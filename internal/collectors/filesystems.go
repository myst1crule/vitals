package collectors

// btrfs and ZFS, with Netdata's chart contexts and dimension ids.

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"vitals/internal/model"
)

// hostPath maps an absolute path on the monitored host to where it is
// visible to the agent (under /host when it runs in a container).
func hostPath(p string) string {
	if pr := filepath.Clean(ProcRoot); pr != "/proc" && strings.HasSuffix(pr, "/proc") {
		return filepath.Join(filepath.Dir(pr), p)
	}
	return p
}

func mustReadlink(p string) string {
	s, _ := filepath.EvalSymlinks(p)
	return s
}

// ---- btrfs ----

func (p *Proc) btrfs(b *Batch) {
	fss, _ := filepath.Glob(sysPath("fs/btrfs/*-*-*-*-*"))
	for i, fs := range fss {
		uuid := filepath.Base(fs)
		label := readString(filepath.Join(fs, "label"))
		name := label
		if name == "" {
			name = uuid
		}
		alloc := filepath.Join(fs, "allocation")
		rd := func(f string) float64 { v, _ := readInt(filepath.Join(alloc, f)); return float64(v) }
		var devTotal float64
		devs, _ := filepath.Glob(filepath.Join(fs, "devices", "*"))
		for _, d := range devs {
			if s, ok := readInt(filepath.Join(d, "size")); ok {
				devTotal += float64(s) * 512 // sectors
			}
		}
		labels := map[string]string{"filesystem_uuid": uuid, "filesystem_label": label}
		// charts of one filesystem share a family, so alert values such as
		// $btrfs_allocated resolve between them as they do in Netdata
		mk := func(id, ctx, title, units, typ string, off int, d []model.DimDef) *model.ChartDef {
			return p.chart(id+"_"+uuid, func() *model.ChartDef {
				c := slow(def("btrfs", name, ctx, title, units, typ, 2400+i*20+off, d), 10)
				c.Labels = labels
				return c
			})
		}
		dataDisk, metaDisk, sysDisk := rd("data/disk_total"), rd("metadata/disk_total"), rd("system/disk_total")
		unalloc := devTotal - dataDisk - metaDisk - sysDisk
		if unalloc < 0 {
			unalloc = 0
		}
		b.Emit(mk("btrfs.disk", "btrfs.disk", "BTRFS physical disk allocation", "MiB", "stacked", 0,
			dims(model.AlgAbsolute, 1, 1<<20, "unallocated", "data_free", "data_used", "meta_free", "meta_used", "sys_free", "sys_used")),
			map[string]float64{"unallocated": unalloc,
				"data_free": dataDisk - rd("data/disk_used"), "data_used": rd("data/disk_used"),
				"meta_free": metaDisk - rd("metadata/disk_used"), "meta_used": rd("metadata/disk_used"),
				"sys_free": sysDisk - rd("system/disk_used"), "sys_used": rd("system/disk_used")})
		b.Emit(mk("btrfs.data", "btrfs.data", "BTRFS data allocation", "MiB", "stacked", 1, dims(model.AlgAbsolute, 1, 1<<20, "free", "used")),
			map[string]float64{"free": rd("data/total_bytes") - rd("data/bytes_used"), "used": rd("data/bytes_used")})
		rsv := rd("global_rsv_size")
		b.Emit(mk("btrfs.metadata", "btrfs.metadata", "BTRFS metadata allocation", "MiB", "stacked", 2, dims(model.AlgAbsolute, 1, 1<<20, "free", "used", "reserved")),
			map[string]float64{"free": max(rd("metadata/total_bytes")-rd("metadata/bytes_used")-rsv, 0), "used": rd("metadata/bytes_used"), "reserved": rsv})
		b.Emit(mk("btrfs.system", "btrfs.system", "BTRFS system allocation", "MiB", "stacked", 3, dims(model.AlgAbsolute, 1, 1<<20, "free", "used")),
			map[string]float64{"free": rd("system/total_bytes") - rd("system/bytes_used"), "used": rd("system/bytes_used")})
		if cs := parseKV(filepath.Join(fs, "commit_stats")); len(cs) > 0 {
			b.Emit(mk("btrfs.commits", "btrfs.commits", "BTRFS commits", "commits", "line", 4, dims(model.AlgIncremental, 1, 1, "commits")),
				map[string]float64{"commits": cs["commits"]})
			b.Emit(mk("btrfs.commits_perc_time", "btrfs.commits_perc_time", "BTRFS commits time share", "percentage", "line", 5, dims(model.AlgIncremental, 1, 10, "commits")),
				map[string]float64{"commits": cs["total_commit_ms"]})
			b.Emit(mk("btrfs.commit_timings", "btrfs.commit_timings", "BTRFS commit timings", "ms", "line", 6, dims(model.AlgAbsolute, 1, 1, "last", "max")),
				map[string]float64{"last": cs["last_commit_ms"], "max": cs["max_commit_ms"]})
		}
		// per-device error counters (kernel 5.14+)
		infos, _ := filepath.Glob(filepath.Join(fs, "devinfo", "*", "error_stats"))
		for _, ef := range infos {
			devid := filepath.Base(filepath.Dir(ef))
			es := parseKV(ef)
			c := p.chart("btrfs.device_errors_"+uuid+"_"+devid, func() *model.ChartDef {
				c := slow(def("btrfs", name, "btrfs.device_errors", "BTRFS device errors", "errors", "line", 2400+i*20+7,
					dims(model.AlgAbsolute, 1, 1, "write_errs", "read_errs", "flush_errs", "corruption_errs", "generation_errs")), 10)
				c.Labels = map[string]string{"filesystem_uuid": uuid, "filesystem_label": label, "device_id": devid}
				return c
			})
			b.Emit(c, map[string]float64{"write_errs": es["write_errs"], "read_errs": es["read_errs"], "flush_errs": es["flush_errs"],
				"corruption_errs": es["corruption_errs"], "generation_errs": es["generation_errs"]})
		}
	}
}

