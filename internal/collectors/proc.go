package collectors

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"vitals/internal/model"
)

// Proc collects system metrics from /proc and /sys.
type Proc struct {
	charts   map[string]*model.ChartDef
	diskPrev map[string][]float64
	cores    int
}

func NewProc() *Proc {
	return &Proc{charts: map[string]*model.ChartDef{}, diskPrev: map[string][]float64{}}
}

func (p *Proc) Name() string { return "proc" }

func (p *Proc) Init() error {
	if !exists(procPath("stat")) {
		return fmt.Errorf("%s/stat not found (not Linux?)", ProcRoot)
	}
	return nil
}

// chart returns a cached chart definition, creating it with mk on first use.
func (p *Proc) chart(id string, mk func() *model.ChartDef) *model.ChartDef {
	c := p.charts[id]
	if c == nil {
		c = mk()
		c.ID = id
		if c.Plugin == "" {
			c.Plugin = "proc"
		}
		p.charts[id] = c
	}
	return c
}

func def(section, family, ctx, title, units, typ string, prio int, d []model.DimDef) *model.ChartDef {
	return &model.ChartDef{Section: section, Family: family, Context: ctx, Title: title, Units: units, Type: typ, Priority: prio, UpdateEvery: 1, Dims: d}
}

func (p *Proc) Collect(b *Batch) error {
	p.stat(b)
	p.loadavg(b)
	p.meminfo(b)
	p.vmstat(b)
	p.pressure(b)
	p.misc(b)
	p.diskstats(b)
	p.filesystems(b)
	p.netdev(b)
	p.snmp(b)
	p.sockstat(b)
	p.softnet(b)
	p.cpufreq(b)
	p.zfs(b)
	return nil
}

var cpuStates = []string{"user", "nice", "system", "idle", "iowait", "irq", "softirq", "steal", "guest", "guest_nice"}

func cpuDims() []model.DimDef {
	order := []string{"guest_nice", "guest", "steal", "softirq", "irq", "user", "system", "nice", "iowait", "idle"}
	d := dims(model.AlgPctOfIncRow, 1, 1, order...)
	d[len(d)-1].Hidden = true
	return d
}

func (p *Proc) stat(b *Batch) {
	lines, err := readLines(procPath("stat"))
	if err != nil {
		return
	}
	cores := 0
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		switch {
		case f[0] == "cpu" || strings.HasPrefix(f[0], "cpu"):
			vals := map[string]float64{}
			for i, s := range cpuStates {
				if i+1 < len(f) {
					vals[s] = pf(f[i+1])
				}
			}
			// guest time is already included in user/nice
			vals["user"] -= vals["guest"]
			vals["nice"] -= vals["guest_nice"]
			if f[0] == "cpu" {
				c := p.chart("system.cpu", func() *model.ChartDef {
					return def("System Overview", "cpu", "system.cpu", "Total CPU utilization", "percentage", "stacked", 100, cpuDims())
				})
				b.Emit(c, vals)
			} else {
				cores++
				id := "cpu." + f[0]
				c := p.chart(id, func() *model.ChartDef {
					n, _ := strconv.Atoi(strings.TrimPrefix(f[0], "cpu"))
					d := def("CPUs", "utilization", "cpu.cpu", "Core utilization", "percentage", "stacked", 1000+n, cpuDims())
					d.Labels = map[string]string{"cpu": f[0]}
					return d
				})
				b.Emit(c, vals)
			}
		case f[0] == "intr":
			b.Emit(p.chart("system.intr", func() *model.ChartDef {
				return def("System Overview", "interrupts", "system.intr", "CPU interrupts", "interrupts/s", "line", 430, dims(model.AlgIncremental, 1, 1, "interrupts"))
			}), map[string]float64{"interrupts": pf(f[1])})
		case f[0] == "ctxt":
			b.Emit(p.chart("system.ctxt", func() *model.ChartDef {
				return def("System Overview", "processes", "system.ctxt", "CPU context switches", "context switches/s", "line", 420, dims(model.AlgIncremental, 1, 1, "switches"))
			}), map[string]float64{"switches": pf(f[1])})
		case f[0] == "processes":
			b.Emit(p.chart("system.forks", func() *model.ChartDef {
				return def("System Overview", "processes", "system.forks", "Started processes", "processes/s", "line", 410, dims(model.AlgIncremental, 1, 1, "started"))
			}), map[string]float64{"started": pf(f[1])})
		}
	}
	var running, blocked float64
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) == 2 && f[0] == "procs_running" {
			running = pf(f[1])
		}
		if len(f) == 2 && f[0] == "procs_blocked" {
			blocked = pf(f[1])
		}
	}
	b.Emit(p.chart("system.processes", func() *model.ChartDef {
		return def("System Overview", "processes", "system.processes", "System processes", "processes", "line", 400, dims(model.AlgAbsolute, 1, 1, "running", "blocked"))
	}), map[string]float64{"running": running, "blocked": blocked})
	p.cores = cores
}

