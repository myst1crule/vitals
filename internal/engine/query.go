package engine

import (
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"vitals/internal/model"
	"vitals/internal/pattern"
	"vitals/internal/storage"
)

// ResolveTimes turns relative (<=0) after/before into absolute timestamps.
// Relative values are seconds before "now" (the latest data time, if given).
func ResolveTimes(after, before, latest int64) (int64, int64) {
	now := time.Now().Unix()
	if latest > 0 && latest <= now+2 {
		now = latest
	}
	if before <= 0 {
		before = now + before
	}
	if after <= 0 {
		if after == 0 {
			after = -600
		}
		after = before + after
	}
	if after >= before {
		after = before - 1
	}
	return after, before
}

// SeriesOut is one output series.
type SeriesOut struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Host    string       `json:"host,omitempty"`
	Chart   string       `json:"chart,omitempty"`
	Hidden  bool         `json:"hidden,omitempty"`
	Values  model.Floats `json:"values"`
	Anomaly model.Floats `json:"anomaly"`
}

// DataResponse is the answer to a chart or composite data query.
type DataResponse struct {
	Host      string       `json:"host,omitempty"`
	Chart     string       `json:"chart,omitempty"`
	Context   string       `json:"context,omitempty"`
	Title     string       `json:"title"`
	Units     string       `json:"units"`
	ChartType string       `json:"chart_type"`
	After     int64        `json:"after"`
	Before    int64        `json:"before"`
	Step      int64        `json:"step"`
	Tier      int          `json:"tier"`
	Times     []int64      `json:"times"`
	Series    []*SeriesOut `json:"series"`
	Anomaly   model.Floats `json:"anomaly_rate"` // per-bucket mean over series
	Instances int          `json:"instances,omitempty"`
	Nodes     int          `json:"nodes,omitempty"`
}

// DataRequest asks for one chart's data.
type DataRequest struct {
	After, Before int64
	Points        int
	Group         string
	Tier          int // -1 = auto
	Dims          []string
}

func gridFor(st *storage.Store, refKey string, after, before int64, points, tier int) (storage.Grid, int) {
	if tier < 0 || tier >= st.Tiers() {
		tier = st.ChooseTier(refKey, after, before, points)
	}
	_, _, every := st.Bounds(refKey, tier)
	if every <= 0 {
		every = st.TierEvery(tier)
	}
	if every <= 0 {
		every = 1
	}
	return storage.MakeGrid(after, before, points, every), tier
}

type job struct {
	key string
	out *storage.Result
}

func runJobs(st *storage.Store, jobs []job, tier int, g storage.Grid, group string) {
	ch := make(chan int)
	var wg sync.WaitGroup
	workers := 8
	if len(jobs) < workers {
		workers = len(jobs)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range ch {
				r := st.Query(jobs[i].key, tier, g, group)
				*jobs[i].out = r
			}
		}()
	}
	for i := range jobs {
		ch <- i
	}
	close(ch)
	wg.Wait()
}

func times(g storage.Grid) []int64 {
	out := make([]int64, g.N)
	for i := range out {
		out[i] = g.End(i)
	}
	return out
}

func meanAnomaly(series []*SeriesOut, n int) model.Floats {
	out := make(model.Floats, n)
	for i := 0; i < n; i++ {
		var s, c float64
		for _, se := range series {
			if i < len(se.Anomaly) && !math.IsNaN(se.Anomaly[i]) {
				s += se.Anomaly[i]
				c++
			}
		}
		if c == 0 {
			out[i] = math.NaN()
		} else {
			out[i] = s / c
		}
	}
	return out
}

