package collectors

import (
	"bytes"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"vitals/internal/model"
)

const clkTck = 100.0

// DefaultAppGroups maps a group name to process-name glob patterns.
var DefaultAppGroups = []AppGroup{
	{"kernel", nil}, // kernel threads (detected by parent pid 2)
	{"system", []string{"systemd*", "*udevd*", "udisksd", "dbus-daemon", "dbus-broker*", "polkitd", "rsyslogd", "cron", "crond", "atd", "irqbalance", "agetty", "login", "snapd", "accounts-daemon", "upowerd", "thermald", "acpid", "chronyd", "ntpd", "auditd", "multipathd", "packagekitd", "ModemManager", "NetworkManager", "wpa_supplicant", "dhclient", "avahi-daemon"}},
	{"ssh", []string{"sshd*", "ssh-agent", "ssh"}},
	{"web", []string{"nginx*", "apache*", "httpd*", "caddy", "lighttpd*", "traefik", "haproxy", "envoy", "varnish*", "squid"}},
	{"sql", []string{"mysqld*", "mariadbd*", "postgres*", "postmaster", "clickhouse*", "sqlservr"}},
	{"nosql", []string{"redis*", "valkey*", "mongod*", "memcached", "cassandra", "etcd", "couchdb", "influxd", "rabbitmq*", "beam.smp", "kafka*", "zookeeper"}},
	{"containers", []string{"dockerd", "docker-proxy", "containerd*", "runc", "podman", "conmon", "crio", "kubelet", "kube-*", "k3s*", "lxc*", "lxd"}},
	{"vms", []string{"qemu*", "libvirtd", "virtqemud", "VBox*", "vmware*"}},
	{"java", []string{"java"}},
	{"python", []string{"python*", "gunicorn*", "uwsgi*", "celery*"}},
	{"nodejs", []string{"node", "npm", "nodejs", "bun", "deno"}},
	{"php", []string{"php*"}},
	{"ruby", []string{"ruby*", "puma*", "unicorn*", "sidekiq*"}},
	{"mail", []string{"master", "postfix*", "qmgr", "pickup", "dovecot*", "exim*", "opendkim", "spamd"}},
	{"dns", []string{"named", "unbound", "dnsmasq", "coredns", "pdns*", "systemd-resolve"}},
	{"monitoring", []string{"vitals", "prometheus", "grafana*", "telegraf", "node_exporter", "*_exporter", "zabbix*", "collectd", "alloy", "otelcol*", "fluent*", "filebeat", "vector"}},
	{"shells", []string{"bash", "sh", "zsh", "fish", "dash", "tmux*", "screen", "su", "sudo"}},
	{"browsers", []string{"chrome*", "chromium*", "firefox*", "Web Content", "Isolated Web*"}},
	{"build", []string{"make", "gcc", "cc1*", "go", "cargo", "rustc", "ld", "clang*", "javac", "gradle*", "mvn"}},
}

// AppGroup is a named set of process patterns.
type AppGroup struct {
	Name     string   `yaml:"name" json:"name"`
	Patterns []string `yaml:"patterns" json:"patterns"`
}

// ProcInfo is a per-process snapshot (used by the processes function).
type ProcInfo struct {
	PID      int     `json:"pid"`
	PPID     int     `json:"ppid"`
	Name     string  `json:"name"`
	Cmd      string  `json:"cmd,omitempty"`
	User     string  `json:"user"`
	Group    string  `json:"group"`
	State    string  `json:"state"`
	CPU      float64 `json:"cpu"`
	RSS      float64 `json:"rss_mib"`
	Swap     float64 `json:"swap_mib"`
	Threads  int     `json:"threads"`
	ReadKBs  float64 `json:"read_kib_s"`
	WriteKBs float64 `json:"write_kib_s"`
	Started  int64   `json:"started"`
	Uptime   float64 `json:"uptime_s"`
	// GPU: the busy percentage of the process's busiest GPU engine (100 is
	// one engine busy all the time), each engine it uses, the GPU memory of
	// its clients and how many it has open. GPUStats is false when the
	// kernel does not report busy time (i915 before Linux 5.19).
	GPU        float64 `json:"gpu,omitempty"`
	GPUEngines string  `json:"gpu_engines,omitempty"`
	GPUMem     float64 `json:"gpu_mem_mib,omitempty"`
	GPUClients int     `json:"gpu_clients,omitempty"`
	GPUStats   bool    `json:"gpu_stats,omitempty"`
}