func (p *Proc) loadavg(b *Batch) {
	f := strings.Fields(readString(procPath("loadavg")))
	if len(f) < 4 {
		return
	}
	b.Emit(p.chart("system.load", func() *model.ChartDef {
		return def("System Overview", "load", "system.load", "System load average", "load", "line", 110, dims(model.AlgAbsolute, 1, 1, "load1", "load5", "load15"))
	}), map[string]float64{"load1": pf(f[0]), "load5": pf(f[1]), "load15": pf(f[2])})
	if parts := strings.Split(f[3], "/"); len(parts) == 2 {
		c := b.Emit(p.chart("system.active_processes", func() *model.ChartDef {
			return def("System Overview", "processes", "system.active_processes", "System active threads", "threads", "line", 405, dims(model.AlgAbsolute, 1, 1, "active"))
		}), map[string]float64{"active": pf(parts[1])})
		// chart variables Netdata's alerts expect
		if v, ok := readInt(procPath("sys/kernel/pid_max")); ok {
			c.SetVar("pidmax", float64(v))
		}
	}
}

func parseKV(path string) map[string]float64 {
	lines, _ := readLines(path)
	m := make(map[string]float64, len(lines))
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		m[strings.TrimSuffix(f[0], ":")] = pf(f[1])
	}
	return m
}

func (p *Proc) meminfo(b *Batch) {
	m := parseKV(procPath("meminfo"))
	if len(m) == 0 {
		return
	}
	// values are KiB
	total, free := m["MemTotal"], m["MemFree"]
	cached := m["Cached"] + m["SReclaimable"] - m["Shmem"]
	buffers := m["Buffers"]
	used := total - free - cached - buffers
	if used < 0 {
		used = total - free
	}
	mib := 1024.0
	b.Emit(p.chart("system.ram", func() *model.ChartDef {
		return def("System Overview", "ram", "system.ram", "System RAM", "MiB", "stacked", 200, dims(model.AlgAbsolute, 1, mib, "free", "used", "cached", "buffers"))
	}), map[string]float64{"free": free, "used": used, "cached": cached, "buffers": buffers})
	if v, ok := m["MemAvailable"]; ok {
		b.Emit(p.chart("mem.available", func() *model.ChartDef {
			return def("Memory", "overview", "mem.available", "Available RAM for applications", "MiB", "area", 2000, dims(model.AlgAbsolute, 1, mib, "avail"))
		}), map[string]float64{"avail": v})
	}
	if st := m["SwapTotal"]; st > 0 {
		b.Emit(p.chart("mem.swap", func() *model.ChartDef {
			return def("Memory", "swap", "mem.swap", "System swap", "MiB", "stacked", 2010, dims(model.AlgAbsolute, 1, mib, "free", "used"))
		}), map[string]float64{"free": m["SwapFree"], "used": st - m["SwapFree"]})
	}
	b.Emit(p.chart("mem.committed", func() *model.ChartDef {
		return def("Memory", "overview", "mem.committed", "Committed (allocated) memory", "MiB", "area", 2020, dims(model.AlgAbsolute, 1, mib, "Committed_AS"))
	}), map[string]float64{"Committed_AS": m["Committed_AS"]})
	b.Emit(p.chart("mem.writeback", func() *model.ChartDef {
		return def("Memory", "kernel", "mem.writeback", "Writeback memory", "MiB", "line", 2030, dims(model.AlgAbsolute, 1, mib, "Dirty", "Writeback"))
	}), map[string]float64{"Dirty": m["Dirty"], "Writeback": m["Writeback"]})
	b.Emit(p.chart("mem.kernel", func() *model.ChartDef {
		return def("Memory", "kernel", "mem.kernel", "Memory used by the kernel", "MiB", "stacked", 2040, dims(model.AlgAbsolute, 1, mib, "Slab", "KernelStack", "PageTables", "VmallocUsed"))
	}), map[string]float64{"Slab": m["Slab"], "KernelStack": m["KernelStack"], "PageTables": m["PageTables"], "VmallocUsed": m["VmallocUsed"]})
	b.Emit(p.chart("mem.slab", func() *model.ChartDef {
		return def("Memory", "kernel", "mem.slab", "Reclaimable kernel memory", "MiB", "stacked", 2050, dims(model.AlgAbsolute, 1, mib, "reclaimable", "unreclaimable"))
	}), map[string]float64{"reclaimable": m["SReclaimable"], "unreclaimable": m["SUnreclaim"]})
	if m["HugePages_Total"] > 0 {
		b.Emit(p.chart("mem.hugepages", func() *model.ChartDef {
			return def("Memory", "hugepages", "mem.hugepages", "Dedicated HugePages memory", "MiB", "stacked", 2060, dims(model.AlgAbsolute, 1, 1, "free", "used", "surplus", "reserved"))
		}), map[string]float64{
			"free": m["HugePages_Free"] * m["Hugepagesize"] / 1024, "used": (m["HugePages_Total"] - m["HugePages_Free"]) * m["Hugepagesize"] / 1024,
			"surplus": m["HugePages_Surp"] * m["Hugepagesize"] / 1024, "reserved": m["HugePages_Rsvd"] * m["Hugepagesize"] / 1024})
	}
}

