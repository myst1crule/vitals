// Package health evaluates alert definitions against charts on every node,
// tracks alert state transitions, applies silencing rules and hands events
// to the notification dispatcher.
package health

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"vitals/internal/engine"
)

// Alert statuses (same numeric values as the classic health engine so expressions port over).
const (
	StatusRemoved       = -2
	StatusUndefined     = -1
	StatusUninitialized = 0
	StatusClear         = 1
	StatusRaised        = 2
	StatusWarning       = 3
	StatusCritical      = 4
)

// StatusName returns the display name of a status.
func StatusName(s int) string {
	switch s {
	case StatusRemoved:
		return "REMOVED"
	case StatusUndefined:
		return "UNDEFINED"
	case StatusUninitialized:
		return "UNINITIALIZED"
	case StatusClear:
		return "CLEAR"
	case StatusRaised:
		return "RAISED"
	case StatusWarning:
		return "WARNING"
	case StatusCritical:
		return "CRITICAL"
	}
	return "UNKNOWN"
}

// Def is an alert definition (applies to every chart matching On).
type Def struct {
	Name      string            `yaml:"name" json:"name"`
	On        string            `yaml:"on" json:"on"`
	Charts    string            `yaml:"charts,omitempty" json:"charts,omitempty"`
	Hosts     string            `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	Labels    map[string]string `yaml:"chart_labels,omitempty" json:"chart_labels,omitempty"`
	Lookup    string            `yaml:"lookup,omitempty" json:"lookup,omitempty"`
	Calc      string            `yaml:"calc,omitempty" json:"calc,omitempty"`
	Every     string            `yaml:"every,omitempty" json:"every,omitempty"`
	Warn      string            `yaml:"warn,omitempty" json:"warn,omitempty"`
	Crit      string            `yaml:"crit,omitempty" json:"crit,omitempty"`
	Delay     string            `yaml:"delay,omitempty" json:"delay,omitempty"`
	Repeat    string            `yaml:"repeat,omitempty" json:"repeat,omitempty"`
	Units     string            `yaml:"units,omitempty" json:"units,omitempty"`
	Summary   string            `yaml:"summary,omitempty" json:"summary,omitempty"`
	Info      string            `yaml:"info,omitempty" json:"info,omitempty"`
	Class     string            `yaml:"class,omitempty" json:"class,omitempty"`
	Type      string            `yaml:"type,omitempty" json:"type,omitempty"`
	Component string            `yaml:"component,omitempty" json:"component,omitempty"`
	To        string            `yaml:"to,omitempty" json:"to,omitempty"`
	Enabled   *bool             `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Source    string            `yaml:"-" json:"source,omitempty"`
}

// IsEnabled reports whether the definition is active.
func (d *Def) IsEnabled() bool { return d.Enabled == nil || *d.Enabled }

// Lookup describes a database lookup.
type Lookup struct {
	Method     string
	After      int64
	Before     int64
	Dims       []string
	Percentage bool
	Absolute   bool
	Unaligned  bool
}

// ParseDuration parses durations like 10s, -5m, 1h, 2d, 1w.
func ParseDuration(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "-"), "+")
	mult := int64(1)
	unit := s[len(s)-1]
	num := s
	switch unit {
	case 's':
		num = s[:len(s)-1]
	case 'm':
		mult, num = 60, s[:len(s)-1]
	case 'h':
		mult, num = 3600, s[:len(s)-1]
	case 'd':
		mult, num = 86400, s[:len(s)-1]
	case 'w':
		mult, num = 7*86400, s[:len(s)-1]
	}
	v, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return 0, fmt.Errorf("bad duration %q", s)
	}
	out := int64(v * float64(mult))
	if neg {
		out = -out
	}
	return out, nil
}