type procPrev struct {
	start   uint64
	ticks   float64
	rbytes  float64
	wbytes  float64
	fdLimit float64  // soft RLIMIT_NOFILE, read once per process
	fds     float64  // open file descriptors, counted every fdEvery seconds
	fdsAt   int64    // when fds and the status below were read
	uid     int      // from /proc/<pid>/status, read every fdEvery seconds
	swap    float64  // too: both change rarely or slowly
	drmFDs  []string // its file descriptors open on /dev/dri
	drmNext int64    // when to look through its file descriptors again
}

// fdEvery is how often (seconds) each process's open files are counted and
// its status read: they change slowly, and reading them each second was
// most of the collector's work.
const fdEvery = 5

// readStatus returns a process's uid (-1 when unknown) and swap use (bytes)
// from /proc/<pid>/status.
func (a *Apps) readStatus(pid string) (uid int, swap float64) {
	uid = -1
	eachLine(procPath(pid, "status"), func(l []byte) bool {
		if bytes.HasPrefix(l, []byte("Uid:")) {
			if v, ok := parseUint(field1(l[4:])); ok {
				uid = int(v)
			}
		} else if bytes.HasPrefix(l, []byte("VmSwap:")) {
			v, _ := parseUint(field1(l[7:]))
			swap = float64(v) * 1024
			return false // the last line needed
		}
		return true
	})
	return uid, swap
}

// procStat is what the apps collector uses of /proc/<pid>/stat.
type procStat struct {
	name, state         string
	ppid                int
	ticks, threads, rss float64
	start               uint64
}

// readStat parses /proc/<pid>/stat without allocating, except for a
// process name not seen before.
func (a *Apps) readStat(pid string) (procStat, bool) {
	var st procStat
	bp, err := readFileBuf(procPath(pid, "stat"))
	if err != nil {
		return st, false
	}
	defer putReadBuf(bp)
	b := *bp
	lp, rp := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if lp < 0 || rp < lp {
		return st, false
	}
	nb := b[lp+1 : rp]
	if n, ok := a.names[string(nb)]; ok {
		st.name = n
	} else {
		if len(a.names) > 20000 {
			clear(a.names)
			clear(a.groupCache)
		}
		st.name = string(nb)
		a.names[st.name] = st.name
	}
	var f [22][]byte
	rest := bytes.TrimRight(b[rp+1:], "\n")
	n := 0
	for n < len(f) {
		for len(rest) > 0 && rest[0] == ' ' {
			rest = rest[1:]
		}
		if len(rest) == 0 {
			break
		}
		j := bytes.IndexByte(rest, ' ')
		if j < 0 {
			j = len(rest)
		}
		f[n], rest = rest[:j], rest[j:]
		n++
	}
	if n < 22 {
		return st, false
	}
	ppid, _ := parseUint(f[1])
	ut, _ := parseUint(f[11])
	stt, _ := parseUint(f[12])
	th, _ := parseUint(f[17])
	st.start, _ = parseUint(f[19])
	rss, _ := parseUint(f[21])
	st.ppid, st.ticks, st.threads, st.rss = int(ppid), float64(ut+stt), float64(th), float64(rss)
	if len(f[0]) == 1 {
		st.state = oneChar[f[0][0]]
	} else {
		st.state = string(f[0])
	}
	return st, true
}

// oneChar holds the one-letter strings, for process states.
var oneChar = func() (t [256]string) {
	for i := range t {
		t[i] = string(rune(i))
	}
	return
}()

// field1 returns the first whitespace-separated field of b.
func field1(b []byte) []byte {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	j := i
	for j < len(b) && b[j] != ' ' && b[j] != '\t' {
		j++
	}
	return b[i:j]
}

// parseUint parses a decimal number without allocating.
func parseUint(b []byte) (uint64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return v, false
		}
		v = v*10 + uint64(c-'0')
	}
	return v, true
}