func (p *Proc) vmstat(b *Batch) {
	m := parseKV(procPath("vmstat"))
	if len(m) == 0 {
		return
	}
	b.Emit(p.chart("system.pgpgio", func() *model.ChartDef {
		d := dims(model.AlgIncremental, 1, 1, "in", "out")
		d[1].Multiplier = -1
		return def("System Overview", "disk", "system.pgpgio", "Memory paged from/to disk", "KiB/s", "area", 160, d)
	}), map[string]float64{"in": m["pgpgin"], "out": m["pgpgout"]})
	b.Emit(p.chart("mem.pgfaults", func() *model.ChartDef {
		d := dims(model.AlgIncremental, 1, 1, "minor", "major")
		d[1].Multiplier = -1
		return def("Memory", "page faults", "mem.pgfaults", "Memory page faults", "faults/s", "line", 2100, d)
	}), map[string]float64{"minor": m["pgfault"] - m["pgmajfault"], "major": m["pgmajfault"]})
	b.Emit(p.chart("mem.swapio", func() *model.ChartDef {
		d := dims(model.AlgIncremental, 4, 1, "in", "out")
		d[1].Multiplier = -4
		return def("Memory", "swap", "mem.swapio", "Swap I/O", "KiB/s", "area", 2015, d)
	}), map[string]float64{"in": m["pswpin"], "out": m["pswpout"]})
	if v, ok := m["oom_kill"]; ok {
		b.Emit(p.chart("mem.oom_kill", func() *model.ChartDef {
			return def("Memory", "OOM kills", "mem.oom_kill", "Out of memory kills", "kills/s", "line", 2110, dims(model.AlgIncremental, 1, 1, "kills"))
		}), map[string]float64{"kills": v})
	}
}

func (p *Proc) pressure(b *Batch) {
	for i, res := range []string{"cpu", "memory", "io"} {
		lines, err := readLines(procPath("pressure", res))
		if err != nil {
			continue
		}
		for _, l := range lines {
			f := strings.Fields(l)
			if len(f) < 5 {
				continue
			}
			kind := f[0] // some|full
			vals := map[string]float64{}
			for _, kv := range f[1:] {
				parts := strings.SplitN(kv, "=", 2)
				if len(parts) == 2 && strings.HasPrefix(parts[0], "avg") {
					vals["some"+strings.TrimPrefix(parts[0], "avg")] = pf(parts[1])
				}
			}
			if res == "cpu" && kind == "full" && vals["some10"] == 0 && vals["some60"] == 0 && vals["some300"] == 0 {
				continue
			}
			id := "system." + res + "_" + kind + "_pressure"
			prio := []int{115, 215, 155}[i]
			if kind == "full" {
				prio++
			}
			title := fmt.Sprintf("%s pressure (%s)", map[string]string{"cpu": "CPU", "memory": "Memory", "io": "I/O"}[res], kind)
			family := map[string]string{"cpu": "cpu", "memory": "ram", "io": "disk"}[res]
			c := p.chart(id, func() *model.ChartDef {
				d := []model.DimDef{{ID: "some10", Name: kind + " 10"}, {ID: "some60", Name: kind + " 60"}, {ID: "some300", Name: kind + " 300"}}
				return def("System Overview", family, id, title, "percentage", "line", prio, d)
			})
			b.Emit(c, vals)
		}
	}
}