// ParseLookup parses "METHOD AFTER [at BEFORE] [unaligned] [percentage] [absolute] [of DIMS]".
func ParseLookup(s string) (*Lookup, error) {
	w := strings.Fields(s)
	if len(w) < 2 {
		return nil, fmt.Errorf("lookup needs a method and a duration")
	}
	l := &Lookup{Method: strings.ReplaceAll(w[0], "_", "-")}
	switch l.Method {
	case "average", "avg", "mean", "median":
		l.Method = "average"
	case "min", "max", "sum", "incremental-sum":
	default:
		return nil, fmt.Errorf("unsupported lookup method %q", w[0])
	}
	a, err := ParseDuration(w[1])
	if err != nil {
		return nil, err
	}
	if a > 0 {
		a = -a
	}
	l.After = a
	for i := 2; i < len(w); i++ {
		switch w[i] {
		case "at":
			if i+1 < len(w) {
				b, err := ParseDuration(w[i+1])
				if err != nil {
					return nil, err
				}
				if b > 0 {
					b = -b
				}
				l.Before = b
				i++
			}
		case "every":
			i++
		case "unaligned":
			l.Unaligned = true
		case "percentage":
			l.Percentage = true
		case "absolute", "abs":
			l.Absolute = true
		case "match-ids", "match-names", "min2max", "null2zero":
		case "of", "foreach":
			for _, d := range w[i+1:] {
				for _, p := range strings.Split(d, ",") {
					if p = strings.TrimSpace(p); p != "" {
						l.Dims = append(l.Dims, strings.Split(p, "|")...)
					}
				}
			}
			i = len(w)
		}
	}
	return l, nil
}

// simple patterns: space-separated globs, "!" negates, first match wins.
func matchPattern(pattern, s string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || pattern == "*" {
		return true
	}
	for _, p := range strings.Fields(pattern) {
		neg := strings.HasPrefix(p, "!")
		p = strings.TrimPrefix(p, "!")
		if ok, _ := path.Match(p, s); ok {
			return !neg
		}
	}
	return false
}

type compiled struct {
	def                 *Def
	lookup              *Lookup
	calc, warn, crit    *Expr
	every               int64
	up, down            int64
	repeatWarn, repCrit int64
}

// Compile validates and compiles a definition.
func CompileDef(d *Def) (*compiled, error) {
	c := &compiled{def: d, every: 10}
	if d.Name == "" || d.On == "" {
		return nil, fmt.Errorf("name and on are required")
	}
	var err error
	if d.Lookup != "" {
		if c.lookup, err = ParseLookup(d.Lookup); err != nil {
			return nil, fmt.Errorf("lookup: %w", err)
		}
	}
	for _, x := range []struct {
		src string
		dst **Expr
		nm  string
	}{{d.Calc, &c.calc, "calc"}, {d.Warn, &c.warn, "warn"}, {d.Crit, &c.crit, "crit"}} {
		if strings.TrimSpace(x.src) == "" {
			continue
		}
		if *x.dst, err = Compile(x.src); err != nil {
			return nil, fmt.Errorf("%s: %w", x.nm, err)
		}
	}
	if c.lookup == nil && c.calc == nil {
		return nil, fmt.Errorf("lookup or calc is required")
	}
	if d.Every != "" {
		if c.every, err = ParseDuration(d.Every); err != nil || c.every <= 0 {
			return nil, fmt.Errorf("every: bad duration %q", d.Every)
		}
	}
	w := strings.Fields(d.Delay)
	for i := 0; i+1 < len(w); i += 2 {
		v, err := ParseDuration(w[i+1])
		if err != nil && w[i] != "multiplier" {
			return nil, fmt.Errorf("delay: %w", err)
		}
		switch w[i] {
		case "up":
			c.up = v
		case "down":
			c.down = v
		}
	}
	w = strings.Fields(d.Repeat)
	for i := 0; i+1 < len(w); i += 2 {
		v, _ := ParseDuration(w[i+1])
		switch w[i] {
		case "warning":
			c.repeatWarn = v
		case "critical":
			c.repCrit = v
		}
	}
	return c, nil
}

