// Package ml implements unsupervised per-metric anomaly detection.
//
// Every dimension gets its own model: feature vectors are built from the
// differenced, smoothed and lagged series, clustered with k-means (k=2) over
// a recent training window, and new points are flagged anomalous when their
// distance to the nearest centroid is at or beyond the 99th-percentile-of-range
// distance seen during training.
package ml

import (
	"math"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"vitals/internal/storage"
)

const (
	smoothN  = 3
	lagN     = 5
	featDim  = lagN + 1
	window   = 1 + (smoothN - 1) + lagN + 1 // raw values needed for one feature vector
	k        = 2
	maxIters = 12
)

// Config controls training.
type Config struct {
	Enabled        bool          `yaml:"enabled"`
	TrainWindow    time.Duration `yaml:"train_window"`
	MinTrainWindow time.Duration `yaml:"min_train_window"`
	RetrainEvery   time.Duration `yaml:"retrain_every"`
	Threshold      float64       `yaml:"threshold"`
	MaxSamples     int           `yaml:"max_samples"`
	TrainPerSecond int           `yaml:"train_per_second"`
}

// DefaultConfig returns the stock ML configuration.
func DefaultConfig() Config {
	return Config{Enabled: true, TrainWindow: 6 * time.Hour, MinTrainWindow: 5 * time.Minute,
		RetrainEvery: 3 * time.Hour, Threshold: 0.99, MaxSamples: 4000, TrainPerSecond: 10}
}

// Model is a trained k-means model.
type Model struct {
	C        [k][featDim]float64
	Min, Max float64
	Trained  int64 // unix time
	Span     int64 // seconds of data trained on
}

type detector struct {
	model     atomic.Pointer[Model]
	mu        sync.Mutex
	ring      [window]float64
	n         int
	pos       int
	lastTry   int64
	nextTry   int64 // no training before (too little history until then)
	anomalous bool
}

// Engine owns all detectors.
type Engine struct {
	cfg   Config
	store *storage.Store

	mu   sync.RWMutex
	dets map[string]*detector

	trainedTotal atomic.Int64
	trainingUs   atomic.Int64
}

// New creates an ML engine.
func New(cfg Config, store *storage.Store) *Engine {
	if cfg.Threshold <= 0 || cfg.Threshold > 1 {
		cfg.Threshold = 0.99
	}
	if cfg.MaxSamples <= 0 {
		cfg.MaxSamples = 4000
	}
	if cfg.TrainPerSecond <= 0 {
		cfg.TrainPerSecond = 10
	}
	if cfg.TrainWindow <= 0 {
		cfg.TrainWindow = 6 * time.Hour
	}
	if cfg.MinTrainWindow <= 0 {
		cfg.MinTrainWindow = 5 * time.Minute
	}
	if cfg.RetrainEvery <= 0 {
		cfg.RetrainEvery = 3 * time.Hour
	}
	return &Engine{cfg: cfg, store: store, dets: map[string]*detector{}}
}

// Enabled reports whether detection is on.
func (e *Engine) Enabled() bool { return e != nil && e.cfg.Enabled }

