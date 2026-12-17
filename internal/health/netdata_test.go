package health

import (
	"math"
	"os"
	"reflect"
	"strings"
	"testing"

	"vitals/internal/engine"
	"vitals/internal/model"
)

const sampleHealth = `
# comment
 template: disk_space_usage
       on: disk.space
    class: Utilization
     type: System
component: Disk
chart labels: mount_point=!/dev !/dev/* !/run !/run/* *
     calc: $used * 100 / ($avail + $used)
    units: %
    every: 1m
     warn: $this > (($status >= $WARNING ) ? (80) : (90))
     crit: ($this > (($status == $CRITICAL) ? (90) : (98))) && $avail < 5
    delay: up 1m down 15m multiplier 1.5 max 1h
  summary: Disk ${label:mount_point} space usage
     info: Total space utilization of disk ${label:mount_point}
       to: sysadmin

    alarm: system_reserved
       on: disk_space._
host labels: _os=linux freebsd
   lookup: average -1m unaligned of reserved for root
    units: GiB
    every: 10s
     warn: $this > 1 \
           AND $this < 1000
  options: no-clear-notification

 template: ping_rtt
       on: ping.host_rtt
   lookup: countif(!=1) -15m unaligned of value
    green: 500
      red: 1000
     warn: $this > $green OR $max > $red
`

func TestParseNetdataHealth(t *testing.T) {
	defs, errs := ParseNetdataHealth(strings.NewReader(sampleHealth), "test.conf")
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	if len(defs) != 3 {
		t.Fatalf("got %d defs", len(defs))
	}
	d := defs[0]
	if d.Kind != "template" || d.On != "disk.space" || d.Labels["mount_point"] != "!/dev !/dev/* !/run !/run/* *" || d.Every != "1m" {
		t.Fatalf("bad def %+v", d)
	}
	if defs[1].Kind != "alarm" || defs[1].HostLabels["_os"] != "linux freebsd" || defs[1].Warn != "$this > 1             AND $this < 1000" && !strings.Contains(defs[1].Warn, "AND $this < 1000") {
		t.Fatalf("bad def %+v", defs[1])
	}
	for _, d := range defs {
		c, err := CompileDef(d)
		if err != nil {
			t.Fatalf("%s: %v", d.Name, err)
		}
		if d.Name == "disk_space_usage" && (c.up != 60 || c.down != 900 || c.multiplier != 1.5 || c.maxDelay != 3600) {
			t.Fatalf("delay %+v", c)
		}
		if d.Name == "system_reserved" {
			if !c.noClear || len(c.lookup.Dims) != 1 || c.lookup.Dims[0] != "reserved for root" {
				t.Fatalf("system_reserved %+v %+v", c, c.lookup)
			}
		}
		if d.Name == "ping_rtt" && (c.lookup.Method != "countif" || c.lookup.CountIf != "!=" || c.lookup.CountIfValue != 1 || c.green != 500) {
			t.Fatalf("ping %+v", c.lookup)
		}
	}
}

func TestParseLookupForms(t *testing.T) {
	for src, want := range map[string]Lookup{
		"average -10m unaligned of user,system":                 {Method: "average", After: -600, Unaligned: true, Dims: []string{"user", "system"}},
		"sum -1m at -1m every 10s absolute of in|out":           {Method: "sum", After: -60, Before: -60, Every: 10, Absolute: true, Dims: []string{"in", "out"}},
		"percentile95 -5m match-names of *":                     {Method: "percentile", Param: 95, After: -300, MatchNames: true, Dims: []string{"*"}},
		"average -10m anomaly-bit of received,sent":             {Method: "average", After: -600, AnomalyBit: true, Dims: []string{"received", "sent"}},
		"max -2h foreach *":                                     {Method: "max", After: -7200, Foreach: true, Dims: []string{"*"}},
		"trimmed-mean10 -1m percentage of used":                 {Method: "trimmed-mean", Param: 10, After: -60, Percentage: true, Dims: []string{"used"}},
		"incremental_sum -1h unaligned":                         {Method: "incremental-sum", After: -3600, Unaligned: true},
		"min -1h30m unaligned of reserved for root, used space": {Method: "min", After: -5400, Unaligned: true, Dims: []string{"reserved for root", "used space"}},
	} {
		l, err := ParseLookup(src)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if strings.Join(l.Dims, ";") != strings.Join(want.Dims, ";") {
			t.Fatalf("%s: dims %q", src, l.Dims)
		}
		l.Dims, want.Dims = nil, nil
		if !reflect.DeepEqual(*l, want) {
			t.Fatalf("%s: got %+v want %+v", src, *l, want)
		}
	}
	for _, bad := range []string{"avg", "foo -1m", "average -1m bogus", "average 0"} {
		if _, err := ParseLookup(bad); err == nil {
			t.Fatalf("%q: expected an error", bad)
		}
	}
}