// Event is an alert state transition.
type Event struct {
	ID        int64   `json:"id"`
	When      int64   `json:"when"`
	Instance  string  `json:"instance"`
	Alert     string  `json:"alert"`
	Host      string  `json:"host"`
	Hostname  string  `json:"hostname"`
	Chart     string  `json:"chart"`
	Context   string  `json:"context"`
	OldStatus string  `json:"old_status"`
	Status    string  `json:"status"`
	OldValue  float64 `json:"-"`
	Value     float64 `json:"-"`
	ValueStr  string  `json:"value"`
	Units     string  `json:"units"`
	Summary   string  `json:"summary"`
	Info      string  `json:"info"`
	Class     string  `json:"class,omitempty"`
	Type      string  `json:"type,omitempty"`
	Component string  `json:"component,omitempty"`
	To        string  `json:"to,omitempty"`
	Duration  int64   `json:"duration"` // seconds spent in the old status
	Silenced  bool    `json:"silenced,omitempty"`
	Repeat    bool    `json:"repeat,omitempty"`
	Notify    bool    `json:"notify"`
}

// Silence suppresses notifications for matching alerts.
type Silence struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Alerts    string `json:"alerts"`
	Hosts     string `json:"hosts"`
	Contexts  string `json:"contexts"`
	Severity  string `json:"severity,omitempty"` // "" | warning | critical
	Starts    int64  `json:"starts,omitempty"`
	Ends      int64  `json:"ends,omitempty"`
	Enabled   bool   `json:"enabled"`
	Comment   string `json:"comment,omitempty"`
	CreatedBy string `json:"created_by,omitempty"`
}

// Matches reports whether s silences an alert at time now.
func (s *Silence) Matches(alert, hostname, context, status string, now int64) bool {
	if !s.Enabled || (s.Starts > 0 && now < s.Starts) || (s.Ends > 0 && now > s.Ends) {
		return false
	}
	if s.Severity != "" && !strings.EqualFold(s.Severity, status) {
		return false
	}
	return matchPattern(s.Alerts, alert) && matchPattern(s.Hosts, hostname) && matchPattern(s.Contexts, context)
}

// Notifier receives events that should be delivered.
type Notifier interface {
	Notify(ev Event)
}

// Instance is an alert bound to one chart.
type Instance struct {
	ID               string
	c                *compiled
	host             *engine.Host
	chart            *engine.Chart
	Status           int
	Value            float64
	LastUpdated      int64
	LastStatusChange int64
	pending          int
	pendingSince     int64
	nextRun          int64
	lastNotified     int64
	silenced         bool
	err              string
}

// View is the API representation of an alert instance.
type View struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Host             string   `json:"host"`
	Hostname         string   `json:"hostname"`
	HostOnline       bool     `json:"host_online"`
	Chart            string   `json:"chart"`
	Context          string   `json:"context"`
	Status           string   `json:"status"`
	Value            *float64 `json:"value"`
	Units            string   `json:"units"`
	Summary          string   `json:"summary"`
	Info             string   `json:"info"`
	Class            string   `json:"class,omitempty"`
	Type             string   `json:"type,omitempty"`
	Component        string   `json:"component,omitempty"`
	LastUpdated      int64    `json:"last_updated"`
	LastStatusChange int64    `json:"last_status_change"`
	Every            int64    `json:"every"`
	Lookup           string   `json:"lookup,omitempty"`
	Calc             string   `json:"calc,omitempty"`
	Warn             string   `json:"warn,omitempty"`
	Crit             string   `json:"crit,omitempty"`
	Source           string   `json:"source,omitempty"`
	Silenced         bool     `json:"silenced"`
	Error            string   `json:"error,omitempty"`
}

// Engine runs the alerts.
type Engine struct {
	eng      *engine.Engine
	notifier Notifier
	silences func() []Silence
	logPath  string

	mu       sync.RWMutex
	defs     []*compiled
	defErrs  map[string]string
	inst     map[string]*Instance
	events   []Event
	nextID   int64
	restored map[string]restoredStatus
	rebind   bool
	reach    map[string]*Instance
}

// New creates a health engine.
func New(e *engine.Engine, dataDir string, n Notifier, silences func() []Silence) *Engine {
	os.MkdirAll(dataDir, 0o755)
	h := &Engine{eng: e, notifier: n, silences: silences, logPath: path.Join(dataDir, "alert-log.jsonl"),
		inst: map[string]*Instance{}, restored: map[string]restoredStatus{}, defErrs: map[string]string{}, reach: map[string]*Instance{}}
	h.loadLog()
	e.OnHostStatus(h.hostStatus)
	return h
}

