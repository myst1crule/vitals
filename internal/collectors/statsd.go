package collectors

// StatsD server, compatible with Netdata's statsd.plugin: the same metric
// types, private charts per metric, and synthetic application charts
// configured in Netdata's statsd.d/*.conf format.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vitals/internal/model"
	"vitals/internal/pattern"
)

// StatsdConfig configures the StatsD server.
type StatsdConfig struct {
	Enabled *bool `yaml:"enabled" json:"enabled"`
	// Listen addresses as "udp:host:port" or "tcp:host:port".
	// Default: udp and tcp on 127.0.0.1:8125, like Netdata.
	Listen []string `yaml:"listen" json:"listen"`
	// PrivateCharts creates one chart per metric (Netdata's "private charts").
	PrivateCharts *bool `yaml:"private_charts" json:"private_charts"`
	// PrivateChartsMatching limits private charts to metrics matching this
	// Netdata simple pattern (default: all).
	PrivateChartsMatching string `yaml:"private_charts_matching" json:"private_charts_matching"`
	MaxPrivateCharts      int    `yaml:"max_private_charts" json:"max_private_charts"`
	// Percentile reported for timers and histograms (default 95).
	Percentile float64 `yaml:"histogram_percentile" json:"histogram_percentile"`
	// ConfDirs hold synthetic chart files in Netdata's statsd.d format.
	ConfDirs []string `yaml:"conf_dirs" json:"conf_dirs"`
	// ObsoleteAfter drops metrics not updated for this long (0 = never).
	ObsoleteAfter time.Duration `yaml:"set_charts_obsolete_after" json:"set_charts_obsolete_after"`
}

const (
	sdGauge      = "gauge"
	sdCounter    = "counter"
	sdMeter      = "meter"
	sdTimer      = "timer"
	sdHistogram  = "histogram"
	sdSet        = "set"
	sdDictionary = "dictionary"
)

var sdTypes = map[string]string{"g": sdGauge, "c": sdCounter, "m": sdMeter, "ms": sdTimer, "h": sdHistogram, "s": sdSet, "d": sdDictionary}

type sdMetric struct {
	name, typ string
	labels    map[string]string
	updated   time.Time

	value   float64 // gauge value, or counter/meter total
	events  float64 // cumulative number of samples
	samples []float64
	last    float64 // last sample (timers/histograms) or set size
	set     map[string]struct{}
	dict    map[string]float64 // cumulative counts per value

	// flushed values of the latest interval
	stats map[string]float64
}

type sdApp struct {
	name           string
	metrics        string
	privateCharts  *bool
	gaps           bool
	dictionary     map[string]string
	charts         []*sdAppChart
	matchedMetrics map[string]bool
}

type sdAppChart struct {
	id, title, family, context, units, typ string
	priority                               int
	dims                                   []sdAppDim
	def                                    *model.ChartDef
}

type sdAppDim struct {
	metric, name, valueType string
	isPattern               bool
	mul, div                float64
	hidden                  bool
}

// Statsd is the StatsD server and collector.
type Statsd struct {
	cfg  StatsdConfig
	apps []*sdApp

	mu      sync.Mutex
	metrics map[string]*sdMetric

	charts       map[string]*model.ChartDef
	privateCount int

	// counters for the server's own charts
	packets, bytes, tcpConns atomic.Int64
	tcpConnected             atomic.Int64
	events                   map[string]*atomic.Int64

	conns []closer
	stop  context.CancelFunc
}

type closer interface{ Close() error }

// NewStatsd creates the StatsD server.
func NewStatsd(cfg StatsdConfig) *Statsd {
	if len(cfg.Listen) == 0 {
		cfg.Listen = []string{"udp:127.0.0.1:8125", "tcp:127.0.0.1:8125"}
	}
	if cfg.MaxPrivateCharts == 0 {
		cfg.MaxPrivateCharts = 1000
	}
	if cfg.Percentile <= 0 || cfg.Percentile >= 100 {
		cfg.Percentile = 95
	}
	s := &Statsd{cfg: cfg, metrics: map[string]*sdMetric{}, charts: map[string]*model.ChartDef{}, events: map[string]*atomic.Int64{}}
	for _, t := range []string{sdGauge, sdCounter, sdMeter, sdTimer, sdHistogram, sdSet, sdDictionary} {
		s.events[t] = &atomic.Int64{}
	}
	return s
}

