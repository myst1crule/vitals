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
	k        *kstate
	rc6      map[string]rc6Sample // Intel GPU sleep time, by card and GT
	nics     map[string]*nic      // network interfaces' sysfs attributes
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
	p.kernel(b)
	p.timex(b)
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
	if v, ok := m["HardwareCorrupted"]; ok {
		b.Emit(p.chart("mem.hwcorrupt", func() *model.ChartDef {
			return def("Memory", "ecc", "mem.hwcorrupt", "Corrupted memory detected by ECC", "MiB", "line", 2090, dims(model.AlgAbsolute, 1, mib, "HardwareCorrupted"))
		}), map[string]float64{"HardwareCorrupted": v})
	}
	if _, ok := m["AnonHugePages"]; ok {
		b.Emit(p.chart("mem.thp", func() *model.ChartDef {
			return def("Memory", "hugepages", "mem.thp", "Transparent HugePages memory", "MiB", "stacked", 2061, dims(model.AlgAbsolute, 1, mib, "anonymous", "shmem"))
		}), map[string]float64{"anonymous": m["AnonHugePages"], "shmem": m["ShmemHugePages"]})
	}
	if _, ok := m["DirectMap4k"]; ok {
		b.Emit(p.chart("mem.directmaps", func() *model.ChartDef {
			return def("Memory", "overview", "mem.directmaps", "Direct memory mappings", "MiB", "stacked", 2080, dims(model.AlgAbsolute, 1, mib, "4k", "2m", "4m", "1g"))
		}), map[string]float64{"4k": m["DirectMap4k"], "2m": m["DirectMap2M"], "4m": m["DirectMap4M"], "1g": m["DirectMap1G"]})
	}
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
		b.Emit(mk("disk_busy", "disk.busy", "Disk busy time", "milliseconds", "area", 3006, dims(model.AlgIncremental, 1, 1, "busy")), map[string]float64{"busy": ioms})
		b.Emit(mk("disk_mops", "disk.mops", "Disk merged operations", "merged operations/s", "line", 3007, rw(model.AlgIncremental, 1, 1)), map[string]float64{"reads": pf(f[4]), "writes": pf(f[8])})
		b.Emit(mk("disk_iotime", "disk.iotime", "Disk total I/O time", "milliseconds/s", "line", 3008, rw(model.AlgIncremental, 1, 1)), map[string]float64{"reads": rms, "writes": wms})
		var discards, dsect, flushes float64
		if len(f) >= 18 { // kernel 4.18+: discards
			discards, dsect = pf(f[14]), pf(f[16])
			b.Emit(mk("disk_ext", "disk.ext_io", "Amount of discarded data", "KiB/s", "area", 3010, dims(model.AlgIncremental, 512, 1024, "discards")), map[string]float64{"discards": dsect})
		}
		if len(f) >= 20 { // kernel 5.5+: flushes
			flushes = pf(f[18])
		}
		if len(f) >= 18 {
			b.Emit(mk("disk_ext_ops", "disk.ext_ops", "Disk completed extended I/O operations", "operations/s", "line", 3011, dims(model.AlgIncremental, 1, 1, "discards", "flushes")),
				map[string]float64{"discards": discards, "flushes": flushes})
		}
		// per-operation averages need the previous sample
		cur := []float64{reads, writes, rms, wms, rsect, wsect, ioms}
		if prev, ok := p.diskPrev[dev]; ok && len(prev) == len(cur) {
			aw := map[string]float64{"reads": 0, "writes": 0}
			sz := map[string]float64{"reads": 0, "writes": 0}
			dr, dw := cur[0]-prev[0], cur[1]-prev[1]
			if dr > 0 {
				aw["reads"] = (cur[2] - prev[2]) / dr
				sz["reads"] = (cur[4] - prev[4]) * 512 / 1024 / dr
			}
			if dw > 0 {
				aw["writes"] = -(cur[3] - prev[3]) / dw
				sz["writes"] = -(cur[5] - prev[5]) * 512 / 1024 / dw
			}
			svc := 0.0
			if dr+dw > 0 {
				svc = (cur[6] - prev[6]) / (dr + dw)
			}
			b.Emit(mk("disk_await", "disk.await", "Average completed I/O operation time", "milliseconds/operation", "line", 3005, dims(model.AlgAbsolute, 1, 1, "reads", "writes")), aw)
			b.Emit(mk("disk_avgsz", "disk.avgsz", "Average completed I/O operation bandwidth", "KiB/operation", "area", 3009, dims(model.AlgAbsolute, 1, 1, "reads", "writes")), sz)
			b.Emit(mk("disk_svctm", "disk.svctm", "Average service time", "milliseconds/operation", "line", 3012, dims(model.AlgAbsolute, 1, 1, "svctm")), map[string]float64{"svctm": svc})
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
		rb, rp, rerr, rdrop, rfifo, rframe, rcomp, rmc := pf(f[0]), pf(f[1]), pf(f[2]), pf(f[3]), pf(f[4]), pf(f[5]), pf(f[6]), pf(f[7])
		tb, tp, terr, tdrop, tfifo, tcoll, tcarrier, tcomp := pf(f[8]), pf(f[9]), pf(f[10]), pf(f[11]), pf(f[12]), pf(f[13]), pf(f[14]), pf(f[15])
		sid := sanitize(iface)
		nic := p.nicInfo(iface, b.T)
		virtual := nic.virtual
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
		if !virtual && nic.speed > 0 {
			speed = float64(nic.speed) * 1000
		}
		netc.SetVar("nic_speed_max", speed)
		b.Emit(mk("net_packets", "net.packets", "Packets", "packets/s", "line", 1, append(rs([]string{"received", "sent"}, 1, 1), model.DimDef{ID: "multicast", Algorithm: model.AlgIncremental})), map[string]float64{"received": rp, "sent": tp, "multicast": rmc})
		b.Emit(mk("net_errors", "net.errors", "Interface errors", "errors/s", "line", 2, rs([]string{"inbound", "outbound"}, 1, 1)), map[string]float64{"inbound": rerr, "outbound": terr})
		b.Emit(mk("net_drops", "net.drops", "Interface drops", "drops/s", "line", 3, rs([]string{"inbound", "outbound"}, 1, 1)), map[string]float64{"inbound": rdrop, "outbound": tdrop})
		b.Emit(mk("net_fifo", "net.fifo", "Interface FIFO buffer errors", "errors", "line", 6, rs([]string{"receive", "transmit"}, 1, 1)), map[string]float64{"receive": rfifo, "transmit": tfifo})
		b.Emit(mk("net_events", "net.events", "Network interface events", "events/s", "line", 7, dims(model.AlgIncremental, 1, 1, "frames", "collisions", "carrier")),
			map[string]float64{"frames": rframe, "collisions": tcoll, "carrier": tcarrier})
		if rcomp > 0 || tcomp > 0 {
			b.Emit(mk("net_compressed", "net.compressed", "Compressed packets", "packets/s", "line", 8, rs([]string{"received", "sent"}, 1, 1)), map[string]float64{"received": rcomp, "sent": tcomp})
		}
		if nic.mtuOK {
			b.Emit(mk("net_mtu", "net.mtu", "Interface MTU", "octets", "line", 9, dims(model.AlgAbsolute, 1, 1, "mtu")), map[string]float64{"mtu": float64(nic.mtu)})
		}
		if !virtual {
			if dup := nic.duplex; dup != "" {
				b.Emit(mk("net_duplex", "net.duplex", "Interface duplex state", "state", "line", 10, dims(model.AlgAbsolute, 1, 1, "full", "half", "unknown")),
					map[string]float64{"full": b2f(dup == "full"), "half": b2f(dup == "half"), "unknown": b2f(dup != "full" && dup != "half")})
			}
			if car, ok := nic.carrier, nic.carrierOK; ok {
				b.Emit(mk("net_carrier", "net.carrier", "Interface physical link state", "state", "line", 11, dims(model.AlgAbsolute, 1, 1, "up", "down")),
					map[string]float64{"up": b2f(car == 1), "down": b2f(car != 1)})
			}
		}
		if !virtual && nic.speed > 0 {
			b.Emit(mk("net_speed", "net.speed", "Interface speed", "kilobits/s", "line", 4, dims(model.AlgAbsolute, 1, 1, "speed")), map[string]float64{"speed": float64(nic.speed) * 1000})
		}
		state := nic.state
		up := 0.0
		if state == "up" || state == "unknown" {
			up = 1
		}
		b.Emit(mk("net_operstate", "net.operstate", "Interface operational state", "state", "line", 5, dims(model.AlgAbsolute, 1, 1, "up")), map[string]float64{"up": up})
	}
}