// SetDefs replaces all definitions (later entries override earlier ones with the same name).
func (h *Engine) SetDefs(defs []*Def) {
	byName := map[string]int{}
	var list []*Def
	for _, d := range defs {
		if i, ok := byName[d.Name]; ok {
			list[i] = d
			continue
		}
		byName[d.Name] = len(list)
		list = append(list, d)
	}
	var cs []*compiled
	errs := map[string]string{}
	for _, d := range list {
		c, err := CompileDef(d)
		if err != nil {
			errs[d.Name] = err.Error()
			log.Printf("health: alert %s: %v", d.Name, err)
			continue
		}
		cs = append(cs, c)
	}
	h.mu.Lock()
	h.defs = cs
	h.defErrs = errs
	h.rebind = true
	h.mu.Unlock()
}

// Defs returns the active definitions and compile errors.
func (h *Engine) Defs() ([]*Def, map[string]string) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]*Def, len(h.defs))
	for i, c := range h.defs {
		out[i] = c.def
	}
	errs := map[string]string{}
	for k, v := range h.defErrs {
		errs[k] = v
	}
	return out, errs
}

func chartMatches(c *compiled, hostname string, ch *engine.Chart) bool {
	d := c.def
	if !d.IsEnabled() {
		return false
	}
	def := ch.Def()
	if d.On != def.Context && d.On != def.ID {
		return false
	}
	if !matchPattern(d.Charts, def.ID) || !matchPattern(d.Hosts, hostname) {
		return false
	}
	for k, v := range d.Labels {
		if !matchPattern(v, def.Labels[k]) {
			return false
		}
	}
	return true
}

func (h *Engine) bind(now int64) {
	h.mu.Lock()
	defs := h.defs
	h.rebind = false
	h.mu.Unlock()
	seen := map[string]bool{}
	var added []*Instance
	for _, host := range h.eng.Hosts() {
		hn := host.Info().Hostname
		for _, ch := range host.Charts() {
			for _, c := range defs {
				if !chartMatches(c, hn, ch) {
					continue
				}
				id := host.GUID() + "|" + ch.Def().ID + "|" + c.def.Name
				seen[id] = true
				h.mu.RLock()
				in := h.inst[id]
				h.mu.RUnlock()
				if in != nil {
					in.c, in.chart = c, ch
					continue
				}
				in = &Instance{ID: id, c: c, host: host, chart: ch, Status: StatusUninitialized, Value: math.NaN(), pending: StatusUninitialized,
					nextRun: now + int64(len(added)%10)}
				if r, ok := h.restored[id]; ok {
					in.Status, in.pending, in.LastStatusChange = r.status, r.status, r.since
				}
				added = append(added, in)
			}
		}
	}
	h.mu.Lock()
	for _, in := range added {
		h.inst[in.ID] = in
	}
	var removed []*Instance
	for id, in := range h.inst {
		if !seen[id] {
			delete(h.inst, id)
			removed = append(removed, in)
		}
	}
	h.mu.Unlock()
	for _, in := range removed {
		if in.Status == StatusWarning || in.Status == StatusCritical {
			h.transition(in, StatusRemoved, now, false)
		}
	}
}

// Run evaluates alerts until stop is closed.
func (h *Engine) Run(stop <-chan struct{}) {
	tk := time.NewTicker(time.Second)
	defer tk.Stop()
	var lastBind int64
	for {
		select {
		case <-stop:
			return
		case <-tk.C:
		}
		now := time.Now().Unix()
		h.mu.RLock()
		rb := h.rebind
		h.mu.RUnlock()
		if rb || now-lastBind >= 10 {
			h.bind(now)
			lastBind = now
		}
		h.mu.RLock()
		due := make([]*Instance, 0, 64)
		for _, in := range h.inst {
			if in.nextRun <= now {
				due = append(due, in)
			}
		}
		h.mu.RUnlock()
		for _, in := range due {
			h.evaluate(in, now)
		}
		h.checkReachability(now)
	}
}

