package plugind

import (
	"bufio"
	"io"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vitals/internal/engine"
	"vitals/internal/model"
)

// session is one run of a plugin process: it parses the plugin's output and
// writes commands (function calls) to its input.
type session struct {
	m *Manager
	p *Plugin

	in     io.WriteCloser
	inCh   chan string
	inDone chan struct{}
	exitCh chan struct{} // closed when a restart is requested
	last   atomic.Int64  // unix nano of the last line read

	mu        sync.Mutex
	useful    bool
	disabled  bool
	exit      bool
	closed    bool
	nCharts   int
	vnodes    map[string]*vnode
	charts    map[*engine.Host]map[string]*chartState
	unknownKw map[string]bool

	// parser state (only touched by the reader goroutine)
	host       *engine.Host
	chart      *chartState // last chart defined (DIMENSION, CLABEL, VARIABLE refer to it)
	begin      *chartState // chart between BEGIN and END
	beginUsec  int64
	vals       map[string]float64
	inChart    bool // VARIABLE defaults to chart scope
	clabels    map[string]string
	hlabels    map[string]string
	vdef       *vnode
	result     *pendingResult
	trustTimes bool
}

type vnode struct {
	guid, hostname string
	labels         map[string]string
	host           *engine.Host
	staleAfter     int64
	lastData       time.Time
}

type chartState struct {
	host      *engine.Host
	id        string
	def       *model.ChartDef
	chart     *engine.Chart
	dirty     bool
	floatDims map[string]bool
	lastEnd   time.Time
	lastTS    float64
	every     int
}

type pendingResult struct {
	tx      string
	code    int
	ctype   string
	expires int64
	buf     strings.Builder
	size    int
}

const maxResultBytes = 100 << 20

func newSession(m *Manager, p *Plugin, in io.WriteCloser) *session {
	s := &session{m: m, p: p, in: in, inCh: make(chan string, 256), inDone: make(chan struct{}), exitCh: make(chan struct{}),
		vnodes: map[string]*vnode{}, charts: map[*engine.Host]map[string]*chartState{}, unknownKw: map[string]bool{}}
	s.last.Store(time.Now().UnixNano())
	s.host = m.local
	go s.writer()
	return s
}

// writer sends queued commands to the plugin's stdin.
func (s *session) writer() {
	defer close(s.inDone)
	for msg := range s.inCh {
		if _, err := io.WriteString(s.in, msg+"\n"); err != nil {
			for range s.inCh {
			}
			return
		}
	}
}

// send queues a command for the plugin. It never blocks.
func (s *session) send(msg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	select {
	case s.inCh <- msg:
		return true
	default:
		return false
	}
}

func (s *session) close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.inCh)
	}
	vns := make([]*vnode, 0, len(s.vnodes))
	for _, v := range s.vnodes {
		vns = append(vns, v)
	}
	s.mu.Unlock()
	s.in.Close()
	for _, v := range vns {
		if v.host != nil {
			v.host.SetOnline(false, "virtual node · "+s.p.Name)
		}
	}
}

func (s *session) lastLine() time.Time { return time.Unix(0, s.last.Load()) }

func (s *session) wasUseful() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.useful
}

func (s *session) isDisabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.disabled
}

func (s *session) exitRequested() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exit
}

func (s *session) requestExit() {
	s.mu.Lock()
	if !s.exit {
		s.exit = true
		close(s.exitCh)
	}
	s.mu.Unlock()
}

func (s *session) markUseful() {
	s.mu.Lock()
	s.useful = true
	s.mu.Unlock()
}

func (s *session) counts() (charts, vnodes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nCharts, len(s.vnodes)
}

// checkStale marks virtual nodes offline when they have not been updated
// within their _node_stale_after_seconds.
func (s *session) checkStale() {
	s.mu.Lock()
	var stale []*vnode
	for _, v := range s.vnodes {
		if v.staleAfter > 0 && v.host != nil && time.Since(v.lastData) > time.Duration(v.staleAfter)*time.Second {
			stale = append(stale, v)
		}
	}
	s.mu.Unlock()
	for _, v := range stale {
		if v.host.Online() {
			v.host.SetOnline(false, "virtual node · "+s.p.Name)
		}
	}
}

// ---- reading ----

type lineReader struct {
	br  *bufio.Reader
	max int
}

