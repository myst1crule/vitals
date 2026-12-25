// Package storage implements a tiered, disk-backed time-series database.
//
// Tier 0 keeps every collected sample (one value + anomaly bit per point).
// Higher tiers keep min/max/sum/count/anomaly-count aggregates at coarser
// resolution (per-minute and per-hour by default). Each tier writes compressed
// fixed-window pages into append-only data files and enforces a disk budget
// by deleting its oldest files.
package storage

import (
	"errors"
	"log"
	"math"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// TierConfig configures one storage tier.
type TierConfig struct {
	Every      int64 // seconds per point (ignored for tier 0)
	PagePoints int
	MaxBytes   int64
}

// DefaultTiers returns the stock tier layout.
func DefaultTiers() []TierConfig {
	return []TierConfig{
		{Every: 0, PagePoints: 1024, MaxBytes: 512 << 20},
		{Every: 60, PagePoints: 256, MaxBytes: 256 << 20},
		{Every: 3600, PagePoints: 256, MaxBytes: 128 << 20},
	}
}

type accum struct {
	t   int64
	pt  Point
	has bool
}

type series struct {
	mu    sync.Mutex
	every int64
	lastT int64
	open  []*page
	acc   []accum
}

// Store is the time-series database.
type Store struct {
	tiers []*tier
	cache *pageCache

	mu     sync.RWMutex
	series map[string]*series
	stop   chan struct{}
	wg     sync.WaitGroup

	ioErrs, fsErrs atomic.Int64
}

// Open opens (or creates) a store in dir.
func Open(dir string, cfg []TierConfig) (*Store, error) {
	if len(cfg) == 0 {
		cfg = DefaultTiers()
	}
	s := &Store{cache: newPageCache(8192), series: map[string]*series{}, stop: make(chan struct{})}
	for i, c := range cfg {
		if c.PagePoints <= 0 {
			c.PagePoints = 256
		}
		if i > 0 && c.Every <= 0 {
			c.Every = 60
		}
		t, err := openTier(filepath.Join(dir, "tier"+strconv.Itoa(i)), i, c.Every, c.PagePoints, c.MaxBytes)
		if err != nil {
			return nil, err
		}
		s.tiers = append(s.tiers, t)
	}
	s.wg.Add(1)
	go s.sweeper()
	return s, nil
}

// Tiers returns the number of tiers.
func (s *Store) Tiers() int { return len(s.tiers) }

// countErr counts a failed write: filesystem errors (full, read-only or
// over quota) apart from other I/O errors, like Netdata's dbengine.
func (s *Store) countErr(err error) {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || errors.Is(err, syscall.EROFS) {
		s.fsErrs.Add(1)
	} else {
		s.ioErrs.Add(1)
	}
}

// Errors returns how many writes failed since start: I/O and filesystem errors.
func (s *Store) Errors() (io, fs int64) { return s.ioErrs.Load(), s.fsErrs.Load() }

func (s *Store) getSeries(key string, every int64) *series {
	s.mu.RLock()
	sr := s.series[key]
	s.mu.RUnlock()
	if sr != nil {
		return sr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sr = s.series[key]; sr != nil {
		return sr
	}
	sr = &series{every: every, open: make([]*page, len(s.tiers)), acc: make([]accum, len(s.tiers))}
	// resume after whatever is already on disk, so we never write duplicates
	for _, t := range s.tiers {
		if _, last, _ := t.bounds(key); last > sr.lastT {
			sr.lastT = last
		}
		break // tier 0 is authoritative
	}
	s.series[key] = sr
	return sr
}

func floorTo(t, step int64) int64 {
	if step <= 1 {
		return t
	}
	r := t % step
	if r < 0 {
		r += step
	}
	return t - r
}

func ceilTo(t, step int64) int64 {
	f := floorTo(t, step)
	if f == t {
		return t
	}
	return f + step
}

// Append stores one sample. Samples must arrive in increasing time order per key;
// older or duplicate samples are ignored. NaN values record a gap.
func (s *Store) Append(key string, every int64, t int64, v float64, anomalous bool) {
	if every <= 0 {
		every = 1
	}
	sr := s.getSeries(key, every)
	sr.mu.Lock()
	defer sr.mu.Unlock()
	if sr.every != every {
		// update frequency changed: flush and start fresh pages
		s.flushSeries(key, sr, false)
		sr.every = every
	}
	t = floorTo(t, every)
	if t <= sr.lastT {
		return
	}
	sr.lastT = t
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	s.putTier0(key, sr, t, float32(v), anomalous)
	var a uint16
	if anomalous {
		a = 1
	}
	s.aggregate(key, sr, 1, t, Point{Min: float32(v), Max: float32(v), Sum: float32(v), Count: 1, Anom: a})
}

func (s *Store) pageFor(key string, sr *series, ti int, kind byte, t, every int64) *page {
	tr := s.tiers[ti]
	span := int64(tr.pagePoints) * every
	start := floorTo(t, span)
	p := sr.open[ti]
	if p != nil && (p.start != start || p.every != every) {
		if p.dirty {
			if err := tr.write(key, p); err != nil {
				s.countErr(err)
				log.Printf("storage: write tier%d: %v", ti, err)
			}
		}
		p = nil
	}
	if p == nil {
		p = newPage(kind, start, every, tr.pagePoints)
		sr.open[ti] = p
	}
	return p
}

func (s *Store) putTier0(key string, sr *series, t int64, v float32, anomalous bool) {
	p := s.pageFor(key, sr, 0, kindValues, t, sr.every)
	p.setValue(t, v, anomalous)
}

// aggregate feeds a point into tier ti's accumulator, emitting finished buckets.
func (s *Store) aggregate(key string, sr *series, ti int, t int64, pt Point) {
	if ti >= len(s.tiers) {
		return
	}
	every := s.tiers[ti].every
	bucket := ceilTo(t, every)
	acc := &sr.acc[ti]
	if acc.has && acc.t != bucket {
		s.emit(key, sr, ti, acc.t, acc.pt)
		acc.has = false
	}
	if !acc.has {
		acc.t, acc.pt, acc.has = bucket, pt, true
	} else {
		acc.pt = mergePoint(acc.pt, pt)
	}
}

func (s *Store) emit(key string, sr *series, ti int, t int64, pt Point) {
	p := s.pageFor(key, sr, ti, kindAgg, t, s.tiers[ti].every)
	p.addPoint(t, pt)
	s.aggregate(key, sr, ti+1, t, pt)
}

// flushSeries writes open pages (and partial aggregates if final) to disk.
func (s *Store) flushSeries(key string, sr *series, final bool) {
	if final {
		for ti := 1; ti < len(s.tiers); ti++ {
			if sr.acc[ti].has {
				s.emit(key, sr, ti, sr.acc[ti].t, sr.acc[ti].pt)
				sr.acc[ti].has = false
			}
		}
	}
	for ti, p := range sr.open {
		if p != nil && p.dirty {
			if err := s.tiers[ti].write(key, p); err != nil {
				s.countErr(err)
				log.Printf("storage: flush tier%d: %v", ti, err)
			}
			p.dirty = false
		}
		if final {
			sr.open[ti] = nil
		}
	}
}

// sweeper flushes series that stopped receiving data.
func (s *Store) sweeper() {
	defer s.wg.Done()
	tk := time.NewTicker(time.Minute)
	defer tk.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-tk.C:
		}
		now := time.Now().Unix()
		s.mu.RLock()
		var stale []string
		for k, sr := range s.series {
			sr.mu.Lock()
			idle := now-sr.lastT > 600 && now-sr.lastT > 10*sr.every
			sr.mu.Unlock()
			if idle {
				stale = append(stale, k)
			}
		}
		s.mu.RUnlock()
		for _, k := range stale {
			s.mu.Lock()
			sr := s.series[k]
			delete(s.series, k)
			s.mu.Unlock()
			if sr != nil {
				sr.mu.Lock()
				s.flushSeries(k, sr, true)
				sr.mu.Unlock()
			}
		}
	}
}