func (p *Proc) misc(b *Batch) {
	if up := strings.Fields(readString(procPath("uptime"))); len(up) > 0 {
		b.Emit(p.chart("system.uptime", func() *model.ChartDef {
			return def("System Overview", "uptime", "system.uptime", "System uptime", "seconds", "line", 1000, dims(model.AlgAbsolute, 1, 1, "uptime"))
		}), map[string]float64{"uptime": pf(up[0])})
	}
	if v, ok := readInt(procPath("sys/kernel/random/entropy_avail")); ok {
		b.Emit(p.chart("system.entropy", func() *model.ChartDef {
			return def("System Overview", "entropy", "system.entropy", "Available entropy", "entropy", "line", 500, dims(model.AlgAbsolute, 1, 1, "entropy"))
		}), map[string]float64{"entropy": float64(v)})
	}
	if f := strings.Fields(readString(procPath("sys/fs/file-nr"))); len(f) == 3 {
		used, max := pf(f[0])-pf(f[1]), pf(f[2])
		b.Emit(p.chart("system.file_nr_used", func() *model.ChartDef {
			return def("System Overview", "files", "system.file_nr_used", "File descriptors", "files", "line", 510, dims(model.AlgAbsolute, 1, 1, "used"))
		}), map[string]float64{"used": used})
		if max > 0 && max < 1e18 {
			b.Emit(p.chart("system.file_nr_utilization", func() *model.ChartDef {
				return def("System Overview", "files", "system.file_nr_utilization", "File descriptors utilization", "percentage", "line", 511, dims(model.AlgAbsolute, 1, 1, "used"))
			}), map[string]float64{"used": used * 100 / max})
		}
	}
	if v, ok := readInt(procPath("sys/net/netfilter/nf_conntrack_count")); ok {
		max, _ := readInt(procPath("sys/net/netfilter/nf_conntrack_max"))
		c := b.Emit(p.chart("netfilter.conntrack_sockets", func() *model.ChartDef {
			return def("Networking", "netfilter", "netfilter.conntrack_sockets", "Connection tracker connections", "active connections", "line", 5800, dims(model.AlgAbsolute, 1, 1, "connections", "max"))
		}), map[string]float64{"connections": float64(v), "max": float64(max)})
		c.SetVar("netfilter_conntrack_max", float64(max))
	}
}

// ---- disks ----

func diskName(dev string) string {
	if n := readString(sysPath("block", dev, "dm", "name")); n != "" {
		return n
	}
	return dev
}

func (p *Proc) diskstats(b *Batch) {
	lines, err := readLines(procPath("diskstats"))
	if err != nil {
		return
	}
	var totR, totW float64
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 14 {
			continue
		}
		dev := f[2]
		if strings.HasPrefix(dev, "loop") || strings.HasPrefix(dev, "ram") || strings.HasPrefix(dev, "fd") {
			continue
		}
		if !exists(sysPath("block", dev)) { // partitions are not top-level in /sys/block
			continue
		}
		reads, rsect, rms := pf(f[3]), pf(f[5]), pf(f[6])
		writes, wsect, wms := pf(f[7]), pf(f[9]), pf(f[10])
		inprog, ioms, wtd := pf(f[11]), pf(f[12]), pf(f[13])
		if reads == 0 && writes == 0 {
			continue
		}
		physical := !strings.HasPrefix(dev, "dm-") && !strings.HasPrefix(dev, "md") && !strings.HasPrefix(dev, "zram")
		if physical {
			totR += rsect
			totW += wsect
		}
		name := diskName(dev)
		sid := sanitize(name)
		labels := map[string]string{"device": dev, "disk": name}
		mk := func(prefix, ctx, title, units, typ string, prio int, d []model.DimDef) *model.ChartDef {
			return p.chart(prefix+"."+sid, func() *model.ChartDef {
				c := def("Disks", name, ctx, title, units, typ, prio, d)
				c.Labels = labels
				return c
			})
		}
		rw := func(alg string, mul, div float64) []model.DimDef {
			d := dims(alg, mul, div, "reads", "writes")
			d[1].Multiplier = -mul
			return d
		}
		b.Emit(mk("disk", "disk.io", "Disk I/O bandwidth", "KiB/s", "area", 3000, rw(model.AlgIncremental, 512, 1024)), map[string]float64{"reads": rsect, "writes": wsect})
		b.Emit(mk("disk_ops", "disk.ops", "Disk completed I/O operations", "operations/s", "line", 3001, rw(model.AlgIncremental, 1, 1)), map[string]float64{"reads": reads, "writes": writes})
		b.Emit(mk("disk_util", "disk.util", "Disk utilization time", "% of time working", "area", 3002, dims(model.AlgIncremental, 1, 10, "utilization")), map[string]float64{"utilization": ioms})
		b.Emit(mk("disk_backlog", "disk.backlog", "Disk backlog", "milliseconds", "area", 3003, dims(model.AlgIncremental, 1, 1, "backlog")), map[string]float64{"backlog": wtd})
		b.Emit(mk("disk_qops", "disk.qops", "Disk current I/O operations", "operations", "line", 3004, dims(model.AlgAbsolute, 1, 1, "operations")), map[string]float64{"operations": inprog})
		// average completion time per op
		cur := []float64{reads, writes, rms, wms}
		if prev, ok := p.diskPrev[dev]; ok {
			aw := map[string]float64{"reads": 0, "writes": 0}
			if dr := cur[0] - prev[0]; dr > 0 {
				aw["reads"] = (cur[2] - prev[2]) / dr
			}
			if dw := cur[1] - prev[1]; dw > 0 {
				aw["writes"] = -(cur[3] - prev[3]) / dw
			}
			b.Emit(mk("disk_await", "disk.await", "Average completed I/O operation time", "milliseconds/operation", "line", 3005, dims(model.AlgAbsolute, 1, 1, "reads", "writes")), aw)
		}
		p.diskPrev[dev] = cur
	}
	b.Emit(p.chart("system.io", func() *model.ChartDef {
		d := dims(model.AlgIncremental, 512, 1024, "in", "out")
		d[1].Multiplier = -512
		return def("System Overview", "disk", "system.io", "Disk I/O", "KiB/s", "area", 150, d)
	}), map[string]float64{"in": totR, "out": totW})
}