// Data answers a single-chart query.
func (c *Chart) Data(req DataRequest) *DataResponse {
	def := c.Def()
	dims := c.Dims()
	resp := &DataResponse{Host: c.host.GUID(), Chart: def.ID, Context: def.Context, Title: def.Title, Units: def.Units, ChartType: def.Type}
	if len(dims) == 0 {
		return resp
	}
	after, before := ResolveTimes(req.After, req.Before, c.LastT())
	g, tier := gridFor(c.host.e.Store, dims[0].Key, after, before, req.Points, req.Tier)
	resp.After, resp.Before, resp.Step, resp.Tier = after, before, g.Step, tier
	resp.Times = times(g)
	want := map[string]bool{}
	for _, d := range req.Dims {
		want[d] = true
	}
	var jobs []job
	for _, d := range dims {
		if len(want) > 0 && !want[d.Def.ID] && !want[d.Def.Name] {
			continue
		}
		so := &SeriesOut{ID: d.Def.ID, Name: d.Def.Name, Hidden: d.Def.Hidden}
		r := &storage.Result{}
		jobs = append(jobs, job{d.Key, r})
		resp.Series = append(resp.Series, so)
	}
	runJobs(c.host.e.Store, jobs, tier, g, req.Group)
	for i, j := range jobs {
		resp.Series[i].Values, resp.Series[i].Anomaly = j.out.Values, j.out.Anomaly
	}
	resp.Anomaly = meanAnomaly(resp.Series, g.N)
	return resp
}

// CompositeRequest aggregates all charts of a context across nodes.
type CompositeRequest struct {
	Context       string
	Hosts         []string // GUIDs; empty = all
	Instances     []string // chart id globs; empty = all
	Dims          []string // dimension names; empty = all
	After, Before int64
	Points        int
	Group         string // time aggregation: average|min|max|sum
	Agg           string // across series: sum|average|min|max
	GroupBy       string // dimension|node|instance|node-dimension
	Tier          int
}

type compSrc struct {
	h   *Host
	c   *Chart
	d   *Dim
	res storage.Result
}