func newLineReader(r io.Reader, max int) *lineReader {
	return &lineReader{br: bufio.NewReaderSize(r, 64<<10), max: max}
}

// next returns the next line without its newline. Lines longer than max are truncated.
func (l *lineReader) next() (string, error) {
	chunk, err := l.br.ReadSlice('\n')
	if err == nil { // the usual case: the whole line is in the buffer
		return strings.TrimRight(string(chunk), "\r\n"), nil
	}
	b := append([]byte(nil), chunk...)
	if len(b) > l.max {
		b = b[:0]
	}
	if err != bufio.ErrBufferFull {
		if len(b) == 0 {
			return "", err
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	for {
		chunk, err := l.br.ReadSlice('\n')
		if len(b)+len(chunk) <= l.max {
			b = append(b, chunk...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && len(b) == 0 {
			return "", err
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
}

// run parses the plugin's output until it ends.
func (s *session) run(r io.Reader) {
	lr := newLineReader(r, 16<<20)
	for {
		line, err := lr.next()
		if err != nil {
			return
		}
		s.last.Store(time.Now().UnixNano())
		if s.result != nil {
			s.resultLine(line)
			continue
		}
		if s.handle(line) {
			return
		}
	}
}

// handle processes one line; it returns true when the plugin asked to stop.
func (s *session) handle(line string) bool {
	line = strings.TrimLeft(line, " \t")
	if line == "" {
		return false
	}
	w := splitParams(line)
	if len(w) == 0 {
		return false
	}
	switch w[0] {
	case "CHART":
		s.defineChart(w)
	case "DIMENSION":
		s.defineDim(w)
	case "BEGIN":
		s.beginChart(w)
	case "SET":
		s.set(w)
	case "END":
		s.end(w)
	case "FLUSH":
		s.begin, s.vals = nil, nil
	case "VARIABLE":
		s.variable(w)
	case "CLABEL":
		if len(w) >= 3 {
			if s.clabels == nil {
				s.clabels = map[string]string{}
			}
			s.clabels[cleanLabelName(w[1])] = cleanLabelValue(w[2])
		}
	case "CLABEL_COMMIT":
		if s.chart != nil {
			l := map[string]string{}
			for k, v := range s.chart.def.Labels {
				if strings.HasPrefix(k, "_vitals") {
					l[k] = v
				}
			}
			for k, v := range s.clabels {
				l[k] = v
			}
			s.chart.def.Labels = l
			s.chart.dirty = true
		}
		s.clabels = nil
	case "LABEL":
		if len(w) >= 3 {
			if s.hlabels == nil {
				s.hlabels = map[string]string{}
			}
			s.hlabels[cleanLabelName(w[1])] = cleanLabelValue(w[2])
		}
	case "OVERWRITE":
		if len(s.hlabels) > 0 && s.host != nil {
			s.host.MergeLabels(s.hlabels)
		}
		s.hlabels = nil
	case "HOST_DEFINE":
		if len(w) >= 3 {
			s.vdef = &vnode{guid: w[1], hostname: w[2], labels: map[string]string{}}
		}
	case "HOST_LABEL":
		if s.vdef != nil && len(w) >= 3 {
			s.vdef.labels[cleanLabelName(w[1])] = cleanLabelValue(w[2])
		}
	case "HOST_DEFINE_END":
		s.hostDefined()
	case "HOST":
		s.switchHost(param(w, 1))
	case "FUNCTION":
		s.registerFunction(w)
	case "FUNCTION_DEL":
		s.deleteFunction(w)
	case "FUNCTION_RESULT_BEGIN":
		s.resultBegin(w)
	case "FUNCTION_PROGRESS":
		// progress of a running call: nothing to do, the caller just waits
	case "CONFIG":
		s.config(w)
	case "DISABLE":
		s.mu.Lock()
		s.disabled = true
		s.mu.Unlock()
		return true
	case "EXIT":
		s.mu.Lock()
		s.exit = true
		s.mu.Unlock()
		return true
	case "TRUST_DURATIONS":
		s.trustTimes = true
	case "PLUGIN_KEEPALIVE":
	case "BEGIN2", "SET2", "END2", "CHART_DEFINITION_END", "RBEGIN", "RSET", "REND", "RDSTATE", "RSSTATE", "CLAIMED_ID", "JSON",
		"DYNCFG_ENABLE", "DYNCFG_REGISTER_MODULE", "DYNCFG_REGISTER_JOB", "DYNCFG_RESET", "REPORT_JOB_STATUS", "DELETE_JOB":
		// streaming-only or retired keywords
	default:
		if !s.unknownKw[w[0]] && len(s.unknownKw) < 20 {
			s.unknownKw[w[0]] = true
			k := w[0]
			if len(k) > 40 {
				k = k[:40] + "…"
			}
			log.Printf("plugin %s: ignoring unknown command %q", s.p.Name, k)
		}
	}
	return false
}

// ---- charts ----

func (s *session) hostCharts(h *engine.Host) map[string]*chartState {
	m := s.charts[h]
	if m == nil {
		m = map[string]*chartState{}
		s.charts[h] = m
	}
	return m
}

func (s *session) findChart(id string) *chartState {
	if s.host == nil {
		return nil
	}
	return s.charts[s.host][id]
}

// CHART type.id name title units [family [context [charttype [priority [update_every [options [plugin [module]]]]]]]]
func (s *session) defineChart(w []string) {
	s.commitChart(s.chart)
	s.chart, s.clabels = nil, nil
	full := param(w, 1)
	if full == "" || s.host == nil {
		return
	}
	typ, id, ok := strings.Cut(full, ".")
	if !ok || typ == "" || id == "" {
		typ, id = s.p.Name, full
		full = typ + "." + id
	}
	charts := s.hostCharts(s.host)
	cs := charts[full]
	if cs == nil {
		cs = &chartState{host: s.host, id: full, def: &model.ChartDef{ID: full}, floatDims: map[string]bool{}}
		charts[full] = cs
		if name := param(w, 2); !emptyName(name) && name != id {
			charts[typ+"."+name] = cs
		}
		s.mu.Lock()
		s.nCharts++
		s.mu.Unlock()
	}
	d := cs.def
	d.Title = cleanText(param(w, 3))
	if d.Title == "" {
		d.Title = full
	}
	d.Units = cleanText(param(w, 4))
	d.Family = cleanText(param(w, 5))
	if d.Family == "" {
		d.Family = id
	}
	d.Context = cleanText(param(w, 6))
	if d.Context == "" {
		d.Context = full
	}
	switch t := param(w, 7); t {
	case "line", "area", "stacked", "heatmap":
		d.Type = t
	default:
		d.Type = "line"
	}
	d.Priority = 1000
	if v, err := strconv.Atoi(param(w, 8)); err == nil {
		d.Priority = v
	}
	cs.every = s.p.every
	if v, err := strconv.Atoi(param(w, 9)); err == nil && v > 0 {
		cs.every = v
	}
	d.UpdateEvery = cs.every
	opts := strings.Fields(param(w, 10))
	d.Obsolete = false
	for _, o := range opts {
		if o == "obsolete" {
			d.Obsolete = true
		}
	}
	d.Plugin = param(w, 11)
	if d.Plugin == "" {
		d.Plugin = s.p.Name + ".plugin"
	}
	d.Module = param(w, 12)
	d.Section = model.SectionForContext(d.Context)
	cs.dirty = true
	s.chart = cs
	s.inChart = true
}

// DIMENSION id [name [algorithm [multiplier [divisor [options]]]]]
func (s *session) defineDim(w []string) {
	cs := s.chart
	if cs == nil || len(w) < 2 || w[1] == "" {
		return
	}
	id := w[1]
	opts := strings.Fields(param(w, 6))
	obsolete, hidden, isFloat := false, false, false
	for _, o := range opts {
		switch o {
		case "obsolete":
			obsolete = true
		case "hidden":
			hidden = true
		case "type=float":
			isFloat = true
		}
	}
	idx := -1
	for i := range cs.def.Dims {
		if cs.def.Dims[i].ID == id {
			idx = i
			break
		}
	}
	if obsolete {
		if idx >= 0 {
			cs.def.Dims = append(cs.def.Dims[:idx], cs.def.Dims[idx+1:]...)
			cs.dirty = true
		}
		return
	}
	alg := model.AlgAbsolute
	switch param(w, 3) {
	case "incremental":
		alg = model.AlgIncremental
	case "percentage-of-absolute-row":
		alg = model.AlgPctOfAbsRow
	case "percentage-of-incremental-row":
		alg = model.AlgPctOfIncRow
	}
	mul, _ := strconv.ParseFloat(param(w, 4), 64)
	div, _ := strconv.ParseFloat(param(w, 5), 64)
	if mul == 0 {
		mul = 1
	}
	if div == 0 {
		div = 1
	}
	name := cleanText(param(w, 2))
	if emptyName(name) {
		name = id
	}
	d := model.DimDef{ID: id, Name: name, Algorithm: alg, Multiplier: mul, Divisor: div, Hidden: hidden}
	if idx >= 0 {
		if cs.def.Dims[idx] != d {
			cs.def.Dims[idx] = d
			cs.dirty = true
		}
	} else {
		cs.def.Dims = append(cs.def.Dims, d)
		cs.dirty = true
	}
	cs.floatDims[id] = isFloat
	s.inChart = true
}

// commitChart sends a changed chart definition to the engine.
func (s *session) commitChart(cs *chartState) {
	if cs == nil || !cs.dirty {
		return
	}
	cs.dirty = false
	if len(cs.def.Dims) == 0 && cs.chart == nil {
		cs.dirty = true // wait for dimensions
		return
	}
	if cs.chart == nil {
		// never take over a chart another collector owns on this node
		if ex := cs.host.Chart(cs.def.ID); ex != nil && ex.Def().Plugin != cs.def.Plugin {
			typ, id, _ := strings.Cut(cs.id, ".")
			cs.def.ID = typ + "_" + strings.ReplaceAll(s.p.Name, ".", "_") + "." + id
		}
	}
	cs.chart = cs.host.DefineChart(cs.def)
}

// BEGIN type.id [microseconds]
func (s *session) beginChart(w []string) {
	s.commitChart(s.chart)
	cs := s.findChart(param(w, 1))
	if cs == nil {
		s.begin, s.vals = nil, nil
		return
	}
	s.commitChart(cs)
	s.begin = cs
	s.vals = make(map[string]float64, len(cs.def.Dims))
	s.beginUsec, _ = strconv.ParseInt(param(w, 2), 10, 64)
	s.inChart = true
}

// SET id = value
func (s *session) set(w []string) {
	if s.begin == nil || len(w) < 2 {
		return
	}
	id, val := w[1], ""
	if i := strings.IndexByte(id, '='); i > 0 {
		id, val = id[:i], id[i+1:]
	} else if param(w, 2) == "=" {
		val = param(w, 3)
	} else if v := param(w, 2); strings.HasPrefix(v, "=") {
		val = v[1:]
	} else {
		val = v
	}
	if val == "" {
		return // empty value: a gap
	}
	var v float64
	var ok bool
	if s.begin.floatDims[id] {
		v, ok = parseFloatValue(val)
	} else {
		v, ok = parseIntValue(val)
	}
	if ok {
		s.vals[id] = v
	}
}

// END [seconds [microseconds [pending]]]
func (s *session) end(w []string) {
	cs := s.begin
	s.begin = nil
	s.inChart = false
	if cs == nil {
		return
	}
	s.markUseful()
	if cs.chart == nil {
		s.commitChart(cs)
		if cs.chart == nil {
			return
		}
	}
	now := time.Now()
	ts := float64(now.UnixNano()) / 1e9
	sec, _ := strconv.ParseInt(param(w, 1), 10, 64)
	usec, _ := strconv.ParseInt(param(w, 2), 10, 64)
	pending := param(w, 3) != ""
	if sec > 0 {
		ts = float64(sec) + float64(usec)/1e6
	}
	var elapsed float64
	switch {
	case pending && cs.lastTS > 0:
		elapsed = ts - cs.lastTS
	case s.beginUsec > 0:
		elapsed = float64(s.beginUsec) / 1e6
	case !cs.lastEnd.IsZero():
		elapsed = now.Sub(cs.lastEnd).Seconds()
	}
	cs.lastEnd, cs.lastTS = now, ts
	every := int64(max(1, cs.every))
	t := int64(ts)
	t -= t % every
	vals := s.vals
	s.vals = nil
	if cs.host != s.m.local {
		s.touchVnode(cs.host)
	}
	cs.chart.CollectElapsed(t, elapsed, vals)
}

// VARIABLE [GLOBAL|HOST|LOCAL|CHART] name = value
func (s *session) variable(w []string) {
	i := 1
	scope := ""
	switch strings.ToUpper(param(w, 1)) {
	case "GLOBAL", "HOST":
		scope, i = "host", 2
	case "LOCAL", "CHART":
		scope, i = "chart", 2
	}
	name := param(w, i)
	val := param(w, i+1)
	if val == "=" {
		val = param(w, i+2)
	} else if j := strings.IndexByte(name, '='); j > 0 {
		name, val = name[:j], name[j+1:]
	}
	if name == "" {
		return
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
	if err != nil {
		v = math.NaN()
	}
	cs := s.begin
	if cs == nil {
		cs = s.chart
	}
	if scope == "" {
		scope = "host"
		if s.inChart && cs != nil {
			scope = "chart"
		}
	}
	if scope == "chart" && cs != nil {
		s.commitChart(cs)
		if cs.chart != nil {
			cs.chart.SetVar(name, v)
			return
		}
	}
	if s.host != nil {
		s.host.SetVar(name, v)
	}
}

// ---- virtual nodes ----

func (s *session) hostDefined() {
	v := s.vdef
	s.vdef = nil
	if v == nil || v.guid == "" {
		return
	}
	loc := s.m.local
	if v.guid == loc.GUID() || v.guid == "localhost" {
		return
	}
	if h := s.m.eng.Host(v.guid); h != nil && !h.Local && h.Virtual() == "" && h.Online() {
		log.Printf("plugin %s: virtual node %s uses the id of a streaming node; ignored", s.p.Name, v.guid)
		return
	}
	info := model.HostInfo{GUID: v.guid, Hostname: v.hostname, AgentVersion: "virtual node", Labels: map[string]string{}}
	for k, val := range v.labels {
		switch k {
		case "_os_name":
			info.OS = val
		case "_os_version":
			info.OSVersion = val
		case "_kernel_version":
			info.Kernel = val
		case "_architecture":
			info.Arch = val
		case "_virtualization":
			info.Virtualization = val
		case "_container":
			info.Container = val
		case "_system_cores":
			info.Cores, _ = strconv.Atoi(val)
		case "_system_ram_total":
			info.RAMBytes, _ = strconv.ParseInt(val, 10, 64)
		case "_node_stale_after_seconds":
			v.staleAfter, _ = strconv.ParseInt(val, 10, 64)
		default:
			if !strings.HasPrefix(k, "_") {
				info.Labels[k] = val
			}
		}
	}
	info.Labels["_virtual_node"] = "true"
	info.Labels["_collected_by"] = s.p.Name
	h := s.m.eng.GetOrCreateHost(info)
	h.SetVirtual(s.p.Name)
	h.SetOnline(true, "virtual node · "+s.p.Name)
	v.host, v.lastData = h, time.Now()
	s.mu.Lock()
	if old := s.vnodes[v.guid]; old != nil && old.lastData.After(v.lastData) {
		v.lastData = old.lastData
	}
	s.vnodes[v.guid] = v
	s.mu.Unlock()
}

func (s *session) switchHost(guid string) {
	s.commitChart(s.chart)
	s.chart, s.begin = nil, nil
	if guid == "" || guid == "localhost" || guid == s.m.local.GUID() {
		s.host = s.m.local
		return
	}
	s.mu.Lock()
	v := s.vnodes[guid]
	s.mu.Unlock()
	if v != nil && v.host != nil {
		s.host = v.host
		if !v.host.Online() {
			v.host.SetOnline(true, "virtual node · "+s.p.Name)
		}
		return
	}
	s.host = nil // unknown node: ignore its data until it is defined
}

func (s *session) touchVnode(h *engine.Host) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.vnodes {
		if v.host == h {
			v.lastData = time.Now()
			if !h.Online() {
				go h.SetOnline(true, "virtual node · "+s.p.Name)
			}
			return
		}
	}
}

// ---- functions ----

// FUNCTION [GLOBAL] "name and parameters" timeout "help" "tags" "access" priority version
func (s *session) registerFunction(w []string) {
	i := 1
	if param(w, 1) == "GLOBAL" {
		i = 2
	}
	cmd := strings.TrimSpace(param(w, i))
	if cmd == "" {
		return
	}
	name := strings.Fields(cmd)[0]
	timeout, _ := strconv.Atoi(param(w, i+1))
	prio, err := strconv.Atoi(param(w, i+5))
	if err != nil {
		prio = 100
	}
	ver, _ := strconv.Atoi(param(w, i+6))
	access := parseAccess(param(w, i+4))
	scope, ok := s.functionScope(i == 2)
	if !ok {
		return
	}
	f := &Function{Name: name, Host: scope, Plugin: s.p.Name, Command: cmd, Help: param(w, i+2), Tags: param(w, i+3), Access: access,
		Priority: prio, Timeout: timeout, Version: ver, MinLevel: max(levelForAccess(access), levelAnonymous), sess: s}
	if f.MinLevel < defaultFunctionLevel {
		// Vitals never runs functions for anonymous visitors.
		f.MinLevel = defaultFunctionLevel
	}
	s.markUseful()
	s.m.mu.Lock()
	key := funcKey(scope, name)
	if old := s.m.funcs[key]; old != nil && old.Plugin != s.p.Name && old.sess != nil {
		s.m.mu.Unlock()
		log.Printf("plugin %s: function %q is already offered by %s; ignored", s.p.Name, name, old.Plugin)
		return
	}
	s.m.funcs[key] = f
	s.m.mu.Unlock()
}

// FUNCTION_DEL [GLOBAL] "name"
func (s *session) deleteFunction(w []string) {
	i := 1
	if param(w, 1) == "GLOBAL" {
		i = 2
	}
	name := strings.TrimSpace(param(w, i))
	if f := strings.Fields(name); len(f) > 0 {
		name = f[0]
	}
	s.markUseful()
	scope, ok := s.functionScope(i == 2)
	if !ok {
		return
	}
	key := funcKey(scope, name)
	s.m.mu.Lock()
	if f := s.m.funcs[key]; f != nil && f.sess == s {
		delete(s.m.funcs, key)
	}
	s.m.mu.Unlock()
}

// functionScope is the node a FUNCTION or FUNCTION_DEL line is about: the
// agent for GLOBAL ones, otherwise the node selected by the last HOST line.
// ok is false after HOST named a node that was never defined.
func (s *session) functionScope(global bool) (scope string, ok bool) {
	if global || s.host == s.m.local {
		return "", true
	}
	if s.host == nil {
		return "", false
	}
	return s.host.GUID(), true
}

// FUNCTION_RESULT_BEGIN transaction code content_type expires
func (s *session) resultBegin(w []string) {
	code, err := strconv.Atoi(param(w, 2))
	if err != nil {
		code = 200
	}
	exp, _ := strconv.ParseInt(param(w, 4), 10, 64)
	s.result = &pendingResult{tx: param(w, 1), code: code, ctype: param(w, 3), expires: exp}
}

func (s *session) resultLine(line string) {
	r := s.result
	if strings.TrimSpace(line) == "FUNCTION_RESULT_END" {
		s.result = nil
		s.markUseful()
		s.m.deliver(r.tx, &Result{Code: r.code, ContentType: r.ctype, Expires: r.expires, Body: []byte(r.buf.String())})
		return
	}
	if r.size+len(line)+1 > maxResultBytes {
		return
	}
	if r.size > 0 {
		r.buf.WriteByte('\n')
	}
	r.buf.WriteString(line)
	r.size += len(line) + 1
}

// ---- dynamic configuration ----

// CONFIG id create status type path source_type source "commands" view_access edit_access
// CONFIG id delete
// CONFIG id status status
func (s *session) config(w []string) {
	id := param(w, 1)
	if id == "" {
		return
	}
	s.markUseful()
	switch strings.ToLower(param(w, 2)) {
	case "create":
		cmds := strings.FieldsFunc(param(w, 8), func(r rune) bool { return r == ' ' || r == '|' })
		c := &ConfigEntity{ID: id, Plugin: s.p.Name, Status: strings.ToLower(param(w, 3)), Type: strings.ToLower(param(w, 4)),
			Path: param(w, 5), SourceType: param(w, 6), Source: param(w, 7), Commands: cmds}
		s.m.configCreated(s, c)
	case "delete":
		s.m.configDeleted(id)
	case "status":
		s.m.configStatus(id, strings.ToLower(param(w, 3)))
	}
}
