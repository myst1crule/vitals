package collectors

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

const testContainerID = "4f9e2b1c0d3a5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f"

// a cgroup v1 host as most distributions mount it: cpu and cpuacct share
// one hierarchy, reached through symlinks
func v1Tree(t *testing.T) string {
	root := t.TempDir()
	ctr := "docker/" + testContainerID + "/"
	svc := "system.slice/ssh.service/"
	files := map[string]string{}
	for _, cg := range []string{"", "docker/", ctr, "system.slice/", svc} {
		for _, ctl := range []string{"cpu,cpuacct", "memory", "blkio", "pids"} {
			files[ctl+"/"+cg+"cgroup.procs"] = ""
		}
	}
	for k, v := range map[string]string{
		"cpu,cpuacct/" + ctr + "cpuacct.usage_user":     "3000000000",
		"cpu,cpuacct/" + ctr + "cpuacct.usage_sys":      "1000000000",
		"cpu,cpuacct/" + ctr + "cpu.stat":               "nr_periods 100\nnr_throttled 25\nthrottled_time 5000000\n",
		"cpu,cpuacct/" + ctr + "cpu.cfs_quota_us":       "50000",
		"cpu,cpuacct/" + ctr + "cpu.cfs_period_us":      "100000",
		"memory/" + ctr + "memory.usage_in_bytes":       "209715200",
		"memory/" + ctr + "memory.limit_in_bytes":       "536870912",
		"memory/" + ctr + "memory.memsw.usage_in_bytes": "220200960",
		"memory/" + ctr + "memory.stat": "cache 1\nrss 1\ntotal_cache 104857600\ntotal_rss 73400320\ntotal_rss_huge 20971520\n" +
			"total_mapped_file 1048576\ntotal_swap 10485760\ntotal_dirty 4096\ntotal_writeback 0\ntotal_pgfault 900\n" +
			"total_pgmajfault 10\ntotal_inactive_file 52428800\n",
		"blkio/" + ctr + "blkio.throttle.io_service_bytes_recursive": "8:0 Read 4096\n8:0 Write 8192\n8:0 Sync 0\n8:0 Async 0\n8:0 Discard 0\n8:0 Total 12288\n" +
			"8:16 Read 1024\n8:16 Write 0\n8:16 Total 1024\nTotal 13312\n",
		"blkio/" + ctr + "blkio.throttle.io_serviced_recursive": "8:0 Read 3\n8:0 Write 5\nTotal 8\n",
		"pids/" + ctr + "pids.current":                          "7",
		// no cpuacct.usage_user here: the older cpuacct.stat ticks are used
		"cpu,cpuacct/" + svc + "cpuacct.stat":     "user 250\nsystem 50\n",
		"memory/" + svc + "memory.usage_in_bytes": "10485760",
		"memory/" + svc + "memory.limit_in_bytes": "9223372036854771712",
		"memory/" + svc + "memory.stat":           "total_inactive_file 0\n",
		"blkio/" + svc + "blkio.io_service_bytes": "Total 0\n",
	} {
		files[k] = v
	}
	writeFiles(t, root, files)
	for _, l := range []string{"cpu", "cpuacct"} {
		if err := os.Symlink("cpu,cpuacct", filepath.Join(root, l)); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestCgroupV1(t *testing.T) {
	c := NewCgroups()
	c.root = v1Tree(t)
	if err := c.Init(); err != nil {
		t.Fatal(err)
	}
	if c.v1 == nil || c.v1.memory == "" || c.v1.blkio == "" || c.v1.pids == "" || filepath.Base(c.v1.cpu) != "cpu,cpuacct" {
		t.Fatalf("controllers: %+v", c.v1)
	}
	var ctr, svc *cgroupInfo
	groups := c.discover()
	for i, g := range groups {
		switch {
		case g.kind == cgContainer && g.ctype == "docker" && g.name == testContainerID:
			ctr = &groups[i]
		case g.kind == cgService && g.name == "ssh":
			svc = &groups[i]
		}
	}
	if ctr == nil || svc == nil {
		t.Fatalf("discovered %+v", groups)
	}

	s := c.read(ctr.rel)
	const mib = 1 << 20
	for name, got := range map[string][2]float64{
		"cpu user":      {s.cpuUser, 3e6},
		"cpu system":    {s.cpuSys, 1e6},
		"cpu limit":     {s.cpuLimit, 0.5},
		"throttled":     {s.throttled, 25},
		"periods":       {s.periods, 100},
		"throttled us":  {s.throttledUs, 5000},
		"ram":           {s.mem, 150 * mib}, // 200 MiB less 50 MiB of inactive file cache
		"limit":         {s.memMax, 512 * mib},
		"swap":          {s.swap, 10 * mib},
		"rss":           {s.rss, 50 * mib}, // without the huge pages
		"rss_huge":      {s.rssHuge, 20 * mib},
		"cache":         {s.cache, 100 * mib},
		"read bytes":    {s.rbytes, 5120},
		"write bytes":   {s.wbytes, 8192},
		"read ops":      {s.rios, 3},
		"write ops":     {s.wios, 5},
		"pids":          {s.pids, 7},
		"page faults":   {s.pgfault, 900},
		"major faults":  {s.pgmajfault, 10},
		"dirty":         {s.dirty, 4096},
		"swap (detail)": {s.swapStat, 10 * mib},
	} {
		if !near(got[0], got[1]) {
			t.Errorf("%s: got %v, want %v", name, got[0], got[1])
		}
	}
	if !s.ok || !s.v1 || !s.hasSwap {
		t.Errorf("flags: %+v", s)
	}

	s = c.read(svc.rel)
	if !s.ok || !near(s.cpuUser, 2.5e6) || !near(s.cpuSys, 0.5e6) || s.memMax != 0 || s.rbytes != 0 {
		t.Errorf("service: %+v", s)
	}

	// the charts, with Netdata's v1 memory breakdown
	h := testHost(t)
	got := collect(t, h, c, 1, 2)
	for _, ctx := range []string{"cgroup.cpu", "cgroup.cpu_limit", "cgroup.mem", "cgroup.mem_usage", "cgroup.mem_usage_limit", "cgroup.io", "cgroup.pids_current", "services.cpu"} {
		if len(got[ctx]) == 0 {
			t.Errorf("no %s chart", ctx)
		}
	}
	if cs := got["cgroup.mem"]; len(cs) > 0 {
		var ids []string
		for _, d := range cs[0].Def().Dims {
			ids = append(ids, d.ID)
		}
		if strings.Join(ids, ",") != "cache,rss,swap,rss_huge,mapped_file" {
			t.Errorf("memory breakdown: %v", ids)
		}
	}
	if len(got["cgroup.cpu_pressure"]) > 0 {
		t.Error("cgroup v1 has no pressure information")
	}
}

func TestCgroupV2UsedMemory(t *testing.T) {
	root := t.TempDir()
	ctr := "system.slice/docker-" + testContainerID + ".scope/"
	writeFiles(t, root, map[string]string{
		"cgroup.controllers":              "cpu memory io pids",
		ctr + "cpu.stat":                  "usage_usec 10\nuser_usec 6\nsystem_usec 4\n",
		ctr + "memory.current":            "104857600",
		ctr + "memory.stat":               "anon 41943040\nfile 62914560\ninactive_file 31457280\n",
		ctr + "memory.max":                "max",
		"system.slice/x.service/cpu.stat": "user_usec 1\nsystem_usec 1\n",
	})
	c := NewCgroups()
	c.root = root
	if err := c.Init(); err != nil || c.v1 != nil {
		t.Fatalf("init: %v %+v", err, c.v1)
	}
	var rel string
	for _, g := range c.discover() {
		if g.ctype == "docker" {
			rel = g.rel
		}
	}
	if rel == "" {
		t.Fatal("container not found")
	}
	if s := c.read(rel); !s.ok || s.v1 || !near(s.mem, 70*(1<<20)) || s.memMax != 0 {
		t.Fatalf("used memory should leave out inactive file cache: %+v", s)
	}
}

func TestCgroupNone(t *testing.T) {
	c := NewCgroups()
	c.root = filepath.Join(t.TempDir(), "missing")
	if err := c.Init(); err == nil || !strings.Contains(err.Error(), "mount the host's /sys") {
		t.Fatalf("init on a missing tree: %v", err)
	}
}

func TestProcessContainers(t *testing.T) {
	old := ProcRoot
	ProcRoot = t.TempDir()
	t.Cleanup(func() { ProcRoot = old })
	id := testContainerID
	writeFiles(t, ProcRoot, map[string]string{
		"10/cgroup": "12:pids:/docker/" + id + "\n4:memory:/docker/" + id + "\n1:name=systemd:/docker/" + id + "\n", // cgroup v1, cgroupfs
		"11/cgroup": "0::/system.slice/docker-" + id + ".scope\n",                                                   // cgroup v2, systemd
		"12/cgroup": "0::/../../system.slice/docker-" + id + ".scope\n",                                             // seen from a container's own cgroup namespace
		"13/cgroup": "0::/lxc.payload.web/init.scope\n",
		"14/cgroup": "0::/system.slice/sshd.service\n",
		"15/cgroup": "0::/init.scope\n",
	})
	got := ProcessContainers([]int{10, 11, 12, 13, 14, 15, 99})
	// the Docker API is not reachable here, so containers are named by ID
	want := map[int]string{10: id[:12], 11: id[:12], 12: id[:12], 13: "web"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for pid, n := range want {
		if got[pid] != n {
			t.Fatalf("pid %d: %q, want %q (all: %v)", pid, got[pid], n, got)
		}
	}
}
