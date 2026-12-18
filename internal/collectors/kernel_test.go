package collectors

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"vitals/internal/engine"
	"vitals/internal/model"
	"vitals/internal/storage"
)

func testHost(t *testing.T) *engine.Host {
	t.Helper()
	dir := t.TempDir()
	st, err := storage.Open(dir+"/db", []storage.TierConfig{{PagePoints: 64, MaxBytes: 1 << 26}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := engine.New(st, nil, dir+"/meta")
	return e.SetLocal(model.HostInfo{GUID: "g1", Hostname: "h1", OS: "linux"})
}

// collect runs c for a few aligned timestamps and returns the contexts it emitted.
func collect(t *testing.T, h *engine.Host, c Collector, times ...int64) map[string][]*engine.Chart {
	t.Helper()
	for _, ts := range times {
		b := &Batch{T: ts, host: h, plugin: c.Name()}
		if err := c.Collect(b); err != nil {
			t.Fatal(err)
		}
	}
	out := map[string][]*engine.Chart{}
	for _, ch := range h.Charts() {
		out[ch.Def().Context] = append(out[ch.Def().Context], ch)
	}
	return out
}

func TestProcOnThisMachine(t *testing.T) {
	if _, err := os.Stat("/proc/stat"); err != nil {
		t.Skip("no /proc")
	}
	h := testHost(t)
	got := collect(t, h, NewProc(), 1000, 1001, 1010)
	var ctxs []string
	for k := range got {
		ctxs = append(ctxs, k)
	}
	sort.Strings(ctxs)
	t.Logf("%d contexts: %s", len(ctxs), strings.Join(ctxs, " "))
	for _, want := range []string{"ip.tcpsock", "ip.tcphandshake", "system.clock_sync_state", "system.interrupts", "system.softirqs"} {
		if got[want] == nil {
			t.Errorf("missing %s", want)
		}
	}
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestKernelFixtures(t *testing.T) {
	root := t.TempDir()
	oldP, oldS := ProcRoot, SysRoot
	ProcRoot, SysRoot = filepath.Join(root, "proc"), filepath.Join(root, "sys")
	t.Cleanup(func() { ProcRoot, SysRoot = oldP, oldS })
	write(t, root, "proc/stat", "cpu  1 2 3 4 5 6 7 8 0 0\n")
	write(t, root, "proc/mdstat", `Personalities : [raid1] [raid0]
md0 : active raid1 sdb1[1](F) sda1[0]
      1048512 blocks super 1.2 [2/1] [U_]
      [==>..................]  recovery = 12.6% (132224/1048512) finish=0.6min speed=22037K/sec

md1 : active raid0 sdc[1] sdd[0]
      2096128 blocks super 1.2 512k chunks

unused devices: <none>
`)
	write(t, root, "sys/block/md0/md/mismatch_cnt", "8\n")
	mc := "sys/devices/system/edac/mc/mc0/"
	write(t, root, mc+"ce_count", "3\n")
	write(t, root, mc+"ue_count", "0\n")
	write(t, root, mc+"ce_noinfo_count", "1\n")
	write(t, root, mc+"ue_noinfo_count", "0\n")
	write(t, root, mc+"mc_name", "Skylake Socket#0 IMC#0\n")
	write(t, root, mc+"dimm0/dimm_ce_count", "2\n")
	write(t, root, mc+"dimm0/dimm_ue_count", "0\n")
	write(t, root, mc+"dimm0/dimm_label", "CPU_SrcID#0_MC#0_Chan#0_DIMM#0\n")
	write(t, root, "proc/sysvipc/sem", "       key      semid perms      nsems   uid   gid  cuid  cgid      otime      ctime\n         0          0   600          4     0     0     0     0          0 1700000000\n         0          1   600          8     0     0     0     0          0 1700000000\n")
	write(t, root, "proc/sys/kernel/sem", "32000\t1024000000\t500\t32000\n")
	fs := "sys/fs/btrfs/11111111-2222-3333-4444-555555555555/"
	write(t, root, fs+"label", "data\n")
	write(t, root, fs+"devices/sda/size", "2097152\n") // 1 GiB
	for k, v := range map[string]string{"data/disk_total": "536870912", "data/disk_used": "268435456", "data/total_bytes": "536870912", "data/bytes_used": "268435456",
		"metadata/disk_total": "134217728", "metadata/disk_used": "16777216", "metadata/total_bytes": "67108864", "metadata/bytes_used": "8388608",
		"system/disk_total": "8388608", "system/disk_used": "16384", "system/total_bytes": "4194304", "system/bytes_used": "16384", "global_rsv_size": "3670016"} {
		write(t, root, fs+"allocation/"+k, v+"\n")
	}
	write(t, root, fs+"devinfo/1/error_stats", "write_errs 0\nread_errs 2\nflush_errs 0\ncorruption_errs 0\ngeneration_errs 0\n")
	write(t, root, "proc/spl/kstat/zfs/arcstats", "13 1 0x01 123 33456 1 2\nname type data\nhits 4 100\nmisses 4 10\nsize 4 1073741824\nc 4 2147483648\nc_min 4 1\nc_max 4 4\nmemory_throttle_count 4 0\n")
	write(t, root, "proc/spl/kstat/zfs/tank/state", "DEGRADED\n")
	write(t, root, "sys/kernel/mm/ksm/run", "1\n")
	write(t, root, "sys/kernel/mm/ksm/pages_shared", "100\n")
	write(t, root, "sys/kernel/mm/ksm/pages_sharing", "300\n")
	write(t, root, "sys/kernel/mm/ksm/pages_unshared", "50\n")
	write(t, root, "sys/kernel/mm/ksm/pages_volatile", "0\n")
	write(t, root, "sys/block/zram0/mm_stat", "4194304 1048576 1310720 0 1310720 0 0 0\n")
	write(t, root, "proc/net/rpc/nfsd", "rc 1 2 3\nfh 0 0 0 0 0\nio 1024 2048\nth 8 0 0 0 0 0 0 0 0 0 0 0\nnet 10 0 10 2\nrpc 10 0 0 0 0\nproc3 22 0 5 0 3 0 0 7 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0\n")
	write(t, root, "sys/block/bcache0/bcache/dirty_data", "1.5M\n")
	write(t, root, "sys/block/bcache0/bcache/cache/cache0/priority_stats", "Unused:\t\t50%\nClean:\t\t20%\nDirty:\t\t20%\nMetadata:\t5%\n")

	h := testHost(t)
	got := collect(t, h, NewProc(), 1000, 1010)
	need := func(ctx string, n int) []*engine.Chart {
		t.Helper()
		if len(got[ctx]) != n {
			t.Fatalf("%s: %d charts, want %d", ctx, len(got[ctx]), n)
		}
		return got[ctx]
	}
	last := func(c *engine.Chart, dim string) float64 {
		t.Helper()
		if v, ok := c.LastValues()[dim]; ok {
			return v
		}
		t.Fatalf("%s has no dimension %s", c.Def().ID, dim)
		return 0
	}
	md := need("md.disks", 1)[0]
	if v := last(md, "down"); v != 1 {
		t.Errorf("md0 down = %v, want 1", v)
	}
	if md.Def().Labels["raid_level"] != "raid1" {
		t.Errorf("labels %v", md.Def().Labels)
	}
	if v := last(need("md.status", 1)[0], "recovery"); v != 12.6 {
		t.Errorf("recovery = %v", v)
	}
	if v := last(need("md.mismatch_cnt", 1)[0], "count"); v != 8 {
		t.Errorf("mismatch = %v", v)
	}
	need("md.nonredundant", 1)
	if v := last(need("mem.edac_mc_errors", 1)[0], "correctable"); v != 3 {
		t.Errorf("edac ce = %v", v)
	}
	need("mem.edac_mc_dimm_errors", 1)
	sem := need("system.ipc_semaphores", 1)[0]
	if v := last(sem, "semaphores"); v != 12 {
		t.Errorf("semaphores = %v", v)
	}
	if v, ok := sem.Var("ipc_semaphores_max"); !ok || v != 1024000000 {
		t.Errorf("ipc_semaphores_max = %v %v", v, ok)
	}
	disk := need("btrfs.disk", 1)[0]
	if v := last(disk, "unallocated"); v != 376 { // 1024 - 512 - 128 - 8 MiB
		t.Errorf("btrfs unallocated = %v MiB", v)
	}
	if v := last(need("btrfs.device_errors", 1)[0], "read_errs"); v != 2 {
		t.Errorf("btrfs read errors = %v", v)
	}
	zs := need("zfspool.pool_health_state", 1)[0]
	if last(zs, "degraded") != 1 || last(zs, "online") != 0 {
		t.Errorf("zfs state wrong")
	}
	need("zfs.memory_ops", 1)
	need("mem.ksm", 1)
	if v := last(need("mem.zram_ratio", 1)[0], "ratio"); v != 4 {
		t.Errorf("zram ratio = %v", v)
	}
	need("nfsd.proc3", 1)
	need("nfsd.readcache", 1)
	alloc := need("disk.bcache_cache_alloc", 1)[0]
	if v := last(alloc, "undefined"); v != 5 {
		t.Errorf("bcache undefined = %v", v)
	}
}

func TestParseVdevs(t *testing.T) {
	out := "tank\tDEGRADED\n\tmirror-0\tDEGRADED\n\t\tsda\tONLINE\n\t\tsdb\tFAULTED\nlogs\t-\n\tsdc\tONLINE\n"
	v := parseVdevs([]byte(out))
	var got []string
	for _, x := range v {
		got = append(got, x.pool+":"+x.name+"="+x.health)
	}
	want := "tank:mirror-0=DEGRADED tank:mirror-0/sda=ONLINE tank:mirror-0/sdb=FAULTED tank:logs/sdc=ONLINE"
	if strings.Join(got, " ") != want {
		t.Errorf("got  %s\nwant %s", strings.Join(got, " "), want)
	}
}

func TestParseTC(t *testing.T) {
	out := `class htb 1:1 root rate 1Gbit ceil 1Gbit burst 1375b cburst 1375b 
 Sent 5000 bytes 50 pkt (dropped 0, overlimits 0 requeues 0) 
 backlog 0b 0p requeues 0
 lended: 0 borrowed: 0 giants: 0
 tokens: 187 ctokens: 187

class htb 1:10 parent 1:1 prio 0 rate 100Mbit ceil 1Gbit burst 1600b cburst 1375b 
 Sent 4000 bytes 40 pkt (dropped 3, overlimits 0 requeues 0) 
 backlog 0b 0p requeues 0
 lended: 40 borrowed: 0 giants: 0
 tokens: 2000 ctokens: 171

class fq_codel 8001:2 parent 8001: 
 (dropped 0, overlimits 0 requeues 0) 
`
	c := parseTC([]byte(out))
	if len(c) != 2 {
		t.Fatalf("got %d classes: %+v", len(c), c)
	}
	if c[0].leaf || !c[1].leaf || c[1].dropped != 3 || c[1].bytes != 4000 || c[1].ctokens != 171 {
		t.Errorf("parsed %+v", c)
	}
}