func (h *Engine) resolver(in *Instance, this float64, now int64) Resolver {
	info := in.host.Info()
	vals := in.chart.LastValues()
	dimsByName := map[string]float64{}
	for _, d := range in.chart.Dims() {
		dimsByName[d.Def.Name] = vals[d.Def.ID]
	}
	return func(name string) (float64, bool) {
		switch name {
		case "this":
			return this, true
		case "status":
			return float64(in.Status), true
		case "REMOVED":
			return StatusRemoved, true
		case "UNDEFINED":
			return StatusUndefined, true
		case "UNINITIALIZED":
			return StatusUninitialized, true
		case "CLEAR":
			return StatusClear, true
		case "RAISED":
			return StatusRaised, true
		case "WARNING":
			return StatusWarning, true
		case "CRITICAL":
			return StatusCritical, true
		case "now":
			return float64(now), true
		case "update_every":
			return float64(in.chart.Def().UpdateEvery), true
		case "last_collected_t":
			return float64(in.chart.LastT()), true
		case "active_processors", "cores":
			return float64(info.Cores), true
		case "ram_total":
			return float64(info.RAMBytes) / (1 << 20), true
		}
		if v, ok := vals[name]; ok {
			return v, true
		}
		if v, ok := dimsByName[name]; ok {
			return v, true
		}
		// variables set by collectors (VARIABLE in the plugin protocol)
		if v, ok := in.chart.Var(name); ok {
			return v, true
		}
		if v, ok := in.host.Var(name); ok {
			return v, true
		}
		// another alert on this chart, or on the host
		h.mu.RLock()
		other := h.inst[in.host.GUID()+"|"+in.chart.Def().ID+"|"+name]
		if other == nil {
			for _, o := range h.inst {
				if o.host == in.host && o.c.def.Name == name {
					other = o
					break
				}
			}
		}
		h.mu.RUnlock()
		if other != nil && other != in {
			return other.Value, true
		}
		// chart.dimension on the same host
		if i := strings.LastIndexByte(name, '.'); i > 0 {
			if ch := in.host.Chart(name[:i]); ch != nil {
				lv := ch.LastValues()
				if v, ok := lv[name[i+1:]]; ok {
					return v, true
				}
				for _, d := range ch.Dims() {
					if d.Def.Name == name[i+1:] {
						return lv[d.Def.ID], true
					}
				}
			}
		}
		return math.NaN(), false
	}
}

// Evaluate computes an instance's value and new status (no side effects).
func (h *Engine) compute(in *Instance, now int64) (float64, int, string) {
	c := in.c
	this := math.NaN()
	if c.lookup != nil {
		l := c.lookup
		v, ok := in.chart.Lookup(engine.LookupOptions{Method: l.Method, After: l.After, Before: l.Before, Dims: l.Dims, Percentage: l.Percentage, Absolute: l.Absolute, Unaligned: l.Unaligned})
		if ok {
			this = v
		}
	}
	r := h.resolver(in, this, now)
	if c.calc != nil {
		v, err := c.calc.Eval(r)
		if err != nil {
			return math.NaN(), StatusUndefined, err.Error()
		}
		this = v
		r = h.resolver(in, this, now)
	}
	if math.IsNaN(this) || math.IsInf(this, 0) {
		return this, StatusUndefined, ""
	}
	if c.warn == nil && c.crit == nil {
		return this, StatusClear, ""
	}
	status := StatusClear
	if c.crit != nil {
		v, err := c.crit.Eval(r)
		if err != nil {
			return this, StatusUndefined, "crit: " + err.Error()
		}
		if v != 0 && !math.IsNaN(v) {
			return this, StatusCritical, ""
		}
	}
	if c.warn != nil {
		v, err := c.warn.Eval(r)
		if err != nil {
			return this, StatusUndefined, "warn: " + err.Error()
		}
		if v != 0 && !math.IsNaN(v) {
			status = StatusWarning
		}
	}
	return this, status, ""
}

func severity(s int) int {
	if s < StatusClear {
		return 0
	}
	return s
}