func (s *Statsd) Name() string { return "statsd" }

// Init loads the synthetic chart files and starts listening.
func (s *Statsd) Init() error {
	// a file in a later directory replaces one of the same name in an
	// earlier one (Netdata's user statsd.d overrides its stock files)
	byName := map[string]string{}
	var order []string
	for _, d := range s.cfg.ConfDirs {
		files, _ := filepath.Glob(filepath.Join(d, "*.conf"))
		for _, f := range files {
			base := filepath.Base(f)
			if _, ok := byName[base]; !ok {
				order = append(order, base)
			}
			byName[base] = f
		}
	}
	for _, base := range order {
		apps, err := parseStatsdConf(byName[base])
		if err != nil {
			log.Printf("statsd: %v", err)
			continue
		}
		s.apps = append(s.apps, apps...)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	var started []string
	for _, l := range s.cfg.Listen {
		proto, addr, ok := strings.Cut(l, ":")
		if !ok {
			proto, addr = "udp", l
		}
		switch proto {
		case "udp":
			pc, err := net.ListenPacket("udp", addr)
			if err != nil {
				log.Printf("statsd: %v", err)
				continue
			}
			s.conns = append(s.conns, pc)
			go s.serveUDP(pc)
		case "tcp":
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				log.Printf("statsd: %v", err)
				continue
			}
			s.conns = append(s.conns, ln)
			go s.serveTCP(ctx, ln)
		default:
			log.Printf("statsd: unknown protocol in %q (use udp: or tcp:)", l)
			continue
		}
		started = append(started, l)
	}
	if len(started) == 0 {
		cancel()
		return errors.New("could not listen on any address")
	}
	log.Printf("statsd: listening on %s (%d synthetic chart apps)", strings.Join(started, ", "), len(s.apps))
	return nil
}

// Close stops listening.
func (s *Statsd) Close() {
	if s.stop != nil {
		s.stop()
	}
	for _, c := range s.conns {
		c.Close()
	}
}

func (s *Statsd) serveUDP(pc net.PacketConn) {
	buf := make([]byte, 65536)
	for {
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		s.packets.Add(1)
		s.bytes.Add(int64(n))
		s.Process(string(buf[:n]))
	}
}

func (s *Statsd) serveTCP(ctx context.Context, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		s.tcpConns.Add(1)
		s.tcpConnected.Add(1)
		go func() {
			defer c.Close()
			defer s.tcpConnected.Add(-1)
			sc := bufio.NewScanner(c)
			sc.Buffer(make([]byte, 64*1024), 1<<20)
			for sc.Scan() {
				s.packets.Add(1)
				s.bytes.Add(int64(len(sc.Bytes()) + 1))
				s.Process(sc.Text())
			}
		}()
	}
}

// Process handles one packet: metrics separated by newlines, each
// "name:value|type[|@rate][|#tag:value,...]". A name may carry several
// values: "name:1:2:3|ms".
func (s *Statsd) Process(packet string) {
	for _, line := range strings.Split(packet, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			s.processLine(line)
		}
	}
}

