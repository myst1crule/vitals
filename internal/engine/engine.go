// Package engine owns nodes and charts, runs the ingest pipeline
// (algorithm -> anomaly detection -> storage -> listeners) and answers queries.
package engine

import (
	"encoding/json"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"vitals/internal/ml"
	"vitals/internal/model"
	"vitals/internal/storage"
)

// Listener receives chart definitions and values as they are ingested.
// It is used by the streaming sender and exporters.
type Listener interface {
	ChartDefined(h *Host, def *model.ChartDef)
	Values(h *Host, chartID string, t int64, vals []float64, anom []bool)
}

// Engine is the central registry.
type Engine struct {
	Store   *storage.Store
	ML      *ml.Engine
	metaDir string

	mu        sync.RWMutex
	hosts     map[string]*Host
	local     *Host
	listeners []Listener
	hooks     []func(h *Host, online bool)
}

// Host is one monitored node (the local one or a streaming child).
type Host struct {
	e     *Engine
	Local bool

	mu        sync.RWMutex
	info      model.HostInfo
	charts    map[string]*Chart
	online    bool
	since     int64
	lastSeen  int64
	dirty     bool
	streamVia string
}

// Chart is one chart instance on a host.
type Chart struct {
	host *Host

	mu        sync.Mutex
	def       *model.ChartDef
	dims      []*Dim
	byID      map[string]*Dim
	lastT     int64
	prevT     int64
	excludeML bool
}

// Dim is one dimension of a chart.
type Dim struct {
	Def      model.DimDef
	Key      string
	prevRaw  float64
	hasPrev  bool
	last     float64
	lastT    int64
	lastAnom bool
}

// New creates the engine. metaDir stores node and chart metadata.
func New(store *storage.Store, mle *ml.Engine, metaDir string) *Engine {
	os.MkdirAll(metaDir, 0o755)
	e := &Engine{Store: store, ML: mle, metaDir: metaDir, hosts: map[string]*Host{}}
	e.loadMeta()
	return e
}

// AddListener registers a listener for all ingested data.
func (e *Engine) AddListener(l Listener) {
	e.mu.Lock()
	e.listeners = append(e.listeners, l)
	e.mu.Unlock()
}

// OnHostStatus registers a callback for nodes going online/offline.
func (e *Engine) OnHostStatus(fn func(h *Host, online bool)) {
	e.mu.Lock()
	e.hooks = append(e.hooks, fn)
	e.mu.Unlock()
}

func (e *Engine) getListeners() []Listener {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.listeners
}

// SetLocal registers the local node.
func (e *Engine) SetLocal(info model.HostInfo) *Host {
	h := e.GetOrCreateHost(info)
	h.mu.Lock()
	h.Local = true
	h.online = true
	h.since = time.Now().Unix()
	h.mu.Unlock()
	e.mu.Lock()
	e.local = h
	e.mu.Unlock()
	return h
}

// Local returns the local node.
func (e *Engine) Local() *Host {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.local
}

// GetOrCreateHost returns the host with info.GUID, creating or updating it.
func (e *Engine) GetOrCreateHost(info model.HostInfo) *Host {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := e.hosts[info.GUID]
	if h == nil {
		h = &Host{e: e, info: info, charts: map[string]*Chart{}, dirty: true}
		e.hosts[info.GUID] = h
		return h
	}
	h.mu.Lock()
	h.info = info
	h.dirty = true
	h.mu.Unlock()
	return h
}

// Host returns a host by GUID or hostname ("" = local).
func (e *Engine) Host(id string) *Host {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if id == "" || id == "localhost" {
		return e.local
	}
	if h := e.hosts[id]; h != nil {
		return h
	}
	for _, h := range e.hosts {
		if h.Info().Hostname == id {
			return h
		}
	}
	return nil
}

// Hosts returns all hosts, local first then by hostname.
func (e *Engine) Hosts() []*Host {
	e.mu.RLock()
	out := make([]*Host, 0, len(e.hosts))
	for _, h := range e.hosts {
		out = append(out, h)
	}
	e.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Local != out[j].Local {
			return out[i].Local
		}
		return out[i].Info().Hostname < out[j].Info().Hostname
	})
	return out
}

// RemoveHost forgets an offline host's metadata.
func (e *Engine) RemoveHost(guid string) bool {
	e.mu.Lock()
	h := e.hosts[guid]
	if h == nil || h.Local || h.Online() {
		e.mu.Unlock()
		return false
	}
	delete(e.hosts, guid)
	e.mu.Unlock()
	os.Remove(filepath.Join(e.metaDir, guid+".json"))
	if e.ML != nil {
		e.ML.Forget(guid + "|")
	}
	return true
}

// ---- Host ----

// Info returns a copy of the node info.
func (h *Host) Info() model.HostInfo {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.info
}

// GUID returns the node id.
func (h *Host) GUID() string { return h.Info().GUID }

// Online reports whether the node is currently sending data.
func (h *Host) Online() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.online
}

// Status returns online flag, connected-since and last-seen times.
func (h *Host) Status() (online bool, since, lastSeen int64, via string) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.online, h.since, h.lastSeen, h.streamVia
}