func (h *Engine) evaluate(in *Instance, now int64) {
	in.nextRun = now + in.c.every
	if !in.host.Local && !in.host.Online() {
		return // keep the last known state of disconnected nodes
	}
	v, st, errMsg := h.compute(in, now)
	h.mu.Lock()
	in.Value, in.LastUpdated, in.err = v, now, errMsg
	cur := in.Status
	h.mu.Unlock()
	if st == cur {
		in.pending = cur
		if (cur == StatusWarning && in.c.repeatWarn > 0 && now-in.lastNotified >= in.c.repeatWarn) ||
			(cur == StatusCritical && in.c.repCrit > 0 && now-in.lastNotified >= in.c.repCrit) {
			h.emit(in, cur, cur, now, true, now-in.LastStatusChange)
		}
		return
	}
	if in.pending != st {
		in.pending, in.pendingSince = st, now
	}
	delay := in.c.down
	if severity(st) > severity(cur) {
		delay = in.c.up
	}
	if st == StatusUndefined || cur == StatusUninitialized {
		delay = 0
	}
	if now-in.pendingSince >= delay {
		h.transition(in, st, now, true)
	}
}

func (h *Engine) transition(in *Instance, st int, now int64, keep bool) {
	h.mu.Lock()
	old := in.Status
	in.Status = st
	in.pending = st
	var dur int64
	if in.LastStatusChange > 0 {
		dur = now - in.LastStatusChange
	}
	in.LastStatusChange = now
	h.mu.Unlock()
	h.emit(in, old, st, now, false, dur)
}

func fmtValue(v float64, units string) string {
	if math.IsNaN(v) {
		return "-"
	}
	s := strconv.FormatFloat(v, 'f', 2, 64)
	s = strings.TrimSuffix(strings.TrimSuffix(s, "0"), ".0")
	if strings.HasSuffix(s, ".") {
		s = strings.TrimSuffix(s, ".")
	}
	if units == "%" || units == "percentage" {
		return s + "%"
	}
	if units != "" {
		return s + " " + units
	}
	return s
}

func (h *Engine) emit(in *Instance, old, st int, now int64, repeat bool, dur int64) {
	d := in.c.def
	info := in.host.Info()
	def := in.chart.Def()
	units := d.Units
	if units == "" {
		units = def.Units
	}
	h.mu.Lock()
	h.nextID++
	ev := Event{ID: h.nextID, When: now, Instance: in.ID, Alert: d.Name, Host: info.GUID, Hostname: info.Hostname, Chart: def.ID, Context: def.Context,
		OldStatus: StatusName(old), Status: StatusName(st), Value: in.Value, ValueStr: fmtValue(in.Value, units), Units: units,
		Summary: expand(d.Summary, in, def.ID), Info: expand(d.Info, in, def.ID), Class: d.Class, Type: d.Type, Component: d.Component, To: d.To, Repeat: repeat}
	ev.Duration = dur
	h.mu.Unlock()
	if ev.Summary == "" {
		ev.Summary = d.Name
	}
	// notify on raised alerts and on recoveries
	ev.Notify = st == StatusWarning || st == StatusCritical || ((st == StatusClear || st == StatusRemoved) && (old == StatusWarning || old == StatusCritical))
	if ev.Notify && h.silences != nil {
		for _, s := range h.silences() {
			if s.Matches(d.Name, info.Hostname, def.Context, ev.Status, now) || (st == StatusClear && s.Matches(d.Name, info.Hostname, def.Context, ev.OldStatus, now)) {
				ev.Silenced = true
				break
			}
		}
	}
	in.silenced = ev.Silenced
	if !repeat || ev.Notify {
		h.record(ev)
	}
	if ev.Notify && !ev.Silenced && h.notifier != nil {
		in.lastNotified = now
		h.notifier.Notify(ev)
	}
}

func expand(s string, in *Instance, chart string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	r := strings.NewReplacer("${label:", "${", "${chart}", chart, "${host}", in.host.Info().Hostname, "${alert}", in.c.def.Name)
	s = r.Replace(s)
	def := in.chart.Def()
	for k, v := range def.Labels {
		s = strings.ReplaceAll(s, "${"+k+"}", v)
	}
	return s
}

