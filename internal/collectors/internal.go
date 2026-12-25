package collectors

import (
	"fmt"
	"runtime"
	"strings"
	"syscall"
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

	// Src supplies the state of other subsystems; nil fields are skipped.
	Src SelfSources

	seenOnline  map[string]bool  // remote nodes seen connected since start
	exportCycle map[string]int64 // last exporter cycle published
}

// SelfSources reports subsystem state for the agent's own charts. They use
// Netdata's contexts (netdata.*), which its stock alerts watch.
type SelfSources struct {
	Plugins   func() []PluginState
	Exporters func() []ExportState
	Web       func() WebState
	StoreErrs func() (io, fs int64)
}

// PluginState is an external plugin's availability, and its process.
type PluginState struct {
	Name    string
	Running bool
	PID     int
}

// ExportState is an exporter's latest cycle, in samples.
type ExportState struct {
	Name                 string
	Cycle                int64
	Buffered, Sent, Lost float64
}

// WebState is the dashboard/API server's activity since start.
type WebState struct {
	Clients           float64 // open connections
	Requests          float64 // completed requests (counter)
	BytesIn, BytesOut float64 // counters
	AvgMs, MaxMs      float64 // response times since the previous read
}

func NewSelf(e *engine.Engine, r *Runner) *Self {
	return &Self{e: e, runner: r, charts: map[string]*model.ChartDef{}, start: time.Now(), seenOnline: map[string]bool{}, exportCycle: map[string]int64{}}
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
	s.cpuByProcess(b)
	if st := s.e.ML.Stats(); s.e.ML.Enabled() {
		b.Emit(s.chart("vitals.ml_training", "Machine learning training time", "milliseconds/s", "line", 6, dims(model.AlgIncremental, 1, 1000, "training")),
			map[string]float64{"training": float64(st.TrainingUs)})
	}
	s.netdataCharts(b)
	return nil
}

// cpuByProcess charts the CPU time of the agent and of each plugin it runs
// (with the plugin's finished children), in percent of one core: what the
// Vitals container costs, and which part of it.
func (s *Self) cpuByProcess(b *Batch) {
	u, sy, ok := selfCPU()
	if !ok {
		return
	}
	ids := []string{"vitals"}
	vals := map[string]float64{"vitals": (u + sy) / 1e4} // centiseconds: their rate is % of a core
	if s.Src.Plugins != nil {
		for _, p := range s.Src.Plugins() {
			if !p.Running || p.PID <= 0 {
				continue
			}
			ticks, ok := procCPUTicks(p.PID)
			if !ok {
				continue
			}
			id := sanitize(p.Name)
			if _, dup := vals[id]; dup {
				continue
			}
			ids = append(ids, id)
			vals[id] = ticks * 100 / clkTck
		}
	}
	sortStrings(ids[1:])
	c := s.charts["vitals.cpu"]
	if c == nil {
		c = &model.ChartDef{ID: "vitals.cpu", Section: "Vitals Agent", Family: "cpu", Context: "vitals.cpu", Title: "Agent CPU by process (Vitals and its plugins)",
			Units: "percentage", Type: "stacked", Priority: 99005, UpdateEvery: 5, Plugin: "self", Labels: map[string]string{"_ml": "off"}}
		s.charts[c.ID] = c
	}
	have := map[string]bool{}
	for _, d := range c.Dims {
		have[d.ID] = true
	}
	all := append([]string(nil), ids...)
	for _, d := range c.Dims { // keep plugins that stopped, at 0
		if _, ok := vals[d.ID]; !ok {
			all = append(all, d.ID)
		}
	}
	if len(all) != len(c.Dims) || func() bool {
		for _, id := range ids {
			if !have[id] {
				return true
			}
		}
		return false
	}() {
		sortStrings(all[1:])
		c.Dims = dims(model.AlgIncremental, 1, 1, all...)
	}
	b.Emit(c, vals)
}

// procCPUTicks returns a process's CPU time, with its children that it
// waited for, in clock ticks. Plugins are the agent's children: they are in
// its own /proc, whatever the host's is mounted as.
func procCPUTicks(pid int) (float64, bool) {
	st := readString(fmt.Sprintf("/proc/%d/stat", pid))
	rp := strings.LastIndexByte(st, ')')
	if rp < 0 {
		return 0, false
	}
	f := strings.Fields(st[rp+1:])
	if len(f) < 15 {
		return 0, false
	}
	return pf(f[11]) + pf(f[12]) + pf(f[13]) + pf(f[14]), true
}

// nd defines a chart with a Netdata context (netdata.*) in the agent section.
func (s *Self) nd(id, family, title, units, typ string, prio int, labels map[string]string, d []model.DimDef) *model.ChartDef {
	c := s.charts[id]
	if c == nil || len(c.Dims) != len(d) {
		ctx := id
		if i := strings.LastIndexByte(id, '|'); i >= 0 { // per-instance charts: "context|instance"
			ctx = id[:i]
			id = strings.ReplaceAll(id, "|", "_")
		}
		c = &model.ChartDef{ID: id, Section: "Vitals Agent", Family: family, Context: ctx, Title: title, Units: units, Type: typ, Priority: 99100 + prio,
			UpdateEvery: 5, Plugin: "self", Dims: d, Labels: map[string]string{"_ml": "off"}}
		for k, v := range labels {
			c.Labels[k] = v
		}
		s.charts[id] = c
		if id != c.ID {
			s.charts[c.ID] = c
		}
	}
	return c
}

