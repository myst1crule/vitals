package collectors

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"vitals/internal/engine"
)

const fdinfoI915 = `pos:	0
flags:	02100002
mnt_id:	26
ino:	685
drm-driver:	i915
drm-client-id:	14
drm-pdev:	0000:00:02.0
drm-total-system0:	12 MiB
drm-shared-system0:	0
drm-resident-system0:	10 MiB
drm-engine-render:	%d ns
drm-engine-copy:	0 ns
drm-engine-video:	%d ns
drm-engine-capacity-video:	2
drm-engine-video-enhance:	0 ns
`

func TestParseDRMFdinfo(t *testing.T) {
	c, ok := parseDRMFdinfo(fmt.Sprintf(fdinfoI915, 2000000, 500000000))
	if !ok || c.driver != "i915" || c.id != "14" || c.pdev != "0000:00:02.0" || !c.stats {
		t.Fatalf("i915: %+v %v", c, ok)
	}
	if c.mem != 10<<20 {
		t.Errorf("i915 memory = %v, want the resident 10 MiB", c.mem)
	}
	if len(c.engines) != 4 || c.engines["video"].capacity != 2 || c.engines["video"].ns != 500000000 || c.engines["render"].ns != 2000000 {
		t.Errorf("i915 engines %+v", c.engines)
	}

	xe, ok := parseDRMFdinfo("drm-driver:\txe\ndrm-client-id:\t3\ndrm-pdev:\t0000:03:00.0\ndrm-total-vram0:\t4 MiB\n" +
		"drm-cycles-rcs:\t1000\ndrm-total-cycles-rcs:\t100000\ndrm-cycles-vcs:\t0\ndrm-total-cycles-vcs:\t100000\ndrm-engine-capacity-vcs:\t2\n")
	if !ok || !xe.stats || xe.mem != 4<<20 {
		t.Fatalf("xe: %+v", xe)
	}
	if e := xe.engines["render"]; e.cycles != 1000 || e.total != 100000 {
		t.Errorf("xe render %+v (engines %+v)", e, xe.engines)
	}
	if xe.engines["video"].capacity != 2 {
		t.Errorf("xe video %+v", xe.engines["video"])
	}

	amd, ok := parseDRMFdinfo("drm-driver:\tamdgpu\ndrm-pdev:\t0000:03:00.0\ndrm-client-id:\t52\ndrm-memory-vram:\t1024 KiB\ndrm-memory-gtt:\t2048 KiB\n" +
		"drm-engine-gfx:\t1000000 ns\ndrm-engine-dec:\t0 ns\n")
	if !ok || amd.mem != 3<<20 || len(amd.engines) != 2 {
		t.Errorf("amdgpu: %+v", amd)
	}

	if _, ok := parseDRMFdinfo("pos:\t0\nflags:\t02\nmnt_id:\t26\n"); ok {
		t.Error("a file without drm- keys is not a DRM client")
	}
	old, ok := parseDRMFdinfo("drm-driver:\ti915\ndrm-pdev:\t0000:00:02.0\ndrm-client-id:\t1\n")
	if !ok || old.stats {
		t.Errorf("client without engine stats: %+v %v", old, ok)
	}

	// busy: render 250 ms of 1 s, video 1 s over its 2 engines, xe cycles
	t0 := time.Unix(1000, 0)
	a, _ := parseDRMFdinfo(fmt.Sprintf(fdinfoI915, 0, 0))
	b, _ := parseDRMFdinfo(fmt.Sprintf(fdinfoI915, 250000000, 1000000000))
	a.at, b.at = t0, t0.Add(time.Second)
	got := b.busy(&a)
	if got["render"] != 25 || got["video"] != 50 || got["copy"] != 0 {
		t.Errorf("i915 busy %v", got)
	}
	x2 := xe
	x2.engines = map[string]drmEngine{"render": {cycles: 6000, total: 110000}}
	if got := x2.busy(&xe); got["render"] != 50 {
		t.Errorf("xe busy %v", got)
	}
}

