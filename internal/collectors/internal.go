package collectors

import (
	"fmt"
	"runtime"
	"strings"
	"time"

	"vitals/internal/engine"
	"vitals/internal/model"
)

// Anomaly publishes the node-level anomaly detection charts.
type Anomaly struct {
	e      *engine.Engine
	charts map[string]*model.ChartDef
}

func NewAnomaly(e *engine.Engine) *Anomaly {
	return &Anomaly{e: e, charts: map[string]*model.ChartDef{}}
}

func (a *Anomaly) Name() string { return "anomaly_detection" }

func (a *Anomaly) Init() error {
	if !a.e.ML.Enabled() {
		return fmt.Errorf("machine learning is disabled")
	}
	return nil
}

func (a *Anomaly) Collect(b *Batch) error {
	h := a.e.Local()
	anom, total := h.AnomalyCounts(b.T - 1)
	rate := 0.0
	if total > 0 {
		rate = float64(anom) * 100 / float64(total)
	}
	b.Emit(a.chart("anomaly_detection.dimensions", "Anomalous dimensions", "dimensions", "stacked", 9000, "anomalous", "normal"),
		map[string]float64{"anomalous": float64(anom), "normal": float64(total - anom)})
	b.Emit(a.chart("anomaly_detection.anomaly_rate", "Node anomaly rate", "percentage", "area", 9001, "anomaly_rate"),
		map[string]float64{"anomaly_rate": rate})
	st := a.e.ML.Stats()
	b.Emit(a.chart("anomaly_detection.ml_models", "Trained ML models", "models", "line", 9002, "trained", "untrained"),
		map[string]float64{"trained": float64(st.Trained), "untrained": float64(st.Detectors - st.Trained)})
	return nil
}

func (a *Anomaly) chart(id, title, units, typ string, prio int, ids ...string) *model.ChartDef {
	c := a.charts[id]
	if c == nil {
		c = &model.ChartDef{ID: id, Section: "Anomaly Detection", Family: "anomaly detection", Context: id, Title: title, Units: units, Type: typ, Priority: prio, UpdateEvery: 1, Plugin: "ml",
			Dims: dims(model.AlgAbsolute, 1, 1, ids...)}
		a.charts[id] = c
	}
	return c
}

// Self monitors the agent itself.
type Self struct {
	e      *engine.Engine
	runner *Runner
	charts map[string]*model.ChartDef
	start  time.Time
}

func NewSelf(e *engine.Engine, r *Runner) *Self {
	return &Self{e: e, runner: r, charts: map[string]*model.ChartDef{}, start: time.Now()}
}

func (s *Self) Name() string         { return "self" }
func (s *Self) Init() error          { return nil }
func (s *Self) Every() time.Duration { return 5 * time.Second }

func (s *Self) chart(id, title, units, typ string, prio int, d []model.DimDef) *model.ChartDef {
	c := s.charts[id]
	if c == nil || len(c.Dims) != len(d) {
		c = &model.ChartDef{ID: id, Section: "Vitals Agent", Family: strings.SplitN(strings.TrimPrefix(id, "vitals."), "_", 2)[0], Context: id, Title: title, Units: units, Type: typ, Priority: 99000 + prio,
			UpdateEvery: 5, Plugin: "self", Dims: d, Labels: map[string]string{"_ml": "off"}}
		s.charts[id] = c
	}
	return c
}

func (s *Self) Collect(b *Batch) error {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	b.Emit(s.chart("vitals.memory", "Agent memory", "MiB", "stacked", 0, dims(model.AlgAbsolute, 1, 1<<20, "heap", "stack", "other")),
		map[string]float64{"heap": float64(ms.HeapAlloc), "stack": float64(ms.StackInuse), "other": float64(ms.Sys - ms.HeapAlloc - ms.StackInuse)})
	b.Emit(s.chart("vitals.goroutines", "Agent goroutines", "goroutines", "line", 1, dims(model.AlgAbsolute, 1, 1, "goroutines")),
		map[string]float64{"goroutines": float64(runtime.NumGoroutine())})
	var charts, ds, nodes float64
	for _, h := range s.e.Hosts() {
		nodes++
		for _, c := range h.Charts() {
			charts++
			ds += float64(len(c.Dims()))
		}
	}
	b.Emit(s.chart("vitals.metrics", "Metrics", "count", "line", 2, dims(model.AlgAbsolute, 1, 1, "nodes", "charts", "dimensions")),
		map[string]float64{"nodes": nodes, "charts": charts, "dimensions": ds})
	var ids []string
	vals := map[string]float64{}
	for _, r := range s.e.Store.Retention() {
		id := fmt.Sprintf("tier%d", r.Tier)
		ids = append(ids, id)
		vals[id] = float64(r.Bytes)
	}
	b.Emit(s.chart("vitals.storage", "Database disk usage", "MiB", "stacked", 3, dims(model.AlgAbsolute, 1, 1<<20, ids...)), vals)
	if s.runner != nil {
		var cids []string
		cv := map[string]float64{}
		for _, st := range s.runner.Statuses() {
			if st.Enabled {
				id := sanitize(st.Name)
				cids = append(cids, id)
				cv[id] = st.Duration
			}
		}
		sortStrings(cids)
		b.Emit(s.chart("vitals.collector_duration", "Collector run time", "ms", "line", 4, dims(model.AlgAbsolute, 1, 1, cids...)), cv)
	}
	return nil
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