// nic is what sysfs says about a network interface. It is read again every
// nicEvery seconds: reading it each second for every interface (each
// container adds one) was most of the network collector's work.
type nic struct {
	at                  int64
	virtual             bool
	speed, mtu, carrier int64
	mtuOK, carrierOK    bool
	duplex, state       string
}

const nicEvery = 5

func (p *Proc) nicInfo(iface string, now int64) *nic {
	if p.nics == nil {
		p.nics = map[string]*nic{}
	}
	n := p.nics[iface]
	if n != nil && now-n.at < nicEvery && now >= n.at {
		return n
	}
	if n == nil {
		if len(p.nics) > 4096 { // interfaces come and go with containers
			clear(p.nics)
		}
		n = &nic{}
		p.nics[iface] = n
	}
	dir := sysPath("class/net", iface)
	n.at = now
	n.virtual = !exists(filepath.Join(dir, "device"))
	n.mtu, n.mtuOK = readInt(filepath.Join(dir, "mtu"))
	n.state = readString(filepath.Join(dir, "operstate"))
	n.speed, n.duplex, n.carrier, n.carrierOK = 0, "", 0, false
	if !n.virtual {
		if sp, ok := readInt(filepath.Join(dir, "speed")); ok && sp > 0 {
			n.speed = sp
		}
		n.duplex = readString(filepath.Join(dir, "duplex"))
		n.carrier, n.carrierOK = readInt(filepath.Join(dir, "carrier"))
	}
	return n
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

// snmpChart describes one chart built from /proc/net/{snmp,netstat} counters.
// Dimension ids are the kernel's counter names (Netdata's alerts look them
// up by those); names are the friendlier labels shown on the dashboard.
type snmpChart struct {
	table, ctx, family, title, units string
	prio                             int
	alg                              string
	keys, names                      []string
	negate                           []bool
}

// Linux TCP charts are protocol-wide in Netdata (ip.*), not IPv4-only.
var snmpCharts = []snmpChart{
	{"Tcp", "ip.tcppackets", "tcp", "TCP packets", "packets/s", 5600, model.AlgIncremental, []string{"InSegs", "OutSegs"}, []string{"received", "sent"}, []bool{false, true}},
	{"TcpExt", "ip.tcp_accept_queue", "tcp", "TCP accept queue issues", "packets/s", 5604, model.AlgIncremental, []string{"ListenOverflows", "ListenDrops"}, []string{"overflows", "drops"}, nil},
	{"TcpExt", "ip.tcp_syn_queue", "tcp", "TCP SYN queue issues", "packets/s", 5605, model.AlgIncremental, []string{"TCPReqQFullDrop", "TCPReqQFullDoCookies"}, []string{"drops", "cookies"}, nil},
	{"Tcp", "ip.tcpopens", "tcp", "TCP opens", "connections/s", 5602, model.AlgIncremental, []string{"ActiveOpens", "PassiveOpens"}, []string{"active", "passive"}, nil},
	{"Tcp", "ip.tcperrors", "tcp", "TCP errors", "packets/s", 5603, model.AlgIncremental, []string{"InErrs", "InCsumErrors", "RetransSegs"}, nil, nil},
	{"TcpExt", "ip.tcpconnaborts", "tcp", "TCP connection aborts", "connections/s", 5607, model.AlgIncremental,
		[]string{"TCPAbortOnData", "TCPAbortOnClose", "TCPAbortOnMemory", "TCPAbortOnTimeout", "TCPAbortOnLinger", "TCPAbortFailed"},
		[]string{"baddata", "userclosed", "nomemory", "timeout", "linger", "failed"}, nil},
	{"TcpExt", "ip.tcpreorders", "tcp", "TCP reordered packets by detection method", "packets/s", 5608, model.AlgIncremental,
		[]string{"TCPTSReorder", "TCPSACKReorder", "TCPFACKReorder", "TCPRenoReorder"}, []string{"timestamp", "sack", "fack", "reno"}, nil},
	{"TcpExt", "ip.tcpofo", "tcp", "TCP out-of-order queue", "packets/s", 5609, model.AlgIncremental,
		[]string{"TCPOFOQueue", "TCPOFODrop", "TCPOFOMerge", "OfoPruned"}, []string{"inqueue", "dropped", "merged", "pruned"}, []bool{false, true, false, true}},
	{"TcpExt", "ip.tcpsyncookies", "tcp", "TCP SYN cookies", "packets/s", 5610, model.AlgIncremental,
		[]string{"SyncookiesRecv", "SyncookiesSent", "SyncookiesFailed"}, []string{"received", "sent", "failed"}, []bool{false, true, false}},
	{"TcpExt", "ip.tcpmemorypressures", "tcp", "TCP memory pressures", "events/s", 5611, model.AlgIncremental, []string{"TCPMemoryPressures"}, []string{"pressures"}, nil},
	{"IpExt", "ip.inerrors", "ip", "IP input errors", "packets/s", 5450, model.AlgIncremental,
		[]string{"InNoRoutes", "InTruncatedPkts", "InCsumErrors"}, []string{"noroutes", "truncated", "checksum"}, nil},
	{"IpExt", "ip.mcast", "ip", "IP multicast traffic", "kilobits/s", 5451, model.AlgIncremental, []string{"InMcastOctets", "OutMcastOctets"}, []string{"received", "sent"}, []bool{false, true}},
	{"IpExt", "ip.bcast", "ip", "IP broadcast traffic", "kilobits/s", 5452, model.AlgIncremental, []string{"InBcastOctets", "OutBcastOctets"}, []string{"received", "sent"}, []bool{false, true}},
	{"IpExt", "ip.ecnpkts", "ip", "IP ECN statistics", "packets/s", 5453, model.AlgIncremental,
		[]string{"InCEPkts", "InNoECTPkts", "InECT0Pkts", "InECT1Pkts"}, []string{"CEP", "NoECTP", "ECTP0", "ECTP1"}, nil},
	{"Ip", "ipv4.errors", "ipv4", "IPv4 errors", "packets/s", 5501, model.AlgIncremental,
		[]string{"InDiscards", "OutDiscards", "InHdrErrors", "OutNoRoutes", "InAddrErrors", "InUnknownProtos"}, nil, []bool{false, true, false, true, false, false}},
	{"Ip", "ipv4.fragsin", "ipv4", "IPv4 reassembly", "packets/s", 5502, model.AlgIncremental, []string{"ReasmOKs", "ReasmFails", "ReasmReqds"}, []string{"ok", "failed", "all"}, nil},
	{"Ip", "ipv4.fragsout", "ipv4", "IPv4 fragmentation", "packets/s", 5503, model.AlgIncremental, []string{"FragOKs", "FragFails", "FragCreates"}, []string{"ok", "failed", "created"}, nil},
	{"Udp", "ipv4.udppackets", "udp", "UDP packets", "packets/s", 5700, model.AlgIncremental, []string{"InDatagrams", "OutDatagrams"}, []string{"received", "sent"}, []bool{false, true}},
	{"Udp", "ipv4.udperrors", "udp", "UDP errors", "events/s", 5701, model.AlgIncremental, []string{"RcvbufErrors", "SndbufErrors", "InErrors", "NoPorts", "InCsumErrors", "IgnoredMulti"}, nil, nil},
	{"Icmp", "ipv4.icmp", "icmp", "IPv4 ICMP packets", "packets/s", 5750, model.AlgIncremental, []string{"InMsgs", "OutMsgs"}, []string{"received", "sent"}, []bool{false, true}},
	{"Icmp", "ipv4.icmp_errors", "icmp", "IPv4 ICMP errors", "packets/s", 5751, model.AlgIncremental, []string{"InErrors", "OutErrors", "InCsumErrors"}, nil, nil},
}

func (p *Proc) snmp(b *Batch) {
	tables := parseSNMPTable(procPath("net/snmp"))
	for k, v := range parseSNMPTable(procPath("net/netstat")) {
		tables[k] = v
	}
	rs := func(ids []string, mul, div float64) []model.DimDef {
		d := dims(model.AlgIncremental, mul, div, ids...)
		d[1].Multiplier = -mul
		return d
	}
	if ip := tables["IpExt"]; ip != nil {
		b.Emit(p.chart("system.net", func() *model.ChartDef {
			return def("System Overview", "network", "system.net", "Physical network interfaces aggregated bandwidth", "kilobits/s", "area", 300, rs([]string{"received", "sent"}, 8, 1000))
		}), map[string]float64{"received": ip["InOctets"], "sent": ip["OutOctets"]})
	}
	if ip := tables["Ip"]; ip != nil {
		b.Emit(p.chart("ipv4.packets", func() *model.ChartDef {
			return def("Networking", "ipv4", "ipv4.packets", "IPv4 packets", "packets/s", "line", 5500, append(rs([]string{"received", "sent"}, 1, 1),
				model.DimDef{ID: "forwarded", Algorithm: model.AlgIncremental}, model.DimDef{ID: "delivered", Algorithm: model.AlgIncremental}))
		}), map[string]float64{"received": ip["InReceives"], "sent": ip["OutRequests"], "forwarded": ip["ForwDatagrams"], "delivered": ip["InDelivers"]})
	}
	if t := tables["Tcp"]; t != nil {
		c := b.Emit(p.chart("ip.tcpsock", func() *model.ChartDef {
			return def("Networking", "tcp", "ip.tcpsock", "TCP connections", "active connections", "line", 5601, dims(model.AlgAbsolute, 1, 1, "connections"))
		}), map[string]float64{"connections": t["CurrEstab"]})
		// MaxConn is -1 when the kernel imposes no limit; Netdata's alert then reads 0
		c.SetVar("tcp_max_connections", max(t["MaxConn"], 0))
		hs := map[string]float64{"EstabResets": t["EstabResets"], "OutRsts": t["OutRsts"], "AttemptFails": t["AttemptFails"]}
		if te := tables["TcpExt"]; te != nil {
			hs["SynRetrans"] = te["TCPSynRetrans"]
		}
		b.Emit(p.chart("ip.tcphandshake", func() *model.ChartDef {
			return def("Networking", "tcp", "ip.tcphandshake", "TCP handshake issues", "events/s", "line", 5606, dims(model.AlgIncremental, 1, 1, "EstabResets", "OutRsts", "AttemptFails", "SynRetrans"))
		}), hs)
	}
	for _, sc := range snmpCharts {
		t := tables[sc.table]
		if t == nil {
			continue
		}
		if _, ok := t[sc.keys[0]]; !ok {
			continue // counter not provided by this kernel
		}
		c := p.chart(sc.ctx, func() *model.ChartDef {
			mul, div := 1.0, 1.0
			if sc.units == "kilobits/s" {
				mul, div = 8, 1000
			}
			d := dims(sc.alg, mul, div, sc.keys...)
			for i := range d {
				if i < len(sc.names) {
					d[i].Name = sc.names[i]
				}
				if i < len(sc.negate) && sc.negate[i] {
					d[i].Multiplier = -mul
				}
			}
			typ := "line"
			if sc.units == "kilobits/s" {
				typ = "area"
			}
			return def("Networking", sc.family, sc.ctx, sc.title, sc.units, typ, sc.prio, d)
		})
		vals := make(map[string]float64, len(sc.keys))
		for _, k := range sc.keys {
			vals[k] = t[k]
		}
		b.Emit(c, vals)
	}
	if l6 := parseKV(procPath("net/snmp6")); len(l6) > 0 {
		b.Emit(p.chart("ipv6.packets", func() *model.ChartDef {
			return def("Networking", "ipv6", "ipv6.packets", "IPv6 packets", "packets/s", "line", 5900, append(rs([]string{"received", "sent"}, 1, 1),
				model.DimDef{ID: "forwarded", Algorithm: model.AlgIncremental}, model.DimDef{ID: "delivers", Algorithm: model.AlgIncremental}))
		}), map[string]float64{"received": l6["Ip6InReceives"], "sent": l6["Ip6OutRequests"], "forwarded": l6["Ip6OutForwDatagrams"], "delivers": l6["Ip6InDelivers"]})
		b.Emit(p.chart("ipv6.errors", func() *model.ChartDef {
			return def("Networking", "ipv6", "ipv6.errors", "IPv6 errors", "packets/s", "line", 5901, dims(model.AlgIncremental, 1, 1, "InDiscards", "OutDiscards", "InHdrErrors", "InAddrErrors", "InUnknownProtos", "InTooBigErrors", "InTruncatedPkts", "InNoRoutes", "OutNoRoutes"))
		}), map[string]float64{"InDiscards": l6["Ip6InDiscards"], "OutDiscards": l6["Ip6OutDiscards"], "InHdrErrors": l6["Ip6InHdrErrors"], "InAddrErrors": l6["Ip6InAddrErrors"],
			"InUnknownProtos": l6["Ip6InUnknownProtos"], "InTooBigErrors": l6["Ip6InTooBigErrors"], "InTruncatedPkts": l6["Ip6InTruncatedPkts"], "InNoRoutes": l6["Ip6InNoRoutes"], "OutNoRoutes": l6["Ip6OutNoRoutes"]})
		b.Emit(p.chart("ipv6.udppackets", func() *model.ChartDef {
			return def("Networking", "udp6", "ipv6.udppackets", "IPv6 UDP packets", "packets/s", "line", 5910, rs([]string{"received", "sent"}, 1, 1))
		}), map[string]float64{"received": l6["Udp6InDatagrams"], "sent": l6["Udp6OutDatagrams"]})
		b.Emit(p.chart("ipv6.udperrors", func() *model.ChartDef {
			return def("Networking", "udp6", "ipv6.udperrors", "IPv6 UDP errors", "events/s", "line", 5911, dims(model.AlgIncremental, 1, 1, "RcvbufErrors", "SndbufErrors", "InErrors", "NoPorts", "InCsumErrors", "IgnoredMulti"))
		}), map[string]float64{"RcvbufErrors": l6["Udp6RcvbufErrors"], "SndbufErrors": l6["Udp6SndbufErrors"], "InErrors": l6["Udp6InErrors"], "NoPorts": l6["Udp6NoPorts"], "InCsumErrors": l6["Udp6InCsumErrors"], "IgnoredMulti": l6["Udp6IgnoredMulti"]})
		b.Emit(p.chart("ipv6.icmp", func() *model.ChartDef {
			return def("Networking", "icmp6", "ipv6.icmp", "IPv6 ICMP messages", "messages/s", "line", 5920, rs([]string{"received", "sent"}, 1, 1))
		}), map[string]float64{"received": l6["Icmp6InMsgs"], "sent": l6["Icmp6OutMsgs"]})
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
			if _, ok := kv["mem"]; ok {
				c := b.Emit(p.chart("ipv4.sockstat_tcp_mem", func() *model.ChartDef {
					return def("Networking", "tcp", "ipv4.sockstat_tcp_mem", "TCP sockets memory", "KiB", "area", 5612, dims(model.AlgAbsolute, 1, 1, "mem"))
				}), map[string]float64{"mem": kv["mem"] * p.pageKiB()})
				// tcp_mem holds the low, pressure and high thresholds in pages
				if lim := strings.Fields(readString(procPath("sys/net/ipv4/tcp_mem"))); len(lim) == 3 {
					c.SetVar("tcp_mem_low", pf(lim[0])*p.pageKiB())
					c.SetVar("tcp_mem_pressure", pf(lim[1])*p.pageKiB())
					c.SetVar("tcp_mem_high", pf(lim[2])*p.pageKiB())
				}
			}
		case "UDP:":
			b.Emit(p.chart("ipv4.sockstat_udp_sockets", func() *model.ChartDef {
				return def("Networking", "udp", "ipv4.sockstat_udp_sockets", "UDP sockets", "sockets", "line", 5702, dims(model.AlgAbsolute, 1, 1, "inuse"))
			}), map[string]float64{"inuse": kv["inuse"]})
			if _, ok := kv["mem"]; ok {
				b.Emit(p.chart("ipv4.sockstat_udp_mem", func() *model.ChartDef {
					return def("Networking", "udp", "ipv4.sockstat_udp_mem", "UDP sockets memory", "KiB", "area", 5703, dims(model.AlgAbsolute, 1, 1, "mem"))
				}), map[string]float64{"mem": kv["mem"] * p.pageKiB()})
			}
		case "RAW:":
			b.Emit(p.chart("ipv4.sockstat_raw_sockets", func() *model.ChartDef {
				return def("Networking", "raw", "ipv4.sockstat_raw_sockets", "IPv4 raw sockets", "sockets", "line", 5760, dims(model.AlgAbsolute, 1, 1, "inuse"))
			}), map[string]float64{"inuse": kv["inuse"]})
		case "FRAG:":
			b.Emit(p.chart("ipv4.sockstat_frag_sockets", func() *model.ChartDef {
				return def("Networking", "fragments", "ipv4.sockstat_frag_sockets", "IPv4 fragments in use", "fragments", "line", 5761, dims(model.AlgAbsolute, 1, 1, "inuse"))
			}), map[string]float64{"inuse": kv["inuse"]})
		}
	}
	for _, l := range mustLines(procPath("net/sockstat6")) {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		proto := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(f[0], ":"), "6"))
		if proto == "udplite" {
			continue
		}
		inuse := 0.0
		for i := 1; i+1 < len(f); i += 2 {
			if f[i] == "inuse" {
				inuse = pf(f[i+1])
			}
		}
		id := "ipv6.sockstat6_" + proto + "_sockets"
		b.Emit(p.chart(id, func() *model.ChartDef {
			return def("Networking", proto+"6", id, "IPv6 "+strings.ToUpper(proto)+" sockets", "sockets", "line", 5930, dims(model.AlgAbsolute, 1, 1, "inuse"))
		}), map[string]float64{"inuse": inuse})
	}
}

// pageKiB is the memory page size in KiB.
func (p *Proc) pageKiB() float64 { return float64(os.Getpagesize()) / 1024 }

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

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func cpuNum(path string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(filepath.Base(filepath.Dir(filepath.Dir(path))), "cpu"))
	return n
}

// HostCores returns the number of CPU cores seen at last collection.
func (p *Proc) HostCores() int { return p.cores }

var _ = os.Getpid
