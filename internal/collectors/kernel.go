package collectors

// Kernel subsystems beyond the basics in proc.go. Chart contexts, dimension
// ids and chart variables follow Netdata's, so its stock alerts bind to them.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"vitals/internal/model"
)

// kstate keeps what the kernel modules need between collections.
type kstate struct {
	energy map[string]energySample // RAPL zone -> last reading
}

type energySample struct {
	uj, max float64
	at      time.Time
}

func (p *Proc) kernel(b *Batch) {
	if p.k == nil {
		p.k = &kstate{energy: map[string]energySample{}}
	}
	p.interrupts(b)
	p.softirqs(b)
	p.mdstat(b)
	p.edac(b)
	p.ipc(b)
	p.conntrackStats(b)
	p.wireless(b)
	p.ksm(b)
	p.zram(b)
	p.numa(b)
	p.nfs(b)
	p.ipvs(b)
	p.sctp(b)
	p.throttling(b)
	p.powercap(b)
	p.amdgpu(b)
	p.intelgpu(b)
	p.infiniband(b)
	if b.T%5 == 0 {
		p.cpuidle(b)
		p.slabinfo(b)
	}
	if b.T%10 == 0 {
		p.btrfs(b)
		p.bcache(b)
		p.pciAER(b)
		p.rebootRequired(b)
	}
}

// slow returns a chart definition that is collected every n seconds.
func slow(c *model.ChartDef, n int) *model.ChartDef {
	c.UpdateEvery = n
	return c
}

// setDims replaces c's dimensions when the set of ids changes, keeping the
// order given. It reports whether anything changed.
func setDims(c *model.ChartDef, alg string, mul, div float64, ids []string) bool {
	if len(c.Dims) == len(ids) {
		same := true
		for i, d := range c.Dims {
			if d.ID != ids[i] {
				same = false
				break
			}
		}
		if same {
			return false
		}
	}
	c.Dims = dims(alg, mul, div, ids...)
	return true
}

// ---- /proc/interrupts and /proc/softirqs ----

// cpuTable parses /proc/interrupts or /proc/softirqs: a header of CPU names
// followed by one row per source with a count per CPU.
type cpuRow struct {
	id, name string
	perCPU   []float64
	total    float64
}

func cpuTable(path string) (cpus []string, rows []cpuRow) {
	lines, err := readLines(path)
	if err != nil || len(lines) < 2 {
		return nil, nil
	}
	cpus = strings.Fields(lines[0])
	for _, l := range lines[1:] {
		i := strings.IndexByte(l, ':')
		if i < 0 {
			continue
		}
		id := strings.TrimSpace(l[:i])
		f := strings.Fields(l[i+1:])
		r := cpuRow{id: id, name: id}
		n := min(len(f), len(cpus))
		for j := 0; j < n; j++ {
			v, err := strconv.ParseFloat(f[j], 64)
			if err != nil {
				n = j
				break
			}
			r.perCPU = append(r.perCPU, v)
			r.total += v
		}
		if rest := f[n:]; len(rest) > 0 {
			// numbered IRQs end with the controller, the trigger type and the device
			r.name = id + "_" + sanitize(rest[len(rest)-1])
			if _, err := strconv.Atoi(id); err != nil {
				r.name = id // ERR, MIS, NMI, LOC...: the id is the name
			}
		}
		rows = append(rows, r)
	}
	return cpus, rows
}

func (p *Proc) cpuTableCharts(b *Batch, file, sysID, ctxCPU, title, units string, prio int) {
	cpus, rows := cpuTable(procPath(file))
	if len(rows) == 0 {
		return
	}
	var ids, names []string
	vals := map[string]float64{}
	for _, r := range rows {
		if r.total == 0 {
			continue
		}
		ids = append(ids, r.id)
		names = append(names, r.name)
		vals[r.id] = r.total
	}
	c := p.chart(sysID, func() *model.ChartDef {
		return def("System Overview", strings.TrimPrefix(sysID, "system."), sysID, "System "+title, units, "stacked", prio, nil)
	})
	if setDims(c, model.AlgIncremental, 1, 1, ids) {
		for i := range c.Dims {
			c.Dims[i].Name = names[i]
		}
	}
	b.Emit(c, vals)
	if len(cpus) > 64 {
		return // per-core charts would be too many on very large machines
	}
	for ci, cpu := range cpus {
		cpu = strings.ToLower(cpu)
		var cids, cnames []string
		cv := map[string]float64{}
		for _, r := range rows {
			if ci < len(r.perCPU) && r.perCPU[ci] > 0 {
				cids = append(cids, r.id)
				cnames = append(cnames, r.name)
				cv[r.id] = r.perCPU[ci]
			}
		}
		if len(cids) == 0 {
			continue
		}
		n, _ := strconv.Atoi(strings.TrimPrefix(cpu, "cpu"))
		cc := p.chart("cpu."+cpu+"_"+strings.TrimPrefix(ctxCPU, "cpu."), func() *model.ChartDef {
			d := def("CPUs", strings.TrimPrefix(ctxCPU, "cpu."), ctxCPU, title+" per core", units, "stacked", prio+1100+n, nil)
			d.Labels = map[string]string{"cpu": cpu}
			return d
		})
		if setDims(cc, model.AlgIncremental, 1, 1, cids) {
			for i := range cc.Dims {
				cc.Dims[i].Name = cnames[i]
			}
		}
		b.Emit(cc, cv)
	}
}

func (p *Proc) interrupts(b *Batch) {
	p.cpuTableCharts(b, "interrupts", "system.interrupts", "cpu.interrupts", "interrupts", "interrupts/s", 1000)
}

func (p *Proc) softirqs(b *Batch) {
	p.cpuTableCharts(b, "softirqs", "system.softirqs", "cpu.softirqs", "softirqs", "softirqs/s", 950)
}

// ---- MD RAID (/proc/mdstat) ----

type mdArray struct {
	name, level       string
	active            bool
	total, inuse      int
	failed            int
	op                string
	pct, finish, rate float64
	redundant         bool
}

func parseMdstat(lines []string) []mdArray {
	var out []mdArray
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if !strings.HasPrefix(l, "md") || !strings.Contains(l, " : ") {
			continue
		}
		name, rest, _ := strings.Cut(l, " : ")
		f := strings.Fields(rest)
		a := mdArray{name: strings.TrimSpace(name), redundant: true}
		if len(f) > 0 {
			a.active = f[0] == "active"
		}
		members := 0
		for _, w := range f[1:] {
			switch {
			case strings.HasPrefix(w, "("):
			case strings.HasPrefix(w, "raid") || w == "linear" || w == "multipath" || w == "faulty":
				a.level = w
			case strings.Contains(w, "["):
				members++
				if strings.HasSuffix(w, "(F)") {
					a.failed++
				}
			}
		}
		if a.level == "raid0" || a.level == "linear" || a.level == "" {
			a.redundant = false
		}
		// the following lines (indented) describe the array until a blank line
		for j := i + 1; j < len(lines) && strings.HasPrefix(lines[j], " "); j++ {
			s := strings.TrimSpace(lines[j])
			if k := strings.Index(s, "] ["); k > 0 || strings.HasSuffix(s, "]") {
				// "... [2/1] [U_]"
				for _, w := range strings.Fields(s) {
					if strings.HasPrefix(w, "[") && strings.Contains(w, "/") && strings.HasSuffix(w, "]") {
						t, u, _ := strings.Cut(strings.Trim(w, "[]"), "/")
						a.total, _ = strconv.Atoi(t)
						a.inuse, _ = strconv.Atoi(u)
					}
				}
			}
			for _, op := range []string{"check", "resync", "recovery", "reshape"} {
				if k := strings.Index(s, op+" ="); k >= 0 {
					a.op = op
					v := strings.Fields(s[k+len(op)+2:])
					if len(v) > 0 {
						a.pct = pf(strings.TrimSuffix(v[0], "%"))
					}
					for _, w := range strings.Fields(s) {
						if strings.HasPrefix(w, "finish=") {
							a.finish = pf(strings.TrimSuffix(strings.TrimPrefix(w, "finish="), "min")) * 60
						}
						if strings.HasPrefix(w, "speed=") {
							a.rate = pf(strings.TrimSuffix(strings.TrimPrefix(w, "speed="), "K/sec"))
						}
					}
				}
			}
		}
		if a.total == 0 {
			a.total, a.inuse = members, members-a.failed
		}
		out = append(out, a)
	}
	return out
}