// Detect pushes a new value for key and returns whether it is anomalous.
func (e *Engine) Detect(key string, v float64) bool {
	if !e.Enabled() {
		return false
	}
	e.mu.RLock()
	d := e.dets[key]
	e.mu.RUnlock()
	if d == nil {
		e.mu.Lock()
		if d = e.dets[key]; d == nil {
			d = &detector{}
			e.dets[key] = d
		}
		e.mu.Unlock()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if math.IsNaN(v) {
		d.n = 0
		return false
	}
	d.ring[d.pos] = v
	d.pos = (d.pos + 1) % window
	if d.n < window {
		d.n++
	}
	m := d.model.Load()
	if m == nil || d.n < window {
		return false
	}
	var buf [window]float64
	for i := 0; i < window; i++ {
		buf[i] = d.ring[(d.pos+i)%window]
	}
	f, ok := featureAt(buf[:], window-1)
	if !ok {
		return false
	}
	d.anomalous = m.score(f) >= e.cfg.Threshold
	return d.anomalous
}

// featureAt builds the feature vector ending at index i of x.
func featureAt(x []float64, i int) ([featDim]float64, bool) {
	var f [featDim]float64
	for l := 0; l <= lagN; l++ {
		var s float64
		for j := 0; j < smoothN; j++ {
			idx := i - l - j
			if idx < 1 {
				return f, false
			}
			a, b := x[idx], x[idx-1]
			if math.IsNaN(a) || math.IsNaN(b) {
				return f, false
			}
			s += a - b
		}
		f[l] = s / smoothN
	}
	return f, true
}

// smoothedDiffs returns, for each index k of x, the mean of the last
// smoothN differences ending at k (NaN where one is missing): the values
// featureAt computes, once for the whole series.
func smoothedDiffs(x []float64) []float64 {
	sm := make([]float64, len(x))
	for k := range sm {
		if k < smoothN {
			sm[k] = math.NaN()
			continue
		}
		var s float64
		for j := 0; j < smoothN; j++ {
			s += x[k-j] - x[k-j-1] // NaN in, NaN out
		}
		sm[k] = s / smoothN
	}
	return sm
}

// featureFrom is featureAt from smoothedDiffs.
func featureFrom(sm []float64, i int) ([featDim]float64, bool) {
	var f [featDim]float64
	for l := 0; l <= lagN; l++ {
		v := sm[i-l]
		if math.IsNaN(v) {
			return f, false
		}
		f[l] = v
	}
	return f, true
}

func dist(a, b *[featDim]float64) float64 { return math.Sqrt(dist2(a, b)) }

// dist2 is the squared distance, enough to compare distances.
func dist2(a, b *[featDim]float64) float64 {
	var s float64
	for i := 0; i < featDim; i++ {
		d := a[i] - b[i]
		s += d * d
	}
	return s
}

func (m *Model) nearest(f *[featDim]float64) float64 {
	best := math.Inf(1)
	for c := 0; c < k; c++ {
		if d := dist(f, &m.C[c]); d < best {
			best = d
		}
	}
	return best
}

func (m *Model) score(f [featDim]float64) float64 {
	d := m.nearest(&f)
	rng := m.Max - m.Min
	if rng <= 1e-12 {
		if d > m.Max+1e-9*(1+math.Abs(m.Max)) {
			return 1
		}
		return 0
	}
	return (d - m.Min) / rng
}

// Train fits a model to the raw series x (NaN = gap).
func Train(x []float64, maxSamples int, rnd *rand.Rand) *Model {
	// a uniform sample of the feature vectors (reservoir sampling), so the
	// vectors of the whole window are not all kept in memory
	sample := make([][featDim]float64, 0, min(maxSamples, max(len(x)-window+1, 0)))
	sm := smoothedDiffs(x)
	seen := 0
	for i := window - 1; i < len(x); i++ {
		f, ok := featureFrom(sm, i)
		if !ok {
			continue
		}
		seen++
		if len(sample) < maxSamples {
			sample = append(sample, f)
		} else if j := rnd.Intn(seen); j < maxSamples {
			sample[j] = f
		}
	}
	if seen < 30 {
		return nil
	}
	m := &Model{}
	// init: one random point, then the farthest point from it (k-means++ for k=2)
	m.C[0] = sample[rnd.Intn(len(sample))]
	far, fd := 0, -1.0
	for i := range sample {
		if d := dist2(&sample[i], &m.C[0]); d > fd {
			far, fd = i, d
		}
	}
	m.C[1] = sample[far]
	assign := make([]int, len(sample))
	for it := 0; it < maxIters; it++ {
		changed := false
		for i := range sample {
			c := 0
			if dist2(&sample[i], &m.C[1]) < dist2(&sample[i], &m.C[0]) {
				c = 1
			}
			if c != assign[i] || it == 0 {
				changed = changed || c != assign[i]
				assign[i] = c
			}
		}
		var sums [k][featDim]float64
		var cnt [k]int
		for i := range sample {
			c := assign[i]
			cnt[c]++
			for j := 0; j < featDim; j++ {
				sums[c][j] += sample[i][j]
			}
		}
		for c := 0; c < k; c++ {
			if cnt[c] == 0 {
				continue
			}
			for j := 0; j < featDim; j++ {
				m.C[c][j] = sums[c][j] / float64(cnt[c])
			}
		}
		if !changed && it > 0 {
			break
		}
	}
	// the range of distances to the nearest centroid, squared until the end
	m.Min, m.Max = math.Inf(1), math.Inf(-1)
	for i := window - 1; i < len(x); i++ {
		f, ok := featureFrom(sm, i)
		if !ok {
			continue
		}
		d := min(dist2(&f, &m.C[0]), dist2(&f, &m.C[1]))
		if d < m.Min {
			m.Min = d
		}
		if d > m.Max {
			m.Max = d
		}
	}
	m.Min, m.Max = math.Sqrt(m.Min), math.Sqrt(m.Max)
	return m
}

// Run trains models in the background until stop is closed.
func (e *Engine) Run(stop <-chan struct{}) {
	if !e.Enabled() {
		return
	}
	rnd := rand.New(rand.NewSource(time.Now().UnixNano()))
	tk := time.NewTicker(time.Second)
	defer tk.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tk.C:
		}
		now := time.Now().Unix()
		type cand struct {
			key string
			d   *detector
		}
		var due []cand
		e.mu.RLock()
		for key, d := range e.dets {
			if e.needsTraining(d, now) {
				due = append(due, cand{key, d})
				if len(due) >= e.cfg.TrainPerSecond {
					break
				}
			}
		}
		e.mu.RUnlock()
		began := time.Now()
		for _, c := range due {
			c.d.lastTry = now
			x, every := e.store.RawSince(c.key, now-int64(e.cfg.TrainWindow.Seconds()), now)
			valid := 0
			for _, v := range x {
				if !math.IsNaN(v) {
					valid++
				}
			}
			if have, need := int64(valid)*every, int64(e.cfg.MinTrainWindow.Seconds()); have < need {
				c.d.nextTry = now + need - have // when it can have enough
				continue
			}
			if m := Train(x, e.cfg.MaxSamples, rnd); m != nil {
				m.Trained = now
				m.Span = int64(valid) * every
				c.d.model.Store(m)
				e.trainedTotal.Add(1)
			}
		}
		if len(due) > 0 {
			e.trainingUs.Add(time.Since(began).Microseconds())
		}
	}
}