// fdSoftLimit reads the "Max open files" soft limit from /proc/<pid>/limits.
func fdSoftLimit(pid string) float64 {
	for _, l := range mustLines(procPath(pid, "limits")) {
		if strings.HasPrefix(l, "Max open files") {
			f := strings.Fields(l[len("Max open files"):])
			if len(f) > 0 && f[0] != "unlimited" {
				return pf(f[0])
			}
		}
	}
	return 0
}

// Apps groups processes into applications and users.
type Apps struct {
	groups   []AppGroup
	prev     map[int]procPrev
	prevT    time.Time
	users    map[int]string
	usersAt  time.Time
	charts   map[string]*model.ChartDef
	seen     map[string]map[string]bool
	pageSize float64
	bootTime float64
	drm      *drmTracker
	gpuCtrs  map[string]bool // containers seen using a GPU
	// process names and the app group of each, so the names are not
	// allocated and matched against every pattern each second
	names      map[string]string
	groupCache map[string]string

	mu   sync.RWMutex
	snap []ProcInfo
}

var appsInstance *Apps

// ProcessSnapshot returns the latest process table (nil if apps disabled).
func ProcessSnapshot() []ProcInfo {
	if appsInstance == nil {
		return nil
	}
	appsInstance.mu.RLock()
	defer appsInstance.mu.RUnlock()
	return append([]ProcInfo(nil), appsInstance.snap...)
}

func NewApps(groups []AppGroup) *Apps {
	if len(groups) == 0 {
		groups = DefaultAppGroups
	}
	a := &Apps{groups: groups, prev: map[int]procPrev{}, charts: map[string]*model.ChartDef{}, seen: map[string]map[string]bool{}, pageSize: float64(os.Getpagesize()),
		drm: newDRMTracker(), gpuCtrs: map[string]bool{}, names: map[string]string{}, groupCache: map[string]string{}}
	appsInstance = a
	return a
}

func (a *Apps) Name() string { return "apps" }

func (a *Apps) Init() error {
	for _, l := range mustLines(procPath("stat")) {
		if strings.HasPrefix(l, "btime ") {
			a.bootTime = pf(strings.TrimPrefix(l, "btime "))
		}
	}
	_, err := os.Stat(procPath("1", "stat"))
	return err
}

func mustLines(p string) []string { l, _ := readLines(p); return l }

func (a *Apps) loadUsers() {
	if time.Since(a.usersAt) < time.Minute && a.users != nil {
		return
	}
	a.usersAt = time.Now()
	a.users = map[int]string{}
	for _, l := range mustLines("/etc/passwd") {
		f := strings.Split(l, ":")
		if len(f) > 2 {
			if uid, err := strconv.Atoi(f[2]); err == nil {
				a.users[uid] = f[0]
			}
		}
	}
}

func (a *Apps) groupOf(name string, ppid, pid int) string {
	if ppid == 2 || pid == 2 {
		return "kernel"
	}
	if g, ok := a.groupCache[name]; ok {
		return g
	}
	g := "other"
match:
	for _, ag := range a.groups {
		for _, p := range ag.Patterns {
			if ok, _ := path.Match(p, name); ok {
				g = ag.Name
				break match
			}
		}
	}
	a.groupCache[name] = g
	return g
}

type agg struct {
	fds, fdPct                             float64
	fdsKnown                               bool
	cpu, mem, swap, threads, procs, rd, wr float64
	gpu                                    float64
}