func (p *Proc) mdstat(b *Batch) {
	lines, err := readLines(procPath("mdstat"))
	if err != nil {
		return
	}
	arrays := parseMdstat(lines)
	if len(arrays) == 0 {
		return
	}
	var ids []string
	health := map[string]float64{}
	for _, a := range arrays {
		ids = append(ids, a.name)
		health[a.name] = float64(a.total - a.inuse)
	}
	hc := p.chart("md.health", func() *model.ChartDef {
		return def("Disks", "health", "md.health", "Faulty devices in MD arrays", "failed disks", "line", 2100, nil)
	})
	setDims(hc, model.AlgAbsolute, 1, 1, ids)
	b.Emit(hc, health)
	for i, a := range arrays {
		labels := map[string]string{"device": a.name, "raid_level": a.level}
		mk := func(id, ctx, title, units, typ string, off int, d []model.DimDef) *model.ChartDef {
			return p.chart(id+"_"+a.name, func() *model.ChartDef {
				c := def("Disks", a.name, ctx, title, units, typ, 2101+i*10+off, d)
				c.Labels = labels
				return c
			})
		}
		if !a.redundant {
			b.Emit(mk("md.nonredundant", "md.nonredundant", "Nonredundant array availability", "boolean", "line", 0, dims(model.AlgAbsolute, 1, 1, "available")),
				map[string]float64{"available": b2f(a.active)})
			continue
		}
		b.Emit(mk("md.disks", "md.disks", "Disks stats", "disks", "stacked", 1, dims(model.AlgAbsolute, 1, 1, "inuse", "down")),
			map[string]float64{"inuse": float64(a.inuse), "down": float64(a.total - a.inuse)})
		if v, ok := readInt(sysPath("block", a.name, "md/mismatch_cnt")); ok {
			b.Emit(mk("md.mismatch_cnt", "md.mismatch_cnt", "Mismatch count", "unsynchronized blocks", "line", 2, dims(model.AlgAbsolute, 1, 1, "count")),
				map[string]float64{"count": float64(v)})
		}
		st := map[string]float64{"check": 0, "resync": 0, "recovery": 0, "reshape": 0}
		if a.op != "" {
			st[a.op] = a.pct
		}
		b.Emit(mk("md.status", "md.status", "Current status", "percent", "line", 3, dims(model.AlgAbsolute, 1, 1, "check", "resync", "recovery", "reshape")), st)
		b.Emit(mk("md.expected_time_until_operation_finish", "md.expected_time_until_operation_finish", "Approximate time until operation finish", "seconds", "line", 4,
			dims(model.AlgAbsolute, 1, 1, "finish_in")), map[string]float64{"finish_in": a.finish})
		b.Emit(mk("md.operation_speed", "md.operation_speed", "Operation speed", "KiB/s", "line", 5, dims(model.AlgAbsolute, 1, 1, "speed")),
			map[string]float64{"speed": a.rate})
	}
}

// ---- EDAC (ECC memory errors) ----

func (p *Proc) edac(b *Batch) {
	mcs, _ := filepath.Glob(sysPath("devices/system/edac/mc/mc[0-9]*"))
	for _, mc := range mcs {
		name := filepath.Base(mc)
		labels := map[string]string{"controller": name, "mc_name": readString(filepath.Join(mc, "mc_name")),
			"size_mb": readString(filepath.Join(mc, "size_mb")), "max_location": readString(filepath.Join(mc, "max_location"))}
		rd := func(f string) float64 { v, _ := readInt(filepath.Join(mc, f)); return float64(v) }
		b.Emit(p.chart("mem.edac_"+name, func() *model.ChartDef {
			c := def("Memory", "ecc", "mem.edac_mc_errors", "Memory controller (MC) errors", "errors", "line", 2095,
				dims(model.AlgAbsolute, 1, 1, "correctable", "uncorrectable", "correctable_noinfo", "uncorrectable_noinfo"))
			c.Labels = labels
			return c
		}), map[string]float64{"correctable": rd("ce_count"), "uncorrectable": rd("ue_count"), "correctable_noinfo": rd("ce_noinfo_count"), "uncorrectable_noinfo": rd("ue_noinfo_count")})
		// DIMMs appear as dimmN (newer kernels) or rankN
		parts, _ := filepath.Glob(filepath.Join(mc, "dimm[0-9]*"))
		if len(parts) == 0 {
			parts, _ = filepath.Glob(filepath.Join(mc, "rank[0-9]*"))
		}
		for _, d := range parts {
			dn := filepath.Base(d)
			dl := map[string]string{"controller": name, "dimm": dn}
			for _, k := range []string{"dimm_dev_type", "dimm_edac_mode", "dimm_label", "dimm_location", "dimm_mem_type", "size"} {
				if v := readString(filepath.Join(d, k)); v != "" {
					dl[k] = v
				}
			}
			ce, _ := readInt(filepath.Join(d, "dimm_ce_count"))
			ue, _ := readInt(filepath.Join(d, "dimm_ue_count"))
			b.Emit(p.chart("mem.edac_"+name+"_"+dn, func() *model.ChartDef {
				c := def("Memory", "ecc", "mem.edac_mc_dimm_errors", "DIMM errors", "errors", "line", 2096, dims(model.AlgAbsolute, 1, 1, "correctable", "uncorrectable"))
				c.Labels = dl
				return c
			}), map[string]float64{"correctable": float64(ce), "uncorrectable": float64(ue)})
		}
	}
}

// ---- System V IPC ----

func (p *Proc) ipc(b *Batch) {
	if lines, err := readLines(procPath("sysvipc/sem")); err == nil {
		var arrays, sems float64
		for _, l := range lines[1:] {
			if f := strings.Fields(l); len(f) >= 4 {
				arrays++
				sems += pf(f[3])
			}
		}
		lim := strings.Fields(readString(procPath("sys/kernel/sem"))) // SEMMSL SEMMNS SEMOPM SEMMNI
		c := b.Emit(p.chart("system.ipc_semaphores", func() *model.ChartDef {
			return def("System Overview", "ipc semaphores", "system.ipc_semaphores", "IPC semaphores", "semaphores", "area", 1200, dims(model.AlgAbsolute, 1, 1, "semaphores"))
		}), map[string]float64{"semaphores": sems})
		a := b.Emit(p.chart("system.ipc_semaphore_arrays", func() *model.ChartDef {
			return def("System Overview", "ipc semaphores", "system.ipc_semaphore_arrays", "IPC semaphore arrays", "arrays", "area", 1201, dims(model.AlgAbsolute, 1, 1, "arrays"))
		}), map[string]float64{"arrays": arrays})
		if len(lim) == 4 {
			c.SetVar("ipc_semaphores_max", pf(lim[1]))
			a.SetVar("ipc_semaphores_arrays_max", pf(lim[3]))
		}
	}
	if lines, err := readLines(procPath("sysvipc/msg")); err == nil {
		var ids []string
		msgs, bytes := map[string]float64{}, map[string]float64{}
		for _, l := range lines[1:] {
			f := strings.Fields(l) // key msqid perms cbytes qnum ...
			if len(f) < 5 {
				continue
			}
			id := f[0]
			ids = append(ids, id)
			bytes[id], msgs[id] = pf(f[3]), pf(f[4])
		}
		mc := p.chart("system.message_queue_messages", func() *model.ChartDef {
			return def("System Overview", "ipc message queues", "system.message_queue_messages", "IPC message queue number of messages", "messages", "stacked", 1202, nil)
		})
		bc := p.chart("system.message_queue_bytes", func() *model.ChartDef {
			return def("System Overview", "ipc message queues", "system.message_queue_bytes", "IPC message queue bytes", "bytes", "stacked", 1203, nil)
		})
		if len(ids) > 0 {
			setDims(mc, model.AlgAbsolute, 1, 1, ids)
			setDims(bc, model.AlgAbsolute, 1, 1, ids)
			b.Emit(mc, msgs)
			b.Emit(bc, bytes)
		}
	}
	if lines, err := readLines(procPath("sysvipc/shm")); err == nil {
		var segs, size float64
		for _, l := range lines[1:] {
			if f := strings.Fields(l); len(f) >= 4 {
				segs++
				size += pf(f[3])
			}
		}
		b.Emit(p.chart("system.shared_memory_segments", func() *model.ChartDef {
			return def("System Overview", "ipc shared memory", "system.shared_memory_segments", "IPC shared memory segments", "segments", "stacked", 1204, dims(model.AlgAbsolute, 1, 1, "segments"))
		}), map[string]float64{"segments": segs})
		b.Emit(p.chart("system.shared_memory_bytes", func() *model.ChartDef {
			return def("System Overview", "ipc shared memory", "system.shared_memory_bytes", "IPC shared memory segments size", "bytes", "stacked", 1205, dims(model.AlgAbsolute, 1, 1, "bytes"))
		}), map[string]float64{"bytes": size})
	}
}