func (e *Engine) needsTraining(d *detector, now int64) bool {
	m := d.model.Load()
	if now-d.lastTry < 60 || now < d.nextTry {
		return false
	}
	if m == nil {
		// Try right away: after a restart the history is already on disk. Run()
		// skips series with less than MinTrainWindow of data, and waits until
		// they can have it.
		return true
	}
	// While the history is short, retrain once it has doubled: after 5, 10,
	// 20, 40 minutes... up to RetrainEvery.
	interval := min(max(m.Span, 300), int64(e.cfg.RetrainEvery.Seconds()))
	return now-m.Trained >= interval
}

// Forget drops detectors whose key has the given prefix.
func (e *Engine) Forget(prefix string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for k := range e.dets {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			delete(e.dets, k)
		}
	}
}

// Stats returns detector counts.
type Stats struct {
	Detectors    int   `json:"detectors"`
	Trained      int   `json:"trained"`
	Anomalous    int   `json:"anomalous"`
	TrainingRuns int64 `json:"training_runs"`
	TrainingUs   int64 `json:"training_us"` // time spent training since start
}

func (e *Engine) Stats() Stats {
	var s Stats
	if e == nil {
		return s
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	s.Detectors = len(e.dets)
	for _, d := range e.dets {
		if d.model.Load() != nil {
			s.Trained++
		}
		d.mu.Lock()
		if d.anomalous {
			s.Anomalous++
		}
		d.mu.Unlock()
	}
	s.TrainingRuns = e.trainedTotal.Load()
	s.TrainingUs = e.trainingUs.Load()
	return s
}