func (a *Apps) Collect(b *Batch) error {
	a.loadUsers()
	now := time.Now()
	dt := now.Sub(a.prevT).Seconds()
	first := a.prevT.IsZero()
	a.prevT = now
	entries, err := os.ReadDir(ProcRoot)
	if err != nil {
		return err
	}
	byGroup := map[string]*agg{}
	byUser := map[string]*agg{}
	next := make(map[int]procPrev, len(a.prev))
	snap := make([]ProcInfo, 0, len(entries))
	uptime := pf(strings.Fields(readString(procPath("uptime")) + " 0")[0])
	a.drm.begin()
	gpuPIDs := map[int]float64{} // processes with GPU busy time -> % busy
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		st, ok := a.readStat(e.Name())
		if !ok {
			continue
		}
		name, ppid, ticks, threads, start, rss := st.name, st.ppid, st.ticks, st.threads, st.start, st.rss*a.pageSize
		prev, seen := a.prev[pid]
		seen = seen && prev.start == start
		cur := procPrev{start: start, ticks: ticks}
		if seen {
			cur.drmFDs, cur.drmNext = prev.drmFDs, prev.drmNext
			cur.fds, cur.fdsAt, cur.uid, cur.swap = prev.fds, prev.fdsAt, prev.uid, prev.swap
		} else {
			cur.fdsAt = b.T - fdEvery - 1 // read now
		}
		if b.T-cur.fdsAt >= fdEvery || b.T < cur.fdsAt {
			cur.uid, cur.swap = a.readStatus(e.Name())
			cur.fds = countFDs(e.Name())
			cur.fdsAt = b.T - int64(pid%fdEvery) // spread the processes over the interval
			if cur.fdsAt > b.T || b.T-cur.fdsAt >= fdEvery {
				cur.fdsAt = b.T
			}
		}
		uid, swap, fds := cur.uid, cur.swap, cur.fds
		var rb, wb float64
		ioOK := false
		eachLine(procPath(e.Name(), "io"), func(l []byte) bool {
			ioOK = true
			if bytes.HasPrefix(l, []byte("read_bytes:")) {
				v, _ := parseUint(field1(l[11:]))
				rb = float64(v)
			} else if bytes.HasPrefix(l, []byte("write_bytes:")) {
				v, _ := parseUint(field1(l[12:]))
				wb = float64(v)
				return false
			}
			return true
		})
		cur.rbytes, cur.wbytes = rb, wb
		if seen && prev.fdLimit > 0 {
			cur.fdLimit = prev.fdLimit
		} else {
			cur.fdLimit = fdSoftLimit(e.Name())
		}
		gu := a.drm.process(pid, &cur, b.T, uptime-float64(start)/clkTck < 10)
		next[pid] = cur
		var dCPU, dR, dW float64
		if seen && dt > 0 {
			p := prev
			dCPU = (ticks - p.ticks) / clkTck / dt * 100
			if ioOK {
				dR = (rb - p.rbytes) / 1024 / dt
				dW = (wb - p.wbytes) / 1024 / dt
			}
		} else if !first && dt > 0 && a.bootTime > 0 && float64(start)/clkTck > uptime-dt-1 {
			// process started during this interval: all its time is new
			dCPU = ticks / clkTck / dt * 100
		}
		if dCPU < 0 {
			dCPU = 0
		}
		if dR < 0 {
			dR = 0
		}
		if dW < 0 {
			dW = 0
		}
		grp := a.groupOf(name, ppid, pid)
		user := a.users[uid]
		if user == "" {
			user = strconv.Itoa(uid)
		}
		for _, m := range []struct {
			mp  map[string]*agg
			key string
		}{{byGroup, grp}, {byUser, user}} {
			g := m.mp[m.key]
			if g == nil {
				g = &agg{}
				m.mp[m.key] = g
			}
			g.cpu += dCPU
			g.mem += rss
			g.swap += swap
			g.threads += threads
			g.procs++
			g.rd += dR
			g.wr += dW
			if gu.stats {
				g.gpu += gu.busiest()
			}
			if fds >= 0 {
				g.fds += fds
				g.fdsKnown = true
				if cur.fdLimit > 0 {
					g.fdPct = max(g.fdPct, fds*100/cur.fdLimit)
				}
			}
		}
		pi := ProcInfo{PID: pid, PPID: ppid, Name: name, User: user, Group: grp, State: st.state, CPU: dCPU,
			RSS: rss / (1 << 20), Swap: swap / (1 << 20), Threads: int(threads), ReadKBs: dR, WriteKBs: dW,
			Started: int64(a.bootTime + float64(start)/clkTck), Uptime: uptime - float64(start)/clkTck}
		if gu.clients > 0 {
			pi.GPU, pi.GPUEngines, pi.GPUMem, pi.GPUClients, pi.GPUStats = gu.busiest(), gu.describe(), gu.mem/(1<<20), gu.clients, gu.stats
			if gu.stats {
				gpuPIDs[pid] = pi.GPU
			}
		}
		snap = append(snap, pi)
	}
	a.drm.end()
	a.prev = next
	a.mu.Lock()
	a.snap = snap
	a.mu.Unlock()
	if first {
		return nil
	}
	a.emit(b, "apps", "Applications", 20000, byGroup)
	a.emit(b, "users", "Users", 21000, byUser)
	a.emitFDs(b, "app", "app_group", byGroup, 20100)
	a.emitFDs(b, "user", "user", byUser, 21100)
	a.emitGPU(b, gpuPIDs)
	return nil
}