func TestReduce(t *testing.T) {
	pts := []float64{1, 2, math.NaN(), 3, 4, 100}
	for m, want := range map[string]float64{"average": 22, "median": 3, "min": 1, "max": 100, "sum": 110, "incremental-sum": 99} {
		if got := engine.Reduce(pts, m, 0, "", 0); got != want {
			t.Fatalf("%s: %v", m, got)
		}
	}
	if got := engine.Reduce([]float64{1, 1, 0, 1}, "countif", 0, "!=", 1); got != 25 {
		t.Fatalf("countif %v", got)
	}
	if got := engine.Reduce([]float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, "trimmed-mean", 10, "", 0); got != 5.5 {
		t.Fatalf("trimmed-mean %v", got)
	}
}

func TestHostLabelsAndMatching(t *testing.T) {
	hl := HostLabels(model.HostInfo{Hostname: "web1", OS: "Ubuntu", Kernel: "6.8.0", Labels: map[string]string{"role": "db"}})
	if hl["_os"] != "linux" || hl["_hostname"] != "web1" {
		t.Fatal(hl)
	}
	for src, want := range map[string]bool{
		"_os=linux":                true,
		"_os=freebsd":              false,
		"_os=linux freebsd":        true,
		"_hostname=!*":             false,
		"role=d* _os=linux":        true,
		"missing=*":                false,
		"_hostname=!web* *":        false,
		"_hostname=!db* * role=db": true,
	} {
		c, err := CompileDef(&Def{Name: "x", On: "y", Calc: "1", HostLabels: labelMap(src)})
		if err != nil {
			t.Fatal(err)
		}
		if got := hostMatches(c, model.HostInfo{Hostname: "web1"}, hl); got != want {
			t.Fatalf("%s: got %v", src, got)
		}
	}
	virt := HostLabels(model.HostInfo{Hostname: "switch", Labels: map[string]string{"_virtual_node": "true"}})
	if _, ok := virt["_os"]; ok {
		t.Fatal("virtual nodes have no _os")
	}
}

func TestExprNetdataEquality(t *testing.T) {
	r := func(n string) (float64, bool) { return map[string]float64{"x": math.NaN(), "y": 1}[n], true }
	for src, want := range map[string]float64{"$x == nan": 1, "$x != nan": 0, "$y == nan": 0, "$y != nan": 1, "$x == 1": 0} {
		e, err := Compile(src)
		if err != nil {
			t.Fatal(err)
		}
		if v, _ := e.Eval(r); v != want {
			t.Fatalf("%s = %v", src, v)
		}
	}
}

// TestNetdataStockHealth parses and compiles every definition shipped with a
// Netdata installation. Point VITALS_NETDATA_HEALTH_DIR at its
// conf.d/health.d directory to run it.
func TestNetdataStockHealth(t *testing.T) {
	dir := os.Getenv("VITALS_NETDATA_HEALTH_DIR")
	if dir == "" {
		t.Skip("VITALS_NETDATA_HEALTH_DIR not set")
	}
	defs, errs := NetdataHealth{StockDir: dir}.Load()
	for _, e := range errs {
		t.Error(e)
	}
	failed := 0
	for _, d := range defs {
		if _, err := CompileDef(d); err != nil {
			failed++
			t.Errorf("%s (%s): %v", d.Name, d.Source, err)
		}
	}
	keys := map[string]bool{}
	for _, d := range defs {
		keys[d.Key()] = true
	}
	t.Logf("%d definitions, %d distinct, %d failed to compile", len(defs), len(keys), failed)
}