var skipFS = map[string]bool{"proc": true, "sysfs": true, "devtmpfs": true, "devpts": true, "cgroup": true, "cgroup2": true, "pstore": true,
	"bpf": true, "tracefs": true, "debugfs": true, "securityfs": true, "mqueue": true, "hugetlbfs": true, "configfs": true, "fusectl": true,
	"autofs": true, "binfmt_misc": true, "squashfs": true, "nsfs": true, "tmpfs": true, "ramfs": true, "rpc_pipefs": true, "nfsd": true,
	"nfs": true, "nfs4": true, "cifs": true, "smb3": true, "fuse.sshfs": true, "fuse.gvfsd-fuse": true, "efivarfs": true, "selinuxfs": true, "fuse.lxcfs": true}

func (p *Proc) filesystems(b *Batch) {
	lines, err := readLines(procPath("self/mounts"))
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		dev, mnt, fstype := f[0], unescapeMount(f[1]), f[2]
		if skipFS[fstype] || seen[mnt] {
			continue
		}
		if strings.HasPrefix(mnt, "/proc") || strings.HasPrefix(mnt, "/sys") || strings.HasPrefix(mnt, "/snap/") ||
			strings.HasPrefix(mnt, "/var/lib/docker") || strings.HasPrefix(mnt, "/run/") || strings.HasPrefix(mnt, "/var/lib/kubelet") {
			continue
		}
		if fstype == "overlay" && mnt != "/" {
			continue
		}
		seen[mnt] = true
		var st syscall.Statfs_t
		if syscall.Statfs(mnt, &st) != nil || st.Blocks == 0 {
			continue
		}
		bs := float64(st.Bsize)
		total, free, avail := float64(st.Blocks)*bs, float64(st.Bfree)*bs, float64(st.Bavail)*bs
		sid := sanitize(mnt)
		if mnt == "/" {
			sid = "_"
		}
		labels := map[string]string{"mount_point": mnt, "filesystem": fstype, "device": dev}
		b.Emit(p.chart("disk_space."+sid, func() *model.ChartDef {
			c := def("Mount Points", mnt, "disk.space", "Disk space usage", "GiB", "stacked", 4000, dims(model.AlgAbsolute, 1, 1<<30, "avail", "used", "reserved_for_root"))
			c.Labels = labels
			return c
		}), map[string]float64{"avail": avail, "used": total - free, "reserved_for_root": free - avail})
		if st.Files > 0 {
			ifree, iavail := float64(st.Ffree), float64(st.Ffree)
			b.Emit(p.chart("disk_inodes."+sid, func() *model.ChartDef {
				c := def("Mount Points", mnt, "disk.inodes", "Disk files (inodes) usage", "inodes", "stacked", 4001, dims(model.AlgAbsolute, 1, 1, "avail", "used", "reserved_for_root"))
				c.Labels = labels
				return c
			}), map[string]float64{"avail": iavail, "used": float64(st.Files) - ifree, "reserved_for_root": ifree - iavail})
		}
	}
}

func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ---- network ----

