package collectors

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"vitals/internal/model"
)

// Cgroups collects per-container and per-systemd-service resource usage (cgroup v2).
type Cgroups struct {
	root    string
	charts  map[string]*model.ChartDef
	docker  *dockerClient
	every   time.Duration
	svcSeen map[string]bool
}

func NewCgroups() *Cgroups {
	return &Cgroups{root: sysPath("fs/cgroup"), charts: map[string]*model.ChartDef{}, docker: newDockerClient(), svcSeen: map[string]bool{}}
}

func (c *Cgroups) Name() string { return "cgroups" }

func (c *Cgroups) Every() time.Duration { return time.Second }

func (c *Cgroups) Init() error {
	if !exists(filepath.Join(c.root, "cgroup.controllers")) {
		return fmt.Errorf("cgroup v2 unified hierarchy not found at %s", c.root)
	}
	return nil
}

type cgroupKind int

const (
	cgContainer cgroupKind = iota
	cgService
)

type cgroupInfo struct {
	path  string
	name  string
	kind  cgroupKind
	ctype string // docker, podman, lxc, kubepods, machine
	image string
}

var (
	reDocker = regexp.MustCompile(`^docker-([0-9a-f]{64})\.scope$`)
	rePodman = regexp.MustCompile(`^libpod-([0-9a-f]{64})\.scope$`)
	reHexID  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reCri    = regexp.MustCompile(`^(?:cri-containerd|crio)-([0-9a-f]{64})\.scope$`)
)

func (c *Cgroups) discover() []cgroupInfo {
	var out []cgroupInfo
	filepath.WalkDir(c.root, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(c.root, p)
		if rel == "." {
			return nil
		}
		if strings.Count(rel, "/") > 6 {
			return filepath.SkipDir
		}
		base := filepath.Base(p)
		parent := filepath.Base(filepath.Dir(p))
		switch {
		case reDocker.MatchString(base):
			id := reDocker.FindStringSubmatch(base)[1]
			out = append(out, cgroupInfo{path: p, name: id, kind: cgContainer, ctype: "docker"})
			return filepath.SkipDir
		case parent == "docker" && reHexID.MatchString(base):
			out = append(out, cgroupInfo{path: p, name: base, kind: cgContainer, ctype: "docker"})
			return filepath.SkipDir
		case rePodman.MatchString(base):
			id := rePodman.FindStringSubmatch(base)[1]
			out = append(out, cgroupInfo{path: p, name: id[:12], kind: cgContainer, ctype: "podman"})
			return filepath.SkipDir
		case reCri.MatchString(base):
			id := reCri.FindStringSubmatch(base)[1]
			out = append(out, cgroupInfo{path: p, name: id[:12], kind: cgContainer, ctype: "kubernetes"})
			return filepath.SkipDir
		case strings.HasPrefix(base, "lxc.payload."):
			out = append(out, cgroupInfo{path: p, name: strings.TrimPrefix(base, "lxc.payload."), kind: cgContainer, ctype: "lxc"})
			return filepath.SkipDir
		case parent == "machine.slice" && strings.HasSuffix(base, ".scope"):
			n := strings.TrimSuffix(strings.TrimPrefix(base, "machine-"), ".scope")
			out = append(out, cgroupInfo{path: p, name: strings.ReplaceAll(n, `\x2d`, "-"), kind: cgContainer, ctype: "vm"})
			return filepath.SkipDir
		case parent == "system.slice" && strings.HasSuffix(base, ".service"):
			out = append(out, cgroupInfo{path: p, name: strings.TrimSuffix(base, ".service"), kind: cgService})
			return filepath.SkipDir
		}
		return nil
	})
	return out
}

func readKVFile(path string) map[string]float64 {
	m := map[string]float64{}
	for _, l := range mustLines(path) {
		f := strings.Fields(l)
		if len(f) == 2 {
			m[f[0]] = pf(f[1])
		}
	}
	return m
}

type cgStats struct {
	cpuUser, cpuSys, throttled, throttledUs float64
	mem, memMax, anon, file, kernel         float64
	rbytes, wbytes, rios, wios              float64
	pids                                    float64
	ok                                      bool
}