// ---- node reachability (synthetic alert) ----

func (h *Engine) hostStatus(host *engine.Host, online bool) {
	if host.Local {
		return
	}
	h.mu.Lock()
	in := h.reach[host.GUID()]
	if in == nil {
		in = &Instance{ID: host.GUID() + "|node|node_reachability", host: host, Status: StatusClear, pending: StatusClear,
			c: &compiled{def: &Def{Name: "node_reachability", On: "node", Summary: "Node connectivity", Info: "Streaming connection between the node and this parent", Class: "Errors", Type: "Reachability"}}}
		h.reach[host.GUID()] = in
	}
	if online {
		in.pending, in.pendingSince = StatusClear, time.Now().Unix()
	} else {
		in.pending, in.pendingSince = StatusCritical, time.Now().Unix()
	}
	h.mu.Unlock()
}

// checkReachability raises "node unreachable" after a grace period.
func (h *Engine) checkReachability(now int64) {
	h.mu.RLock()
	var todo []*Instance
	for _, in := range h.reach {
		if in.pending != in.Status && now-in.pendingSince >= 30 {
			todo = append(todo, in)
		}
	}
	h.mu.RUnlock()
	for _, in := range todo {
		h.mu.Lock()
		old := in.Status
		in.Status = in.pending
		in.LastStatusChange = now
		in.Value = map[bool]float64{true: 1, false: 0}[in.Status == StatusClear]
		h.mu.Unlock()
		info := in.host.Info()
		ev := Event{When: now, Instance: in.ID, Alert: "node_reachability", Host: info.GUID, Hostname: info.Hostname, Chart: "node", Context: "node",
			OldStatus: StatusName(old), Status: StatusName(in.Status), Summary: "Node " + info.Hostname + map[bool]string{true: " is reachable again", false: " is unreachable"}[in.Status == StatusClear],
			Info: "Streaming connection between the node and this parent", ValueStr: map[bool]string{true: "online", false: "offline"}[in.Status == StatusClear], Class: "Errors", Type: "Reachability", Notify: true}
		h.mu.Lock()
		h.nextID++
		ev.ID = h.nextID
		h.mu.Unlock()
		if h.silences != nil {
			for _, s := range h.silences() {
				if s.Matches(ev.Alert, info.Hostname, "node", "CRITICAL", now) {
					ev.Silenced = true
				}
			}
		}
		h.record(ev)
		if !ev.Silenced && h.notifier != nil {
			h.notifier.Notify(ev)
		}
	}
}

// ---- log ----

func (h *Engine) record(ev Event) {
	h.mu.Lock()
	h.events = append(h.events, ev)
	if len(h.events) > 10000 {
		h.events = append([]Event(nil), h.events[len(h.events)-5000:]...)
	}
	h.mu.Unlock()
	f, err := os.OpenFile(h.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(ev)
	f.Write(append(b, '\n'))
	if st, err := f.Stat(); err == nil && st.Size() > 20<<20 {
		h.compactLog()
	}
}

func (h *Engine) compactLog() {
	h.mu.RLock()
	evs := append([]Event(nil), h.events...)
	h.mu.RUnlock()
	tmp := h.logPath + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	w := bufio.NewWriter(f)
	for _, ev := range evs {
		b, _ := json.Marshal(ev)
		w.Write(append(b, '\n'))
	}
	w.Flush()
	f.Close()
	os.Rename(tmp, h.logPath)
}

func (h *Engine) loadLog() {
	f, err := os.Open(h.logPath)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		var ev Event
		if json.Unmarshal(sc.Bytes(), &ev) == nil {
			h.events = append(h.events, ev)
			if ev.ID > h.nextID {
				h.nextID = ev.ID
			}
		}
	}
	if len(h.events) > 10000 {
		h.events = h.events[len(h.events)-10000:]
	}
	for _, ev := range h.events {
		for s := StatusRemoved; s <= StatusCritical; s++ {
			if StatusName(s) == ev.Status {
				h.restored[ev.Instance] = restoredStatus{s, ev.When}
			}
		}
	}
}