// Close flushes everything and closes files.
func (s *Store) Close() {
	close(s.stop)
	s.wg.Wait()
	s.mu.Lock()
	for k, sr := range s.series {
		sr.mu.Lock()
		s.flushSeries(k, sr, true)
		sr.mu.Unlock()
	}
	s.mu.Unlock()
	for _, t := range s.tiers {
		t.close()
	}
}

// ---- reading ----

func (s *Store) readPage(ti int, r pageRef) *page {
	ck := cacheKey{ti, r.file.id, r.off}
	if p := s.cache.get(ck); p != nil {
		return p
	}
	buf := make([]byte, r.length)
	if _, err := r.file.f.ReadAt(buf, r.off); err != nil {
		return nil
	}
	_, p, err := decodeRecord(buf)
	if err != nil {
		return nil
	}
	s.cache.put(ck, p)
	return p
}

// scan calls fn for each stored point of key in tier ti with after < t <= before.
func (s *Store) scan(key string, ti int, after, before int64, fn func(t int64, pt Point)) {
	for _, r := range s.tiers[ti].refs(key, after, before) {
		if p := s.readPage(ti, r); p != nil {
			p.each(after, before, fn)
		}
	}
	s.mu.RLock()
	sr := s.series[key]
	s.mu.RUnlock()
	if sr == nil {
		return
	}
	sr.mu.Lock()
	var open *page
	if p := sr.open[ti]; p != nil && p.last > after && p.first <= before && p.first != 0 {
		open = p.clone()
	}
	var acc accum
	if ti > 0 {
		acc = sr.acc[ti]
	}
	sr.mu.Unlock()
	if open != nil {
		open.each(after, before, fn)
	}
	// include the in-progress aggregate so coarse tiers are not stale
	if acc.has && acc.t > after && acc.t <= before {
		fn(acc.t, acc.pt)
	}
}