// SetOnline marks a streaming node online/offline.
func (h *Host) SetOnline(on bool, via string) {
	h.mu.Lock()
	changed := h.online != on
	h.online = on
	if on {
		h.since = time.Now().Unix()
		h.streamVia = via
	}
	h.lastSeen = time.Now().Unix()
	h.mu.Unlock()
	if changed {
		h.e.mu.RLock()
		hooks := h.e.hooks
		h.e.mu.RUnlock()
		for _, fn := range hooks {
			fn(h, on)
		}
	}
}

// Charts returns charts sorted by section priority.
func (h *Host) Charts() []*Chart {
	h.mu.RLock()
	out := make([]*Chart, 0, len(h.charts))
	for _, c := range h.charts {
		out = append(out, c)
	}
	h.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Def(), out[j].Def()
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		return a.ID < b.ID
	})
	return out
}

// Chart returns a chart by id.
func (h *Host) Chart(id string) *Chart {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.charts[id]
}

// DefineChart creates or updates a chart from def. Returns the chart.
func (h *Host) DefineChart(def *model.ChartDef) *Chart {
	h.mu.RLock()
	c := h.charts[def.ID]
	h.mu.RUnlock()
	if c != nil && !c.needsUpdate(def) {
		return c
	}
	nd := def.Clone()
	nd.Normalize()
	h.mu.Lock()
	c = h.charts[def.ID]
	if c == nil {
		c = &Chart{host: h, byID: map[string]*Dim{}}
		c.excludeML = strings.HasPrefix(nd.ID, "anomaly_detection.") || nd.Labels["_ml"] == "off"
		h.charts[def.ID] = c
	}
	h.dirty = true
	h.mu.Unlock()

	c.mu.Lock()
	c.def = nd
	dims := make([]*Dim, 0, len(nd.Dims))
	for _, dd := range nd.Dims {
		d := c.byID[dd.ID]
		if d == nil {
			d = &Dim{Key: h.info.GUID + "|" + nd.ID + "|" + dd.ID, last: math.NaN()}
			c.byID[dd.ID] = d
		}
		d.Def = dd
		dims = append(dims, d)
	}
	c.dims = dims
	c.mu.Unlock()
	for _, l := range h.e.getListeners() {
		l.ChartDefined(h, nd)
	}
	return c
}

// ---- Chart ----

func (c *Chart) needsUpdate(def *model.ChartDef) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.def == nil || len(def.Dims) != len(c.dims) || def.Title != c.def.Title || def.UpdateEvery != c.def.UpdateEvery && def.UpdateEvery != 0 {
		return true
	}
	for i := range def.Dims {
		if def.Dims[i].ID != c.dims[i].Def.ID || (def.Dims[i].Name != "" && def.Dims[i].Name != c.dims[i].Def.Name) || def.Dims[i].Hidden != c.dims[i].Def.Hidden {
			return true
		}
	}
	return false
}

// Def returns the chart definition (do not modify).
func (c *Chart) Def() *model.ChartDef {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.def
}

// Host returns the owning host.
func (c *Chart) Host() *Host { return c.host }

// Dims returns a snapshot of the dimensions.
func (c *Chart) Dims() []*Dim {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*Dim(nil), c.dims...)
}

// LastT returns the last collection time.
func (c *Chart) LastT() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastT == 0 && len(c.dims) > 0 {
		return c.host.e.Store.LastTime(c.dims[0].Key)
	}
	return c.lastT
}

// LastValues returns the latest value per dimension id.
func (c *Chart) LastValues() map[string]float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := make(map[string]float64, len(c.dims))
	for _, d := range c.dims {
		m[d.Def.ID] = d.last
	}
	return m
}

// Collect ingests raw collected values for this chart at time t, applying the
// dimension algorithms. Used by local collectors.
func (c *Chart) Collect(t int64, raw map[string]float64) {
	c.mu.Lock()
	dt := float64(t - c.prevT)
	first := c.prevT == 0
	vals := make([]float64, len(c.dims))
	// incremental deltas, used by incremental and percentage-of-incremental-row
	deltas := make([]float64, len(c.dims))
	var absRowSum, incRowSum float64
	for i, d := range c.dims {
		v, ok := raw[d.Def.ID]
		if !ok {
			v = math.NaN()
		}
		deltas[i] = math.NaN()
		switch d.Def.Algorithm {
		case model.AlgIncremental, model.AlgPctOfIncRow:
			if ok && d.hasPrev && !first && v >= d.prevRaw {
				deltas[i] = v - d.prevRaw
				if d.Def.Algorithm == model.AlgPctOfIncRow {
					incRowSum += deltas[i]
				}
			}
			if ok {
				d.prevRaw, d.hasPrev = v, true
			} else {
				d.hasPrev = false
			}
		case model.AlgPctOfAbsRow:
			if ok {
				absRowSum += v
			}
		}
		vals[i] = v
	}
	for i, d := range c.dims {
		mul := d.Def.Multiplier / d.Def.Divisor
		switch d.Def.Algorithm {
		case model.AlgIncremental:
			if dt > 0 && !math.IsNaN(deltas[i]) {
				vals[i] = deltas[i] / dt * mul
			} else {
				vals[i] = math.NaN()
			}
		case model.AlgPctOfIncRow:
			if incRowSum > 0 && !math.IsNaN(deltas[i]) {
				vals[i] = deltas[i] * 100 / incRowSum * mul
			} else if !math.IsNaN(deltas[i]) {
				vals[i] = 0
			} else {
				vals[i] = math.NaN()
			}
		case model.AlgPctOfAbsRow:
			if absRowSum > 0 && !math.IsNaN(vals[i]) {
				vals[i] = vals[i] * 100 / absRowSum * mul
			} else if !math.IsNaN(vals[i]) {
				vals[i] = 0
			}
		default:
			vals[i] *= mul
		}
	}
	c.prevT = t
	c.mu.Unlock()
	c.ingest(t, vals, nil)
}

