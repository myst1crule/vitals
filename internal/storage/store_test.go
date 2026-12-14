package storage

import (
	"math"
	"testing"
)

func TestAppendQueryRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := []TierConfig{{PagePoints: 64, MaxBytes: 1 << 30}, {Every: 60, PagePoints: 16, MaxBytes: 1 << 30}, {Every: 3600, PagePoints: 16, MaxBytes: 1 << 30}}
	s, err := Open(dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	start := int64(1_700_000_000)
	start = start - start%3600
	for i := int64(1); i <= 7200; i++ {
		s.Append("h|c|d", 1, start+i, float64(i), i%100 == 0)
	}
	g := MakeGrid(start, start+7200, 7200, 1)
	r := s.Query("h|c|d", 0, g, "average")
	if len(r.Values) != 7200 || r.Values[0] != 1 || r.Values[7199] != 7200 {
		t.Fatalf("tier0 bad: n=%d first=%v last=%v", len(r.Values), r.Values[0], r.Values[len(r.Values)-1])
	}
	g1 := MakeGrid(start, start+7200, 120, 60)
	r1 := s.Query("h|c|d", 1, g1, "average")
	if r1.Values[0] != 30.5 {
		t.Fatalf("tier1 first bucket avg=%v", r1.Values[0])
	}
	if r1.Anomaly[1] != 100.0/60 {
		t.Fatalf("tier1 anomaly=%v", r1.Anomaly[1])
	}
	s.Close()

	s, err = Open(dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r = s.Query("h|c|d", 0, g, "max")
	if r.Values[100] != 101 || math.IsNaN(r.Values[7199]) {
		t.Fatalf("after restart: %v %v", r.Values[100], r.Values[7199])
	}
	// duplicates are ignored after restart
	s.Append("h|c|d", 1, start+5, 999, false)
	r = s.Query("h|c|d", 0, g, "max")
	if r.Values[4] != 5 {
		t.Fatalf("duplicate overwrote: %v", r.Values[4])
	}
	r2 := s.Query("h|c|d", 2, MakeGrid(start, start+7200, 2, 3600), "average")
	if r2.Values[0] != 1800.5 {
		t.Fatalf("tier2 avg=%v", r2.Values)
	}
	if tier := s.ChooseTier("h|c|d", start, start+7200, 50); tier != 1 {
		t.Fatalf("tier choice %d", tier)
	}
}

// A young series (two minutes of data) queried over a 15-minute window must
// use the per-second tier, not an hourly tier whose open bucket "starts" earlier.
func TestChooseTierYoungSeries(t *testing.T) {
	cfg := []TierConfig{{PagePoints: 64, MaxBytes: 1 << 30}, {Every: 60, PagePoints: 16, MaxBytes: 1 << 30}, {Every: 3600, PagePoints: 16, MaxBytes: 1 << 30}}
	s, err := Open(t.TempDir(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	now := int64(1_700_000_000)
	now = now - now%3600 + 1500 // 25 minutes into an hour
	for i := int64(120); i >= 1; i-- {
		s.Append("h|c|d", 1, now-i, 1, false)
	}
	if tier := s.ChooseTier("h|c|d", now-900, now, 300); tier != 0 {
		t.Fatalf("15m window on young data chose tier %d, want 0", tier)
	}
}
