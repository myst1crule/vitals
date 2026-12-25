package ml

import (
	"math"
	"math/rand"
	"testing"
)

func TestTrainAndScore(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	// six hours of a noisy daily-ish wave, with a gap
	x := make([]float64, 21600)
	for i := range x {
		x[i] = 50 + 10*math.Sin(float64(i)/600) + rnd.NormFloat64()
	}
	for i := 5000; i < 5100; i++ {
		x[i] = math.NaN()
	}
	m := Train(x, 4000, rnd)
	if m == nil {
		t.Fatal("no model")
	}
	if !(m.Min < m.Max) {
		t.Fatalf("distance range %v..%v", m.Min, m.Max)
	}
	feat := func(vals ...float64) [featDim]float64 {
		f, ok := featureAt(vals, len(vals)-1)
		if !ok {
			t.Fatalf("no feature from %v", vals)
		}
		return f
	}
	normal := feat(x[len(x)-window:]...)
	if s := m.score(normal); s >= 0.99 {
		t.Errorf("a normal point scores %v", s)
	}
	spike := append([]float64(nil), x[len(x)-window:]...)
	spike[window-1] += 500
	if s := m.score(feat(spike...)); s < 0.99 {
		t.Errorf("a spike scores %v", s)
	}
	if Train(x[:20], 4000, rnd) != nil {
		t.Error("a model from 20 values")
	}
}

func TestNeedsTraining(t *testing.T) {
	e := New(DefaultConfig(), nil)
	d := &detector{}
	now := int64(100000)
	if !e.needsTraining(d, now) {
		t.Error("an untrained detector is trained at once")
	}
	d.lastTry = now
	if e.needsTraining(d, now+30) {
		t.Error("retried within a minute")
	}
	d.nextTry = now + 240 // 4 more minutes of history needed
	if e.needsTraining(d, now+120) || !e.needsTraining(d, now+240) {
		t.Error("nextTry not respected")
	}
	// young models are retrained when their history has doubled
	d.model.Store(&Model{Trained: now, Span: 600})
	if e.needsTraining(d, now+599) || !e.needsTraining(d, now+600) {
		t.Error("a 10-minute model is retrained after 10 minutes")
	}
	d.model.Store(&Model{Trained: now, Span: 6 * 3600})
	if e.needsTraining(d, now+3600) || !e.needsTraining(d, now+3*3600) {
		t.Error("a full model is retrained every 3 hours")
	}
}

func TestFeatureFromMatchesFeatureAt(t *testing.T) {
	rnd := rand.New(rand.NewSource(2))
	x := make([]float64, 500)
	for i := range x {
		x[i] = rnd.Float64() * 100
		if i%97 == 0 {
			x[i] = math.NaN()
		}
	}
	sm := smoothedDiffs(x)
	for i := window - 1; i < len(x); i++ {
		a, okA := featureAt(x, i)
		b, okB := featureFrom(sm, i)
		if okA != okB || okA && a != b {
			t.Fatalf("index %d: featureAt %v %v, featureFrom %v %v", i, a, okA, b, okB)
		}
	}
}
