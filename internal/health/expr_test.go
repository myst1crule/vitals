package health

import (
	"math"
	"testing"
)

func TestExpr(t *testing.T) {
	vars := map[string]float64{"this": 87, "status": StatusWarning, "WARNING": StatusWarning, "CRITICAL": StatusCritical, "used": 30, "avail": 10, "chart.dim": 5}
	r := func(n string) (float64, bool) { v, ok := vars[n]; return v, ok }
	cases := map[string]float64{
		"$this > 80": 1,
		"$this > (($status >= $WARNING) ? (75) : (85))":  1,
		"$this > (($status == $CRITICAL) ? (85) : (95))": 0,
		"$used * 100 / ($avail + $used)":                 75,
		"1 + 2 * 3 - 4 / 2":                              5,
		"$this > 80 AND $used < 50":                      1,
		"$this > 90 OR $used == 30":                      1,
		"!($this > 80)":                                  0,
		"NOT $this":                                      0,
		"abs(-3) + max(1, 7, 2)":                         10,
		"${chart.dim} != 5":                              0,
		"-$used + 1e2":                                   70,
		"$this % 10":                                     7,
	}
	for src, want := range cases {
		e, err := Compile(src)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		got, err := e.Eval(r)
		if err != nil || math.Abs(got-want) > 1e-9 {
			t.Errorf("%s = %v (%v), want %v", src, got, err, want)
		}
	}
	if _, err := MustCompile("$missing + 1").Eval(r); err == nil {
		t.Error("expected unknown variable error")
	}
	for _, bad := range []string{"1 +", "(1", "$", "1 ? 2", "foo(1"} {
		if _, err := Compile(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestParseLookup(t *testing.T) {
	l, err := ParseLookup("average -10m unaligned percentage of user,system")
	if err != nil || l.Method != "average" || l.After != -600 || !l.Unaligned || !l.Percentage || len(l.Dims) != 2 {
		t.Fatalf("%+v %v", l, err)
	}
	l, err = ParseLookup("max -1h at -5m of used")
	if err != nil || l.After != -3600 || l.Before != -300 {
		t.Fatalf("%+v %v", l, err)
	}
}

func TestStockDefsCompile(t *testing.T) {
	for _, d := range StockDefs() {
		if _, err := CompileDef(d); err != nil {
			t.Errorf("%s: %v", d.Name, err)
		}
	}
}
