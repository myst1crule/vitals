package collectors

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"vitals/internal/model"
)

// GPU use per process, from the DRM client statistics the kernel publishes
// in /proc/<pid>/fdinfo/<fd> for every open /dev/dri node (i915 and amdgpu
// since Linux 5.19 and 5.14, xe, msm, panfrost, v3d...): each client's busy
// time per engine class (render, video, copy...), its memory, and the
// device it is on. See the kernel's Documentation/gpu/drm-usage-stats.rst.

// drmEngine is one engine class of a DRM client.
type drmEngine struct {
	ns            uint64 // busy time (drm-engine-<class>), ns
	cycles, total uint64 // xe: drm-cycles-<class> of drm-total-cycles-<class>
	capacity      uint64 // engines of the class (drm-engine-capacity-<class>)
}

// drmClient is a DRM client (an open GPU context) read from fdinfo.
type drmClient struct {
	driver, pdev, id string
	engines          map[string]drmEngine
	stats            bool    // it reports busy time per engine (i915: Linux 5.19+)
	mem              float64 // bytes: resident memory over all regions
	at               time.Time
}

func (c *drmClient) key() string { return c.driver + "|" + c.pdev + "|" + c.id }

// xe names engine classes by the hardware's ring names.
var xeEngines = map[string]string{"rcs": "render", "bcs": "copy", "vcs": "video", "vecs": "video-enhance", "ccs": "compute"}

// parseDRMFdinfo reads a fdinfo file's DRM keys. It reports false when the
// file is not a DRM client's.
func parseDRMFdinfo(data string) (drmClient, bool) {
	c := drmClient{engines: map[string]drmEngine{}}
	mem := map[string]float64{} // by key kind: resident, total, memory
	eng := func(name string) drmEngine { return c.engines[name] }
	for _, l := range strings.Split(data, "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok || !strings.HasPrefix(k, "drm-") {
			continue
		}
		v = strings.TrimSpace(v)
		switch {
		case k == "drm-driver":
			c.driver = v
		case k == "drm-pdev":
			c.pdev = v
		case k == "drm-client-id":
			c.id = v
		case strings.HasPrefix(k, "drm-engine-capacity-"):
			n := k[len("drm-engine-capacity-"):]
			e := eng(n)
			e.capacity = firstUint(v)
			c.engines[n] = e
		case strings.HasPrefix(k, "drm-engine-"):
			n := k[len("drm-engine-"):]
			e := eng(n)
			e.ns = firstUint(v)
			c.engines[n] = e
			c.stats = true
		case strings.HasPrefix(k, "drm-total-cycles-"):
			n := k[len("drm-total-cycles-"):]
			e := eng(n)
			e.total = firstUint(v)
			c.engines[n] = e
		case strings.HasPrefix(k, "drm-cycles-"):
			n := k[len("drm-cycles-"):]
			e := eng(n)
			e.cycles = firstUint(v)
			c.engines[n] = e
			c.stats = true
		case strings.HasPrefix(k, "drm-resident-"):
			mem["resident"] += memBytes(v)
		case strings.HasPrefix(k, "drm-total-"):
			mem["total"] += memBytes(v)
		case strings.HasPrefix(k, "drm-memory-"):
			mem["memory"] += memBytes(v)
		}
	}
	if c.driver == "" {
		return c, false
	}
	for _, kind := range []string{"resident", "total", "memory"} {
		if v, ok := mem[kind]; ok {
			c.mem = v
			break
		}
	}
	if c.driver == "xe" {
		named := make(map[string]drmEngine, len(c.engines))
		for n, e := range c.engines {
			if m, ok := xeEngines[n]; ok {
				n = m
			}
			named[n] = e
		}
		c.engines = named
	}
	return c, true
}

func firstUint(s string) uint64 {
	f, _, _ := strings.Cut(s, " ")
	v, _ := strconv.ParseUint(f, 10, 64)
	return v
}