// ---- netfilter connection tracker and SYN proxy statistics ----

// hexStatTable sums the per-CPU hex counters of /proc/net/stat/* files.
func hexStatTable(path string) map[string]float64 {
	lines, err := readLines(path)
	if err != nil || len(lines) < 2 {
		return nil
	}
	head := strings.Fields(lines[0])
	out := make(map[string]float64, len(head))
	for _, l := range lines[1:] {
		f := strings.Fields(l)
		for i := 0; i < len(f) && i < len(head); i++ {
			v, _ := strconv.ParseUint(f[i], 16, 64)
			if head[i] == "entries" {
				out[head[i]] = float64(v) // the same global value on every line
			} else {
				out[head[i]] += float64(v)
			}
		}
	}
	return out
}

func (p *Proc) conntrackStats(b *Batch) {
	if m := hexStatTable(procPath("net/stat/nf_conntrack")); m != nil {
		type ch struct {
			id, title string
			keys      []string
			names     []string
		}
		for i, c := range []ch{
			{"netfilter.conntrack_new", "Connection tracker new connections", []string{"new", "ignore", "invalid"}, nil},
			{"netfilter.conntrack_changes", "Connection tracker changes", []string{"insert", "delete", "delete_list"}, []string{"inserted", "deleted", "delete_list"}},
			{"netfilter.conntrack_expect", "Connection tracker expectations", []string{"expect_create", "expect_delete", "expect_new"}, []string{"created", "deleted", "new"}},
			{"netfilter.conntrack_search", "Connection tracker searches", []string{"searched", "search_restart", "found"}, []string{"searched", "restarted", "found"}},
			{"netfilter.conntrack_errors", "Connection tracker errors", []string{"icmp_error", "insert_failed", "drop", "early_drop"}, nil},
		} {
			c := c
			vals := map[string]float64{}
			for _, k := range c.keys {
				vals[k] = m[k]
			}
			b.Emit(p.chart(c.id, func() *model.ChartDef {
				d := dims(model.AlgIncremental, 1, 1, c.keys...)
				for j := range d {
					if j < len(c.names) {
						d[j].Name = c.names[j]
					}
				}
				return def("Networking", "netfilter", c.id, c.title, "events/s", "line", 5801+i, d)
			}), vals)
		}
	}
	if m := hexStatTable(procPath("net/stat/synproxy")); m != nil {
		b.Emit(p.chart("netfilter.synproxy_syn_received", func() *model.ChartDef {
			return def("Networking", "netfilter", "netfilter.synproxy_syn_received", "SYN proxy received SYN packets", "packets/s", "line", 5810, dims(model.AlgIncremental, 1, 1, "syn_received"))
		}), map[string]float64{"syn_received": m["syn_received"]})
		b.Emit(p.chart("netfilter.synproxy_conn_reopened", func() *model.ChartDef {
			return def("Networking", "netfilter", "netfilter.synproxy_conn_reopened", "SYN proxy connections reopened", "connections/s", "line", 5811, dims(model.AlgIncremental, 1, 1, "conn_reopened"))
		}), map[string]float64{"conn_reopened": m["conn_reopened"]})
		b.Emit(p.chart("netfilter.synproxy_cookies", func() *model.ChartDef {
			return def("Networking", "netfilter", "netfilter.synproxy_cookies", "SYN proxy TCP cookies", "cookies/s", "line", 5812, dims(model.AlgIncremental, 1, 1, "cookie_valid", "cookie_invalid", "cookie_retrans"))
		}), map[string]float64{"cookie_valid": m["cookie_valid"], "cookie_invalid": m["cookie_invalid"], "cookie_retrans": m["cookie_retrans"]})
	}
}

// ---- wireless interfaces ----

func (p *Proc) wireless(b *Batch) {
	lines, err := readLines(procPath("net/wireless"))
	if err != nil {
		return
	}
	for _, l := range lines {
		iface, rest, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		iface = strings.TrimSpace(iface)
		f := strings.Fields(rest)
		// status link level noise nwid crypt frag retry misc beacon
		if len(f) < 10 {
			continue
		}
		num := func(s string) float64 { return pf(strings.TrimSuffix(s, ".")) }
		status, _ := strconv.ParseInt(f[0], 16, 64)
		labels := map[string]string{"device": iface}
		mk := func(id, ctx, title, units string, off int, d []model.DimDef) *model.ChartDef {
			return p.chart(id+"_"+sanitize(iface), func() *model.ChartDef {
				c := def("Network Interfaces", iface, ctx, title, units, "line", 5200+off, d)
				c.Labels = labels
				return c
			})
		}
		b.Emit(mk("wireless.status", "wireless.status", "Internal status reported by interface", "status", 0, dims(model.AlgAbsolute, 1, 1, "status")), map[string]float64{"status": float64(status)})
		b.Emit(mk("wireless.link_quality", "wireless.link_quality", "Overall quality of the link", "value", 1, dims(model.AlgAbsolute, 1, 1, "link_quality")), map[string]float64{"link_quality": num(f[1])})
		b.Emit(mk("wireless.signal_level", "wireless.signal_level", "Received signal strength", "dBm", 2, dims(model.AlgAbsolute, 1, 1, "signal_level")), map[string]float64{"signal_level": num(f[2])})
		b.Emit(mk("wireless.noise_level", "wireless.noise_level", "Background noise level", "dBm", 3, dims(model.AlgAbsolute, 1, 1, "noise_level")), map[string]float64{"noise_level": num(f[3])})
		b.Emit(mk("wireless.discarded_packets", "wireless.discarded_packets", "Discarded packets", "packets/s", 4, dims(model.AlgIncremental, 1, 1, "nwid", "crypt", "frag", "retry", "misc")),
			map[string]float64{"nwid": num(f[4]), "crypt": num(f[5]), "frag": num(f[6]), "retry": num(f[7]), "misc": num(f[8])})
		b.Emit(mk("wireless.missed_beacons", "wireless.missed_beacons", "Missed beacons", "frames/s", 5, dims(model.AlgIncremental, 1, 1, "missed_beacons")), map[string]float64{"missed_beacons": num(f[9])})
	}
}

// ---- KSM, zram and NUMA ----

func (p *Proc) ksm(b *Batch) {
	dir := sysPath("kernel/mm/ksm")
	shared, ok := readInt(filepath.Join(dir, "pages_shared"))
	if !ok {
		return
	}
	sharing, _ := readInt(filepath.Join(dir, "pages_sharing"))
	unshared, _ := readInt(filepath.Join(dir, "pages_unshared"))
	volatile, _ := readInt(filepath.Join(dir, "pages_volatile"))
	if run, _ := readInt(filepath.Join(dir, "run")); run != 1 && shared == 0 && sharing == 0 {
		return // KSM is off and has nothing merged
	}
	pg := float64(p.pageKiB()) * 1024
	b.Emit(p.chart("mem.ksm", func() *model.ChartDef {
		return def("Memory", "ksm", "mem.ksm", "Kernel same memory", "MiB", "stacked", 2200, dims(model.AlgAbsolute, 1, 1<<20, "shared", "unshared", "sharing", "volatile"))
	}), map[string]float64{"shared": float64(shared) * pg, "unshared": float64(unshared) * pg, "sharing": float64(sharing) * pg, "volatile": float64(volatile) * pg})
	b.Emit(p.chart("mem.ksm_savings", func() *model.ChartDef {
		d := dims(model.AlgAbsolute, 1, 1<<20, "savings", "offered")
		d[0].Multiplier = -1
		return def("Memory", "ksm", "mem.ksm_savings", "Kernel same memory savings", "MiB", "area", 2201, d)
	}), map[string]float64{"savings": float64(sharing) * pg, "offered": float64(shared+sharing) * pg})
	ratio := 0.0
	if shared+sharing > 0 {
		ratio = float64(sharing) * 100 / float64(shared+sharing)
	}
	b.Emit(p.chart("mem.ksm_ratios", func() *model.ChartDef {
		return def("Memory", "ksm", "mem.ksm_ratios", "Kernel same memory effectiveness", "percentage", "line", 2202, dims(model.AlgAbsolute, 1, 1, "savings"))
	}), map[string]float64{"savings": ratio})
}

