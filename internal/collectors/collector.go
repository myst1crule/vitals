// Package collectors gathers metrics. Each collector runs in its own goroutine
// on a time-aligned schedule and pushes values into the engine.
package collectors

import (
	"bufio"
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"vitals/internal/engine"
	"vitals/internal/model"
)

// Collector produces metrics.
type Collector interface {
	Name() string
	// Init prepares the collector. Returning an error disables it.
	Init() error
	// Collect gathers one sample set and emits it with b.
	Collect(b *Batch) error
}

// Interval lets a collector choose its own update frequency.
type Interval interface {
	Every() time.Duration
}

// Batch emits values for one collection cycle.
type Batch struct {
	T      int64
	host   *engine.Host
	plugin string
}

// Emit defines (if needed) and collects one chart. Dimension values are raw;
// the chart's dimension algorithms are applied by the engine.
func (b *Batch) Emit(def *model.ChartDef, vals map[string]float64) *engine.Chart {
	if def.Plugin == "" {
		def.Plugin = b.plugin
	}
	c := b.host.DefineChart(def)
	c.Collect(b.T, vals)
	return c
}

// Runner schedules collectors.
type Runner struct {
	host *engine.Host
	wg   sync.WaitGroup

	mu     sync.Mutex
	status map[string]*Status
}

// Status describes a collector's health.
type Status struct {
	Name     string  `json:"name"`
	Enabled  bool    `json:"enabled"`
	Every    float64 `json:"update_every"`
	LastErr  string  `json:"last_error,omitempty"`
	Runs     int64   `json:"runs"`
	Failures int64   `json:"failures"`
	Duration float64 `json:"last_duration_ms"`
}

// NewRunner creates a runner for host.
func NewRunner(h *engine.Host) *Runner {
	return &Runner{host: h, status: map[string]*Status{}}
}

// StartAuto starts an auto-detected collector: if Init fails it is retried
// quietly every few minutes instead of being disabled.
func (r *Runner) StartAuto(ctx context.Context, c Collector, every time.Duration) {
	go func() {
		for {
			if c.Init() == nil {
				r.start(ctx, c, every, true)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Minute):
			}
		}
	}()
}

// Start initializes c and runs it until ctx is cancelled.
func (r *Runner) Start(ctx context.Context, c Collector, every time.Duration) {
	r.start(ctx, c, every, false)
}

func (r *Runner) start(ctx context.Context, c Collector, every time.Duration, initDone bool) {
	if iv, ok := c.(Interval); ok && iv.Every() > 0 {
		every = iv.Every()
	}
	if every < time.Second {
		every = time.Second
	}
	st := &Status{Name: c.Name(), Every: every.Seconds()}
	r.mu.Lock()
	r.status[c.Name()] = st
	r.mu.Unlock()
	if initDone {
		log.Printf("collector %s: auto-detected", c.Name())
	} else if err := c.Init(); err != nil {
		r.mu.Lock()
		st.LastErr = err.Error()
		r.mu.Unlock()
		log.Printf("collector %s disabled: %v", c.Name(), err)
		return
	}
	r.mu.Lock()
	st.Enabled = true
	r.mu.Unlock()
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		step := int64(every / time.Second)
		for {
			now := time.Now()
			next := (now.Unix()/step + 1) * step
			wait := time.Until(time.Unix(next, 0)) + 5*time.Millisecond
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			b := &Batch{T: next, host: r.host, plugin: c.Name()}
			start := time.Now()
			err := safeCollect(c, b)
			r.mu.Lock()
			st.Runs++
			st.Duration = float64(time.Since(start).Microseconds()) / 1000
			if err != nil {
				st.Failures++
				st.LastErr = err.Error()
			} else {
				st.LastErr = ""
			}
			r.mu.Unlock()
		}
	}()
}

func safeCollect(c Collector, b *Batch) (err error) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("collector %s panicked: %v", c.Name(), p)
			err = errPanic
		}
	}()
	return c.Collect(b)
}

type constErr string

func (e constErr) Error() string { return string(e) }

const errPanic = constErr("collector panicked")

// Statuses lists collector states.
func (r *Runner) Statuses() []Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Status, 0, len(r.status))
	for _, s := range r.status {
		out = append(out, *s)
	}
	return out
}

// Wait blocks until all collectors stop.
func (r *Runner) Wait() { r.wg.Wait() }

// ---- helpers ----

// ProcRoot allows running against a different /proc (e.g. in containers: /host/proc).
var ProcRoot = "/proc"

// SysRoot is the sysfs mount point.
var SysRoot = "/sys"

func procPath(p ...string) string { return filepath.Join(append([]string{ProcRoot}, p...)...) }
func sysPath(p ...string) string  { return filepath.Join(append([]string{SysRoot}, p...)...) }

func readLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out, sc.Err()
}

func readString(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readInt(path string) (int64, bool) {
	v, err := strconv.ParseInt(readString(path), 10, 64)
	return v, err == nil
}

func pf(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func dims(alg string, mul, div float64, ids ...string) []model.DimDef {
	out := make([]model.DimDef, len(ids))
	for i, id := range ids {
		out[i] = model.DimDef{ID: id, Name: id, Algorithm: alg, Multiplier: mul, Divisor: div}
	}
	return out
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// sanitize makes a string safe as a chart/dimension id component.
func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// CollectOnce runs one collection of c for host h at time t (for tests and
// tools; the Runner schedules collectors in normal operation).
func CollectOnce(c Collector, h *engine.Host, t int64) error {
	return c.Collect(&Batch{T: t, host: h, plugin: c.Name()})
}