// Composite answers a multi-node context query.
func (e *Engine) Composite(req CompositeRequest) *DataResponse {
	resp := &DataResponse{Context: req.Context}
	hostSet := map[string]bool{}
	for _, h := range req.Hosts {
		if h != "" && h != "*" {
			hostSet[h] = true
		}
	}
	dimSet := map[string]bool{}
	for _, d := range req.Dims {
		dimSet[d] = true
	}
	var srcs []*compSrc
	var latest int64
	nodes := map[string]bool{}
	for _, h := range e.Hosts() {
		if len(hostSet) > 0 && !hostSet[h.GUID()] {
			continue
		}
		for _, c := range h.Charts() {
			def := c.Def()
			if def.Context != req.Context {
				continue
			}
			if len(req.Instances) > 0 && !matchAny(req.Instances, def.ID) {
				continue
			}
			if resp.Title == "" {
				resp.Title, resp.Units, resp.ChartType = def.Title, def.Units, def.Type
			}
			if lt := c.LastT(); lt > latest {
				latest = lt
			}
			resp.Instances++
			nodes[h.GUID()] = true
			for _, d := range c.Dims() {
				if len(dimSet) > 0 && !dimSet[d.Def.Name] && !dimSet[d.Def.ID] {
					continue
				}
				srcs = append(srcs, &compSrc{h: h, c: c, d: d})
			}
		}
	}
	resp.Nodes = len(nodes)
	if len(srcs) == 0 {
		return resp
	}
	after, before := ResolveTimes(req.After, req.Before, latest)
	g, tier := gridFor(e.Store, srcs[0].d.Key, after, before, req.Points, req.Tier)
	resp.After, resp.Before, resp.Step, resp.Tier = after, before, g.Step, tier
	resp.Times = times(g)
	jobs := make([]job, len(srcs))
	for i, s := range srcs {
		jobs[i] = job{s.d.Key, &s.res}
	}
	runJobs(e.Store, jobs, tier, g, req.Group)

	// Two-level aggregation: inside one chart instance, the group's dimensions
	// are summed (e.g. CPU user+system+... for "by node"); then instances are
	// combined with req.Agg (sum/average/min/max across disks, nodes, ...).
	mergesDims := req.GroupBy == "node" || req.GroupBy == "instance"
	type part struct {
		sum, an []float64
		ok, anc []float64
	}
	type acc struct {
		so    *SeriesOut
		parts map[*Chart]*part
		order []*Chart
	}
	groups := map[string]*acc{}
	var order []string
	for _, s := range srcs {
		if mergesDims && s.d.Def.Hidden && !dimSet[s.d.Def.Name] && !dimSet[s.d.Def.ID] {
			continue // e.g. cpu "idle": not part of a node's total
		}
		var key, name string
		hn := s.h.Info().Hostname
		switch req.GroupBy {
		case "node":
			key, name = s.h.GUID(), hn
		case "instance":
			key, name = s.h.GUID()+"|"+s.c.Def().ID, s.c.Def().ID
			if len(nodes) > 1 {
				name = hn + ": " + name
			}
		case "node-dimension":
			key, name = s.h.GUID()+"|"+s.d.Def.Name, hn+": "+s.d.Def.Name
		default:
			key, name = s.d.Def.Name, s.d.Def.Name
		}
		a := groups[key]
		if a == nil {
			a = &acc{so: &SeriesOut{ID: key, Name: name}, parts: map[*Chart]*part{}}
			if req.GroupBy == "node" || req.GroupBy == "node-dimension" {
				a.so.Host = s.h.GUID()
			}
			if req.GroupBy == "instance" {
				a.so.Host, a.so.Chart = s.h.GUID(), s.c.Def().ID
			}
			a.so.Hidden = s.d.Def.Hidden && !mergesDims
			groups[key] = a
			order = append(order, key)
		}
		p := a.parts[s.c]
		if p == nil {
			p = &part{sum: make([]float64, g.N), an: make([]float64, g.N), ok: make([]float64, g.N), anc: make([]float64, g.N)}
			a.parts[s.c] = p
			a.order = append(a.order, s.c)
		}
		for i := 0; i < g.N; i++ {
			v := s.res.Values[i]
			if math.IsNaN(v) {
				continue
			}
			p.sum[i] += v
			p.ok[i] = 1
			if !math.IsNaN(s.res.Anomaly[i]) {
				p.an[i] += s.res.Anomaly[i]
				p.anc[i]++
			}
		}
	}
	agg := req.Agg
	if agg == "" {
		// sensible defaults: sum across instances, but averages for percentages
		agg = "sum"
		if resp.Units == "%" || strings.Contains(resp.Units, "percent") {
			agg = "average"
		}
	}
	for _, k := range order {
		a := groups[k]
		a.so.Values = make(model.Floats, g.N)
		a.so.Anomaly = make(model.Floats, g.N)
		for i := 0; i < g.N; i++ {
			var sum, cnt, an, anc float64
			mn, mx := math.Inf(1), math.Inf(-1)
			for _, c := range a.order {
				p := a.parts[c]
				if p.ok[i] == 0 {
					continue
				}
				v := p.sum[i]
				sum += v
				cnt++
				mn, mx = math.Min(mn, v), math.Max(mx, v)
				an += p.an[i]
				anc += p.anc[i]
			}
			if cnt == 0 {
				a.so.Values[i], a.so.Anomaly[i] = math.NaN(), math.NaN()
				continue
			}
			switch agg {
			case "average", "avg":
				a.so.Values[i] = sum / cnt
			case "min":
				a.so.Values[i] = mn
			case "max":
				a.so.Values[i] = mx
			default:
				a.so.Values[i] = sum
			}
			if anc > 0 {
				a.so.Anomaly[i] = an / anc
			} else {
				a.so.Anomaly[i] = math.NaN()
			}
		}
		resp.Series = append(resp.Series, a.so)
	}
	if req.GroupBy != "" && req.GroupBy != "dimension" && resp.ChartType == "stacked" && (resp.Units == "%" || strings.Contains(resp.Units, "percent")) {
		resp.ChartType = "line" // stacking per-node percentages would add up to nonsense
	}
	if req.GroupBy != "" && req.GroupBy != "dimension" && resp.ChartType == "heatmap" {
		resp.ChartType = "line" // rows of a heatmap are buckets, not nodes or instances
	}
	if req.GroupBy == "node" || req.GroupBy == "instance" {
		sort.SliceStable(resp.Series, func(i, j int) bool { return resp.Series[i].Name < resp.Series[j].Name })
	}
	resp.Anomaly = meanAnomaly(resp.Series, g.N)
	return resp
}