// Bounds returns the first and last timestamps and the point interval of key in tier ti.
func (s *Store) Bounds(key string, ti int) (first, last, every int64) {
	first, last, every = s.tiers[ti].bounds(key)
	s.mu.RLock()
	sr := s.series[key]
	s.mu.RUnlock()
	if sr != nil {
		sr.mu.Lock()
		if p := sr.open[ti]; p != nil && p.first != 0 {
			if first == 0 || p.first < first {
				first = p.first
			}
			if p.last > last {
				last = p.last
			}
			every = p.every
		}
		if ti > 0 && sr.acc[ti].has && sr.acc[ti].t > last {
			last = sr.acc[ti].t
			if first == 0 {
				first = last
			}
		}
		if ti == 0 && every == 0 {
			every = sr.every
		}
		sr.mu.Unlock()
	}
	if ti > 0 {
		every = s.tiers[ti].every
	}
	return
}

// TierEvery returns the nominal resolution of tier ti (0 = per-series).
func (s *Store) TierEvery(ti int) int64 { return s.tiers[ti].every }

// Retention describes a tier's disk usage and span.
type Retention struct {
	Tier     int   `json:"tier"`
	Every    int64 `json:"every"`
	Oldest   int64 `json:"oldest"`
	Bytes    int64 `json:"disk_bytes"`
	MaxBytes int64 `json:"disk_max_bytes"`
	Files    int   `json:"files"`
}

// Retention reports per-tier stats.
func (s *Store) Retention() []Retention {
	var out []Retention
	for i, t := range s.tiers {
		t.mu.RLock()
		r := Retention{Tier: i, Every: t.every, Bytes: t.total, MaxBytes: t.maxBytes, Files: len(t.files)}
		t.mu.RUnlock()
		r.Oldest = t.oldest()
		out = append(out, r)
	}
	return out
}

// ChooseTier picks the best tier for a query given the reference key.
//
// Each tier with data is scored by coverage (the fraction of [after, before]
// it holds) times resolution adequacy (1 when its interval is at most the
// requested point spacing, falling off as it gets coarser). Among tiers that
// score about the same, the coarsest one still fine enough wins: it is cheaper.
func (s *Store) ChooseTier(key string, after, before int64, points int) int {
	if points <= 0 {
		points = 1
	}
	span := before - after
	if span <= 0 {
		span = 1
	}
	want := float64(span) / float64(points)
	best, bestScore := -1, -1.0
	for ti := range s.tiers {
		first, last, every := s.Bounds(key, ti)
		if first == 0 {
			continue
		}
		if every <= 0 {
			every = s.tiers[ti].every
		}
		if every <= 0 {
			every = 1
		}
		lo, hi := max(after, first-every), min(before, last)
		cov := 0.0
		if hi > lo {
			cov = float64(hi-lo) / float64(span)
		}
		score := cov * math.Min(1, want/float64(every))
		switch {
		case best == -1, score > bestScore+0.02:
			best, bestScore = ti, score
		case score >= bestScore-0.02 && float64(every) <= want:
			best, bestScore = ti, math.Max(score, bestScore)
		}
	}
	if best == -1 {
		return 0
	}
	return best
}

// Grid is a set of query buckets. Bucket i covers (End(i)-Step, End(i)].
type Grid struct {
	First int64
	Step  int64
	N     int
}

// End returns the timestamp of bucket i.
func (g Grid) End(i int) int64 { return g.First + int64(i)*g.Step }

// MakeGrid builds an aligned grid for [after, before] with about points buckets.
func MakeGrid(after, before int64, points int, minStep int64) Grid {
	if minStep <= 0 {
		minStep = 1
	}
	if points <= 0 {
		points = int(before - after)
	}
	if points <= 0 {
		points = 1
	}
	span := before - after
	step := (span + int64(points) - 1) / int64(points)
	step = ceilTo(step, minStep)
	if step < minStep {
		step = minStep
	}
	last := floorTo(before, step)
	first := floorTo(after, step) + step
	if last < first {
		last = first
	}
	return Grid{First: first, Step: step, N: int((last-first)/step) + 1}
}