// symlink makes a symlink, creating its directory.
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestGPU(t *testing.T) {
	root := t.TempDir()
	oldP, oldS, oldNow := ProcRoot, SysRoot, drmNow
	ProcRoot, SysRoot = filepath.Join(root, "proc"), filepath.Join(root, "sys")
	now := time.Unix(1000, 0)
	drmNow = func() time.Time { return now }
	t.Cleanup(func() { ProcRoot, SysRoot, drmNow = oldP, oldS, oldNow })

	// an Intel iGPU, on a kernel with per-GT files
	dev := filepath.Join(root, "sys/devices/pci0000:00/0000:00:02.0")
	write(t, dev, "device", "0x4e71\n")
	symlink(t, "../../../bus/pci/drivers/i915", filepath.Join(dev, "driver"))
	symlink(t, dev, filepath.Join(root, "sys/class/drm/card0/device"))
	symlink(t, dev, filepath.Join(root, "sys/class/drm/renderD128/device"))
	symlink(t, "../card0", filepath.Join(root, "sys/class/drm/card0-HDMI-A-1/device"))
	write(t, root, "sys/class/drm/card0/gt/gt0/rps_act_freq_mhz", "450\n")
	write(t, root, "sys/class/drm/card0/gt/gt0/rps_cur_freq_mhz", "500\n")
	write(t, root, "sys/class/drm/card0/gt/gt0/rc6_residency_ms", "1000\n")

	write(t, root, "proc/stat", "cpu  1 2 3 4 5 6 7 8 0 0\nbtime 1700000000\n")
	write(t, root, "proc/uptime", "1000.00 3000.00\n")
	proc := func(pid int, name string) {
		write(t, root, fmt.Sprintf("proc/%d/stat", pid), fmt.Sprintf("%d (%s) S 1 %d %d 0 -1 0 0 0 0 0 100 0 0 0 20 0 1 0 100 1000 100\n", pid, name, pid, pid))
		write(t, root, fmt.Sprintf("proc/%d/status", pid), "Uid:\t0\t0\t0\t0\n")
	}
	fdinfo := func(pid, fd int, content string) {
		write(t, root, fmt.Sprintf("proc/%d/fdinfo/%d", pid, fd), content)
	}
	proc(1, "init")
	// ffmpeg decoding on the GPU, the same client on two fds
	proc(100, "ffmpeg")
	symlink(t, "/dev/null", filepath.Join(root, "proc/100/fd/0"))
	symlink(t, "/dev/dri/renderD128", filepath.Join(root, "proc/100/fd/3"))
	symlink(t, "/dev/dri/renderD128", filepath.Join(root, "proc/100/fd/4"))
	fdinfo(100, 3, fmt.Sprintf(fdinfoI915, 0, 0))
	fdinfo(100, 4, fmt.Sprintf(fdinfoI915, 0, 0))
	// its child, which inherited the client: counted once, on the parent
	proc(101, "ffmpeg")
	symlink(t, "/dev/dri/renderD128", filepath.Join(root, "proc/101/fd/3"))
	fdinfo(101, 3, fmt.Sprintf(fdinfoI915, 0, 0))
	// a compositor with its own client, idle
	proc(200, "Xorg")
	symlink(t, "/dev/dri/card0", filepath.Join(root, "proc/200/fd/7"))
	fdinfo(200, 7, "drm-driver:\ti915\ndrm-client-id:\t2\ndrm-pdev:\t0000:00:02.0\ndrm-engine-render:\t5 ns\n")
	// a process with the GPU open on a kernel without fdinfo statistics
	proc(300, "old")
	symlink(t, "/dev/dri/renderD128", filepath.Join(root, "proc/300/fd/5"))
	fdinfo(300, 5, "pos:\t0\nflags:\t02\n")
	// no GPU
	proc(400, "python3")
	symlink(t, "/dev/null", filepath.Join(root, "proc/400/fd/0"))

	h := testHost(t)
	apps, kp := NewApps(nil), NewProc()
	if err := apps.Init(); err != nil {
		t.Fatal(err)
	}
	run := func(ts int64) {
		b := &Batch{T: ts, host: h, plugin: "apps"}
		if err := apps.Collect(b); err != nil {
			t.Fatal(err)
		}
		kp.intelgpu(&Batch{T: ts, host: h, plugin: "proc"})
	}
	run(1000)
	// one second later: 250 ms of render and 1 s of video (of 2 engines),
	// and the GT slept 700 ms
	now = now.Add(time.Second)
	fdinfo(100, 3, fmt.Sprintf(fdinfoI915, 250000000, 1000000000))
	fdinfo(100, 4, fmt.Sprintf(fdinfoI915, 250000000, 1000000000))
	fdinfo(101, 3, fmt.Sprintf(fdinfoI915, 250000000, 1000000000))
	write(t, root, "sys/class/drm/card0/gt/gt0/rc6_residency_ms", "1700\n")
	run(1001)

	snap := map[int]ProcInfo{}
	for _, p := range ProcessSnapshot() {
		snap[p.PID] = p
	}
	ff := snap[100]
	if ff.GPUClients != 1 || !ff.GPUStats || ff.GPU != 50 || ff.GPUEngines != "video 50%, render 25%" || ff.GPUMem != 10 {
		t.Errorf("ffmpeg: %+v", ff)
	}
	if c := snap[101]; c.GPUClients != 0 {
		t.Errorf("the shared client is counted twice: %+v", c)
	}
	if x := snap[200]; x.GPUClients != 1 || !x.GPUStats || x.GPU != 0 || x.GPUEngines != "idle" {
		t.Errorf("Xorg: %+v", x)
	}
	if o := snap[300]; o.GPUClients != 1 || o.GPUStats || o.GPUEngines != "open (no usage stats)" {
		t.Errorf("old kernel: %+v", o)
	}
	if p := snap[400]; p.GPUClients != 0 || p.GPUEngines != "" {
		t.Errorf("python3: %+v", p)
	}

	charts := map[string]*engine.Chart{}
	for _, c := range h.Charts() {
		charts[c.Def().ID] = c
	}
	last := func(id, dim string) float64 {
		t.Helper()
		c := charts[id]
		if c == nil {
			t.Fatalf("no chart %s", id)
		}
		v, ok := c.LastValues()[dim]
		if !ok {
			t.Fatalf("%s has no dimension %s", id, dim)
		}
		return v
	}
	eng := charts["gpu.card0_engines"]
	if eng == nil || eng.Def().Labels["driver"] != "i915" || eng.Def().Labels["pcie_id"] != "0000:00:02.0" {
		t.Fatalf("engine chart labels %v", eng.Def().Labels)
	}
	var order []string
	for _, d := range eng.Dims() {
		order = append(order, d.Def.ID)
	}
	if fmt.Sprint(order) != "[render video video-enhance copy]" {
		t.Errorf("engine order %v", order)
	}
	if v := last("gpu.card0_engines", "video"); v != 50 {
		t.Errorf("card video = %v", v)
	}
	if v := last("gpu.card0_engines", "render"); v != 25 {
		t.Errorf("card render = %v", v)
	}
	if v := last("apps.gpu", "other"); v != 50 { // ffmpeg is in no group
		t.Errorf("apps.gpu other = %v", v)
	}
	if charts["gpu.containers"] != nil {
		t.Error("no process is in a container")
	}
	if v := last("intelgpu.busy_card0", "gt0"); math.Abs(v-30) > 1e-9 {
		t.Errorf("GT busy = %v, want 30", v)
	}
	if v := last("intelgpu.frequency_card0", "actual"); v != 450 {
		t.Errorf("actual frequency = %v", v)
	}
	if v := last("intelgpu.frequency_card0", "requested"); v != 500 {
		t.Errorf("requested frequency = %v", v)
	}
	if n := len(charts); n == 0 {
		t.Fatal("no charts")
	}
	for id := range charts {
		if filepath.Base(id) != id {
			t.Errorf("odd chart id %s", id)
		}
	}
}