func matchAny(globs []string, s string) bool {
	for _, g := range globs {
		if g == s || pattern.Match(g, s) {
			return true
		}
	}
	return false
}

// LookupOptions configures an alert lookup.
type LookupOptions struct {
	// Method reduces each dimension's points over the window: average, median,
	// min, max, sum, incremental-sum, stddev, cv, percentile, trimmed-mean,
	// extremes, ses, des or countif.
	Method string
	Param  float64 // percentile/trimmed-mean percentage, ses/des alpha
	After  int64   // seconds, negative relative to before
	Before int64
	// Dims selects dimensions by simple pattern (empty = all). Unless one of
	// MatchIDs/MatchNames is set, a pattern may match either the id or the name.
	Dims       []string
	MatchIDs   bool
	MatchNames bool
	Percentage bool
	Absolute   bool
	Unaligned  bool
	AnomalyBit bool // reduce the anomaly rate (0-100) instead of the values
	// CountIf is the comparison for the countif method (">", ">=", "<", "<=",
	// "==", "!="); the result is the percentage of points that satisfy it.
	CountIf      string
	CountIfValue float64
	Null2Zero    bool // treat gaps as zeros
}

// LookupResult carries the resolved window together with the value.
type LookupResult struct {
	Value         float64
	After, Before int64
}

// Selects reports whether the options select dimension d.
func (o *LookupOptions) Selects(d *Dim) bool {
	if len(o.Dims) == 0 {
		return true
	}
	for _, p := range o.Dims {
		if (!o.MatchNames && (p == d.Def.ID || pattern.Match(p, d.Def.ID))) ||
			(!o.MatchIDs && (p == d.Def.Name || pattern.Match(p, d.Def.Name))) {
			return true
		}
	}
	return false
}

// Lookup reduces a chart's data over a time window to one value (for alerts).
func (c *Chart) Lookup(o LookupOptions) (float64, bool) {
	r, ok := c.LookupWindow(o)
	return r.Value, ok
}

// LookupWindow is Lookup that also reports the window it read. The selected
// dimensions' reductions are summed.
func (c *Chart) LookupWindow(o LookupOptions) (LookupResult, bool) {
	res := LookupResult{Value: math.NaN()}
	dims := c.Dims()
	if len(dims) == 0 {
		return res, false
	}
	latest := c.LastT()
	if latest == 0 {
		return res, false
	}
	before := latest + o.Before
	after := before + o.After
	if after >= before {
		after = before - 1
	}
	st := c.host.e.Store
	every := int64(c.Def().UpdateEvery)
	if every <= 0 {
		every = 1
	}
	if !o.Unaligned && o.After < 0 {
		// aligned lookups read the last whole window of their own duration,
		// so repeated evaluations within it see the same value
		dur := -o.After
		if dur%every != 0 {
			dur += every - dur%every
		}
		before -= before % dur
		after = before - dur
	}
	res.After, res.Before = after, before
	tier := st.ChooseTier(dims[0].Key, after, before, 1)
	if (before - after) <= 3600*6 {
		tier = 0
	}
	method := o.Method
	if method == "" {
		method = "average"
	}
	var sel, all float64
	found := false
	for _, d := range dims {
		v := reduceDim(st, d.Key, tier, after, before, method, &o)
		if math.IsNaN(v) {
			continue
		}
		if o.Absolute {
			v = math.Abs(v)
		}
		all += v
		if o.Selects(d) {
			sel += v
			found = true
		}
	}
	if !found {
		return res, false
	}
	if o.Percentage {
		if all == 0 {
			res.Value = 0
		} else {
			res.Value = sel * 100 / all
		}
		return res, true
	}
	res.Value = sel
	return res, true
}