func readCgroup(p string) cgStats {
	var s cgStats
	cpu := readKVFile(filepath.Join(p, "cpu.stat"))
	if len(cpu) == 0 {
		return s
	}
	s.ok = true
	s.cpuUser, s.cpuSys = cpu["user_usec"], cpu["system_usec"]
	s.throttled, s.throttledUs = cpu["nr_throttled"], cpu["throttled_usec"]
	if v, ok := readInt(filepath.Join(p, "memory.current")); ok {
		s.mem = float64(v)
	}
	if mx := readString(filepath.Join(p, "memory.max")); mx != "" && mx != "max" {
		s.memMax = pf(mx)
	}
	ms := readKVFile(filepath.Join(p, "memory.stat"))
	s.anon, s.file, s.kernel = ms["anon"], ms["file"], ms["kernel"]+ms["slab"]
	for _, l := range mustLines(filepath.Join(p, "io.stat")) {
		for _, kv := range strings.Fields(l)[1:] {
			parts := strings.SplitN(kv, "=", 2)
			if len(parts) != 2 {
				continue
			}
			switch parts[0] {
			case "rbytes":
				s.rbytes += pf(parts[1])
			case "wbytes":
				s.wbytes += pf(parts[1])
			case "rios":
				s.rios += pf(parts[1])
			case "wios":
				s.wios += pf(parts[1])
			}
		}
	}
	if v, ok := readInt(filepath.Join(p, "pids.current")); ok {
		s.pids = float64(v)
	}
	return s
}

func (c *Cgroups) Collect(b *Batch) error {
	groups := c.discover()
	var names map[string]dockerContainer
	for _, g := range groups {
		if g.ctype == "docker" {
			names = c.docker.containers()
			if _, ok := names[g.name]; !ok && time.Since(c.docker.at) > 2*time.Second {
				c.docker.mu.Lock()
				c.docker.cache = nil // unknown container: refresh names now
				c.docker.mu.Unlock()
				names = c.docker.containers()
			}
		}
	}
	svc := map[string]cgStats{}
	for _, g := range groups {
		st := readCgroup(g.path)
		if !st.ok {
			continue
		}
		if g.kind == cgService {
			svc[g.name] = st
			continue
		}
		name := g.name
		labels := map[string]string{"container_type": g.ctype}
		if g.ctype == "docker" {
			if dc, ok := names[g.name]; ok {
				name = dc.Name
				labels["image"] = dc.Image
				labels["container_id"] = g.name[:12]
			} else {
				name = g.name[:12]
			}
		}
		labels["container_name"] = name
		c.emitContainer(b, sanitize(name), name, labels, st)
	}
	c.emitServices(b, svc)
	if c.docker.available() {
		if counts, ok := c.docker.states(); ok {
			id := "docker.containers_state"
			cd := c.charts[id]
			if cd == nil {
				cd = &model.ChartDef{ID: id, Section: "Containers & VMs", Family: "docker", Context: id, Title: "Docker containers by state", Units: "containers", Type: "stacked", Priority: 29000, UpdateEvery: 1, Plugin: "cgroups",
					Dims: dims(model.AlgAbsolute, 1, 1, "running", "paused", "exited", "created", "restarting")}
				c.charts[id] = cd
			}
			b.Emit(cd, counts)
		}
	}
	return nil
}

func (c *Cgroups) chart(id string, mk func() *model.ChartDef) *model.ChartDef {
	cd := c.charts[id]
	if cd == nil {
		cd = mk()
		cd.ID = id
		cd.Plugin = "cgroups"
		cd.UpdateEvery = 1
		c.charts[id] = cd
	}
	return cd
}

func (c *Cgroups) emitContainer(b *Batch, sid, name string, labels map[string]string, st cgStats) {
	mk := func(metric, ctx, title, units, typ string, off int, d []model.DimDef) *model.ChartDef {
		return c.chart("cgroup_"+sid+"."+metric, func() *model.ChartDef {
			return &model.ChartDef{Section: "Containers & VMs", Family: name, Context: ctx, Title: title, Units: units, Type: typ, Priority: 30000 + off, Labels: labels, Dims: d}
		})
	}
	b.Emit(mk("cpu", "cgroup.cpu", "CPU usage (100% = 1 core)", "percentage", "stacked", 0, dims(model.AlgIncremental, 1, 10000, "user", "system")),
		map[string]float64{"user": st.cpuUser, "system": st.cpuSys})
	b.Emit(mk("throttled", "cgroup.throttled", "CPU throttled periods", "periods/s", "line", 1, dims(model.AlgIncremental, 1, 1, "throttled")),
		map[string]float64{"throttled": st.throttled})
	b.Emit(mk("mem_usage", "cgroup.mem_usage", "Memory used", "MiB", "stacked", 2, dims(model.AlgAbsolute, 1, 1<<20, "anon", "file", "kernel")),
		map[string]float64{"anon": st.anon, "file": st.file, "kernel": st.kernel})
	if st.memMax > 0 {
		b.Emit(mk("mem_utilization", "cgroup.mem_utilization", "Memory utilization of limit", "percentage", "area", 3, dims(model.AlgAbsolute, 1, 1, "utilization")),
			map[string]float64{"utilization": st.mem * 100 / st.memMax})
	}
	rw := dims(model.AlgIncremental, 1, 1024, "read", "write")
	rw[1].Multiplier = -1
	b.Emit(mk("io", "cgroup.io", "I/O bandwidth (all disks)", "KiB/s", "area", 4, rw), map[string]float64{"read": st.rbytes, "write": st.wbytes})
	ops := dims(model.AlgIncremental, 1, 1, "read", "write")
	ops[1].Multiplier = -1
	b.Emit(mk("serviced_ops", "cgroup.serviced_ops", "Serviced I/O operations (all disks)", "operations/s", "line", 5, ops), map[string]float64{"read": st.rios, "write": st.wios})
	b.Emit(mk("pids_current", "cgroup.pids_current", "Number of processes", "pids", "line", 6, dims(model.AlgAbsolute, 1, 1, "pids")), map[string]float64{"pids": st.pids})
}