// memBytes reads a "<n> [KiB|MiB|GiB]" memory value.
func memBytes(s string) float64 {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0
	}
	v := pf(f[0])
	if len(f) > 1 {
		switch f[1] {
		case "KiB":
			v *= 1 << 10
		case "MiB":
			v *= 1 << 20
		case "GiB":
			v *= 1 << 30
		}
	}
	return v
}

// busy returns how busy each engine class of c was since prev, in percent
// of the class's capacity.
func (c *drmClient) busy(prev *drmClient) map[string]float64 {
	out := map[string]float64{}
	dt := float64(c.at.Sub(prev.at).Nanoseconds())
	for n, e := range c.engines {
		p, ok := prev.engines[n]
		if !ok {
			continue
		}
		var v float64
		switch {
		case e.total > 0 && p.total > 0:
			if e.total <= p.total || e.cycles < p.cycles {
				continue
			}
			v = float64(e.cycles-p.cycles) / float64(e.total-p.total) * 100
		case dt > 0 && e.ns >= p.ns:
			v = float64(e.ns-p.ns) / dt * 100
		default:
			continue
		}
		if e.capacity > 1 {
			v /= float64(e.capacity)
		}
		out[n] = min(max(v, 0), 100)
	}
	return out
}

// scanDRMFDs lists the file descriptors of pid that are open on a DRM
// device node.
func scanDRMFDs(pid string) []string {
	dir := procPath(pid, "fd")
	f, err := os.Open(dir)
	if err != nil {
		return nil
	}
	names, _ := f.Readdirnames(-1)
	f.Close()
	var out []string
	for _, n := range names {
		if l, err := os.Readlink(filepath.Join(dir, n)); err == nil && strings.HasPrefix(l, "/dev/dri/") {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i]) < len(out[j]) || len(out[i]) == len(out[j]) && out[i] < out[j] })
	return out
}

// drmCard is a GPU in /sys/class/drm.
type drmCard struct {
	name, driver, pdev, device string
}

var reDRMCard = regexp.MustCompile(`^card[0-9]+$`)

// drmCards lists the GPUs by PCI address (the drm-pdev of their clients).
func drmCards() map[string]drmCard {
	out := map[string]drmCard{}
	ents, _ := os.ReadDir(sysPath("class/drm"))
	for _, e := range ents {
		if !reDRMCard.MatchString(e.Name()) {
			continue
		}
		dev := sysPath("class/drm", e.Name(), "device")
		pdev := filepath.Base(mustReadlink(dev))
		if pdev == "" || pdev == "." {
			continue
		}
		if c, ok := out[pdev]; ok && cardNum(c.name) < cardNum(e.Name()) {
			continue
		}
		out[pdev] = drmCard{name: e.Name(), driver: driverName(dev), pdev: pdev, device: readString(filepath.Join(dev, "device"))}
	}
	return out
}

// driverName returns the name of the kernel driver bound to a device.
func driverName(dev string) string {
	l, err := os.Readlink(filepath.Join(dev, "driver"))
	if err != nil {
		return ""
	}
	return filepath.Base(l)
}

func cardNum(name string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(name, "card"))
	return n
}

// gpuUse is what one process did on the GPUs in an interval.
type gpuUse struct {
	clients int
	stats   bool               // its clients report engine busy time
	engines map[string]float64 // engine class -> % busy, summed over its clients
	mem     float64            // bytes
}

// busiest returns the busy percentage of the process's busiest engine.
func (u *gpuUse) busiest() float64 {
	m := 0.0
	for _, v := range u.engines {
		m = max(m, v)
	}
	return min(m, 100)
}