// ---- ZFS ----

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
	type ch struct {
		id, family, title, units, typ, alg string
		div                                float64
		keys, names                        []string
	}
	charts := []ch{
		{"zfs.arc_size", "size", "ZFS ARC size", "MiB", "area", model.AlgAbsolute, 1 << 20, []string{"size", "c", "c_min", "c_max"}, []string{"arcsz", "target", "min", "max"}},
		{"zfs.l2_size", "size", "ZFS L2 ARC size", "MiB", "area", model.AlgAbsolute, 1 << 20, []string{"l2_size", "l2_asize"}, []string{"actual", "size"}},
		{"zfs.reads", "accesses", "ZFS reads", "reads/s", "area", model.AlgIncremental, 1, []string{"arcreads", "demand", "prefetch", "metadata", "l2"}, nil},
		{"zfs.bytes", "efficiency", "ZFS ARC L2 read/write rate", "KiB/s", "area", model.AlgIncremental, 1024, []string{"l2_read_bytes", "l2_write_bytes"}, []string{"read", "write"}},
		{"zfs.hits", "efficiency", "ZFS ARC hits", "percentage", "stacked", model.AlgPctOfIncRow, 1, []string{"hits", "misses"}, nil},
		{"zfs.dhits", "efficiency", "ZFS demand hits", "percentage", "stacked", model.AlgPctOfIncRow, 1, []string{"dhits", "dmisses"}, []string{"hits", "misses"}},
		{"zfs.phits", "efficiency", "ZFS prefetch hits", "percentage", "stacked", model.AlgPctOfIncRow, 1, []string{"phits", "pmisses"}, []string{"hits", "misses"}},
		{"zfs.mhits", "efficiency", "ZFS metadata hits", "percentage", "stacked", model.AlgPctOfIncRow, 1, []string{"mhits", "mmisses"}, []string{"hits", "misses"}},
		{"zfs.l2hits", "efficiency", "ZFS L2 hits", "percentage", "stacked", model.AlgPctOfIncRow, 1, []string{"l2_hits", "l2_misses"}, []string{"hits", "misses"}},
		{"zfs.list_hits", "efficiency", "ZFS list hits", "hits/s", "area", model.AlgIncremental, 1, []string{"mfu_hits", "mfu_ghost_hits", "mru_hits", "mru_ghost_hits"}, []string{"mfu", "mfu_ghost", "mru", "mru_ghost"}},
		{"zfs.arc_size_breakdown", "efficiency", "ZFS ARC size breakdown", "percentage", "stacked", model.AlgAbsolute, 1, []string{"recent", "frequent"}, nil},
		{"zfs.memory_ops", "operations", "ZFS memory operation statistics", "operations/s", "line", model.AlgIncremental, 1, []string{"memory_direct_count", "memory_throttle_count", "memory_indirect_count"}, []string{"direct", "throttled", "indirect"}},
		{"zfs.important_ops", "operations", "ZFS important operations", "operations/s", "line", model.AlgIncremental, 1, []string{"evict_skip", "deleted", "mutex_miss", "hash_collisions"}, nil},
		{"zfs.actual_hits", "efficiency", "ZFS actual cache hits", "percentage", "stacked", model.AlgPctOfIncRow, 1, []string{"actual_hits", "actual_misses"}, []string{"hits", "misses"}},
		{"zfs.demand_data_hits", "efficiency", "ZFS data demand efficiency", "percentage", "stacked", model.AlgPctOfIncRow, 1, []string{"demand_data_hits", "demand_data_misses"}, []string{"hits", "misses"}},
		{"zfs.prefetch_data_hits", "efficiency", "ZFS data prefetch efficiency", "percentage", "stacked", model.AlgPctOfIncRow, 1, []string{"prefetch_data_hits", "prefetch_data_misses"}, []string{"hits", "misses"}},
		{"zfs.hash_elements", "hashes", "ZFS ARC hash elements", "elements", "line", model.AlgAbsolute, 1, []string{"hash_elements", "hash_elements_max"}, []string{"current", "max"}},
		{"zfs.hash_chains", "hashes", "ZFS ARC hash chains", "chains", "line", model.AlgAbsolute, 1, []string{"hash_chains", "hash_chain_max"}, []string{"current", "max"}},
	}
	// derived counters
	m["dhits"] = m["demand_data_hits"] + m["demand_metadata_hits"]
	m["dmisses"] = m["demand_data_misses"] + m["demand_metadata_misses"]
	m["phits"] = m["prefetch_data_hits"] + m["prefetch_metadata_hits"]
	m["pmisses"] = m["prefetch_data_misses"] + m["prefetch_metadata_misses"]
	m["mhits"] = m["demand_metadata_hits"] + m["prefetch_metadata_hits"]
	m["mmisses"] = m["demand_metadata_misses"] + m["prefetch_metadata_misses"]
	m["arcreads"] = m["hits"] + m["misses"]
	m["demand"] = m["dhits"] + m["dmisses"]
	m["prefetch"] = m["phits"] + m["pmisses"]
	m["metadata"] = m["mhits"] + m["mmisses"]
	m["l2"] = m["l2_hits"] + m["l2_misses"]
	m["actual_hits"] = m["mfu_hits"] + m["mru_hits"]
	m["actual_misses"] = m["arcreads"] - m["actual_hits"]
	if m["size"] > 0 {
		mru := m["p"]
		if mru == 0 {
			mru = m["mru_size"]
		}
		m["recent"] = min(mru*100/m["size"], 100)
		m["frequent"] = 100 - m["recent"]
	}
	for i, c := range charts {
		c := c
		if c.id == "zfs.l2_size" || c.id == "zfs.l2hits" || c.id == "zfs.bytes" {
			if m["l2_size"] == 0 && m["l2_hits"] == 0 {
				continue // no L2 ARC device
			}
		}
		vals := make(map[string]float64, len(c.keys))
		for _, k := range c.keys {
			vals[k] = m[k]
		}
		b.Emit(p.chart(c.id, func() *model.ChartDef {
			d := dims(c.alg, 1, c.div, c.keys...)
			for j := range d {
				if j < len(c.names) {
					d[j].Name = c.names[j]
				}
			}
			return def("ZFS Cache", c.family, c.id, c.title, c.units, c.typ, 6000+i, d)
		}), vals)
	}
	p.zfsPools(b)
}