func (c *Cgroups) emitServices(b *Batch, svc map[string]cgStats) {
	if len(svc) == 0 {
		return
	}
	for k := range svc {
		c.svcSeen[k] = true
	}
	names := make([]string, 0, len(c.svcSeen))
	for k := range c.svcSeen {
		names = append(names, k)
	}
	sort.Strings(names)
	type m struct {
		id, title, units, typ, alg string
		div                        float64
		get                        func(cgStats) float64
	}
	for i, mt := range []m{
		{"cpu", "systemd services CPU utilization (100% = 1 core)", "percentage", "stacked", model.AlgIncremental, 10000, func(s cgStats) float64 { return s.cpuUser + s.cpuSys }},
		{"mem_usage", "systemd services used memory", "MiB", "stacked", model.AlgAbsolute, 1 << 20, func(s cgStats) float64 { return s.mem }},
		{"io_read", "systemd services disk read", "KiB/s", "stacked", model.AlgIncremental, 1024, func(s cgStats) float64 { return s.rbytes }},
		{"io_write", "systemd services disk write", "KiB/s", "stacked", model.AlgIncremental, 1024, func(s cgStats) float64 { return s.wbytes }},
		{"pids_current", "systemd services number of processes", "pids", "stacked", model.AlgAbsolute, 1, func(s cgStats) float64 { return s.pids }},
	} {
		id := "services." + mt.id
		cd := c.charts[id]
		if cd == nil {
			cd = &model.ChartDef{ID: id, Section: "systemd Services", Family: mt.id, Context: id, Title: mt.title, Units: mt.units, Type: mt.typ, Priority: 31000 + i, UpdateEvery: 1, Plugin: "cgroups"}
			c.charts[id] = cd
		}
		if len(cd.Dims) != len(names) {
			cd.Dims = dims(mt.alg, 1, mt.div, names...)
		}
		vals := map[string]float64{}
		for _, n := range names {
			if s, ok := svc[n]; ok {
				vals[n] = mt.get(s)
			}
		}
		b.Emit(cd, vals)
	}
}

// ---- docker API (unix socket) ----

type dockerContainer struct {
	ID    string
	Name  string
	Image string
	State string
}

type dockerClient struct {
	sock   string
	client *http.Client
	mu     sync.Mutex
	cache  map[string]dockerContainer
	at     time.Time
}

func newDockerClient() *dockerClient {
	sock := "/var/run/docker.sock"
	if v := os.Getenv("DOCKER_HOST"); strings.HasPrefix(v, "unix://") {
		sock = strings.TrimPrefix(v, "unix://")
	}
	d := &dockerClient{sock: sock}
	d.client = &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dl net.Dialer
			return dl.DialContext(ctx, "unix", d.sock)
		}}}
	return d
}

func (d *dockerClient) available() bool { return exists(d.sock) }

func (d *dockerClient) list() ([]dockerContainer, error) {
	resp, err := d.client.Get("http://docker/containers/json?all=1")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var raw []struct {
		Id    string
		Names []string
		Image string
		State string
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	out := make([]dockerContainer, 0, len(raw))
	for _, r := range raw {
		n := r.Id[:12]
		if len(r.Names) > 0 {
			n = strings.TrimPrefix(r.Names[0], "/")
		}
		out = append(out, dockerContainer{ID: r.Id, Name: n, Image: r.Image, State: r.State})
	}
	return out, nil
}

func (d *dockerClient) containers() map[string]dockerContainer {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cache != nil && time.Since(d.at) < 10*time.Second {
		return d.cache
	}
	d.at = time.Now()
	if !d.available() {
		return d.cache
	}
	list, err := d.list()
	if err != nil {
		return d.cache
	}
	d.cache = map[string]dockerContainer{}
	for _, c := range list {
		d.cache[c.ID] = c
	}
	return d.cache
}

func (d *dockerClient) states() (map[string]float64, bool) {
	cs := d.containers()
	if cs == nil {
		return nil, false
	}
	m := map[string]float64{"running": 0, "paused": 0, "exited": 0, "created": 0, "restarting": 0}
	for _, c := range cs {
		m[c.State]++
	}
	return m, true
}