// reduceDim reduces one series over (after, before].
func reduceDim(st *storage.Store, key string, tier int, after, before int64, method string, o *LookupOptions) float64 {
	g := storage.Grid{First: before, Step: before - after, N: 1}
	if o.AnomalyBit {
		// the anomaly bit is 0 or 100 per point: its average is the anomaly rate
		r := st.Query(key, tier, g, "average")
		rate := r.Anomaly[0]
		if math.IsNaN(rate) {
			return rate
		}
		switch method {
		case "max":
			if rate > 0 {
				return 100
			}
			return 0
		case "min":
			if rate >= 100 {
				return 100
			}
			return 0
		}
		return rate
	}
	switch method {
	case "average", "min", "max", "sum":
		if !o.Null2Zero {
			return st.Query(key, tier, g, method).Values[0]
		}
	}
	pts := windowPoints(st, key, tier, after, before)
	if o.Null2Zero {
		for i, x := range pts {
			if math.IsNaN(x) {
				pts[i] = 0
			}
		}
	}
	return Reduce(pts, method, o.Param, o.CountIf, o.CountIfValue)
}

// windowPoints returns the points of key in (after, before]: tier 0 at its
// own resolution, or up to 1000 buckets of a higher tier for long windows.
func windowPoints(st *storage.Store, key string, tier int, after, before int64) []float64 {
	if tier == 0 {
		v, _ := st.Raw(key, after, before)
		return v
	}
	_, _, every := st.Bounds(key, tier)
	if every <= 0 {
		every = st.TierEvery(tier)
	}
	g := storage.MakeGrid(after, before, 1000, every)
	return st.Query(key, tier, g, "average").Values
}

// Reduce applies a lookup method to points (gaps are NaN and skipped).
func Reduce(pts []float64, method string, param float64, cmp string, cmpValue float64) float64 {
	var xs []float64
	for _, x := range pts {
		if !math.IsNaN(x) {
			xs = append(xs, x)
		}
	}
	if method == "incremental-sum" {
		if len(xs) == 0 {
			return math.NaN()
		}
		return xs[len(xs)-1] - xs[0]
	}
	if len(xs) == 0 {
		return math.NaN()
	}
	sum := func(v []float64) float64 {
		s := 0.0
		for _, x := range v {
			s += x
		}
		return s
	}
	switch method {
	case "min":
		m := xs[0]
		for _, x := range xs {
			m = math.Min(m, x)
		}
		return m
	case "max":
		m := xs[0]
		for _, x := range xs {
			m = math.Max(m, x)
		}
		return m
	case "extremes": // the value furthest from zero
		m := xs[0]
		for _, x := range xs {
			if math.Abs(x) > math.Abs(m) {
				m = x
			}
		}
		return m
	case "sum":
		return sum(xs)
	case "median":
		return percentile(xs, 50)
	case "percentile":
		if param <= 0 {
			param = 95
		}
		return percentile(xs, param)
	case "trimmed-mean":
		if param <= 0 {
			param = 5
		}
		s := append([]float64(nil), xs...)
		sort.Float64s(s)
		cut := int(float64(len(s)) * param / 100)
		if 2*cut >= len(s) {
			return percentile(xs, 50)
		}
		s = s[cut : len(s)-cut]
		return sum(s) / float64(len(s))
	case "stddev", "cv":
		mean := sum(xs) / float64(len(xs))
		if len(xs) < 2 {
			if method == "cv" {
				return math.NaN()
			}
			return 0
		}
		var ss float64
		for _, x := range xs {
			ss += (x - mean) * (x - mean)
		}
		sd := math.Sqrt(ss / float64(len(xs)-1))
		if method == "cv" {
			if mean == 0 {
				return math.NaN()
			}
			return 100 * sd / math.Abs(mean)
		}
		return sd
	case "ses", "ema": // single exponential smoothing
		a := param
		if a <= 0 || a > 1 {
			a = 2.0 / (float64(len(xs)) + 1)
		}
		l := xs[0]
		for _, x := range xs[1:] {
			l = a*x + (1-a)*l
		}
		return l
	case "des": // double exponential smoothing (Holt), the level at the end
		a := param
		if a <= 0 || a > 1 {
			a = 2.0 / (float64(len(xs)) + 1)
		}
		b := a
		l, t := xs[0], 0.0
		if len(xs) > 1 {
			t = xs[1] - xs[0]
		}
		for _, x := range xs[1:] {
			pl := l
			l = a*x + (1-a)*(l+t)
			t = b*(l-pl) + (1-b)*t
		}
		return l + t
	case "countif":
		n := 0
		for _, x := range xs {
			if compare(x, cmp, cmpValue) {
				n++
			}
		}
		return float64(n) * 100 / float64(len(xs))
	}
	return sum(xs) / float64(len(xs))
}