// describe lists the engines a process uses, busiest first:
// "video 45%, render 3%".
func (u *gpuUse) describe() string {
	if !u.stats {
		return "open (no usage stats)"
	}
	type ev struct {
		n string
		v float64
	}
	var l []ev
	for n, v := range u.engines {
		if v >= 0.05 {
			l = append(l, ev{n, min(v, 100)})
		}
	}
	if len(l) == 0 {
		return "idle"
	}
	sort.Slice(l, func(i, j int) bool { return l[i].v > l[j].v || l[i].v == l[j].v && l[i].n < l[j].n })
	parts := make([]string, len(l))
	for i, e := range l {
		if e.v < 1 {
			parts[i] = fmt.Sprintf("%s %.1f%%", e.n, e.v)
		} else {
			parts[i] = fmt.Sprintf("%s %.0f%%", e.n, e.v)
		}
	}
	return strings.Join(parts, ", ")
}

// drmTracker follows the DRM clients of every process between collections.
type drmTracker struct {
	prev, next map[string]*drmClient // by client key
	cards      map[string]drmCard
	cardsAt    time.Time
	// per card name: engine class -> % busy, summed over every client this
	// interval
	cardBusy map[string]map[string]float64
	seen     map[string]drmCard // cards with clients, by name
	stats    bool               // a client with engine statistics has been seen
}

func newDRMTracker() *drmTracker {
	return &drmTracker{prev: map[string]*drmClient{}, seen: map[string]drmCard{}}
}

// drmNow is the clock of the samples (replaced in tests).
var drmNow = time.Now

// drmRescan is how often (seconds) the open files of a process are looked
// through again for DRM nodes it opened since; new processes are looked
// through every second while they are young.
const drmRescan = 25

func (t *drmTracker) begin() {
	t.next = map[string]*drmClient{}
	t.cardBusy = map[string]map[string]float64{}
	if t.cards == nil || time.Since(t.cardsAt) > time.Minute {
		t.cards, t.cardsAt = drmCards(), time.Now()
	}
}

func (t *drmTracker) end() { t.prev = t.next }

// cardOf names the GPU of a client: its card in /sys/class/drm, or its
// PCI address or driver when sysfs is not available.
func (t *drmTracker) cardOf(c *drmClient) drmCard {
	if card, ok := t.cards[c.pdev]; ok {
		return card
	}
	name := c.pdev
	if name == "" {
		name = c.driver
	}
	return drmCard{name: name, driver: c.driver, pdev: c.pdev}
}

// process reads the DRM clients of pid and returns what they did since the
// last collection. pp keeps the process's DRM file descriptors between
// collections; now is the collection time in seconds, young tells that the
// process started moments ago.
func (t *drmTracker) process(pid int, pp *procPrev, now int64, young bool) gpuUse {
	var u gpuUse
	ps := strconv.Itoa(pid)
	if now >= pp.drmNext || young && len(pp.drmFDs) == 0 {
		pp.drmFDs = scanDRMFDs(ps)
		pp.drmNext = now + drmRescan + int64(pid%10)
	}
	if len(pp.drmFDs) == 0 {
		return u
	}
	keep := pp.drmFDs[:0:0]
	for _, fd := range pp.drmFDs {
		raw, err := os.ReadFile(procPath(ps, "fdinfo", fd))
		if err != nil {
			pp.drmNext = 0 // closed: look through its files again next time
			continue
		}
		c, ok := parseDRMFdinfo(string(raw))
		if !ok {
			// before Linux 5.19 i915 publishes nothing: a client with no
			// statistics, as long as the fd is still on a DRM node
			if l, err := os.Readlink(procPath(ps, "fd", fd)); err != nil || !strings.HasPrefix(l, "/dev/dri/") {
				pp.drmNext = 0 // closed or reused: look through its files again
				continue
			}
			c = drmClient{driver: "drm", engines: map[string]drmEngine{}}
		}
		keep = append(keep, fd)
		if c.id == "" {
			c.id = "pid" + ps + "/" + fd
		}
		k := c.key()
		if t.next[k] != nil {
			continue // the same client on another fd, or shared with a parent
		}
		c.at = drmNow()
		t.next[k] = &c
		u.clients++
		u.mem += c.mem
		if !c.stats {
			continue
		}
		u.stats, t.stats = true, true
		if u.engines == nil {
			u.engines = map[string]float64{}
		}
		card := t.cardOf(&c)
		t.seen[card.name] = card
		cb := t.cardBusy[card.name]
		if cb == nil {
			cb = map[string]float64{}
			t.cardBusy[card.name] = cb
		}
		var b map[string]float64
		if p := t.prev[k]; p != nil {
			b = c.busy(p)
		}
		for n := range c.engines {
			u.engines[n] += b[n]
			cb[n] += b[n]
		}
	}
	pp.drmFDs = keep
	return u
}

