package health

import (
	"os"
	"path/filepath"
	"testing"

	"vitals/internal/collectors"
	"vitals/internal/engine"
	"vitals/internal/model"
	"vitals/internal/storage"
)

// TestNetdataAlertsOnNewCollectors runs Netdata's stock alerts against the
// kernel collectors fed from fixture files, and checks they bind and fire.
func TestNetdataAlertsOnNewCollectors(t *testing.T) {
	ndDir := os.Getenv("VITALS_NETDATA_HEALTH_DIR")
	if ndDir == "" {
		t.Skip("VITALS_NETDATA_HEALTH_DIR not set")
	}
	root := t.TempDir()
	w := func(rel, s string) {
		p := filepath.Join(root, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(s), 0o644)
	}
	w("proc/stat", "cpu  1 2 3 4 5 6 7 8 0 0\n")
	w("proc/mdstat", "md0 : active raid1 sdb1[1](F) sda1[0]\n      1048512 blocks super 1.2 [2/1] [U_]\n\nunused devices: <none>\n")
	w("sys/devices/system/edac/mc/mc0/ce_count", "4\n")
	w("sys/devices/system/edac/mc/mc0/ue_count", "0\n")
	w("proc/spl/kstat/zfs/arcstats", "x\nname type data\nsize 4 1\nhits 4 1\nmisses 4 1\n")
	w("proc/spl/kstat/zfs/tank/state", "DEGRADED\n")
	w("proc/sysvipc/sem", "key semid perms nsems\n0 0 600 900\n")
	w("proc/sys/kernel/sem", "32000 1000 500 128\n")
	fs := "sys/fs/btrfs/11111111-2222-3333-4444-555555555555/"
	w(fs+"devices/sda/size", "2097152\n")
	for k, v := range map[string]string{"data/disk_total": "1060000000", "data/disk_used": "1055000000", "data/total_bytes": "1060000000", "data/bytes_used": "1055000000",
		"metadata/disk_total": "4194304", "metadata/disk_used": "1048576", "metadata/total_bytes": "4194304", "metadata/bytes_used": "1048576",
		"system/disk_total": "1048576", "system/disk_used": "16384", "system/total_bytes": "1048576", "system/bytes_used": "16384"} {
		w(fs+"allocation/"+k, v+"\n")
	}
	oldP, oldS := collectors.ProcRoot, collectors.SysRoot
	collectors.ProcRoot, collectors.SysRoot = filepath.Join(root, "proc"), filepath.Join(root, "sys")
	defer func() { collectors.ProcRoot, collectors.SysRoot = oldP, oldS }()

	dir := t.TempDir()
	st, err := storage.Open(dir+"/db", []storage.TierConfig{{PagePoints: 64, MaxBytes: 1 << 26}, {Every: 60, PagePoints: 16, MaxBytes: 1 << 26}})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e := engine.New(st, nil, dir+"/meta")
	host := e.SetLocal(model.HostInfo{GUID: "g1", Hostname: "srv", OS: "Ubuntu"})
	defs, _ := NetdataHealth{StockDir: ndDir}.Load()
	h := New(e, dir+"/health", &recorder{}, nil)
	h.SetDefs(defs)
	p := collectors.NewProc()
	for ts := int64(1000); ts <= 1060; ts += 10 {
		if err := collectors.CollectOnce(p, host, ts); err != nil {
			t.Fatal(err)
		}
		h.bind(ts)
		h.mu.RLock()
		var ins []*Instance
		for _, in := range h.inst {
			ins = append(ins, in)
		}
		h.mu.RUnlock()
		for _, in := range ins {
			h.evaluate(in, ts)
		}
	}
	status := map[string]string{}
	h.mu.RLock()
	for _, in := range h.inst {
		status[in.Name()] = StatusName(in.Status)
	}
	h.mu.RUnlock()
	for name, want := range map[string]string{
		"mdstat_disks":                "WARNING",
		"ecc_memory_mc_correctable":   "WARNING",
		"ecc_memory_mc_uncorrectable": "CLEAR",
		"zfs_pool_health_state_warn":  "WARNING",
		"zfs_pool_health_state_crit":  "CLEAR",
		"semaphores_used":             "WARNING", // 900 of 1000
		"semaphore_arrays_used":       "CLEAR",
		"btrfs_allocated":             "WARNING", // 99.2% allocated
		"btrfs_data":                  "CRITICAL",
		"btrfs_metadata":              "CLEAR",
	} {
		if got := status[name]; got != want {
			t.Errorf("%s = %q, want %s", name, got, want)
		}
	}
}
