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
	"vitals/internal/model"
	"vitals/internal/pattern"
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
	Name string `yaml:"name" json:"name"`
	On   string `yaml:"on" json:"on"`
	// Kind is "alarm" (On names a chart id), "template" (On names a context)
	// or empty (either), as in Netdata's health.d files.
	Kind       string            `yaml:"kind,omitempty" json:"kind,omitempty"`
	Charts     string            `yaml:"charts,omitempty" json:"charts,omitempty"`
	Hosts      string            `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	OS         string            `yaml:"os,omitempty" json:"os,omitempty"`
	Plugin     string            `yaml:"plugin,omitempty" json:"plugin,omitempty"`
	Module     string            `yaml:"module,omitempty" json:"module,omitempty"`
	Labels     map[string]string `yaml:"chart_labels,omitempty" json:"chart_labels,omitempty"`
	HostLabels map[string]string `yaml:"host_labels,omitempty" json:"host_labels,omitempty"`
	Families   string            `yaml:"families,omitempty" json:"families,omitempty"` // accepted, not used (as in Netdata 2)
	Lookup     string            `yaml:"lookup,omitempty" json:"lookup,omitempty"`
	Calc       string            `yaml:"calc,omitempty" json:"calc,omitempty"`
	Every      string            `yaml:"every,omitempty" json:"every,omitempty"`
	Green      string            `yaml:"green,omitempty" json:"green,omitempty"`
	Red        string            `yaml:"red,omitempty" json:"red,omitempty"`
	Warn       string            `yaml:"warn,omitempty" json:"warn,omitempty"`
	Crit       string            `yaml:"crit,omitempty" json:"crit,omitempty"`
	Delay      string            `yaml:"delay,omitempty" json:"delay,omitempty"`
	Repeat     string            `yaml:"repeat,omitempty" json:"repeat,omitempty"`
	Options    string            `yaml:"options,omitempty" json:"options,omitempty"`
	Units      string            `yaml:"units,omitempty" json:"units,omitempty"`
	Summary    string            `yaml:"summary,omitempty" json:"summary,omitempty"`
	Info       string            `yaml:"info,omitempty" json:"info,omitempty"`
	Class      string            `yaml:"class,omitempty" json:"class,omitempty"`
	Type       string            `yaml:"type,omitempty" json:"type,omitempty"`
	Component  string            `yaml:"component,omitempty" json:"component,omitempty"`
	To         string            `yaml:"to,omitempty" json:"to,omitempty"`
	Exec       string            `yaml:"exec,omitempty" json:"exec,omitempty"` // accepted, not run: Vitals delivers notifications itself
	Enabled    *bool             `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Source     string            `yaml:"-" json:"source,omitempty"`
}

// IsEnabled reports whether the definition is active.
func (d *Def) IsEnabled() bool { return d.Enabled == nil || *d.Enabled }

// Key identifies a definition: definitions that share a name but apply to
// different charts or operating systems are distinct, later ones with the
// same key replace earlier ones.
func (d *Def) Key() string {
	return d.Name + "\x00" + d.On + "\x00" + d.OS + "\x00" + labelsString(d.HostLabels)
}

func labelsString(m map[string]string) string {
	return labelRules(m).String()
}

func labelRules(m map[string]string) pattern.Labels {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(pattern.Labels, 0, len(keys))
	for _, k := range keys {
		out = append(out, pattern.LabelRule{Key: k, Pattern: m[k]})
	}
	return out
}

// Lookup describes a database lookup.
type Lookup struct {
	Method       string
	Param        float64
	CountIf      string
	CountIfValue float64
	After        int64
	Before       int64
	Every        int64
	Dims         []string
	Foreach      bool // one alert per selected dimension
	Percentage   bool
	Absolute     bool
	Unaligned    bool
	AnomalyBit   bool
	MatchIDs     bool
	MatchNames   bool
	Null2Zero    bool
}