// engineOrder puts the engine classes people look for first.
var engineOrder = map[string]int{"render": 1, "gfx": 1, "video": 2, "dec": 2, "video-enhance": 3, "enc": 3, "copy": 4, "dma": 4, "compute": 5}

// emitGPU publishes the GPU charts that come from the DRM clients: how busy
// each engine of each GPU was, summed over every process, and the GPU use
// of each container. pids holds the busy percentage of each process that
// reports GPU busy time.
func (a *Apps) emitGPU(b *Batch, pids map[int]float64) {
	t := a.drm
	cards := make([]string, 0, len(t.seen))
	for n := range t.seen {
		cards = append(cards, n)
	}
	sort.Strings(cards)
	for i, n := range cards {
		card := t.seen[n]
		id := "gpu." + sanitize(n) + "_engines"
		c := a.charts[id]
		if c == nil {
			c = &model.ChartDef{ID: id, Section: "GPUs", Family: n, Context: "gpu.engine_utilization", Title: "GPU engine utilization (all processes)",
				Units: "percentage", Type: "line", Priority: 3050 + i, UpdateEvery: 1, Plugin: "apps",
				Labels: map[string]string{"card": n, "driver": card.driver, "pcie_id": card.pdev}}
			a.charts[id] = c
		}
		busy := t.cardBusy[n]
		ids := make([]string, 0, len(c.Dims)+len(busy))
		have := map[string]bool{}
		for _, d := range c.Dims {
			ids, have[d.ID] = append(ids, d.ID), true
		}
		for e := range busy {
			if !have[e] {
				ids = append(ids, e)
			}
		}
		sort.Slice(ids, func(i, j int) bool {
			oi, oj := engineOrder[ids[i]], engineOrder[ids[j]]
			if oi == 0 {
				oi = 99
			}
			if oj == 0 {
				oj = 99
			}
			return oi < oj || oi == oj && ids[i] < ids[j]
		})
		setDims(c, model.AlgAbsolute, 1, 1, ids)
		vals := make(map[string]float64, len(ids))
		for _, e := range ids {
			vals[e] = min(busy[e], 100)
		}
		b.Emit(c, vals)
	}

	// by container, once a process in a container has used a GPU
	vals := map[string]float64{}
	if len(pids) > 0 {
		list := make([]int, 0, len(pids))
		for pid := range pids {
			list = append(list, pid)
		}
		ctr := ProcessContainers(list)
		for pid, v := range pids {
			n := ctr[pid]
			if n == "" {
				n = "(host)"
			}
			vals[n] += v
			a.gpuCtrs[n] = true
		}
	}
	inCtr := false
	for n := range a.gpuCtrs {
		inCtr = inCtr || n != "(host)"
	}
	if !inCtr {
		return
	}
	c := a.charts["gpu.containers"]
	if c == nil {
		c = &model.ChartDef{ID: "gpu.containers", Section: "GPUs", Family: "containers", Context: "gpu.container_utilization",
			Title: "GPU utilization by container (busiest engine of each process)", Units: "percentage", Type: "stacked", Priority: 3070, UpdateEvery: 1, Plugin: "apps"}
		a.charts[c.ID] = c
	}
	ids := make([]string, 0, len(a.gpuCtrs))
	for n := range a.gpuCtrs {
		ids = append(ids, n)
	}
	sort.Strings(ids)
	setDims(c, model.AlgAbsolute, 1, 1, ids)
	out := make(map[string]float64, len(ids))
	for _, n := range ids {
		out[n] = vals[n]
	}
	b.Emit(c, out)
}