func (p *Proc) netdev(b *Batch) {
	lines, err := readLines(procPath("net/dev"))
	if err != nil {
		return
	}
	for _, l := range lines {
		i := strings.Index(l, ":")
		if i < 0 {
			continue
		}
		iface := strings.TrimSpace(l[:i])
		f := strings.Fields(l[i+1:])
		if len(f) < 16 {
			continue
		}
		rb, rp, rerr, rdrop, rmc := pf(f[0]), pf(f[1]), pf(f[2]), pf(f[3]), pf(f[7])
		tb, tp, terr, tdrop := pf(f[8]), pf(f[9]), pf(f[10]), pf(f[11])
		sid := sanitize(iface)
		virtual := !exists(sysPath("class/net", iface, "device"))
		labels := map[string]string{"device": iface, "interface_type": map[bool]string{true: "virtual", false: "real"}[virtual]}
		prio := 5100
		if virtual {
			prio = 5300
		}
		mk := func(prefix, ctx, title, units, typ string, off int, d []model.DimDef) *model.ChartDef {
			return p.chart(prefix+"."+sid, func() *model.ChartDef {
				c := def("Network Interfaces", iface, ctx, title, units, typ, prio+off, d)
				c.Labels = labels
				return c
			})
		}
		rs := func(ids []string, mul, div float64) []model.DimDef {
			d := dims(model.AlgIncremental, mul, div, ids...)
			d[1].Multiplier = -mul
			return d
		}
		netc := b.Emit(mk("net", "net.net", "Bandwidth", "kilobits/s", "area", 0, rs([]string{"received", "sent"}, 8, 1000)), map[string]float64{"received": rb, "sent": tb})
		speed := 0.0 // kilobits/s, 0 when unknown (Netdata's nic_speed_max)
		if !virtual {
			if sp, ok := readInt(sysPath("class/net", iface, "speed")); ok && sp > 0 {
				speed = float64(sp) * 1000
			}
		}
		netc.SetVar("nic_speed_max", speed)
		b.Emit(mk("net_packets", "net.packets", "Packets", "packets/s", "line", 1, append(rs([]string{"received", "sent"}, 1, 1), model.DimDef{ID: "multicast", Algorithm: model.AlgIncremental})), map[string]float64{"received": rp, "sent": tp, "multicast": rmc})
		b.Emit(mk("net_errors", "net.errors", "Interface errors", "errors/s", "line", 2, rs([]string{"inbound", "outbound"}, 1, 1)), map[string]float64{"inbound": rerr, "outbound": terr})
		b.Emit(mk("net_drops", "net.drops", "Interface drops", "drops/s", "line", 3, rs([]string{"inbound", "outbound"}, 1, 1)), map[string]float64{"inbound": rdrop, "outbound": tdrop})
		if !virtual {
			if sp, ok := readInt(sysPath("class/net", iface, "speed")); ok && sp > 0 {
				b.Emit(mk("net_speed", "net.speed", "Interface speed", "kilobits/s", "line", 4, dims(model.AlgAbsolute, 1, 1, "speed")), map[string]float64{"speed": float64(sp) * 1000})
			}
		}
		state := readString(sysPath("class/net", iface, "operstate"))
		up := 0.0
		if state == "up" || state == "unknown" {
			up = 1
		}
		b.Emit(mk("net_operstate", "net.operstate", "Interface operational state", "state", "line", 5, dims(model.AlgAbsolute, 1, 1, "up")), map[string]float64{"up": up})
	}
}

// parseSNMPTable parses /proc/net/{snmp,netstat} style header/value line pairs.
func parseSNMPTable(path string) map[string]map[string]float64 {
	lines, err := readLines(path)
	out := map[string]map[string]float64{}
	if err != nil {
		return out
	}
	for i := 0; i+1 < len(lines); i += 2 {
		h, v := strings.Fields(lines[i]), strings.Fields(lines[i+1])
		if len(h) != len(v) || len(h) < 2 {
			continue
		}
		proto := strings.TrimSuffix(h[0], ":")
		m := map[string]float64{}
		for j := 1; j < len(h); j++ {
			m[h[j]] = pf(v[j])
		}
		out[proto] = m
	}
	return out
}