func (s *Statsd) processLine(line string) {
	parts := strings.Split(line, "|")
	nameVals := parts[0]
	typ := "g"
	if len(parts) > 1 {
		typ = parts[1]
	}
	rate := 1.0
	var labels map[string]string
	for _, p := range parts[2:] {
		switch {
		case strings.HasPrefix(p, "@"):
			if r, err := strconv.ParseFloat(p[1:], 64); err == nil && r > 0 && r <= 1 {
				rate = r
			}
		case strings.HasPrefix(p, "#"):
			labels = map[string]string{}
			for _, t := range strings.Split(p[1:], ",") {
				k, v, _ := strings.Cut(t, ":")
				if k = strings.TrimSpace(k); k != "" {
					labels[k] = strings.TrimSpace(v)
				}
			}
		}
	}
	segs := strings.Split(nameVals, ":")
	name := strings.TrimSpace(segs[0])
	if name == "" {
		return
	}
	kind, ok := sdTypes[typ]
	if !ok {
		return
	}
	vals := segs[1:]
	if len(vals) == 0 {
		vals = []string{"1"} // "name|c" counts one event
		if kind == sdGauge || kind == sdTimer || kind == sdHistogram {
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.metrics[name]
	if m == nil || m.typ != kind {
		m = &sdMetric{name: name, typ: kind}
		s.metrics[name] = m
	}
	if labels != nil {
		m.labels = labels
	}
	m.updated = time.Now()
	for _, raw := range vals {
		raw = strings.TrimSpace(raw)
		s.events[kind].Add(1)
		m.events++
		switch kind {
		case sdSet:
			if m.set == nil {
				m.set = map[string]struct{}{}
			}
			m.set[raw] = struct{}{}
			continue
		case sdDictionary:
			if m.dict == nil {
				m.dict = map[string]float64{}
			}
			m.dict[raw]++
			continue
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		switch kind {
		case sdGauge:
			if raw[0] == '+' || raw[0] == '-' {
				m.value += v // relative change
			} else {
				m.value = v
			}
		case sdCounter, sdMeter:
			m.value += v / rate
		case sdTimer, sdHistogram:
			m.samples = append(m.samples, v)
			m.last = v
		}
	}
}

// flush computes each metric's interval values and resets per-interval state.
func (s *Statsd) flush() []*sdMetric {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*sdMetric, 0, len(s.metrics))
	for name, m := range s.metrics {
		if s.cfg.ObsoleteAfter > 0 && time.Since(m.updated) > s.cfg.ObsoleteAfter {
			delete(s.metrics, name)
			continue
		}
		st := map[string]float64{"events": m.events}
		switch m.typ {
		case sdGauge:
			st["last"] = m.value
		case sdCounter, sdMeter:
			st["last"] = m.value
		case sdSet:
			st["last"] = float64(len(m.set))
			m.set = nil
		case sdDictionary:
			for k, v := range m.dict {
				st["dict:"+k] = v
			}
		case sdTimer, sdHistogram:
			if len(m.samples) > 0 {
				x := append([]float64(nil), m.samples...)
				sort.Float64s(x)
				var sum float64
				for _, v := range x {
					sum += v
				}
				avg := sum / float64(len(x))
				var sq float64
				for _, v := range x {
					sq += (v - avg) * (v - avg)
				}
				st["min"], st["max"], st["sum"], st["average"] = x[0], x[len(x)-1], sum, avg
				st["median"] = quantile(x, 50)
				st["percentile"] = quantile(x, s.cfg.Percentile)
				st["stddev"] = math.Sqrt(sq / float64(len(x)))
				st["last"] = m.last
				m.samples = m.samples[:0]
			} else if m.stats != nil {
				// no new samples: repeat the previous interval's statistics
				for _, k := range []string{"min", "max", "average", "median", "percentile", "stddev", "last"} {
					st[k] = m.stats[k]
				}
				st["sum"] = 0
			}
		}
		m.stats = st
		cp := *m
		cp.dict = nil
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// quantile returns the p-th percentile of sorted x (nearest rank).
func quantile(x []float64, p float64) float64 {
	if len(x) == 0 {
		return 0
	}
	i := int(math.Ceil(p/100*float64(len(x)))) - 1
	return x[max(0, min(i, len(x)-1))]
}

// Collect emits private, synthetic and statistics charts.
func (s *Statsd) Collect(b *Batch) error {
	ms := s.flush()
	byName := make(map[string]*sdMetric, len(ms))
	for _, m := range ms {
		byName[m.name] = m
	}
	for _, m := range ms {
		if s.wantPrivate(m.name) {
			s.emitPrivate(b, m)
		}
	}
	for _, a := range s.apps {
		s.emitApp(b, a, ms, byName)
	}
	s.emitOwn(b, ms)
	return nil
}

func (s *Statsd) wantPrivate(name string) bool {
	for _, a := range s.apps {
		if a.privateCharts != nil && pattern.Match(a.metrics, name) {
			return *a.privateCharts
		}
	}
	if s.cfg.PrivateCharts != nil && !*s.cfg.PrivateCharts {
		return false
	}
	if s.cfg.PrivateChartsMatching != "" && !pattern.Match(s.cfg.PrivateChartsMatching, name) {
		return false
	}
	return true
}

var sdUnits = map[string]string{sdGauge: "value", sdCounter: "events/s", sdMeter: "events/s", sdTimer: "milliseconds", sdHistogram: "value", sdSet: "entries", sdDictionary: "events/s"}

func (s *Statsd) emitPrivate(b *Batch, m *sdMetric) {
	id := "statsd_" + m.typ + "." + sanitize(m.name)
	c := s.charts[id]
	if c == nil {
		if s.privateCount >= s.cfg.MaxPrivateCharts {
			return
		}
		s.privateCount++
		family := m.name
		if i := strings.IndexByte(m.name, '.'); i > 0 {
			family = m.name[:i]
		}
		c = &model.ChartDef{ID: id, Section: "StatsD", Family: family, Context: "statsd_" + m.typ + "." + m.name, Title: fmt.Sprintf("statsd private chart for %s %s", m.typ, m.name),
			Units: sdUnits[m.typ], Type: "line", Priority: 91000, UpdateEvery: 1, Plugin: "statsd", Labels: map[string]string{"metric_type": m.typ, "metric": m.name}}
		for k, v := range m.labels {
			switch k {
			case "units":
				c.Units = v
			case "title":
				c.Title = v
			case "family":
				c.Family = v
			default:
				c.Labels[k] = v
			}
		}
		switch m.typ {
		case sdGauge:
			c.Dims = dims(model.AlgAbsolute, 1, 1, "gauge")
		case sdCounter, sdMeter:
			c.Dims = dims(model.AlgIncremental, 1, 1, m.typ)
		case sdSet:
			c.Dims = dims(model.AlgAbsolute, 1, 1, "set")
		case sdTimer, sdHistogram:
			c.Dims = dims(model.AlgAbsolute, 1, 1, "min", "max", "average", "percentile", "median", "stddev", "sum")
			c.Dims[3].Name = fmt.Sprintf("%gth", s.cfg.Percentile)
		case sdDictionary:
			c.Type = "stacked"
		}
		s.charts[id] = c
	}
	vals := map[string]float64{}
	switch m.typ {
	case sdGauge:
		vals["gauge"] = m.stats["last"]
	case sdCounter, sdMeter:
		vals[m.typ] = m.stats["last"]
	case sdSet:
		vals["set"] = m.stats["last"]
	case sdTimer, sdHistogram:
		for _, k := range []string{"min", "max", "average", "percentile", "median", "stddev", "sum"} {
			vals[k] = m.stats[k]
		}
	case sdDictionary:
		var keys []string
		for k, v := range m.stats {
			if strings.HasPrefix(k, "dict:") {
				keys = append(keys, sanitize(k[5:]))
				vals[sanitize(k[5:])] = v
			}
		}
		sort.Strings(keys)
		if len(keys) == 0 {
			return
		}
		if setDims(c, model.AlgIncremental, 1, 1, keys) {
			// keep the original values as names
			for k := range m.stats {
				if strings.HasPrefix(k, "dict:") {
					for i := range c.Dims {
						if c.Dims[i].ID == sanitize(k[5:]) {
							c.Dims[i].Name = k[5:]
						}
					}
				}
			}
		}
	}
	b.Emit(c, vals)
}

// emitApp publishes an app's synthetic charts.
func (s *Statsd) emitApp(b *Batch, a *sdApp, ms []*sdMetric, byName map[string]*sdMetric) {
	for _, ch := range a.charts {
		var dd []model.DimDef
		vals := map[string]float64{}
		any := false
		for _, d := range ch.dims {
			var targets []*sdMetric
			if d.isPattern {
				for _, m := range ms {
					if pattern.Match(d.metric, m.name) {
						targets = append(targets, m)
					}
				}
			} else if m := byName[d.metric]; m != nil {
				targets = append(targets, m)
			}
			if len(targets) == 0 && !d.isPattern {
				// declared dimension without data yet: keep its place
				targets = append(targets, &sdMetric{name: d.metric, stats: nil})
			}
			for _, m := range targets {
				id := d.name
				if d.isPattern || id == "" {
					id = strings.TrimPrefix(m.name, a.name+".")
					if d.name != "" {
						id = d.name + id
					}
				}
				name := id
				if dn, ok := a.dictionary[id]; ok {
					name = dn
				}
				alg := model.AlgAbsolute
				if d.valueType == "events" || (d.valueType == "last" && (m.typ == sdCounter || m.typ == sdMeter)) {
					alg = model.AlgIncremental
				}
				dd = append(dd, model.DimDef{ID: sanitize(id), Name: name, Algorithm: alg, Multiplier: d.mul, Divisor: d.div, Hidden: d.hidden})
				if m.stats != nil {
					if v, ok := m.stats[d.valueType]; ok {
						vals[sanitize(id)] = v
						any = true
					}
				}
			}
		}
		if !any {
			continue
		}
		if ch.def == nil || !sameDims(ch.def.Dims, dd) {
			ch.def = &model.ChartDef{ID: a.name + "." + ch.id, Section: a.name, Family: ch.family, Context: ch.context, Title: ch.title, Units: ch.units,
				Type: ch.typ, Priority: ch.priority, UpdateEvery: 1, Plugin: "statsd", Module: a.name, Dims: dd}
		}
		b.Emit(ch.def, vals)
	}
}

func sameDims(a, b []model.DimDef) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}

func (s *Statsd) emitOwn(b *Batch, ms []*sdMetric) {
	counts := map[string]float64{}
	for _, m := range ms {
		counts[m.typ+"s"]++
	}
	types := []string{"gauges", "counters", "timers", "meters", "histograms", "sets", "dictionaries"}
	own := func(id, title, units, typ string, prio int, d []model.DimDef) *model.ChartDef {
		c := s.charts[id]
		if c == nil {
			c = &model.ChartDef{ID: id, Section: "Vitals Agent", Family: "statsd", Context: id, Title: title, Units: units, Type: typ, Priority: 99200 + prio,
				UpdateEvery: 1, Plugin: "statsd", Dims: d, Labels: map[string]string{"_ml": "off"}}
			s.charts[id] = c
		}
		return c
	}
	if counts["dictionarys"] > 0 {
		counts["dictionaries"] = counts["dictionarys"]
	}
	b.Emit(own("netdata.statsd_metrics", "Metrics in the StatsD server", "metrics", "stacked", 0, dims(model.AlgAbsolute, 1, 1, types...)), counts)
	ev := map[string]float64{}
	var evTypes []string
	for _, t := range []string{sdGauge, sdCounter, sdTimer, sdMeter, sdHistogram, sdSet, sdDictionary} {
		evTypes = append(evTypes, t+"s")
		ev[t+"s"] = float64(s.events[t].Load())
	}
	b.Emit(own("netdata.statsd_events", "Events processed by the StatsD server", "events/s", "stacked", 1, dims(model.AlgIncremental, 1, 1, evTypes...)), ev)
	b.Emit(own("netdata.statsd_packets", "Network packets processed by the StatsD server", "packets/s", "line", 2, dims(model.AlgIncremental, 1, 1, "packets")),
		map[string]float64{"packets": float64(s.packets.Load())})
	b.Emit(own("netdata.statsd_bytes", "Bytes read by the StatsD server", "kilobits/s", "area", 3, dims(model.AlgIncremental, 8, 1000, "bytes")),
		map[string]float64{"bytes": float64(s.bytes.Load())})
	b.Emit(own("netdata.tcp_connected", "StatsD server TCP connected sockets", "sockets", "line", 4, dims(model.AlgAbsolute, 1, 1, "connected")),
		map[string]float64{"connected": float64(s.tcpConnected.Load())})
	b.Emit(own("netdata.private_charts", "Private metric charts created by the StatsD server", "charts", "area", 5, dims(model.AlgAbsolute, 1, 1, "charts")),
		map[string]float64{"charts": float64(s.privateCount)})
}

// ---- statsd.d configuration files ----

func parseStatsdConf(path string) ([]*sdApp, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var apps []*sdApp
	var app *sdApp
	var chart *sdAppChart
	inDict := false
	sc := bufio.NewScanner(f)
	ln := 0
	for sc.Scan() {
		ln++
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, ";") {
			continue
		}
		if strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]") {
			sec := strings.TrimSpace(l[1 : len(l)-1])
			inDict, chart = false, nil
			switch {
			case sec == "app":
				app = &sdApp{dictionary: map[string]string{}}
				apps = append(apps, app)
			case app == nil:
				return nil, fmt.Errorf("%s:%d: [%s] before any [app]", path, ln, sec)
			case sec == "dictionary":
				inDict = true
			default:
				chart = &sdAppChart{id: sec, title: sec, family: sec, units: "value", typ: "line", priority: 91000 + len(app.charts)}
				app.charts = append(app.charts, chart)
			}
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok || app == nil {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch {
		case inDict:
			app.dictionary[k] = v
		case chart == nil:
			switch k {
			case "name":
				app.name = v
			case "metrics":
				app.metrics = v
			case "private charts":
				b := isYes(v)
				app.privateCharts = &b
			case "gaps when not collected":
				app.gaps = isYes(v)
			}
		default:
			switch k {
			case "name":
				chart.id = v
			case "title":
				chart.title = v
			case "family":
				chart.family = v
			case "context":
				chart.context = v
			case "units":
				chart.units = v
			case "priority":
				chart.priority, _ = strconv.Atoi(v)
			case "type":
				chart.typ = v
			case "dimension":
				d, err := parseStatsdDim(v)
				if err != nil {
					return nil, fmt.Errorf("%s:%d: %v", path, ln, err)
				}
				chart.dims = append(chart.dims, d)
			}
		}
	}
	for _, a := range apps {
		if a.name == "" {
			return nil, fmt.Errorf("%s: an [app] has no name", path)
		}
		for _, c := range a.charts {
			if c.context == "" {
				c.context = a.name + "." + c.id
			}
		}
	}
	return apps, sc.Err()
}

func isYes(v string) bool {
	switch strings.ToLower(v) {
	case "yes", "true", "on", "1":
		return true
	}
	return false
}

// parseStatsdDim parses "[pattern] METRIC NAME TYPE MULTIPLIER DIVISOR OPTIONS".
func parseStatsdDim(v string) (sdAppDim, error) {
	w := splitQuoted(v)
	d := sdAppDim{valueType: "last", mul: 1, div: 1}
	if len(w) > 0 && w[0] == "pattern" {
		d.isPattern = true
		w = w[1:]
	}
	if len(w) == 0 {
		return d, errors.New("dimension without a metric")
	}
	d.metric = w[0]
	if len(w) > 1 {
		d.name = w[1]
	} else if !d.isPattern {
		d.name = w[0]
	}
	if len(w) > 2 {
		d.valueType = strings.ToLower(w[2])
		if d.valueType == "avg" {
			d.valueType = "average"
		}
	}
	if len(w) > 3 {
		if m, err := strconv.ParseFloat(w[3], 64); err == nil && m != 0 {
			d.mul = m
		}
	}
	if len(w) > 4 {
		if x, err := strconv.ParseFloat(w[4], 64); err == nil && x != 0 {
			d.div = x
		}
	}
	if len(w) > 5 && strings.Contains(strings.Join(w[5:], " "), "hidden") {
		d.hidden = true
	}
	switch d.valueType {
	case "events", "last", "min", "max", "sum", "average", "percentile", "median", "stddev":
	default:
		return d, fmt.Errorf("unknown dimension type %q", d.valueType)
	}
	return d, nil
}

// splitQuoted splits on spaces, keeping 'quoted' or "quoted" words together.
func splitQuoted(s string) []string {
	var out []string
	var cur strings.Builder
	var q rune
	has := false
	for _, r := range s {
		switch {
		case q != 0 && r == q:
			q = 0
		case q == 0 && (r == '\'' || r == '"'):
			q, has = r, true
		case q == 0 && (r == ' ' || r == '\t'):
			if cur.Len() > 0 || has {
				out = append(out, cur.String())
				cur.Reset()
				has = false
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 || has {
		out = append(out, cur.String())
	}
	return out
}