// restoredStatus is an instance's last logged status, applied when it is re-created after a restart.
type restoredStatus struct {
	status int
	since  int64
}

// Log returns events with id > after, newest last.
func (h *Engine) Log(after int64, limit int, host string) []Event {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []Event
	for i := len(h.events) - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
		ev := h.events[i]
		if ev.ID <= after {
			break
		}
		if host != "" && ev.Host != host && ev.Hostname != host {
			continue
		}
		out = append(out, ev)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func (h *Engine) view(in *Instance) View {
	d := in.c.def
	v := View{ID: in.ID, Name: d.Name, Host: in.host.GUID(), Hostname: in.host.Info().Hostname, HostOnline: in.host.Local || in.host.Online(),
		Status: StatusName(in.Status), Summary: d.Summary, Info: d.Info, Class: d.Class, Type: d.Type, Component: d.Component,
		LastUpdated: in.LastUpdated, LastStatusChange: in.LastStatusChange, Every: in.c.every, Lookup: d.Lookup, Calc: d.Calc, Warn: d.Warn, Crit: d.Crit,
		Source: d.Source, Silenced: in.silenced, Error: in.err, Units: d.Units}
	if in.chart != nil {
		def := in.chart.Def()
		v.Chart, v.Context = def.ID, def.Context
		if v.Units == "" {
			v.Units = def.Units
		}
		v.Summary = expand(d.Summary, in, def.ID)
		v.Info = expand(d.Info, in, def.ID)
	} else {
		v.Chart, v.Context = "node", "node"
	}
	if !math.IsNaN(in.Value) && !math.IsInf(in.Value, 0) {
		val := in.Value
		v.Value = &val
	}
	return v
}

// Instances returns alert views, optionally only raised ones.
func (h *Engine) Instances(host string, raisedOnly bool) []View {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []View
	add := func(in *Instance) {
		if host != "" && in.host.GUID() != host {
			return
		}
		if raisedOnly && in.Status != StatusWarning && in.Status != StatusCritical {
			return
		}
		out = append(out, h.view(in))
	}
	for _, in := range h.inst {
		add(in)
	}
	for _, in := range h.reach {
		add(in)
	}
	sort.Slice(out, func(i, j int) bool {
		si, sj := statusRank(out[i].Status), statusRank(out[j].Status)
		if si != sj {
			return si > sj
		}
		if out[i].Hostname != out[j].Hostname {
			return out[i].Hostname < out[j].Hostname
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func statusRank(s string) int {
	switch s {
	case "CRITICAL":
		return 4
	case "WARNING":
		return 3
	case "CLEAR":
		return 1
	}
	return 0
}

// Counts returns raised alert counts per host GUID.
func (h *Engine) Counts() map[string][2]int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := map[string][2]int{}
	for _, m := range []map[string]*Instance{h.inst, h.reach} {
		for _, in := range m {
			c := out[in.host.GUID()]
			if in.Status == StatusCritical {
				c[1]++
			} else if in.Status == StatusWarning {
				c[0]++
			}
			out[in.host.GUID()] = c
		}
	}
	return out
}

// TestResult is the outcome of evaluating a draft definition.
type TestResult struct {
	Host   string   `json:"host"`
	Chart  string   `json:"chart"`
	Value  *float64 `json:"value"`
	Status string   `json:"status"`
	Error  string   `json:"error,omitempty"`
}

// Test evaluates a draft definition against all matching charts.
func (h *Engine) Test(d *Def) ([]TestResult, error) {
	c, err := CompileDef(d)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	var out []TestResult
	for _, host := range h.eng.Hosts() {
		hn := host.Info().Hostname
		for _, ch := range host.Charts() {
			if !chartMatches(c, hn, ch) {
				continue
			}
			in := &Instance{c: c, host: host, chart: ch, Status: StatusClear}
			v, st, e := h.compute(in, now)
			r := TestResult{Host: hn, Chart: ch.Def().ID, Status: StatusName(st), Error: e}
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				r.Value = &v
			}
			out = append(out, r)
			if len(out) >= 200 {
				return out, nil
			}
		}
	}
	return out, nil
}