func (p *Proc) snmp(b *Batch) {
	s := parseSNMPTable(procPath("net/snmp"))
	n := parseSNMPTable(procPath("net/netstat"))
	rs := func(ids []string, mul, div float64) []model.DimDef {
		d := dims(model.AlgIncremental, mul, div, ids...)
		d[1].Multiplier = -mul
		return d
	}
	if ip := n["IpExt"]; ip != nil {
		b.Emit(p.chart("system.net", func() *model.ChartDef {
			return def("System Overview", "network", "system.net", "Physical network interfaces aggregated bandwidth", "kilobits/s", "area", 300, rs([]string{"received", "sent"}, 8, 1000))
		}), map[string]float64{"received": ip["InOctets"], "sent": ip["OutOctets"]})
	}
	if ip := s["Ip"]; ip != nil {
		b.Emit(p.chart("ipv4.packets", func() *model.ChartDef {
			return def("Networking", "ipv4", "ipv4.packets", "IPv4 packets", "packets/s", "line", 5500, append(rs([]string{"received", "sent"}, 1, 1),
				model.DimDef{ID: "forwarded", Algorithm: model.AlgIncremental}, model.DimDef{ID: "delivered", Algorithm: model.AlgIncremental}))
		}), map[string]float64{"received": ip["InReceives"], "sent": ip["OutRequests"], "forwarded": ip["ForwDatagrams"], "delivered": ip["InDelivers"]})
	}
	if t := s["Tcp"]; t != nil {
		b.Emit(p.chart("ipv4.tcpsock", func() *model.ChartDef {
			return def("Networking", "tcp", "ipv4.tcpsock", "TCP connections", "active connections", "line", 5600, dims(model.AlgAbsolute, 1, 1, "connections"))
		}), map[string]float64{"connections": t["CurrEstab"]})
		b.Emit(p.chart("ipv4.tcpopens", func() *model.ChartDef {
			return def("Networking", "tcp", "ipv4.tcpopens", "TCP opens", "connections/s", "line", 5601, dims(model.AlgIncremental, 1, 1, "active", "passive"))
		}), map[string]float64{"active": t["ActiveOpens"], "passive": t["PassiveOpens"]})
		b.Emit(p.chart("ipv4.tcperrors", func() *model.ChartDef {
			return def("Networking", "tcp", "ipv4.tcperrors", "TCP errors", "packets/s", "line", 5602, dims(model.AlgIncremental, 1, 1, "InErrs", "InCsumErrors", "RetransSegs"))
		}), map[string]float64{"InErrs": t["InErrs"], "InCsumErrors": t["InCsumErrors"], "RetransSegs": t["RetransSegs"]})
		b.Emit(p.chart("ipv4.tcphandshake", func() *model.ChartDef {
			return def("Networking", "tcp", "ipv4.tcphandshake", "TCP handshake issues", "events/s", "line", 5603, dims(model.AlgIncremental, 1, 1, "EstabResets", "OutRsts", "AttemptFails"))
		}), map[string]float64{"EstabResets": t["EstabResets"], "OutRsts": t["OutRsts"], "AttemptFails": t["AttemptFails"]})
	}
	if te := n["TcpExt"]; te != nil {
		b.Emit(p.chart("ipv4.tcplistenissues", func() *model.ChartDef {
			return def("Networking", "tcp", "ipv4.tcplistenissues", "TCP listen queue issues", "packets/s", "line", 5604, dims(model.AlgIncremental, 1, 1, "overflows", "drops"))
		}), map[string]float64{"overflows": te["ListenOverflows"], "drops": te["ListenDrops"]})
		b.Emit(p.chart("ipv4.tcpconnaborts", func() *model.ChartDef {
			return def("Networking", "tcp", "ipv4.tcpconnaborts", "TCP connection aborts", "connections/s", "line", 5605, dims(model.AlgIncremental, 1, 1, "baddata", "userclosed", "nomemory", "timeout", "linger"))
		}), map[string]float64{"baddata": te["TCPAbortOnData"], "userclosed": te["TCPAbortOnClose"], "nomemory": te["TCPAbortOnMemory"], "timeout": te["TCPAbortOnTimeout"], "linger": te["TCPAbortOnLinger"]})
	}
	if u := s["Udp"]; u != nil {
		b.Emit(p.chart("ipv4.udppackets", func() *model.ChartDef {
			return def("Networking", "udp", "ipv4.udppackets", "UDP packets", "packets/s", "line", 5700, rs([]string{"received", "sent"}, 1, 1))
		}), map[string]float64{"received": u["InDatagrams"], "sent": u["OutDatagrams"]})
		b.Emit(p.chart("ipv4.udperrors", func() *model.ChartDef {
			return def("Networking", "udp", "ipv4.udperrors", "UDP errors", "events/s", "line", 5701, dims(model.AlgIncremental, 1, 1, "RcvbufErrors", "SndbufErrors", "InErrors", "NoPorts", "InCsumErrors"))
		}), map[string]float64{"RcvbufErrors": u["RcvbufErrors"], "SndbufErrors": u["SndbufErrors"], "InErrors": u["InErrors"], "NoPorts": u["NoPorts"], "InCsumErrors": u["InCsumErrors"]})
	}
	if ic := s["Icmp"]; ic != nil {
		b.Emit(p.chart("ipv4.icmp", func() *model.ChartDef {
			return def("Networking", "icmp", "ipv4.icmp", "IPv4 ICMP packets", "packets/s", "line", 5750, rs([]string{"received", "sent"}, 1, 1))
		}), map[string]float64{"received": ic["InMsgs"], "sent": ic["OutMsgs"]})
	}
	if l6 := parseKV(procPath("net/snmp6")); len(l6) > 0 {
		b.Emit(p.chart("ipv6.packets", func() *model.ChartDef {
			return def("Networking", "ipv6", "ipv6.packets", "IPv6 packets", "packets/s", "line", 5900, rs([]string{"received", "sent"}, 1, 1))
		}), map[string]float64{"received": l6["Ip6InReceives"], "sent": l6["Ip6OutRequests"]})
	}
}