var zfsStates = []string{"online", "degraded", "faulted", "offline", "removed", "unavail", "suspended"}

func zfsStateVals(state string) map[string]float64 {
	s := strings.ToLower(strings.TrimSpace(state))
	out := make(map[string]float64, len(zfsStates))
	for _, k := range zfsStates {
		out[k] = b2f(k == s)
	}
	return out
}

// zfsPools reports pool health (from the kernel) every second and space and
// vdev states (from the zpool command, if installed) every 10 seconds.
func (p *Proc) zfsPools(b *Batch) {
	states, _ := filepath.Glob(procPath("spl/kstat/zfs/*/state"))
	for _, f := range states {
		pool := filepath.Base(filepath.Dir(f))
		b.Emit(p.chart("zfspool_"+sanitize(pool)+"_health_state", func() *model.ChartDef {
			c := def("ZFS Pools", pool, "zfspool.pool_health_state", "Zpool health state", "state", "line", 6100, dims(model.AlgAbsolute, 1, 1, zfsStates...))
			c.Labels = map[string]string{"pool": pool}
			return c
		}), zfsStateVals(readString(f)))
	}
	if b.T%10 != 0 {
		return
	}
	pools, vdevs := zpoolList()
	for _, z := range pools {
		labels := map[string]string{"pool": z.name}
		mk := func(id, ctx, title, units, typ string, off int, d []model.DimDef) *model.ChartDef {
			return p.chart("zfspool_"+sanitize(z.name)+"_"+id, func() *model.ChartDef {
				c := slow(def("ZFS Pools", z.name, ctx, title, units, typ, 6101+off, d), 10)
				c.Labels = labels
				return c
			})
		}
		util := 0.0
		if z.size > 0 {
			util = z.alloc * 100 / z.size
		}
		b.Emit(mk("space_utilization", "zfspool.pool_space_utilization", "Zpool space utilization", "percentage", "area", 0, dims(model.AlgAbsolute, 1, 1, "utilization")),
			map[string]float64{"utilization": util})
		b.Emit(mk("space_usage", "zfspool.pool_space_usage", "Zpool space usage", "bytes", "stacked", 1, dims(model.AlgAbsolute, 1, 1, "free", "used")),
			map[string]float64{"free": z.free, "used": z.alloc})
		b.Emit(mk("fragmentation", "zfspool.pool_fragmentation", "Zpool fragmentation", "percentage", "line", 2, dims(model.AlgAbsolute, 1, 1, "fragmentation")),
			map[string]float64{"fragmentation": z.frag})
		if !exists(procPath("spl/kstat/zfs", z.name, "state")) {
			b.Emit(mk("health_state", "zfspool.pool_health_state", "Zpool health state", "state", "line", 3, dims(model.AlgAbsolute, 1, 1, zfsStates...)), zfsStateVals(z.health))
		}
	}
	for _, v := range vdevs {
		b.Emit(p.chart("zfspool_"+sanitize(v.pool)+"_vdev_"+sanitize(v.name), func() *model.ChartDef {
			c := slow(def("ZFS Pools", v.pool, "zfspool.vdev_health_state", "Zpool virtual device health state", "state", "line", 6110, dims(model.AlgAbsolute, 1, 1, zfsStates...)), 10)
			c.Labels = map[string]string{"pool": v.pool, "vdev": v.name}
			return c
		}), zfsStateVals(v.health))
	}
}