// ParseDuration parses durations like 10s, -5m, 1h, 2d, 1w, 1h30m or a bare number of seconds.
func ParseDuration(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "-"), "+")
	var total float64
	rest := s
	for rest != "" {
		i := 0
		for i < len(rest) && (rest[i] >= '0' && rest[i] <= '9' || rest[i] == '.') {
			i++
		}
		if i == 0 {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		v, err := strconv.ParseFloat(rest[:i], 64)
		if err != nil {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		rest = rest[i:]
		j := 0
		for j < len(rest) && (rest[j] < '0' || rest[j] > '9') && rest[j] != '.' {
			j++
		}
		mult := 1.0
		switch rest[:j] {
		case "", "s", "sec", "secs":
		case "ms":
			mult = 0.001
		case "m", "min", "mins":
			mult = 60
		case "h", "hour", "hours":
			mult = 3600
		case "d", "day", "days":
			mult = 86400
		case "w", "week", "weeks":
			mult = 7 * 86400
		case "mo", "month", "months":
			mult = 30 * 86400
		case "y", "year", "years":
			mult = 365 * 86400
		default:
			return 0, fmt.Errorf("bad duration %q", s)
		}
		total += v * mult
		rest = rest[j:]
	}
	out := int64(total)
	if neg {
		out = -out
	}
	return out, nil
}

// parseMethod splits methods like "percentile95", "trimmed-mean5" or "countif(!=1)".
func parseMethod(l *Lookup, m string) error {
	m = strings.ToLower(strings.ReplaceAll(m, "_", "-"))
	arg := ""
	if i := strings.IndexByte(m, '('); i > 0 && strings.HasSuffix(m, ")") {
		m, arg = m[:i], m[i+1:len(m)-1]
	}
	for _, p := range []string{"percentile", "trimmed-mean", "trimmed-median"} {
		if strings.HasPrefix(m, p) && len(m) > len(p) {
			arg, m = m[len(p):], p
		}
	}
	switch m {
	case "average", "avg", "mean":
		l.Method = "average"
	case "median", "trimmed-median":
		l.Method = "median"
	case "min", "max", "sum", "incremental-sum", "stddev", "cv", "extremes", "ses", "des":
		l.Method = m
	case "ema":
		l.Method = "ses"
	case "percentile", "trimmed-mean":
		l.Method = m
		if arg != "" {
			v, err := strconv.ParseFloat(arg, 64)
			if err != nil || v <= 0 || v >= 100 {
				return fmt.Errorf("bad %s parameter %q", m, arg)
			}
			l.Param = v
		}
	case "countif":
		l.Method = m
		arg = strings.TrimSpace(arg)
		if arg == "" {
			l.CountIf, l.CountIfValue = "!=", 0
			break
		}
		op := ""
		for _, o := range []string{">=", "<=", "!=", "<>", "==", ">", "<", "=", "!"} {
			if strings.HasPrefix(arg, o) {
				op = o
				break
			}
		}
		val := strings.TrimSpace(arg[len(op):])
		switch op {
		case "":
			op = "=="
		case "!":
			op = "!="
		case "=":
			op = "=="
		case "<>":
			op = "!="
		}
		v, err := strconv.ParseFloat(val, 64)
		if err != nil {
			return fmt.Errorf("bad countif condition %q", arg)
		}
		l.CountIf, l.CountIfValue = op, v
	default:
		return fmt.Errorf("unsupported lookup method %q", m)
	}
	return nil
}

// ParseLookup parses Netdata's lookup line:
//
//	METHOD AFTER [at BEFORE] [every DURATION] [OPTIONS] [of|foreach DIMENSIONS]
//
// DIMENSIONS is the rest of the line, separated by commas or pipes; each one
// is a simple pattern and may contain spaces.
func ParseLookup(s string) (*Lookup, error) {
	type tok struct {
		w   string
		end int
	}
	var toks []tok
	for i := 0; i < len(s); {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		j := i
		for j < len(s) && s[j] != ' ' && s[j] != '\t' {
			j++
		}
		if j > i {
			toks = append(toks, tok{s[i:j], j})
		}
		i = j
	}
	if len(toks) < 2 {
		return nil, fmt.Errorf("lookup needs a method and a duration")
	}
	l := &Lookup{}
	if err := parseMethod(l, toks[0].w); err != nil {
		return nil, err
	}
	a, err := ParseDuration(toks[1].w)
	if err != nil {
		return nil, err
	}
	if a > 0 {
		a = -a
	}
	if a == 0 {
		return nil, fmt.Errorf("lookup duration must not be zero")
	}
	l.After = a
	for i := 2; i < len(toks); i++ {
		switch strings.ToLower(toks[i].w) {
		case "at", "every":
			if i+1 >= len(toks) {
				return nil, fmt.Errorf("%s needs a duration", toks[i].w)
			}
			v, err := ParseDuration(toks[i+1].w)
			if err != nil {
				return nil, err
			}
			if toks[i].w == "at" {
				if v > 0 {
					v = -v
				}
				l.Before = v
			} else {
				if v < 0 {
					v = -v
				}
				l.Every = v
			}
			i++
		case "unaligned":
			l.Unaligned = true
		case "percentage", "percent":
			l.Percentage = true
		case "absolute", "abs", "absolute-sum":
			l.Absolute = true
		case "anomaly-bit":
			l.AnomalyBit = true
		case "match-ids", "match_ids":
			l.MatchIDs = true
		case "match-names", "match_names":
			l.MatchNames = true
		case "null2zero":
			l.Null2Zero = true
		case "min2max", "raw", "natural-points", "virtual-points":
		case "of", "foreach":
			l.Foreach = toks[i].w == "foreach"
			for _, p := range strings.FieldsFunc(s[toks[i].end:], func(r rune) bool { return r == ',' || r == '|' }) {
				if p = strings.TrimSpace(p); p != "" {
					l.Dims = append(l.Dims, p)
				}
			}
			i = len(toks)
		default:
			return nil, fmt.Errorf("unknown lookup option %q", toks[i].w)
		}
	}
	if l.Foreach && len(l.Dims) == 0 {
		return nil, fmt.Errorf("foreach needs dimensions")
	}
	return l, nil
}

// options returns the engine options for this lookup.
func (l *Lookup) options(dims []string) engine.LookupOptions {
	if dims == nil {
		dims = l.Dims
	}
	return engine.LookupOptions{Method: l.Method, Param: l.Param, After: l.After, Before: l.Before, Dims: dims,
		MatchIDs: l.MatchIDs, MatchNames: l.MatchNames, Percentage: l.Percentage, Absolute: l.Absolute,
		Unaligned: l.Unaligned, AnomalyBit: l.AnomalyBit, CountIf: l.CountIf, CountIfValue: l.CountIfValue, Null2Zero: l.Null2Zero}
}

// matchPattern matches a simple pattern; an empty pattern matches everything.
func matchPattern(p, s string) bool {
	p = strings.TrimSpace(p)
	if p == "" || p == "*" {
		return true
	}
	return pattern.Match(p, s)
}

type compiled struct {
	def                     *Def
	lookup                  *Lookup
	calc, warn, crit        *Expr
	every                   int64
	up, down, maxDelay      int64
	multiplier              float64
	repeatWarn, repCrit     int64
	green, red              float64
	noClear, silent         bool
	chartLabels, hostLabels pattern.Labels
}

// CompileDef validates and compiles a definition.
func CompileDef(d *Def) (*compiled, error) {
	c := &compiled{def: d, every: 10, multiplier: 1, green: math.NaN(), red: math.NaN()}
	if d.Name == "" || d.On == "" {
		return nil, fmt.Errorf("name and on are required")
	}
	switch d.Kind {
	case "", "alarm", "template":
	default:
		return nil, fmt.Errorf("kind must be alarm or template")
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
	if c.lookup == nil && c.calc == nil && c.warn == nil && c.crit == nil {
		return nil, fmt.Errorf("lookup, calc, warn or crit is required")
	}
	if d.Every != "" {
		if c.every, err = ParseDuration(d.Every); err != nil || c.every <= 0 {
			return nil, fmt.Errorf("every: bad duration %q", d.Every)
		}
	} else if c.lookup != nil && c.lookup.Every > 0 {
		c.every = c.lookup.Every
	}
	for _, x := range []struct {
		src string
		dst *float64
		nm  string
	}{{d.Green, &c.green, "green"}, {d.Red, &c.red, "red"}} {
		if v := strings.TrimSpace(x.src); v != "" {
			if *x.dst, err = strconv.ParseFloat(v, 64); err != nil {
				return nil, fmt.Errorf("%s: not a number", x.nm)
			}
		}
	}
	w := strings.Fields(d.Delay)
	for i := 0; i < len(w); i += 2 {
		if i+1 >= len(w) {
			return nil, fmt.Errorf("delay: %s needs a value", w[i])
		}
		if w[i] == "multiplier" {
			if c.multiplier, err = strconv.ParseFloat(w[i+1], 64); err != nil || c.multiplier < 1 {
				return nil, fmt.Errorf("delay: bad multiplier %q", w[i+1])
			}
			continue
		}
		v, err := ParseDuration(w[i+1])
		if err != nil || v < 0 {
			return nil, fmt.Errorf("delay: bad duration %q", w[i+1])
		}
		switch w[i] {
		case "up":
			c.up = v
		case "down":
			c.down = v
		case "max":
			c.maxDelay = v
		default:
			return nil, fmt.Errorf("delay: unknown keyword %q", w[i])
		}
	}
	if c.maxDelay == 0 {
		c.maxDelay = int64(float64(max(c.up, c.down)) * c.multiplier)
	}
	w = strings.Fields(d.Repeat)
	for i := 0; i < len(w); i++ {
		switch w[i] {
		case "off":
			c.repeatWarn, c.repCrit = 0, 0
		case "warning", "critical":
			if i+1 >= len(w) {
				return nil, fmt.Errorf("repeat: %s needs a duration", w[i])
			}
			v, err := ParseDuration(w[i+1])
			if err != nil || v < 0 {
				return nil, fmt.Errorf("repeat: bad duration %q", w[i+1])
			}
			if w[i] == "warning" {
				c.repeatWarn = v
			} else {
				c.repCrit = v
			}
			i++
		default:
			return nil, fmt.Errorf("repeat: unknown keyword %q", w[i])
		}
	}
	for _, o := range strings.Fields(d.Options) {
		switch o {
		case "no-clear-notification":
			c.noClear = true
		default:
			return nil, fmt.Errorf("options: unknown option %q", o)
		}
	}
	for _, t := range strings.Fields(d.To) {
		if t == "silent" {
			c.silent = true
		}
	}
	c.chartLabels = labelRules(d.Labels)
	c.hostLabels = labelRules(d.HostLabels)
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
	// DelayUntil is when the notification for this change is due (hysteresis).
	DelayUntil int64 `json:"delay_until,omitempty"`
	Silenced   bool  `json:"silenced,omitempty"`
	Repeat     bool  `json:"repeat,omitempty"`
	Notify     bool  `json:"notify"`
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
	dim              string // foreach: the dimension this instance watches
	name             string // alert name (with the dimension for foreach alerts)
	// notification hysteresis (Netdata's delay up/down/multiplier/max)
	curUp, curDown int64
	delayUntil     int64
	queued         *Event // change waiting for its delay to expire
	notified       int    // last status a notification was decided for
}

// Name returns the alert's name.
func (in *Instance) Name() string {
	if in.name != "" {
		return in.name
	}
	return in.c.def.Name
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

// SetDefs replaces all definitions (later entries override earlier ones with the same Key).
func (h *Engine) SetDefs(defs []*Def) {
	byKey := map[string]int{}
	var list []*Def
	for _, d := range defs {
		if i, ok := byKey[d.Key()]; ok {
			list[i] = d
			continue
		}
		byKey[d.Key()] = len(list)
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

// HostLabels returns a node's labels as alert "host labels" filters see
// them, including _hostname and, for real nodes, _os.
func HostLabels(info model.HostInfo) map[string]string {
	out := make(map[string]string, len(info.Labels)+2)
	for k, v := range info.Labels {
		out[k] = v
	}
	if _, ok := out["_hostname"]; !ok {
		out["_hostname"] = info.Hostname
	}
	if _, ok := out["_os"]; !ok && out["_virtual_node"] != "true" {
		out["_os"] = osFamily(info)
	}
	return out
}

// osFamily maps a node's OS to Netdata's _os values (linux, freebsd, macos, windows).
func osFamily(info model.HostInfo) string {
	s := strings.ToLower(info.OS + " " + info.Kernel)
	switch {
	case strings.Contains(s, "freebsd"):
		return "freebsd"
	case strings.Contains(s, "darwin"), strings.Contains(s, "mac"):
		return "macos"
	case strings.Contains(s, "windows"):
		return "windows"
	}
	return "linux"
}

func hostMatches(c *compiled, info model.HostInfo, hl map[string]string) bool {
	d := c.def
	if !d.IsEnabled() || !matchPattern(d.Hosts, info.Hostname) {
		return false
	}
	if d.OS != "" && !pattern.Match(d.OS, hl["_os"]) {
		return false
	}
	return c.hostLabels.Match(hl)
}

func chartMatches(c *compiled, ch *engine.Chart) bool {
	d := c.def
	def := ch.Def()
	switch d.Kind {
	case "alarm":
		if d.On != def.ID {
			return false
		}
	case "template":
		if d.On != def.Context {
			return false
		}
	default:
		if d.On != def.Context && d.On != def.ID {
			return false
		}
	}
	if !matchPattern(d.Charts, def.ID) {
		return false
	}
	if d.Plugin != "" && !pattern.Match(d.Plugin, chartLabel(def, "_collect_plugin")) {
		return false
	}
	if d.Module != "" && !pattern.Match(d.Module, chartLabel(def, "_collect_module")) {
		return false
	}
	return c.chartLabels.Match(def.Labels)
}

func chartLabel(def *model.ChartDef, k string) string {
	if v, ok := def.Labels[k]; ok {
		return v
	}
	switch k {
	case "_collect_plugin":
		return def.Plugin
	case "_collect_module":
		return def.Module
	}
	return ""
}

// targets lists the instances a definition creates on a chart: one, or one
// per selected dimension for foreach lookups.
func targets(c *compiled, ch *engine.Chart) []string {
	if c.lookup == nil || !c.lookup.Foreach {
		return []string{""}
	}
	o := c.lookup.options(nil)
	var out []string
	for _, d := range ch.Dims() {
		if o.Selects(d) {
			out = append(out, d.Def.ID)
		}
	}
	return out
}

func (h *Engine) bind(now int64) {
	h.mu.Lock()
	defs := h.defs
	h.rebind = false
	h.mu.Unlock()
	seen := map[string]bool{}
	var added []*Instance
	for _, host := range h.eng.Hosts() {
		info := host.Info()
		hl := HostLabels(info)
		var hdefs []*compiled
		for _, c := range defs {
			if hostMatches(c, info, hl) {
				hdefs = append(hdefs, c)
			}
		}
		if len(hdefs) == 0 {
			continue
		}
		for _, ch := range host.Charts() {
			for _, c := range hdefs {
				if !chartMatches(c, ch) {
					continue
				}
				for _, dim := range targets(c, ch) {
					name := c.def.Name
					if dim != "" {
						name += "_" + dim
					}
					id := host.GUID() + "|" + ch.Def().ID + "|" + name
					if seen[id] {
						continue // an earlier definition (an OS variant) already owns it
					}
					seen[id] = true
					h.mu.RLock()
					in := h.inst[id]
					h.mu.RUnlock()
					if in != nil {
						h.mu.Lock()
						in.c, in.chart = c, ch
						h.mu.Unlock()
						continue
					}
					in = &Instance{ID: id, c: c, host: host, chart: ch, Status: StatusUninitialized, Value: math.NaN(), pending: StatusUninitialized,
						nextRun: now + int64(len(added)%10), dim: dim, notified: StatusUninitialized}
					if dim != "" {
						in.name = name
					}
					if r, ok := h.restored[id]; ok {
						in.Status, in.pending, in.LastStatusChange = r.status, r.status, r.since
						if r.status == StatusWarning || r.status == StatusCritical {
							in.notified = r.status
						}
					}
					added = append(added, in)
				}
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
			h.transition(in, StatusRemoved, now)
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
		h.flushNotifications(now)
		h.checkReachability(now)
	}
}

func (h *Engine) resolver(in *Instance, this float64, now, after, before int64) Resolver {
	info := in.host.Info()
	states := in.chart.DimStates()
	byID := make(map[string]int, len(states))
	byName := make(map[string]int, len(states))
	for i, d := range states {
		byID[d.ID] = i
		byName[d.Name] = i
	}
	dim := func(n string) (engine.DimState, bool) {
		if i, ok := byID[n]; ok {
			return states[i], true
		}
		if i, ok := byName[n]; ok {
			return states[i], true
		}
		return engine.DimState{}, false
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
		case "after":
			return float64(after), true
		case "before":
			return float64(before), true
		case "green":
			return in.c.green, true
		case "red":
			return in.c.red, true
		case "update_every":
			return float64(in.chart.Def().UpdateEvery), true
		case "last_collected_t":
			return float64(in.chart.LastT()), true
		case "collected_total_raw":
			var s float64
			for _, d := range states {
				s += d.Raw
			}
			return s, true
		case "active_processors", "cores":
			if v, ok := in.host.Var(name); ok {
				return v, true
			}
			return float64(info.Cores), true
		case "ram_total":
			return float64(info.RAMBytes) / (1 << 20), true
		}
		if d, ok := dim(name); ok {
			return d.Value, true
		}
		if base, ok := strings.CutSuffix(name, "_raw"); ok {
			if d, ok := dim(base); ok {
				return d.Raw, true
			}
		}
		if base, ok := strings.CutSuffix(name, "_last_collected_t"); ok {
			if d, ok := dim(base); ok {
				return float64(d.CollectedT), true
			}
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
			// like Netdata: prefer an alert of the same family (e.g. the same
			// filesystem's charts), then any on the host
			fam := in.chart.Def().Family
			var any *Instance
			for _, o := range h.inst {
				if o.host != in.host || o.Name() != name {
					continue
				}
				if fam != "" && o.chart.Def().Family == fam {
					other = o
					break
				}
				if any == nil {
					any = o
				}
			}
			if other == nil {
				other = any
			}
		}
		var ov float64
		if other != nil {
			ov = other.Value
		}
		h.mu.RUnlock()
		if other != nil && other != in {
			return ov, true
		}
		// chart.dimension on the same host
		if i := strings.LastIndexByte(name, '.'); i > 0 {
			if ch := in.host.Chart(name[:i]); ch != nil {
				for _, d := range ch.DimStates() {
					if d.ID == name[i+1:] || d.Name == name[i+1:] {
						return d.Value, true
					}
				}
			}
		}
		return math.NaN(), false
	}
}

// compute evaluates an instance's value and new status (no side effects).
// warn and crit follow Netdata's rules: an expression that is non-zero raises,
// zero clears, and NaN or an error leaves it undefined; critical wins over
// warning, and the alert is undefined only if both are.
func (h *Engine) compute(in *Instance, now int64) (float64, int, string) {
	c := in.c
	this := math.NaN()
	var after, before int64
	if c.lookup != nil {
		o := c.lookup.options(nil)
		if in.dim != "" {
			o.Dims, o.MatchIDs, o.MatchNames = []string{in.dim}, true, false
		}
		res, ok := in.chart.LookupWindow(o)
		after, before = res.After, res.Before
		if ok {
			this = res.Value
		}
	} else {
		before = in.chart.LastT()
		after = before - c.every
	}
	r := h.resolver(in, this, now, after, before)
	if c.calc != nil {
		v, err := c.calc.Eval(r)
		if err != nil {
			return math.NaN(), StatusUndefined, "calc: " + err.Error()
		}
		this = v
		r = h.resolver(in, this, now, after, before)
	}
	// without lookup or calc there is no value: the status comes from warn/crit alone
	if (c.lookup != nil || c.calc != nil) && (math.IsNaN(this) || math.IsInf(this, 0)) {
		return this, StatusUndefined, ""
	}
	if c.warn == nil && c.crit == nil {
		return this, StatusClear, ""
	}
	var errs []string
	eval := func(x *Expr, nm string) int {
		if x == nil {
			return StatusUndefined
		}
		v, err := x.Eval(r)
		if err != nil {
			errs = append(errs, nm+": "+err.Error())
			return StatusUndefined
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return StatusUndefined
		}
		if v != 0 {
			return StatusRaised
		}
		return StatusClear
	}
	status := StatusUndefined
	switch eval(c.warn, "warn") {
	case StatusClear:
		status = StatusClear
	case StatusRaised:
		status = StatusWarning
	}
	switch eval(c.crit, "crit") {
	case StatusClear:
		if status == StatusUndefined {
			status = StatusClear
		}
	case StatusRaised:
		status = StatusCritical
	}
	return this, status, strings.Join(errs, "; ")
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
	waiting := in.queued != nil
	h.mu.Unlock()
	if st != cur {
		h.transition(in, st, now)
		return
	}
	if !waiting && in.notified == cur && ((cur == StatusWarning && in.c.repeatWarn > 0 && now-in.lastNotified >= in.c.repeatWarn) ||
		(cur == StatusCritical && in.c.repCrit > 0 && now-in.lastNotified >= in.c.repCrit)) {
		h.emit(in, cur, cur, now, true, now-in.LastStatusChange)
	}
}

// transition changes an instance's status at once and logs it. Its
// notification waits for the delay: the down delay when the alert improves,
// the up delay when it gets worse. A change that arrives while the previous
// delay is still running multiplies both delays (up to max), so a flapping
// alert notifies less and less often, and it supersedes the change that was
// waiting.
func (h *Engine) transition(in *Instance, st int, now int64) {
	c := in.c
	h.mu.Lock()
	old := in.Status
	if now > in.delayUntil {
		in.curUp, in.curDown = c.up, c.down
	} else {
		in.curUp = int64(float64(in.curUp) * c.multiplier)
		in.curDown = int64(float64(in.curDown) * c.multiplier)
		if c.maxDelay > 0 {
			in.curUp, in.curDown = min(in.curUp, c.maxDelay), min(in.curDown, c.maxDelay)
		}
	}
	delay := in.curDown
	if severity(st) > severity(old) {
		delay = in.curUp
	}
	in.delayUntil = now + delay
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

func statusOf(name string) int {
	for s := StatusRemoved; s <= StatusCritical; s++ {
		if StatusName(s) == name {
			return s
		}
	}
	return StatusUndefined
}

// emit logs a status change (or a repeat) and queues its notification.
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
	ev := Event{ID: h.nextID, When: now, Instance: in.ID, Alert: in.Name(), Host: info.GUID, Hostname: info.Hostname, Chart: def.ID, Context: def.Context,
		OldStatus: StatusName(old), Status: StatusName(st), Value: in.Value, ValueStr: fmtValue(in.Value, units), Units: units,
		Summary: expand(d.Summary, in, def.ID), Info: expand(d.Info, in, def.ID), Class: d.Class, Type: d.Type, Component: d.Component, To: d.To, Repeat: repeat}
	ev.Duration = dur
	if !repeat && in.delayUntil > now {
		ev.DelayUntil = in.delayUntil
	}
	h.mu.Unlock()
	if ev.Summary == "" {
		ev.Summary = in.Name()
	}
	if repeat {
		ev.Notify = true
		h.deliver(in, ev, now)
		return
	}
	h.record(ev)
	h.mu.Lock()
	in.queued = &ev // supersedes a change still waiting for its delay
	h.mu.Unlock()
	if ev.DelayUntil == 0 {
		h.deliver(in, ev, now)
	}
}

// flushNotifications delivers queued changes whose delay has expired.
func (h *Engine) flushNotifications(now int64) {
	h.mu.RLock()
	var due []*Instance
	for _, in := range h.inst {
		if in.queued != nil && in.queued.DelayUntil <= now {
			due = append(due, in)
		}
	}
	h.mu.RUnlock()
	for _, in := range due {
		h.mu.Lock()
		ev := in.queued
		h.mu.Unlock()
		if ev != nil {
			h.deliver(in, *ev, now)
		}
	}
}

// deliver decides whether a change is worth a notification, as Netdata does:
// a raised status is notified unless it was the last one notified, a recovery
// only after a notified raise (and not with no-clear-notification), and
// nothing for "to: silent" or matching silences.
func (h *Engine) deliver(in *Instance, ev Event, now int64) {
	c := in.c
	st := statusOf(ev.Status)
	h.mu.Lock()
	if !ev.Repeat {
		if in.queued != nil && in.queued.ID == ev.ID {
			in.queued = nil
		}
	}
	notify := ev.Repeat
	switch {
	case ev.Repeat:
	case st == StatusWarning || st == StatusCritical:
		notify = in.notified != st
		in.notified = st
	case st == StatusClear || st == StatusRemoved:
		notify = (in.notified == StatusWarning || in.notified == StatusCritical) && !c.noClear
		in.notified = st
	}
	h.mu.Unlock()
	if c.silent {
		notify = false
	}
	ev.Notify = notify
	if notify && h.silences != nil {
		for _, s := range h.silences() {
			if s.Matches(ev.Alert, ev.Hostname, ev.Context, ev.Status, now) || (st == StatusClear && s.Matches(ev.Alert, ev.Hostname, ev.Context, ev.OldStatus, now)) {
				ev.Silenced = true
				break
			}
		}
	}
	h.mu.Lock()
	in.silenced = ev.Silenced
	h.mu.Unlock()
	if ev.Repeat {
		if notify {
			h.record(ev)
		}
	} else {
		h.updateEvent(ev.ID, func(e *Event) { e.Notify, e.Silenced = ev.Notify, ev.Silenced })
	}
	if notify && !ev.Silenced && h.notifier != nil {
		h.mu.Lock()
		in.lastNotified = now
		h.mu.Unlock()
		h.notifier.Notify(ev)
	}
}

// updateEvent changes a logged event in memory (the file keeps the original line until it is compacted).
func (h *Engine) updateEvent(id int64, f func(*Event)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.events) - 1; i >= 0 && i >= len(h.events)-5000; i-- {
		if h.events[i].ID == id {
			f(&h.events[i])
			return
		}
	}
}

func expand(s string, in *Instance, chart string) string {
	if !strings.Contains(s, "${") && !strings.Contains(s, "$") {
		return s
	}
	def := in.chart.Def()
	r := strings.NewReplacer("${label:", "${", "${chart}", chart, "${host}", in.host.Info().Hostname, "${alert}", in.Name(),
		"${family}", def.Family, "${context}", def.Context, "${units}", def.Units, "${dimension}", in.dim)
	s = r.Replace(s)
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
	v := View{ID: in.ID, Name: in.Name(), Host: in.host.GUID(), Hostname: in.host.Info().Hostname, HostOnline: in.host.Local || in.host.Online(),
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

// InstanceCounts returns how many alert instances each definition (by Key) has.
func (h *Engine) InstanceCounts() map[string]int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := map[string]int{}
	for _, in := range h.inst {
		out[in.c.def.Key()]++
	}
	return out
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
	Host  string `json:"host"`
	Chart string `json:"chart"`
	// Dimension is set for foreach alerts.
	Dimension string   `json:"dimension,omitempty"`
	Value     *float64 `json:"value"`
	Status    string   `json:"status"`
	Error     string   `json:"error,omitempty"`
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
		info := host.Info()
		if !hostMatches(c, info, HostLabels(info)) {
			continue
		}
		for _, ch := range host.Charts() {
			if !chartMatches(c, ch) {
				continue
			}
			for _, dim := range targets(c, ch) {
				in := &Instance{c: c, host: host, chart: ch, Status: StatusClear, dim: dim}
				v, st, e := h.compute(in, now)
				r := TestResult{Host: info.Hostname, Chart: ch.Def().ID, Dimension: dim, Status: StatusName(st), Error: e}
				if !math.IsNaN(v) && !math.IsInf(v, 0) {
					r.Value = &v
				}
				out = append(out, r)
				if len(out) >= 200 {
					return out, nil
				}
			}
		}
	}
	return out, nil
}