func compare(x float64, op string, v float64) bool {
	switch op {
	case ">":
		return x > v
	case ">=":
		return x >= v
	case "<":
		return x < v
	case "<=":
		return x <= v
	case "==", "=", "":
		if op == "" {
			return x != 0
		}
		return x == v
	case "!=", "<>":
		return x != v
	}
	return false
}

func percentile(xs []float64, p float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	if len(s) == 1 {
		return s[0]
	}
	pos := p / 100 * float64(len(s)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if hi >= len(s) {
		hi = len(s) - 1
	}
	f := pos - float64(lo)
	return s[lo]*(1-f) + s[hi]*f
}

// ---- metric correlations & anomaly advisor ----

// Scored is a ranked metric.
type Scored struct {
	Host    string  `json:"host"`
	Chart   string  `json:"chart"`
	Context string  `json:"context"`
	Dim     string  `json:"dimension"`
	Score   float64 `json:"score"`
}

// CorrelateRequest describes a metric-correlation run.
type CorrelateRequest struct {
	Hosts         []string
	After, Before int64 // highlighted window
	BaseAfter     int64 // baseline window (defaults to 4x before highlight)
	BaseBefore    int64
	Method        string // ks2|volume
	Source        string // values|anomaly
	Points        int
}

type corrSrc struct {
	h *Host
	c *Chart
	d *Dim
}

func (e *Engine) collect(hosts []string) []corrSrc {
	hostSet := map[string]bool{}
	for _, h := range hosts {
		if h != "" && h != "*" {
			hostSet[h] = true
		}
	}
	var out []corrSrc
	for _, h := range e.Hosts() {
		if len(hostSet) > 0 && !hostSet[h.GUID()] {
			continue
		}
		for _, c := range h.Charts() {
			if strings.HasPrefix(c.Def().ID, "anomaly_detection.") {
				continue
			}
			for _, d := range c.Dims() {
				out = append(out, corrSrc{h, c, d})
			}
		}
	}
	return out
}

// Correlate ranks metrics by how much they changed in the highlighted window.
func (e *Engine) Correlate(req CorrelateRequest) []Scored {
	span := req.Before - req.After
	if span <= 0 {
		return nil
	}
	if req.BaseBefore <= 0 {
		req.BaseBefore = req.After
		req.BaseAfter = req.After - 4*span
	}
	points := req.Points
	if points <= 0 {
		points = 120
	}
	srcs := e.collect(req.Hosts)
	if len(srcs) == 0 {
		return nil
	}
	gh, tier := gridFor(e.Store, srcs[0].d.Key, req.BaseAfter, req.Before, points*5, -1)
	_ = gh
	step := gh.Step
	gHL := storage.MakeGrid(req.After, req.Before, int((span+step-1)/step), step)
	gBL := storage.MakeGrid(req.BaseAfter, req.BaseBefore, int((req.BaseBefore-req.BaseAfter+step-1)/step), step)
	out := make([]Scored, len(srcs))
	var wg sync.WaitGroup
	ch := make(chan int)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range ch {
				s := srcs[i]
				hl := e.Store.Query(s.d.Key, tier, gHL, "average")
				bl := e.Store.Query(s.d.Key, tier, gBL, "average")
				a, b := hl.Values, bl.Values
				if req.Source == "anomaly" {
					a, b = hl.Anomaly, bl.Anomaly
				}
				var score float64
				if req.Method == "volume" {
					score = volumeScore(b, a)
				} else {
					score = ks2(b, a)
				}
				def := s.c.Def()
				out[i] = Scored{Host: s.h.GUID(), Chart: def.ID, Context: def.Context, Dim: s.d.Def.Name, Score: score}
			}
		}()
	}
	for i := range srcs {
		ch <- i
	}
	close(ch)
	wg.Wait()
	res := out[:0]
	for _, s := range out {
		if s.Score > 0.0001 && !math.IsNaN(s.Score) {
			res = append(res, s)
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Score > res[j].Score })
	return res
}