func (p *Proc) zram(b *Batch) {
	devs, _ := filepath.Glob(sysPath("block/zram[0-9]*"))
	for _, d := range devs {
		name := filepath.Base(d)
		f := strings.Fields(readString(filepath.Join(d, "mm_stat")))
		// orig_data_size compr_data_size mem_used_total mem_limit mem_used_max same_pages pages_compacted ...
		if len(f) < 3 || pf(f[2]) == 0 {
			continue
		}
		orig, compr, used := pf(f[0]), pf(f[1]), pf(f[2])
		labels := map[string]string{"device": name}
		mk := func(id, title, units, typ string, off int, d []model.DimDef) *model.ChartDef {
			return p.chart(id+"_"+name, func() *model.ChartDef {
				c := def("Memory", "zram", id, title, units, typ, 2300+off, d)
				c.Labels = labels
				return c
			})
		}
		b.Emit(mk("mem.zram_usage", "ZRAM memory usage", "MiB", "area", 0, dims(model.AlgAbsolute, 1, 1<<20, "compressed", "metadata")),
			map[string]float64{"compressed": compr, "metadata": used - compr})
		b.Emit(mk("mem.zram_savings", "ZRAM memory savings", "MiB", "area", 1, dims(model.AlgAbsolute, 1, 1<<20, "savings", "original")),
			map[string]float64{"savings": compr - orig, "original": orig})
		ratio, eff := 1.0, 100.0
		if compr > 0 {
			ratio = orig / compr
		}
		if used > 0 {
			eff = compr * 100 / used
		}
		b.Emit(mk("mem.zram_ratio", "ZRAM compression ratio (original to compressed)", "ratio", "line", 2, dims(model.AlgAbsolute, 1, 1, "ratio")), map[string]float64{"ratio": ratio})
		b.Emit(mk("mem.zram_efficiency", "ZRAM efficiency", "percentage", "line", 3, dims(model.AlgAbsolute, 1, 1, "percent")), map[string]float64{"percent": eff})
	}
}

func (p *Proc) numa(b *Batch) {
	nodes, _ := filepath.Glob(sysPath("devices/system/node/node[0-9]*/numastat"))
	if len(nodes) < 2 {
		return
	}
	for _, f := range nodes {
		node := filepath.Base(filepath.Dir(f))
		m := parseKV(f)
		b.Emit(p.chart("mem.numa_"+node, func() *model.ChartDef {
			c := def("Memory", "numa", "mem.numa", "NUMA events", "events/s", "line", 2400, dims(model.AlgIncremental, 1, 1, "hit", "miss", "local", "foreign", "interleave", "other"))
			c.Labels = map[string]string{"numa_node": node}
			return c
		}), map[string]float64{"hit": m["numa_hit"], "miss": m["numa_miss"], "local": m["local_node"], "foreign": m["numa_foreign"], "interleave": m["interleave_hit"], "other": m["other_node"]})
		// node meminfo lines look like "Node 0 MemTotal: 123 kB"
		vals := map[string]float64{}
		for _, l := range mustLines(filepath.Join(filepath.Dir(f), "meminfo")) {
			w := strings.Fields(l)
			if len(w) >= 4 {
				vals[strings.TrimSuffix(w[2], ":")] = pf(w[3])
			}
		}
		if vals["MemTotal"] > 0 {
			b.Emit(p.chart("mem.node_"+node, func() *model.ChartDef {
				c := def("Memory", "numa", "mem.numa_node_mem_usage", "NUMA node memory usage", "MiB", "stacked", 2401, dims(model.AlgAbsolute, 1, 1024, "free", "used"))
				c.Labels = map[string]string{"numa_node": node}
				return c
			}), map[string]float64{"free": vals["MemFree"], "used": vals["MemTotal"] - vals["MemFree"]})
		}
	}
}

// ---- NFS client and server ----

var nfsProcNames = map[string][]string{
	"proc2": {"null", "getattr", "setattr", "root", "lookup", "readlink", "read", "wrcache", "write", "create", "remove", "rename", "link", "symlink", "mkdir", "rmdir", "readdir", "fsstat"},
	"proc3": {"null", "getattr", "setattr", "lookup", "access", "readlink", "read", "write", "create", "mkdir", "symlink", "mknod", "remove", "rmdir", "rename", "link", "readdir", "readdirplus", "fsstat", "fsinfo", "pathconf", "commit"},
	"proc4": {"null", "read", "write", "commit", "open", "open_confirm", "open_noattr", "open_downgrade", "close", "setattr", "fsinfo", "renew", "setclientid", "setclientid_confirm", "lock", "lockt", "locku",
		"access", "getattr", "lookup", "lookup_root", "remove", "rename", "link", "symlink", "create", "pathconf", "statfs", "readlink", "readdir", "server_caps", "delegreturn", "getacl", "setacl",
		"fs_locations", "release_lockowner", "secinfo", "fsid_present", "exchange_id", "create_session", "destroy_session", "sequence", "get_lease_time", "reclaim_complete", "layoutget",
		"getdeviceinfo", "layoutcommit", "layoutreturn", "secinfo_no_name", "test_stateid", "free_stateid", "getdevicelist", "bind_conn_to_session", "destroy_clientid", "seek", "allocate",
		"deallocate", "layoutstats", "clone", "copy", "offload_cancel", "lookupp", "layouterror", "copy_notify", "getxattr", "setxattr", "listxattrs", "removexattr", "read_plus"},
	"proc4server": {"null", "compound"},
	"proc4ops": {"op0-unused", "op1-unused", "op2-future", "access", "close", "commit", "create", "delegpurge", "delegreturn", "getattr", "getfh", "link", "lock", "lockt", "locku", "lookup",
		"lookup_root", "nverify", "open", "openattr", "open_conf", "open_dgrd", "putfh", "putpubfh", "putrootfh", "read", "readdir", "readlink", "remove", "rename", "renew", "restorefh",
		"savefh", "secinfo", "setattr", "setcltid", "setcltidconf", "verify", "write", "rellockowner", "bc_ctl", "bind_conn", "exchange_id", "create_ses", "destroy_ses", "free_stateid",
		"getdirdeleg", "getdevinfo", "getdevlist", "layoutcommit", "layoutget", "layoutreturn", "secinfononam", "sequence", "set_ssv", "test_stateid", "want_deleg", "destroy_clid",
		"reclaim_comp", "allocate", "copy", "copy_notify", "deallocate", "ioadvise", "layouterror", "layoutstats", "offloadcancel", "offloadstatus", "readplus", "seek", "write_same",
		"clone", "getxattr", "setxattr", "listxattrs", "removexattr"},
}

func parseRPC(path string) map[string][]float64 {
	lines, err := readLines(path)
	if err != nil {
		return nil
	}
	out := map[string][]float64{}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		vals := make([]float64, 0, len(f)-1)
		for _, s := range f[1:] {
			vals = append(vals, pf(s))
		}
		out[f[0]] = vals
	}
	return out
}

func at(v []float64, i int) float64 {
	if i < len(v) {
		return v[i]
	}
	return 0
}

func (p *Proc) nfsProcs(b *Batch, prefix, section string, prio int, m map[string][]float64, server bool) {
	for i, key := range []string{"proc2", "proc3", "proc4", "proc4ops"} {
		v := m[key]
		if len(v) < 2 {
			continue
		}
		counts := v[1:] // the first number is how many follow
		names := nfsProcNames[key]
		if key == "proc4" && server {
			names = nfsProcNames["proc4server"]
		}
		var ids []string
		vals := map[string]float64{}
		for j, c := range counts {
			n := fmt.Sprintf("op%d", j)
			if j < len(names) {
				n = names[j]
			}
			ids = append(ids, n)
			vals[n] = c
		}
		id := prefix + "." + key
		c := p.chart(id, func() *model.ChartDef {
			return def(section, "procedures", id, strings.ToUpper(prefix)+" v"+strings.TrimPrefix(strings.TrimSuffix(key, "ops"), "proc")+map[bool]string{true: " operations", false: " remote procedure calls"}[strings.HasSuffix(key, "ops")],
				"calls/s", "stacked", prio+10+i, nil)
		})
		setDims(c, model.AlgIncremental, 1, 1, ids)
		b.Emit(c, vals)
	}
}