func (s *Self) netdataCharts(b *Batch) {
	b.Emit(s.nd("netdata.uptime", "uptime", "Agent uptime", "seconds", "line", 0, nil, dims(model.AlgAbsolute, 1, 1, "uptime")),
		map[string]float64{"uptime": time.Since(s.start).Seconds()})
	if u, sy, ok := selfCPU(); ok {
		b.Emit(s.nd("netdata.server_cpu", "cpu", "Agent CPU usage", "milliseconds/s", "stacked", 1, nil, dims(model.AlgIncremental, 1, 1000, "user", "system")),
			map[string]float64{"user": u, "system": sy})
	}
	if s.Src.StoreErrs != nil {
		io, fs := s.Src.StoreErrs()
		b.Emit(s.nd("netdata.dbengine_global_errors", "dbengine", "Database errors", "errors/s", "line", 2, nil, dims(model.AlgIncremental, 1, 1, "io_errors", "fs_errors")),
			map[string]float64{"io_errors": float64(io), "fs_errors": float64(fs)})
	}
	if s.Src.Web != nil {
		w := s.Src.Web()
		b.Emit(s.nd("netdata.clients", "api", "API and dashboard open connections", "connected clients", "line", 10, nil, dims(model.AlgAbsolute, 1, 1, "clients")),
			map[string]float64{"clients": w.Clients})
		b.Emit(s.nd("netdata.requests", "api", "API and dashboard requests", "requests/s", "line", 11, nil, dims(model.AlgIncremental, 1, 1, "requests")),
			map[string]float64{"requests": w.Requests})
		rs := dims(model.AlgIncremental, 8, 1000, "in", "out")
		rs[1].Multiplier = -8
		b.Emit(s.nd("netdata.net", "api", "API and dashboard network traffic", "kilobits/s", "area", 12, nil, rs),
			map[string]float64{"in": w.BytesIn, "out": w.BytesOut})
		b.Emit(s.nd("netdata.response_time", "api", "API response time", "milliseconds/request", "line", 13, nil, dims(model.AlgAbsolute, 1, 1000, "average", "max")),
			map[string]float64{"average": w.AvgMs * 1000, "max": w.MaxMs * 1000})
	}
	if s.Src.Plugins != nil {
		for _, p := range s.Src.Plugins() {
			if !p.Running {
				continue // the chart stops updating: Netdata's alert fires on its age
			}
			b.Emit(s.nd("netdata.plugin_availability_status|"+sanitize(p.Name), "plugins", "Plugin availability status", "status", "line", 20,
				map[string]string{"_collect_plugin": p.Name, "plugin": p.Name}, dims(model.AlgAbsolute, 1, 1, "available")), map[string]float64{"available": 1})
		}
	}
	if s.Src.Exporters != nil {
		for _, x := range s.Src.Exporters() {
			if x.Cycle == 0 || x.Cycle == s.exportCycle[x.Name] {
				continue // only publish new buffering cycles, so their age is meaningful
			}
			s.exportCycle[x.Name] = x.Cycle
			b.Emit(s.nd("netdata.exporting_data_size|"+sanitize(x.Name), "exporting", "Exporting data size", "metrics", "line", 30,
				map[string]string{"exporting_instance": x.Name}, dims(model.AlgAbsolute, 1, 1, "buffered", "lost", "sent")),
				map[string]float64{"buffered": x.Buffered, "lost": x.Lost, "sent": x.Sent})
		}
	}
	// child nodes streaming to this agent, as Netdata counts them
	counts := map[string]map[string]float64{"permanent": {}, "ephemeral": {}}
	remote := false
	for _, h := range s.e.Hosts() {
		if h.Local || h.Virtual() != "" {
			continue
		}
		remote = true
		kind := "permanent"
		if h.Info().Labels["_is_ephemeral"] == "true" {
			kind = "ephemeral"
		}
		switch {
		case h.Online():
			s.seenOnline[h.GUID()] = true
			counts[kind]["connected"]++
		case s.seenOnline[h.GUID()]:
			counts[kind]["stale_disconnected"]++
		default:
			counts[kind]["stale_archived"]++
		}
	}
	if remote {
		for i, kind := range []string{"permanent", "ephemeral"} {
			d := dims(model.AlgAbsolute, 1, 1, "connected", "replicating", "stale_replicating", "stale_archived", "stale_disconnected")
			for j := range d {
				d[j].Name = strings.ReplaceAll(d[j].ID, "_", " ")
			}
			b.Emit(s.nd("netdata.streaming_inbound|"+kind, "streaming", "Inbound streaming connections", "nodes", "stacked", 40+i,
				map[string]string{"type": kind}, d), counts[kind])
		}
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// selfCPU returns the agent's user and system CPU time in microseconds.
func selfCPU() (user, sys float64, ok bool) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0, 0, false
	}
	return float64(ru.Utime.Sec)*1e6 + float64(ru.Utime.Usec), float64(ru.Stime.Sec)*1e6 + float64(ru.Stime.Usec), true
}