type zpool struct {
	name                    string
	size, alloc, free, frag float64
	health                  string
}

type zvdev struct{ pool, name, health string }

// zpoolList runs "zpool list" from the host's ZFS tools.
func zpoolList() ([]zpool, []zvdev) {
	bin, err := exec.LookPath("zpool")
	if err != nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "list", "-p", "-H", "-o", "name,size,alloc,free,frag,health").Output()
	if err != nil {
		return nil, nil
	}
	var pools []zpool
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(l, "\t")
		if len(f) < 6 {
			continue
		}
		pools = append(pools, zpool{name: f[0], size: pf(f[1]), alloc: pf(f[2]), free: pf(f[3]), frag: pf(strings.TrimSuffix(f[4], "%")), health: f[5]})
	}
	// vdevs: "zpool list -p -H -v -L -o name,health" prints the pool, then its vdevs indented
	out, err = exec.CommandContext(ctx, bin, "list", "-p", "-H", "-v", "-L", "-o", "name,health").Output()
	if err != nil {
		return pools, nil
	}
	return pools, parseVdevs(out)
}

func parseVdevs(out []byte) []zvdev {
	var vdevs []zvdev
	pool := ""
	var stack []string // the vdev path down to the current line
	shift := 0         // 1 while inside a logs/cache/spares section printed at depth 0
	for _, l := range bytes.Split(bytes.TrimRight(out, "\n"), []byte("\n")) {
		s := string(l)
		trimmed := strings.TrimLeft(s, "\t ")
		depth := len(s) - len(trimmed)
		f := strings.Split(trimmed, "\t")
		if len(f) < 2 {
			f = strings.Fields(trimmed)
		}
		if len(f) < 2 {
			continue
		}
		name, health := f[0], f[len(f)-1]
		switch name {
		case "logs", "cache", "spares", "special", "dedup":
			if depth == 0 {
				stack, shift = []string{name}, 1
			} else {
				stack, shift = append(stack[:min(depth-1, len(stack))], name), 0
			}
			continue
		}
		if depth == 0 {
			pool, stack, shift = name, nil, 0
			continue
		}
		idx := min(depth-1+shift, len(stack))
		stack = append(stack[:idx], name)
		if health == "-" || pool == "" {
			continue
		}
		vdevs = append(vdevs, zvdev{pool: pool, name: strings.Join(stack, "/"), health: health})
	}
	return vdevs
}