// Result of a single-series query.
type Result struct {
	Values  []float64
	Anomaly []float64 // anomaly rate 0..100 per bucket
}

// Query aggregates key's points of tier ti into grid buckets using group
// (average, min, max, sum, sum-of-values per second). Empty buckets are NaN.
func (s *Store) Query(key string, ti int, g Grid, group string) Result {
	n := g.N
	sum := make([]float64, n)
	cnt := make([]float64, n)
	mn := make([]float64, n)
	mx := make([]float64, n)
	an := make([]float64, n)
	for i := range mn {
		mn[i] = math.Inf(1)
		mx[i] = math.Inf(-1)
	}
	base := g.First - g.Step
	s.scan(key, ti, base, g.End(n-1), func(t int64, pt Point) {
		i := int((t - base - 1) / g.Step)
		if i < 0 || i >= n {
			return
		}
		sum[i] += float64(pt.Sum)
		cnt[i] += float64(pt.Count)
		an[i] += float64(pt.Anom)
		if float64(pt.Min) < mn[i] {
			mn[i] = float64(pt.Min)
		}
		if float64(pt.Max) > mx[i] {
			mx[i] = float64(pt.Max)
		}
	})
	res := Result{Values: make([]float64, n), Anomaly: make([]float64, n)}
	for i := 0; i < n; i++ {
		if cnt[i] == 0 {
			res.Values[i] = math.NaN()
			res.Anomaly[i] = math.NaN()
			continue
		}
		switch group {
		case "min":
			res.Values[i] = mn[i]
		case "max":
			res.Values[i] = mx[i]
		case "sum":
			res.Values[i] = sum[i]
		default:
			res.Values[i] = sum[i] / cnt[i]
		}
		res.Anomaly[i] = an[i] * 100 / cnt[i]
	}
	return res
}

// Raw returns tier-0 values (NaN for gaps) for (after, before] at the series' own resolution.
func (s *Store) Raw(key string, after, before int64) ([]float64, int64) {
	_, _, every := s.Bounds(key, 0)
	return s.raw(key, after, before, every)
}

// RawSince is Raw from the series' first stored value: the values of a
// series younger than the window, without the gap before it.
func (s *Store) RawSince(key string, after, before int64) ([]float64, int64) {
	first, last, every := s.Bounds(key, 0)
	if first == 0 {
		return nil, every
	}
	if every <= 0 {
		every = 1
	}
	if a := first - every; a > after {
		after = a
	}
	if last < before {
		before = last
	}
	return s.raw(key, after, before, every)
}

// raw reads tier 0 into one slice: the averages of the values in each step
// (one value per step, unless the collection interval changed).
func (s *Store) raw(key string, after, before, every int64) ([]float64, int64) {
	if every <= 0 {
		every = 1
	}
	g := Grid{First: floorTo(after, every) + every, Step: every}
	n := int((floorTo(before, every)-g.First)/every) + 1
	if n <= 0 {
		return nil, every
	}
	vals := make([]float64, n)
	var cnt map[int]float64 // the steps with more than one value, rare
	for i := range vals {
		vals[i] = math.NaN()
	}
	base := g.First - every
	s.scan(key, 0, base, g.End(n-1), func(t int64, pt Point) {
		i := int((t - base - 1) / every)
		if i < 0 || i >= n || pt.Count == 0 {
			return
		}
		v := float64(pt.Sum) / float64(pt.Count)
		if math.IsNaN(vals[i]) {
			vals[i] = v
			return
		}
		if cnt == nil {
			cnt = map[int]float64{}
		}
		c := cnt[i]
		if c == 0 {
			c = 1
		}
		vals[i] = (vals[i]*c + v) / (c + 1)
		cnt[i] = c + 1
	})
	return vals, every
}

// Keys returns all keys with the given prefix known to tier 0 or in memory.
func (s *Store) Keys(prefix string) []string {
	seen := map[string]bool{}
	for _, k := range s.tiers[0].keys(prefix) {
		seen[k] = true
	}
	s.mu.RLock()
	for k := range s.series {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			seen[k] = true
		}
	}
	s.mu.RUnlock()
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	return out
}

// LastTime returns the latest tier-0 timestamp stored for key.
func (s *Store) LastTime(key string) int64 {
	_, last, _ := s.Bounds(key, 0)
	s.mu.RLock()
	sr := s.series[key]
	s.mu.RUnlock()
	if sr != nil {
		sr.mu.Lock()
		if sr.lastT > last {
			last = sr.lastT
		}
		sr.mu.Unlock()
	}
	return last
}
