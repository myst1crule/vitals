package health

import (
	"sync"
	"testing"

	"vitals/internal/engine"
	"vitals/internal/model"
	"vitals/internal/storage"
)

type recorder struct {
	mu  sync.Mutex
	evs []Event
}

func (r *recorder) Notify(ev Event) {
	r.mu.Lock()
	r.evs = append(r.evs, ev)
	r.mu.Unlock()
}

func (r *recorder) statuses() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.evs {
		out = append(out, e.Status)
	}
	return out
}

func testEngine(t *testing.T, defs ...*Def) (*Engine, *engine.Chart, *recorder) {
	t.Helper()
	dir := t.TempDir()
	st, err := storage.Open(dir+"/db", []storage.TierConfig{{PagePoints: 64, MaxBytes: 1 << 26}, {Every: 60, PagePoints: 16, MaxBytes: 1 << 26}})
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(st, nil, dir+"/meta")
	host := e.SetLocal(model.HostInfo{GUID: "g1", Hostname: "web1", OS: "Debian GNU/Linux"})
	ch := host.DefineChart(&model.ChartDef{ID: "test.x", Context: "test.x", Units: "u", Type: "line", UpdateEvery: 1,
		Dims: []model.DimDef{{ID: "v", Name: "v", Algorithm: model.AlgAbsolute, Multiplier: 1, Divisor: 1}}})
	rec := &recorder{}
	h := New(e, dir+"/health", rec, nil)
	h.SetDefs(defs)
	return h, ch, rec
}

func step(h *Engine, ch *engine.Chart, t int64, v float64) {
	ch.Collect(t, map[string]float64{"v": v})
	h.bind(t)
	h.mu.RLock()
	var ins []*Instance
	for _, in := range h.inst {
		ins = append(ins, in)
	}
	h.mu.RUnlock()
	for _, in := range ins {
		h.evaluate(in, t)
	}
	h.flushNotifications(t)
}

func flush(h *Engine, t int64) { h.flushNotifications(t) }

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestNotificationHysteresis(t *testing.T) {
	h, ch, rec := testEngine(t, &Def{Name: "a", On: "test.x", Calc: "$v", Warn: "$this > 10", Every: "1s", Delay: "up 10s down 20s multiplier 2 max 60s"})
	step(h, ch, 1000, 5) // UNINITIALIZED -> CLEAR, nothing to notify
	step(h, ch, 1100, 50)
	flush(h, 1105)
	if len(rec.statuses()) != 0 {
		t.Fatalf("notified before the up delay: %v", rec.statuses())
	}
	flush(h, 1110)
	if !eq(rec.statuses(), []string{"WARNING"}) {
		t.Fatalf("after up delay: %v", rec.statuses())
	}
	step(h, ch, 1200, 5)  // CLEAR, due at 1220
	step(h, ch, 1210, 50) // flaps back within the delay: CLEAR is superseded, delays double
	flush(h, 1225)
	flush(h, 1230)
	if !eq(rec.statuses(), []string{"WARNING"}) {
		t.Fatalf("flapping should not notify: %v", rec.statuses())
	}
	h.mu.RLock()
	var in *Instance
	for _, x := range h.inst {
		in = x
	}
	h.mu.RUnlock()
	if in.curUp != 20 || in.curDown != 40 || in.Status != StatusWarning {
		t.Fatalf("multiplied delays: up %d down %d status %d", in.curUp, in.curDown, in.Status)
	}
	step(h, ch, 1300, 5) // after the delay window: delays reset, CLEAR due at 1320
	flush(h, 1319)
	flush(h, 1320)
	if !eq(rec.statuses(), []string{"WARNING", "CLEAR"}) {
		t.Fatalf("recovery: %v", rec.statuses())
	}
	log := h.Log(0, 0, "")
	if len(log) < 5 {
		t.Fatalf("every change is logged at once, got %d events", len(log))
	}
}

func TestNoClearAndSilent(t *testing.T) {
	h, ch, rec := testEngine(t,
		&Def{Name: "noclear", On: "test.x", Calc: "$v", Warn: "$this > 10", Every: "1s", Options: "no-clear-notification"},
		&Def{Name: "quiet", On: "test.x", Calc: "$v", Crit: "$this > 10", Every: "1s", To: "silent"})
	step(h, ch, 1000, 5)
	step(h, ch, 1001, 50)
	step(h, ch, 1002, 5)
	step(h, ch, 1003, 50)
	if got := rec.statuses(); !eq(got, []string{"WARNING", "WARNING"}) {
		t.Fatalf("got %v", got)
	}
}

func TestOSVariantsAndForeach(t *testing.T) {
	h, ch, _ := testEngine(t,
		&Def{Name: "v", On: "test.x", Calc: "1", HostLabels: map[string]string{"_os": "windows"}},
		&Def{Name: "v", On: "test.x", Calc: "2", HostLabels: map[string]string{"_os": "linux"}},
		&Def{Name: "each", On: "test.x", Lookup: "max -10s unaligned foreach *", Every: "1s"})
	for i := int64(0); i < 5; i++ {
		step(h, ch, 2000+i, float64(i))
	}
	vs := map[string]View{}
	for _, v := range h.Instances("", false) {
		vs[v.Name] = v
	}
	if v, ok := vs["v"]; !ok || v.Value == nil || *v.Value != 2 {
		t.Fatalf("linux variant should bind: %+v", vs)
	}
	if v, ok := vs["each_v"]; !ok || v.Value == nil || *v.Value != 4 {
		t.Fatalf("foreach instance: %+v", vs)
	}
}