// Ingest stores already-computed values (from a streaming child). anom may be nil.
func (c *Chart) Ingest(t int64, vals []float64, anom []bool) {
	c.ingest(t, vals, anom)
}

func (c *Chart) ingest(t int64, vals []float64, anom []bool) {
	e := c.host.e
	c.mu.Lock()
	if t <= c.lastT {
		c.mu.Unlock()
		return
	}
	every := int64(c.def.UpdateEvery)
	runML := anom == nil && !c.excludeML && e.ML.Enabled()
	out := make([]bool, len(c.dims))
	n := len(vals)
	if n > len(c.dims) {
		n = len(c.dims)
	}
	for i := 0; i < n; i++ {
		d := c.dims[i]
		v := vals[i]
		var a bool
		if anom != nil && i < len(anom) {
			a = anom[i]
		} else if runML {
			a = e.ML.Detect(d.Key, v)
		}
		out[i] = a
		e.Store.Append(d.Key, every, t, v, a)
		d.last, d.lastT, d.lastAnom = v, t, a
	}
	c.lastT = t
	id := c.def.ID
	c.mu.Unlock()
	c.host.mu.Lock()
	c.host.lastSeen = time.Now().Unix()
	c.host.mu.Unlock()
	for _, l := range e.getListeners() {
		l.Values(c.host, id, t, vals[:n], out[:n])
	}
}

// AnomalyCounts returns (anomalous, total) dimensions with fresh data on a host.
func (h *Host) AnomalyCounts(now int64) (anom, total int) {
	for _, c := range h.Charts() {
		c.mu.Lock()
		if !c.excludeML {
			for _, d := range c.dims {
				if d.lastT == 0 || now-d.lastT > 2*int64(c.def.UpdateEvery)+2 {
					continue
				}
				total++
				if d.lastAnom {
					anom++
				}
			}
		}
		c.mu.Unlock()
	}
	return
}

// ---- metadata persistence ----

type hostMeta struct {
	Info   model.HostInfo    `json:"info"`
	Charts []*model.ChartDef `json:"charts"`
}

func (e *Engine) loadMeta() {
	files, _ := filepath.Glob(filepath.Join(e.metaDir, "*.json"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var m hostMeta
		if json.Unmarshal(b, &m) != nil || m.Info.GUID == "" {
			continue
		}
		h := &Host{e: e, info: m.Info, charts: map[string]*Chart{}}
		e.hosts[m.Info.GUID] = h
		for _, def := range m.Charts {
			def.Normalize()
			c := &Chart{host: h, def: def, byID: map[string]*Dim{}}
			c.excludeML = strings.HasPrefix(def.ID, "anomaly_detection.") || def.Labels["_ml"] == "off"
			for _, dd := range def.Dims {
				d := &Dim{Def: dd, Key: m.Info.GUID + "|" + def.ID + "|" + dd.ID, last: math.NaN()}
				c.byID[dd.ID] = d
				c.dims = append(c.dims, d)
			}
			h.charts[def.ID] = c
		}
	}
	if len(e.hosts) > 0 {
		log.Printf("engine: loaded metadata for %d node(s)", len(e.hosts))
	}
}

// SaveMeta writes metadata of changed hosts.
func (e *Engine) SaveMeta(force bool) {
	for _, h := range e.Hosts() {
		h.mu.Lock()
		dirty := h.dirty || force
		h.dirty = false
		h.mu.Unlock()
		if !dirty {
			continue
		}
		m := hostMeta{Info: h.Info()}
		for _, c := range h.Charts() {
			m.Charts = append(m.Charts, c.Def())
		}
		b, _ := json.Marshal(m)
		tmp := filepath.Join(e.metaDir, m.Info.GUID+".json.tmp")
		if os.WriteFile(tmp, b, 0o644) == nil {
			os.Rename(tmp, filepath.Join(e.metaDir, m.Info.GUID+".json"))
		}
	}
}

// RunMetaSaver periodically saves metadata.
func (e *Engine) RunMetaSaver(stop <-chan struct{}) {
	tk := time.NewTicker(15 * time.Second)
	defer tk.Stop()
	for {
		select {
		case <-stop:
			e.SaveMeta(false)
			return
		case <-tk.C:
			e.SaveMeta(false)
		}
	}
}