func (p *Proc) nfs(b *Batch) {
	if m := parseRPC(procPath("net/rpc/nfsd")); m != nil {
		if rc := m["rc"]; len(rc) >= 3 {
			b.Emit(p.chart("nfsd.readcache", func() *model.ChartDef {
				return def("NFS Server", "cache", "nfsd.readcache", "Read cache", "reads/s", "stacked", 6400, dims(model.AlgIncremental, 1, 1, "hits", "misses", "nocache"))
			}), map[string]float64{"hits": rc[0], "misses": rc[1], "nocache": rc[2]})
		}
		if fh := m["fh"]; len(fh) >= 1 {
			b.Emit(p.chart("nfsd.filehandle", func() *model.ChartDef {
				return def("NFS Server", "filehandles", "nfsd.filehandle", "File handles", "handles/s", "line", 6401, dims(model.AlgIncremental, 1, 1, "stale"))
			}), map[string]float64{"stale": fh[0]})
		}
		if io := m["io"]; len(io) >= 2 {
			d := dims(model.AlgIncremental, 1, 1024, "read", "write")
			d[1].Multiplier = -1
			b.Emit(p.chart("nfsd.io", func() *model.ChartDef { return def("NFS Server", "io", "nfsd.io", "I/O", "KiB/s", "area", 6402, d) }),
				map[string]float64{"read": io[0], "write": io[1]})
		}
		if th := m["th"]; len(th) >= 1 {
			b.Emit(p.chart("nfsd.threads", func() *model.ChartDef {
				return def("NFS Server", "threads", "nfsd.threads", "Threads", "threads", "line", 6403, dims(model.AlgAbsolute, 1, 1, "threads"))
			}), map[string]float64{"threads": th[0]})
		}
		if n := m["net"]; len(n) >= 3 {
			b.Emit(p.chart("nfsd.net", func() *model.ChartDef {
				return def("NFS Server", "network", "nfsd.net", "Network reads", "packets/s", "stacked", 6404, dims(model.AlgIncremental, 1, 1, "udp", "tcp"))
			}), map[string]float64{"udp": n[1], "tcp": n[2]})
		}
		if r := m["rpc"]; len(r) >= 5 {
			b.Emit(p.chart("nfsd.rpc", func() *model.ChartDef {
				return def("NFS Server", "rpc", "nfsd.rpc", "Remote procedure calls", "calls/s", "line", 6405, dims(model.AlgIncremental, 1, 1, "calls", "bad_format", "bad_auth"))
			}), map[string]float64{"calls": r[0], "bad_format": r[2], "bad_auth": r[3]})
		}
		p.nfsProcs(b, "nfsd", "NFS Server", 6400, m, true)
	}
	if m := parseRPC(procPath("net/rpc/nfs")); m != nil {
		if n := m["net"]; len(n) >= 3 {
			b.Emit(p.chart("nfs.net", func() *model.ChartDef {
				return def("NFS Client", "network", "nfs.net", "Network operations", "operations/s", "stacked", 6300, dims(model.AlgIncremental, 1, 1, "udp", "tcp"))
			}), map[string]float64{"udp": n[1], "tcp": n[2]})
		}
		if r := m["rpc"]; len(r) >= 3 {
			b.Emit(p.chart("nfs.rpc", func() *model.ChartDef {
				return def("NFS Client", "rpc", "nfs.rpc", "Remote procedure calls", "calls/s", "line", 6301, dims(model.AlgIncremental, 1, 1, "calls", "retransmits", "auth_refresh"))
			}), map[string]float64{"calls": r[0], "retransmits": r[1], "auth_refresh": r[2]})
		}
		p.nfsProcs(b, "nfs", "NFS Client", 6300, m, false)
	}
}

// ---- IPVS and SCTP ----

func (p *Proc) ipvs(b *Batch) {
	lines, err := readLines(procPath("net/ip_vs_stats"))
	if err != nil || len(lines) < 3 {
		return
	}
	// "   Total Incoming Outgoing         Incoming         Outgoing"
	// "   Conns  Packets  Packets            Bytes            Bytes"
	// "       0        0        0                0                0"
	f := strings.Fields(lines[2])
	if len(f) < 5 {
		return
	}
	h := func(s string) float64 { v, _ := strconv.ParseUint(s, 16, 64); return float64(v) }
	b.Emit(p.chart("ipvs.sockets", func() *model.ChartDef {
		return def("Networking", "ipvs", "ipvs.sockets", "IPVS new connections", "connections/s", "line", 6100, dims(model.AlgIncremental, 1, 1, "connections"))
	}), map[string]float64{"connections": h(f[0])})
	rs := func(mul, div float64) []model.DimDef {
		d := dims(model.AlgIncremental, mul, div, "received", "sent")
		d[1].Multiplier = -mul
		return d
	}
	b.Emit(p.chart("ipvs.packets", func() *model.ChartDef {
		return def("Networking", "ipvs", "ipvs.packets", "IPVS packets", "packets/s", "line", 6101, rs(1, 1))
	}), map[string]float64{"received": h(f[1]), "sent": h(f[2])})
	b.Emit(p.chart("ipvs.net", func() *model.ChartDef {
		return def("Networking", "ipvs", "ipvs.net", "IPVS bandwidth", "kilobits/s", "area", 6102, rs(8, 1000))
	}), map[string]float64{"received": h(f[3]), "sent": h(f[4])})
}

func (p *Proc) sctp(b *Batch) {
	m := parseKV(procPath("net/sctp/snmp"))
	if len(m) == 0 {
		return
	}
	b.Emit(p.chart("sctp.established", func() *model.ChartDef {
		return def("Networking", "sctp", "sctp.established", "SCTP current total number of established associations", "associations", "line", 6200, dims(model.AlgAbsolute, 1, 1, "established"))
	}), map[string]float64{"established": m["SctpCurrEstab"]})
	b.Emit(p.chart("sctp.transitions", func() *model.ChartDef {
		return def("Networking", "sctp", "sctp.transitions", "SCTP association transitions", "transitions/s", "line", 6201, dims(model.AlgIncremental, 1, 1, "active", "passive", "aborted", "shutdown"))
	}), map[string]float64{"active": m["SctpActiveEstabs"], "passive": m["SctpPassiveEstabs"], "aborted": m["SctpAborteds"], "shutdown": m["SctpShutdowns"]})
	pk := dims(model.AlgIncremental, 1, 1, "received", "sent")
	pk[1].Multiplier = -1
	b.Emit(p.chart("sctp.packets", func() *model.ChartDef {
		return def("Networking", "sctp", "sctp.packets", "SCTP packets", "packets/s", "line", 6202, pk)
	}), map[string]float64{"received": m["SctpInSCTPPacks"], "sent": m["SctpOutSCTPPacks"]})
	b.Emit(p.chart("sctp.packet_errors", func() *model.ChartDef {
		return def("Networking", "sctp", "sctp.packet_errors", "SCTP packet errors", "packets/s", "line", 6203, dims(model.AlgIncremental, 1, 1, "invalid", "checksum"))
	}), map[string]float64{"invalid": m["SctpOutOfBlues"], "checksum": m["SctpChecksumErrors"]})
	b.Emit(p.chart("sctp.fragmentation", func() *model.ChartDef {
		return def("Networking", "sctp", "sctp.fragmentation", "SCTP fragmentation", "packets/s", "line", 6204, dims(model.AlgIncremental, 1, 1, "reassembled", "fragmented"))
	}), map[string]float64{"reassembled": m["SctpReasmUsrMsgs"], "fragmented": m["SctpFragUsrMsgs"]})
}

// ---- CPU throttling, idle states and power ----

func (p *Proc) throttling(b *Batch) {
	files, _ := filepath.Glob(sysPath("devices/system/cpu/cpu[0-9]*/thermal_throttle/core_throttle_count"))
	if len(files) == 0 {
		return
	}
	sort.Slice(files, func(i, j int) bool { return cpuNum(files[i]) < cpuNum(files[j]) })
	var cores []string
	core := map[string]float64{}
	pkg := map[string]float64{}
	var pkgs []string
	for _, f := range files {
		cpu := filepath.Base(filepath.Dir(filepath.Dir(f)))
		v, _ := readInt(f)
		cores = append(cores, cpu)
		core[cpu] = float64(v)
		pid := readString(filepath.Join(filepath.Dir(filepath.Dir(f)), "topology/physical_package_id"))
		if pid == "" {
			continue
		}
		id := "package-" + pid
		if _, seen := pkg[id]; !seen {
			pkgs = append(pkgs, id)
			pv, _ := readInt(filepath.Join(filepath.Dir(f), "package_throttle_count"))
			pkg[id] = float64(pv)
		}
	}
	cc := p.chart("cpu.core_throttling", func() *model.ChartDef {
		return def("CPUs", "throttling", "cpu.core_throttling", "Core thermal throttling events", "events/s", "line", 1950, nil)
	})
	setDims(cc, model.AlgIncremental, 1, 1, cores)
	b.Emit(cc, core)
	if len(pkgs) > 0 {
		pc := p.chart("cpu.package_throttling", func() *model.ChartDef {
			return def("CPUs", "throttling", "cpu.package_throttling", "Package thermal throttling events", "events/s", "line", 1951, nil)
		})
		setDims(pc, model.AlgIncremental, 1, 1, pkgs)
		b.Emit(pc, pkg)
	}
}