func (p *Proc) sockstat(b *Batch) {
	lines, err := readLines(procPath("net/sockstat"))
	if err != nil {
		return
	}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		kv := map[string]float64{}
		for i := 1; i+1 < len(f); i += 2 {
			kv[f[i]] = pf(f[i+1])
		}
		switch f[0] {
		case "sockets:":
			b.Emit(p.chart("ipv4.sockstat_sockets", func() *model.ChartDef {
				return def("Networking", "sockets", "ipv4.sockstat_sockets", "Sockets used for all address families", "sockets", "line", 5400, dims(model.AlgAbsolute, 1, 1, "used"))
			}), map[string]float64{"used": kv["used"]})
		case "TCP:":
			c := b.Emit(p.chart("ipv4.sockstat_tcp_sockets", func() *model.ChartDef {
				return def("Networking", "tcp", "ipv4.sockstat_tcp_sockets", "TCP sockets", "sockets", "line", 5606, dims(model.AlgAbsolute, 1, 1, "alloc", "orphan", "inuse", "timewait"))
			}), map[string]float64{"alloc": kv["alloc"], "orphan": kv["orphan"], "inuse": kv["inuse"], "timewait": kv["tw"]})
			if v, ok := readInt(procPath("sys/net/ipv4/tcp_max_orphans")); ok {
				c.SetVar("tcp_max_orphans", float64(v))
			}
		case "UDP:":
			b.Emit(p.chart("ipv4.sockstat_udp_sockets", func() *model.ChartDef {
				return def("Networking", "udp", "ipv4.sockstat_udp_sockets", "UDP sockets", "sockets", "line", 5702, dims(model.AlgAbsolute, 1, 1, "inuse"))
			}), map[string]float64{"inuse": kv["inuse"]})
		}
	}
}

func (p *Proc) softnet(b *Batch) {
	lines, err := readLines(procPath("net/softnet_stat"))
	if err != nil {
		return
	}
	var processed, dropped, squeezed float64
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		a, _ := strconv.ParseUint(f[0], 16, 64)
		d, _ := strconv.ParseUint(f[1], 16, 64)
		s, _ := strconv.ParseUint(f[2], 16, 64)
		processed += float64(a)
		dropped += float64(d)
		squeezed += float64(s)
	}
	b.Emit(p.chart("system.softnet_stat", func() *model.ChartDef {
		return def("System Overview", "softnet", "system.softnet_stat", "Processed packets by the kernel", "events/s", "line", 440, dims(model.AlgIncremental, 1, 1, "processed", "dropped", "squeezed"))
	}), map[string]float64{"processed": processed, "dropped": dropped, "squeezed": squeezed})
}

func (p *Proc) cpufreq(b *Batch) {
	files, _ := filepath.Glob(sysPath("devices/system/cpu/cpu[0-9]*/cpufreq/scaling_cur_freq"))
	if len(files) == 0 {
		return
	}
	sort.Slice(files, func(i, j int) bool { return cpuNum(files[i]) < cpuNum(files[j]) })
	vals := map[string]float64{}
	var ids []string
	for _, f := range files {
		cpu := filepath.Base(filepath.Dir(filepath.Dir(f)))
		if v, ok := readInt(f); ok {
			vals[cpu] = float64(v)
			ids = append(ids, cpu)
		}
	}
	c := p.chart("cpu.cpufreq", func() *model.ChartDef {
		return def("CPUs", "cpufreq", "cpu.cpufreq", "Current CPU frequency", "MHz", "line", 1900, dims(model.AlgAbsolute, 1, 1000, ids...))
	})
	if len(c.Dims) != len(ids) {
		c.Dims = dims(model.AlgAbsolute, 1, 1000, ids...)
	}
	b.Emit(c, vals)
}

func cpuNum(path string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(filepath.Base(filepath.Dir(filepath.Dir(path))), "cpu"))
	return n
}

func (p *Proc) zfs(b *Batch) {
	lines, err := readLines(procPath("spl/kstat/zfs/arcstats"))
	if err != nil {
		return
	}
	m := map[string]float64{}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) == 3 {
			m[f[0]] = pf(f[2])
		}
	}
	if _, ok := m["size"]; !ok {
		return
	}
	b.Emit(p.chart("zfs.arc_size", func() *model.ChartDef {
		return def("ZFS", "arc", "zfs.arc_size", "ZFS ARC size", "MiB", "line", 6000, dims(model.AlgAbsolute, 1, 1<<20, "arcsz", "target", "min", "max"))
	}), map[string]float64{"arcsz": m["size"], "target": m["c"], "min": m["c_min"], "max": m["c_max"]})
	b.Emit(p.chart("zfs.hits", func() *model.ChartDef {
		return def("ZFS", "arc", "zfs.hits", "ZFS ARC requests", "percentage", "stacked", 6001, dims(model.AlgPctOfIncRow, 1, 1, "hits", "misses"))
	}), map[string]float64{"hits": m["hits"], "misses": m["misses"]})
}

// HostCores returns the number of CPU cores seen at last collection.
func (p *Proc) HostCores() int { return p.cores }

var _ = os.Getpid
