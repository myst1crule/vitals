package storage

import (
	"math"
	"testing"
)

func TestRawAndRawSince(t *testing.T) {
	cfg := []TierConfig{{PagePoints: 64, MaxBytes: 1 << 30}, {Every: 60, PagePoints: 16, MaxBytes: 1 << 30}}
	s, err := Open(t.TempDir(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := int64(1_700_000_000)
	// 500 seconds of data (several flushed pages and an open one), a gap of 10
	for i := int64(1); i <= 500; i++ {
		v := float64(i)
		if i > 200 && i <= 210 {
			v = math.NaN()
		}
		s.Append("k", 1, start+i, v, false)
	}
	// Raw: the whole window, NaN before the data; same as Query
	after, before := start-100, start+500
	x, every := s.Raw("k", after, before)
	if every != 1 || len(x) != 600 {
		t.Fatalf("Raw: %d values every %d", len(x), every)
	}
	q := s.Query("k", 0, Grid{First: after + 1, Step: 1, N: 600}, "average").Values
	for i := range x {
		if x[i] != q[i] && !(math.IsNaN(x[i]) && math.IsNaN(q[i])) {
			t.Fatalf("Raw[%d] = %v, Query = %v", i, x[i], q[i])
		}
	}
	if !math.IsNaN(x[0]) || x[100] != 1 || !math.IsNaN(x[305]) || x[599] != 500 {
		t.Errorf("Raw values %v %v %v %v", x[0], x[100], x[305], x[599])
	}
	// RawSince: from the first value, to the last
	y, _ := s.RawSince("k", start-6*3600, start+10000)
	if len(y) != 500 || y[0] != 1 || y[499] != 500 || !math.IsNaN(y[205]) {
		t.Fatalf("RawSince: %d values, %v..%v", len(y), y[0], y[len(y)-1])
	}
	if z, _ := s.RawSince("missing", start, start+10); z != nil {
		t.Errorf("RawSince of a missing series: %v", z)
	}
}