func (p *Proc) cpuidle(b *Batch) {
	cpus, _ := filepath.Glob(sysPath("devices/system/cpu/cpu[0-9]*/cpuidle"))
	sort.Slice(cpus, func(i, j int) bool { return cpuNum(cpus[i]+"/x") < cpuNum(cpus[j]+"/x") })
	for _, dir := range cpus {
		cpu := filepath.Base(filepath.Dir(dir))
		states, _ := filepath.Glob(filepath.Join(dir, "state[0-9]*"))
		if len(states) == 0 {
			continue
		}
		var ids, names []string
		vals := map[string]float64{}
		for _, s := range states {
			id := filepath.Base(s)
			t, ok := readInt(filepath.Join(s, "time"))
			if !ok {
				continue
			}
			ids = append(ids, id)
			names = append(names, readString(filepath.Join(s, "name")))
			vals[id] = float64(t)
		}
		n, _ := strconv.Atoi(strings.TrimPrefix(cpu, "cpu"))
		c := p.chart("cpuidle."+cpu+"_cpuidle", func() *model.ChartDef {
			d := slow(def("CPUs", "cpuidle", "cpuidle.cpu_cstate_residency_time", "C-state residency time", "percentage", "stacked", 2000+n, nil), 5)
			d.Labels = map[string]string{"cpu": cpu}
			return d
		})
		// time is in microseconds: per second, /10000 is a percentage
		if setDims(c, model.AlgIncremental, 1, 10000, ids) {
			for i := range c.Dims {
				c.Dims[i].Name = names[i]
			}
		}
		b.Emit(c, vals)
	}
}

// powercap reports Intel RAPL energy counters as power (Watts).
func (p *Proc) powercap(b *Batch) {
	zones, _ := filepath.Glob(sysPath("class/powercap/intel-rapl:[0-9]*"))
	now := time.Now()
	for _, z := range zones {
		id := filepath.Base(z)
		if strings.Count(id, ":") != 1 {
			continue // subzones are handled with their zone
		}
		name := readString(filepath.Join(z, "name"))
		read := func(dir string) (float64, bool) {
			uj, ok := readInt(filepath.Join(dir, "energy_uj"))
			if !ok {
				return 0, false
			}
			key := filepath.Base(dir)
			mx, _ := readInt(filepath.Join(dir, "max_energy_range_uj"))
			prev, had := p.k.energy[key]
			p.k.energy[key] = energySample{uj: float64(uj), max: float64(mx), at: now}
			if !had {
				return 0, false
			}
			d := float64(uj) - prev.uj
			if d < 0 && prev.max > 0 {
				d += prev.max // the counter wrapped
			}
			dt := now.Sub(prev.at).Seconds()
			if dt <= 0 || d < 0 {
				return 0, false
			}
			return d / 1e6 / dt, true
		}
		w, ok := read(z)
		if !ok {
			continue
		}
		labels := map[string]string{"zone_name": name}
		b.Emit(p.chart("cpu.intel_rapl_"+sanitize(id), func() *model.ChartDef {
			c := def("CPUs", "power", "cpu.powercap_intel_rapl_zone", "Intel RAPL zone power consumption", "Watts", "line", 1960, dims(model.AlgAbsolute, 1, 1000, "power"))
			c.Labels = labels
			return c
		}), map[string]float64{"power": w * 1000})
		subs, _ := filepath.Glob(filepath.Join(z, id+":[0-9]*"))
		var sids []string
		sv := map[string]float64{}
		for _, s := range subs {
			if sw, ok := read(s); ok {
				sn := readString(filepath.Join(s, "name"))
				sids = append(sids, sn)
				sv[sn] = sw * 1000
			}
		}
		if len(sids) > 0 {
			sc := p.chart("cpu.intel_rapl_"+sanitize(id)+"_subzones", func() *model.ChartDef {
				c := def("CPUs", "power", "cpu.powercap_intel_rapl_subzones", "Intel RAPL subzones power consumption", "Watts", "line", 1961, nil)
				c.Labels = labels
				return c
			})
			setDims(sc, model.AlgAbsolute, 1, 1000, sids)
			b.Emit(sc, sv)
		}
	}
}

// ---- GPUs (AMD, through the DRM driver) ----

func (p *Proc) amdgpu(b *Batch) {
	cards, _ := filepath.Glob(sysPath("class/drm/card[0-9]*"))
	for _, card := range cards {
		dev := filepath.Join(card, "device")
		if readString(filepath.Join(dev, "vendor")) != "0x1002" {
			continue
		}
		busy, ok := readInt(filepath.Join(dev, "gpu_busy_percent"))
		if !ok {
			continue
		}
		name := filepath.Base(card)
		labels := map[string]string{"product_name": readString(filepath.Join(dev, "product_name")), "pcie_id": filepath.Base(mustReadlink(dev))}
		mk := func(id, title, units, typ string, off int, d []model.DimDef) *model.ChartDef {
			return p.chart(id+"_"+name, func() *model.ChartDef {
				c := def("GPUs", name, id, title, units, typ, 3000+off, d)
				c.Labels = labels
				return c
			})
		}
		b.Emit(mk("amdgpu.gpu_utilization", "GPU utilization", "percentage", "line", 0, dims(model.AlgAbsolute, 1, 1, "utilization")), map[string]float64{"utilization": float64(busy)})
		if v, ok := readInt(filepath.Join(dev, "mem_busy_percent")); ok {
			b.Emit(mk("amdgpu.gpu_mem_utilization", "GPU memory utilization", "percentage", "line", 1, dims(model.AlgAbsolute, 1, 1, "utilization")), map[string]float64{"utilization": float64(v)})
		}
		if f := activeClock(filepath.Join(dev, "pp_dpm_sclk")); f > 0 {
			b.Emit(mk("amdgpu.gpu_clk_frequency", "GPU clock frequency", "MHz", "line", 2, dims(model.AlgAbsolute, 1, 1, "frequency")), map[string]float64{"frequency": f})
		}
		if f := activeClock(filepath.Join(dev, "pp_dpm_mclk")); f > 0 {
			b.Emit(mk("amdgpu.gpu_mem_clk_frequency", "GPU memory clock frequency", "MHz", "line", 3, dims(model.AlgAbsolute, 1, 1, "frequency")), map[string]float64{"frequency": f})
		}
		for i, kind := range []string{"vram", "vis_vram", "gtt"} {
			used, ok1 := readInt(filepath.Join(dev, "mem_info_"+kind+"_used"))
			total, ok2 := readInt(filepath.Join(dev, "mem_info_"+kind+"_total"))
			if !ok1 || !ok2 || total == 0 {
				continue
			}
			b.Emit(mk("amdgpu.gpu_mem_"+kind+"_usage_perc", "GPU "+strings.ReplaceAll(kind, "_", " ")+" memory usage percentage", "percentage", "line", 4+i*2,
				dims(model.AlgAbsolute, 1, 1, "usage")), map[string]float64{"usage": float64(used) * 100 / float64(total)})
			b.Emit(mk("amdgpu.gpu_mem_"+kind+"_usage", "GPU "+strings.ReplaceAll(kind, "_", " ")+" memory usage", "MiB", "stacked", 5+i*2,
				dims(model.AlgAbsolute, 1, 1<<20, "free", "used")), map[string]float64{"free": float64(total - used), "used": float64(used)})
		}
	}
}

// ---- GPUs (Intel, through the i915 and xe drivers) ----

type rc6Sample struct {
	at time.Time
	ms float64
}

// intelGT is a graphics tile's files: its sleep (RC6) residency and its
// actual and requested frequency.
type intelGT struct {
	name, rc6, act, cur string
}