func clean(x []float64) []float64 {
	out := make([]float64, 0, len(x))
	for _, v := range x {
		if !math.IsNaN(v) {
			out = append(out, v)
		}
	}
	return out
}

// ks2 is the two-sample Kolmogorov-Smirnov statistic (0..1).
func ks2(a, b []float64) float64 {
	a, b = clean(a), clean(b)
	if len(a) < 2 || len(b) < 2 {
		return 0
	}
	sort.Float64s(a)
	sort.Float64s(b)
	var i, j int
	var d float64
	na, nb := float64(len(a)), float64(len(b))
	for i < len(a) && j < len(b) {
		x := math.Min(a[i], b[j])
		for i < len(a) && a[i] <= x {
			i++
		}
		for j < len(b) && b[j] <= x {
			j++
		}
		if diff := math.Abs(float64(i)/na - float64(j)/nb); diff > d {
			d = diff
		}
	}
	return d
}

func volumeScore(base, hl []float64) float64 {
	base, hl = clean(base), clean(hl)
	if len(base) == 0 || len(hl) == 0 {
		return 0
	}
	mean := func(x []float64) float64 {
		var s float64
		for _, v := range x {
			s += v
		}
		return s / float64(len(x))
	}
	mb, mh := mean(base), mean(hl)
	den := math.Max(math.Abs(mb), math.Abs(mh))
	if den == 0 {
		return 0
	}
	return math.Abs(mh-mb) / den
}

// AnomalyAdvisor ranks dimensions by anomaly rate over a window.
func (e *Engine) AnomalyAdvisor(hosts []string, after, before int64) []Scored {
	srcs := e.collect(hosts)
	if len(srcs) == 0 || before <= after {
		return nil
	}
	g := storage.Grid{First: before, Step: before - after, N: 1}
	out := make([]Scored, len(srcs))
	var wg sync.WaitGroup
	ch := make(chan int)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range ch {
				s := srcs[i]
				tier := e.Store.ChooseTier(s.d.Key, after, before, 1)
				if before-after <= 6*3600 {
					tier = 0
				}
				r := e.Store.Query(s.d.Key, tier, g, "average")
				def := s.c.Def()
				out[i] = Scored{Host: s.h.GUID(), Chart: def.ID, Context: def.Context, Dim: s.d.Def.Name, Score: r.Anomaly[0]}
			}
		}()
	}
	for i := range srcs {
		ch <- i
	}
	close(ch)
	wg.Wait()
	res := out[:0]
	for _, s := range out {
		if s.Score > 0 && !math.IsNaN(s.Score) {
			res = append(res, s)
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Score > res[j].Score })
	return res
}