// emitFDs publishes per-group file descriptor charts (Netdata's
// app.fds_open_limit and user.fds_open_limit, which its alerts watch).
func (a *Apps) emitFDs(b *Batch, prefix, label string, m map[string]*agg, prio int) {
	for name, g := range m {
		if !g.fdsKnown {
			continue
		}
		sid := sanitize(name)
		lim := a.charts[prefix+"."+sid+"_fds_open_limit"]
		if lim == nil {
			labels := map[string]string{label: name}
			lim = &model.ChartDef{ID: prefix + "." + sid + "_fds_open_limit", Section: "Applications", Family: "fds", Context: prefix + ".fds_open_limit",
				Title: "Open file descriptors limit utilization", Units: "percentage", Type: "line", Priority: prio, UpdateEvery: 1, Plugin: "apps",
				Labels: labels, Dims: dims(model.AlgAbsolute, 1, 1, "limit")}
			a.charts[lim.ID] = lim
			open := &model.ChartDef{ID: prefix + "." + sid + "_fds_open", Section: "Applications", Family: "fds", Context: prefix + ".fds_open",
				Title: "Open file descriptors", Units: "fds", Type: "line", Priority: prio + 1, UpdateEvery: 1, Plugin: "apps",
				Labels: labels, Dims: dims(model.AlgAbsolute, 1, 1, "fds")}
			a.charts[open.ID] = open
		}
		b.Emit(lim, map[string]float64{"limit": g.fdPct})
		b.Emit(a.charts[prefix+"."+sid+"_fds_open"], map[string]float64{"fds": g.fds})
	}
}

func (a *Apps) emit(b *Batch, prefix, section string, prio int, m map[string]*agg) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	type metric struct {
		id, title, units, typ string
		get                   func(*agg) float64
		div                   float64
	}
	metrics := []metric{
		{"cpu", "CPU utilization", "percentage", "stacked", func(g *agg) float64 { return g.cpu }, 1},
		{"mem", "Memory (RSS)", "MiB", "stacked", func(g *agg) float64 { return g.mem }, 1 << 20},
		{"swap", "Swap usage", "MiB", "stacked", func(g *agg) float64 { return g.swap }, 1 << 20},
		{"threads", "Threads", "threads", "stacked", func(g *agg) float64 { return g.threads }, 1},
		{"processes", "Processes", "processes", "stacked", func(g *agg) float64 { return g.procs }, 1},
		{"preads", "Disk reads", "KiB/s", "stacked", func(g *agg) float64 { return g.rd }, 1},
		{"pwrites", "Disk writes", "KiB/s", "stacked", func(g *agg) float64 { return g.wr }, 1},
	}
	if a.drm.stats {
		metrics = append(metrics, metric{"gpu", "GPU utilization", "percentage", "stacked", func(g *agg) float64 { return g.gpu }, 1})
	}
	seen := a.seen[prefix]
	if seen == nil {
		seen = map[string]bool{}
		a.seen[prefix] = seen
	}
	for _, k := range keys {
		seen[k] = true
	}
	all := make([]string, 0, len(seen))
	for k := range seen {
		all = append(all, k)
	}
	sort.Strings(all)
	for i, mt := range metrics {
		id := prefix + "." + mt.id
		c := a.charts[id]
		if c == nil {
			c = &model.ChartDef{ID: id, Section: section, Family: mt.id, Context: id, Title: section + " " + mt.title, Units: mt.units, Type: mt.typ, Priority: prio + i, UpdateEvery: 1, Plugin: "apps"}
			a.charts[id] = c
		}
		if len(c.Dims) != len(all) {
			c.Dims = dims(model.AlgAbsolute, 1, mt.div, all...)
		}
		vals := make(map[string]float64, len(all))
		for _, k := range all {
			if g := m[k]; g != nil {
				vals[k] = mt.get(g)
			} else {
				vals[k] = 0
			}
		}
		b.Emit(c, vals)
	}
}