// intelGTs finds the GTs of an Intel card: card/gt/gtN on i915 (Linux 5.17
// and later; gt0 has the card's legacy files too), card/power and
// card/gt_*_freq_mhz on older i915, device/tileN/gtN on xe.
func intelGTs(card, driver string) []intelGT {
	var out []intelGT
	if driver == "xe" {
		gts, _ := filepath.Glob(filepath.Join(card, "device", "tile*", "gt*"))
		for _, g := range gts {
			out = append(out, intelGT{name: filepath.Base(g), rc6: filepath.Join(g, "gtidle", "idle_residency_ms"),
				act: filepath.Join(g, "freq0", "act_freq"), cur: filepath.Join(g, "freq0", "cur_freq")})
		}
		return out
	}
	gts, _ := filepath.Glob(filepath.Join(card, "gt", "gt[0-9]*"))
	for _, g := range gts {
		out = append(out, intelGT{name: filepath.Base(g), rc6: filepath.Join(g, "rc6_residency_ms"),
			act: filepath.Join(g, "rps_act_freq_mhz"), cur: filepath.Join(g, "rps_cur_freq_mhz")})
	}
	if len(out) == 0 {
		out = append(out, intelGT{name: "gt0"})
	}
	// the legacy files, for gt0 or on kernels without card/gt
	for i := range out {
		if out[i].name != "gt0" {
			continue
		}
		for _, f := range []struct {
			p    *string
			path string
		}{{&out[i].rc6, filepath.Join(card, "power", "rc6_residency_ms")}, {&out[i].act, filepath.Join(card, "gt_act_freq_mhz")}, {&out[i].cur, filepath.Join(card, "gt_cur_freq_mhz")}} {
			if *f.p == "" || !exists(*f.p) {
				*f.p = f.path
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return len(out[i].name) < len(out[j].name) || len(out[i].name) == len(out[j].name) && out[i].name < out[j].name
	})
	return out
}

// intelgpu charts Intel GPUs from sysfs, which needs no privileges: how
// busy each GT is (the time it spends out of its RC6 sleep state) and its
// clock. What each engine and process does on it comes from the apps
// collector (gpu.engine_utilization, apps.gpu).
func (p *Proc) intelgpu(b *Batch) {
	ents, _ := os.ReadDir(sysPath("class/drm"))
	for _, e := range ents {
		if !reDRMCard.MatchString(e.Name()) {
			continue
		}
		card := sysPath("class/drm", e.Name())
		dev := filepath.Join(card, "device")
		driver := driverName(dev)
		if driver != "i915" && driver != "xe" {
			continue
		}
		name := e.Name()
		labels := map[string]string{"card": name, "driver": driver, "pcie_id": filepath.Base(mustReadlink(dev)), "device_id": readString(filepath.Join(dev, "device"))}
		mk := func(id, title, units, typ string, off int) *model.ChartDef {
			return p.chart(id+"_"+name, func() *model.ChartDef {
				c := def("GPUs", name, id, title, units, typ, 3020+off, nil)
				c.Labels = labels
				return c
			})
		}
		gts := intelGTs(card, driver)
		now := drmNow()
		busy := map[string]float64{}
		var busyIDs, freqIDs []string
		freq := map[string]float64{}
		for _, g := range gts {
			if ms, ok := readInt(g.rc6); ok {
				if p.rc6 == nil {
					p.rc6 = map[string]rc6Sample{}
				}
				k := name + "/" + g.name
				prev, had := p.rc6[k]
				p.rc6[k] = rc6Sample{now, float64(ms)}
				if dt := now.Sub(prev.at).Seconds() * 1000; had && dt > 0 && float64(ms) >= prev.ms {
					busyIDs = append(busyIDs, g.name)
					busy[g.name] = min(max(100-(float64(ms)-prev.ms)/dt*100, 0), 100)
				}
			}
			pre := ""
			if len(gts) > 1 {
				pre = g.name + "_"
			}
			if v, ok := readInt(g.act); ok {
				freqIDs = append(freqIDs, pre+"actual")
				freq[pre+"actual"] = float64(v)
			}
			if v, ok := readInt(g.cur); ok {
				freqIDs = append(freqIDs, pre+"requested")
				freq[pre+"requested"] = float64(v)
			}
		}
		if len(busyIDs) > 0 {
			c := mk("intelgpu.busy", "GPU busy (time awake, out of RC6 sleep)", "percentage", "line", 0)
			setDims(c, model.AlgAbsolute, 1, 1, busyIDs)
			b.Emit(c, busy)
		}
		if len(freqIDs) > 0 {
			c := mk("intelgpu.frequency", "GPU frequency", "MHz", "line", 1)
			setDims(c, model.AlgAbsolute, 1, 1, freqIDs)
			b.Emit(c, freq)
		}
	}
}

// activeClock returns the frequency of the line marked "*" in a pp_dpm_* file ("1: 1000Mhz *").
func activeClock(path string) float64 {
	for _, l := range mustLines(path) {
		if strings.HasSuffix(strings.TrimSpace(l), "*") {
			f := strings.Fields(l)
			if len(f) >= 2 {
				return pf(strings.TrimSuffix(strings.ToLower(f[1]), "mhz"))
			}
		}
	}
	return 0
}

// ---- InfiniBand ----

func (p *Proc) infiniband(b *Batch) {
	ports, _ := filepath.Glob(sysPath("class/infiniband/*/ports/*/counters"))
	for _, c := range ports {
		port := filepath.Base(filepath.Dir(c))
		dev := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(c))))
		name := dev + "_" + port
		rd := func(f string) float64 { v, _ := readInt(filepath.Join(c, f)); return float64(v) }
		labels := map[string]string{"device": dev, "port": port}
		mk := func(id, title, units, typ string, off int, d []model.DimDef) *model.ChartDef {
			return p.chart(id+"_"+sanitize(name), func() *model.ChartDef {
				cd := def("InfiniBand", name, id, title, units, typ, 6500+off, d)
				cd.Labels = labels
				return cd
			})
		}
		rs := func(mul, div float64) []model.DimDef {
			d := dims(model.AlgIncremental, mul, div, "received", "sent")
			d[1].Multiplier = -mul
			return d
		}
		// data counters count 4-byte words
		b.Emit(mk("ib.bytes", "Bandwidth", "kilobits/s", "area", 0, rs(32, 1000)), map[string]float64{"received": rd("port_rcv_data"), "sent": rd("port_xmit_data")})
		b.Emit(mk("ib.packets", "Packets", "packets/s", "line", 1, rs(1, 1)), map[string]float64{"received": rd("port_rcv_packets"), "sent": rd("port_xmit_packets")})
		b.Emit(mk("ib.errors", "Error counters", "errors/s", "line", 2, dims(model.AlgIncremental, 1, 1, "Pkts_malformated", "Pkts_rcvd_discarded", "Pkts_sent_discarded", "Tick_Wait_to_send", "Pkts_missed_resource", "Buffer_overrun", "Link_Downed", "Link_recovered", "Link_integrity_err", "Link_minor_errors", "Pkts_rcvd_with_EBP", "Pkts_rcvd_discarded_by_switch", "Pkts_sent_discarded_by_switch")),
			map[string]float64{"Pkts_malformated": rd("port_rcv_errors"), "Pkts_rcvd_discarded": rd("port_rcv_remote_physical_errors"), "Pkts_sent_discarded": rd("port_xmit_discards"),
				"Tick_Wait_to_send": rd("port_xmit_wait"), "Pkts_missed_resource": rd("port_rcv_constraint_errors"), "Buffer_overrun": rd("excessive_buffer_overrun_errors"),
				"Link_Downed": rd("link_downed"), "Link_recovered": rd("link_error_recovery"), "Link_integrity_err": rd("local_link_integrity_errors"), "Link_minor_errors": rd("symbol_error"),
				"Pkts_rcvd_with_EBP": rd("VL15_dropped"), "Pkts_rcvd_discarded_by_switch": rd("port_rcv_switch_relay_errors"), "Pkts_sent_discarded_by_switch": rd("port_xmit_constraint_errors")})
	}
}

// ---- slab allocator (root only) ----

func (p *Proc) slabinfo(b *Batch) {
	lines, err := readLines(procPath("slabinfo"))
	if err != nil || len(lines) < 3 {
		return
	}
	type slab struct {
		name                       string
		active, num, objsize, objs float64
		pagesPer, slabs            float64
	}
	var all []slab
	for _, l := range lines[2:] {
		// name <active_objs> <num_objs> <objsize> <objperslab> <pagesperslab> : tunables ... : slabdata <active_slabs> <num_slabs> <sharedavail>
		f := strings.Fields(l)
		if len(f) < 16 {
			continue
		}
		all = append(all, slab{name: f[0], active: pf(f[1]), num: pf(f[2]), objsize: pf(f[3]), objs: pf(f[4]), pagesPer: pf(f[5]), slabs: pf(f[14])})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].num*all[i].objsize > all[j].num*all[j].objsize })
	if len(all) > 30 {
		all = all[:30] // the largest caches; the rest add noise
	}
	sort.Slice(all, func(i, j int) bool { return all[i].name < all[j].name })
	var ids []string
	mem, fill, waste := map[string]float64{}, map[string]float64{}, map[string]float64{}
	pg := float64(p.pageKiB()) * 1024
	for _, s := range all {
		id := sanitize(s.name)
		ids = append(ids, id)
		total := s.slabs * s.pagesPer * pg
		mem[id] = total
		if s.num > 0 {
			fill[id] = s.active * 100 / s.num
		}
		waste[id] = total - s.active*s.objsize
	}
	for i, c := range []struct {
		id, title, units string
		div              float64
		v                map[string]float64
	}{
		{"mem.slabmemory", "Memory usage of the largest slab caches", "MiB", 1 << 20, mem},
		{"mem.slabfilling", "Object filling of the largest slab caches", "percentage", 1, fill},
		{"mem.slabwaste", "Memory waste of the largest slab caches", "MiB", 1 << 20, waste},
	} {
		c := c
		cd := p.chart(c.id, func() *model.ChartDef {
			return slow(def("Memory", "slab", c.id, c.title, c.units, "line", 2500+i, nil), 5)
		})
		setDims(cd, model.AlgAbsolute, 1, c.div, ids)
		b.Emit(cd, c.v)
	}
}

// ---- bcache ----

// parseHuman parses bcache's human readable sizes ("1.5k", "12M", "3.2G").
func parseHuman(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	mul := 1.0
	switch s[len(s)-1] {
	case 'k', 'K':
		mul = 1 << 10
	case 'M':
		mul = 1 << 20
	case 'G':
		mul = 1 << 30
	case 'T':
		mul = 1 << 40
	case 'P':
		mul = 1 << 50
	}
	if mul != 1 {
		s = s[:len(s)-1]
	}
	return pf(s) * mul
}

func (p *Proc) bcache(b *Batch) {
	devs, _ := filepath.Glob(sysPath("block/bcache[0-9]*/bcache"))
	for _, d := range devs {
		name := filepath.Base(filepath.Dir(d))
		cache := filepath.Join(d, "cache")
		labels := map[string]string{"device": name}
		mk := func(id, title, units, typ string, off int, dd []model.DimDef) *model.ChartDef {
			return p.chart(id+"_"+name, func() *model.ChartDef {
				c := slow(def("Disks", name, id, title, units, typ, 2200+off, dd), 10)
				c.Labels = labels
				return c
			})
		}
		rd := func(f string) float64 { v, _ := readInt(filepath.Join(d, f)); return float64(v) }
		b.Emit(mk("disk.bcache_hit_ratio", "BCache cache read ratios", "percentage", "line", 0, dims(model.AlgAbsolute, 1, 1, "5min", "1hour", "1day", "ever")),
			map[string]float64{"5min": rd("stats_five_minute/cache_hit_ratio"), "1hour": rd("stats_hour/cache_hit_ratio"), "1day": rd("stats_day/cache_hit_ratio"), "ever": rd("stats_total/cache_hit_ratio")})
		b.Emit(mk("disk.bcache_rates", "BCache rates", "KiB/s", "area", 1, dims(model.AlgAbsolute, 1, 1024, "congested", "writeback")),
			map[string]float64{"congested": parseHuman(readString(filepath.Join(cache, "congested"))), "writeback": parseHuman(readString(filepath.Join(d, "writeback_rate")))})
		b.Emit(mk("disk.bcache_size", "BCache cache sizes", "MiB", "area", 2, dims(model.AlgAbsolute, 1, 1<<20, "dirty")),
			map[string]float64{"dirty": parseHuman(readString(filepath.Join(d, "dirty_data")))})
		if v, ok := readInt(filepath.Join(cache, "cache_available_percent")); ok {
			b.Emit(mk("disk.bcache_usage", "BCache cache usage", "percentage", "area", 3, dims(model.AlgAbsolute, 1, 1, "avail")), map[string]float64{"avail": float64(v)})
		}
		races, _ := readInt(filepath.Join(cache, "cache_read_races"))
		ioerr, _ := readInt(filepath.Join(cache, "io_errors"))
		b.Emit(mk("disk.bcache_cache_read_races", "BCache cache read races", "operations/s", "line", 4, dims(model.AlgIncremental, 1, 1, "races", "errors")),
			map[string]float64{"races": float64(races), "errors": float64(ioerr)})
		b.Emit(mk("disk.bcache", "BCache cache I/O", "operations/s", "line", 5, dims(model.AlgIncremental, 1, 1, "hits", "misses", "collisions", "readaheads")),
			map[string]float64{"hits": rd("stats_total/cache_hits"), "misses": rd("stats_total/cache_misses"), "collisions": rd("stats_total/cache_miss_collisions"), "readaheads": rd("stats_total/cache_readaheads")})
		b.Emit(mk("disk.bcache_bypass", "BCache cache bypass I/O", "operations/s", "line", 6, dims(model.AlgIncremental, 1, 1, "hits", "misses")),
			map[string]float64{"hits": rd("stats_total/cache_bypass_hits"), "misses": rd("stats_total/cache_bypass_misses")})
		// priority_stats: "Unused: 99%" "Clean: 0%" "Dirty: 0%" "Metadata: 0%"
		ps := map[string]float64{}
		for _, l := range mustLines(filepath.Join(cache, "cache0/priority_stats")) {
			k, v, ok := strings.Cut(l, ":")
			if ok {
				ps[strings.ToLower(strings.TrimSpace(k))] = pf(strings.TrimSuffix(strings.TrimSpace(v), "%"))
			}
		}
		if len(ps) > 0 {
			undef := 100 - ps["unused"] - ps["clean"] - ps["dirty"] - ps["metadata"]
			b.Emit(mk("disk.bcache_cache_alloc", "BCache cache allocations", "percentage", "stacked", 7, dims(model.AlgAbsolute, 1, 1, "unused", "dirty", "clean", "metadata", "undefined")),
				map[string]float64{"unused": ps["unused"], "dirty": ps["dirty"], "clean": ps["clean"], "metadata": ps["metadata"], "undefined": max(undef, 0)})
		}
	}
}

// ---- PCIe Advanced Error Reporting ----

func (p *Proc) pciAER(b *Batch) {
	for _, kind := range []string{"correctable", "fatal", "nonfatal"} {
		files, _ := filepath.Glob(sysPath("bus/pci/devices/*/aer_dev_" + kind))
		for _, f := range files {
			dev := filepath.Base(filepath.Dir(f))
			var ids []string
			vals := map[string]float64{}
			total := 0.0
			for _, l := range mustLines(f) {
				w := strings.Fields(l)
				if len(w) != 2 || strings.HasPrefix(w[0], "TOTAL_") {
					continue
				}
				ids = append(ids, w[0])
				vals[w[0]] = pf(w[1])
				total += pf(w[1])
			}
			id := "pci.aer_" + kind + "_" + sanitize(dev)
			if total == 0 && p.charts[id] == nil {
				continue // like Netdata's default, devices appear once they have errors
			}
			c := p.chart(id, func() *model.ChartDef {
				c := slow(def("PCI", "aer", "pci.aer_"+kind, "PCI Advanced Error Reporting (AER) "+kind+" errors", "errors/s", "line", 3100, nil), 10)
				c.Labels = map[string]string{"device": dev, "class": readString(filepath.Join(filepath.Dir(f), "class"))}
				return c
			})
			setDims(c, model.AlgIncremental, 1, 1, ids)
			b.Emit(c, vals)
		}
	}
}

// ---- pending reboot after updates ----

func (p *Proc) rebootRequired(b *Batch) {
	need := exists(hostPath("/run/reboot-required")) || exists(hostPath("/var/run/reboot-required"))
	if !need {
		// the running kernel's modules were removed by an upgrade
		if rel := readString(procPath("sys/kernel/osrelease")); rel != "" && exists(hostPath("/lib/modules")) && !exists(hostPath(filepath.Join("/lib/modules", rel))) {
			need = true
		}
	}
	b.Emit(p.chart("system.post_update_reboot_status", func() *model.ChartDef {
		return slow(def("System Overview", "reboot", "system.post_update_reboot_status", "Post-update reboot required", "status", "line", 1010, dims(model.AlgAbsolute, 1, 1, "required")), 10)
	}), map[string]float64{"required": b2f(need)})
}
