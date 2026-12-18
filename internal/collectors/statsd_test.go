package collectors

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStatsdTypes(t *testing.T) {
	s := NewStatsd(StatsdConfig{Listen: []string{"udp:127.0.0.1:0"}})
	s.Process("app.gauge:10|g\napp.gauge:+5|g\napp.req:2|c|@0.5\napp.req:1|c\napp.lat:10|ms\napp.lat:20|ms\napp.lat:30|ms|#units:ms,service:api\napp.users:alice|s\napp.users:bob|s\napp.users:alice|s\napp.codes:200|d\napp.codes:500|d\napp.codes:200|d\napp.multi:1:2:3|h")
	ms := s.flush()
	got := map[string]map[string]float64{}
	for _, m := range ms {
		got[m.name] = m.stats
	}
	check := func(metric, key string, want float64) {
		t.Helper()
		if v := got[metric][key]; v != want {
			t.Errorf("%s %s = %v, want %v", metric, key, v, want)
		}
	}
	check("app.gauge", "last", 15)
	check("app.req", "last", 5) // 2 at a 50% sample rate counts as 4
	check("app.lat", "min", 10)
	check("app.lat", "max", 30)
	check("app.lat", "average", 20)
	check("app.lat", "median", 20)
	check("app.lat", "percentile", 30)
	check("app.users", "last", 2)
	check("app.codes", "dict:200", 2)
	check("app.multi", "events", 3)
	// sets reset each interval; gauges and counters keep their value
	ms = s.flush()
	for _, m := range ms {
		got[m.name] = m.stats
	}
	check("app.users", "last", 0)
	check("app.gauge", "last", 15)
	check("app.lat", "sum", 0)
	check("app.lat", "max", 30) // repeated while there are no new samples
}

func TestStatsdServerAndApps(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "shop.conf"), []byte(`
[app]
    name = shop
    metrics = shop.*
    private charts = no

[dictionary]
    orders = Orders placed

[orders]
    name = orders
    title = Orders
    family = sales
    context = shop.orders
    units = orders/s
    dimension = shop.orders orders last 1 1
    dimension = shop.refunds refunds last -1 1

[latency]
    title = Checkout latency
    units = milliseconds
    dimension = shop.checkout p95 percentile 1 1
    dimension = shop.checkout avg average 1 1
`), 0o644)
	s := NewStatsd(StatsdConfig{Listen: []string{"udp:127.0.0.1:0", "tcp:127.0.0.1:0"}, ConfDirs: []string{dir}})
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(s.apps) != 1 || len(s.apps[0].charts) != 2 {
		t.Fatalf("apps parsed: %+v", s.apps)
	}
	udp := s.conns[0].(net.PacketConn).LocalAddr().String()
	tcp := s.conns[1].(net.Listener).Addr().String()
	c, _ := net.Dial("udp", udp)
	c.Write([]byte("shop.orders:3|c\nshop.checkout:120|ms\nother.metric:7|g"))
	c.Close()
	tc, err := net.Dial("tcp", tcp)
	if err != nil {
		t.Fatal(err)
	}
	tc.Write([]byte("shop.refunds:1|c\nshop.checkout:80|ms\n"))
	tc.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		n := len(s.metrics)
		s.mu.Unlock()
		if n == 4 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	h := testHost(t)
	got := collect(t, h, s, 100)
	if len(got["shop.orders"]) != 1 {
		t.Fatalf("no synthetic orders chart; contexts: %v", keys(got))
	}
	orders := got["shop.orders"][0].Def()
	if orders.Dims[0].Name != "Orders placed" || orders.Dims[0].Algorithm != "incremental" || orders.Dims[1].Multiplier != -1 {
		t.Errorf("orders dims %+v", orders.Dims)
	}
	lat := got["shop.latency"]
	if len(lat) != 1 {
		t.Fatalf("no latency chart")
	}
	if v := lat[0].LastValues()["avg"]; v != 100 {
		t.Errorf("avg latency = %v", v)
	}
	if got["statsd_gauge.other.metric"] == nil {
		t.Errorf("private chart for other.metric missing")
	}
	if got["statsd_counter.shop.orders"] != nil {
		t.Errorf("shop has private charts disabled")
	}
	if got["netdata.statsd_metrics"] == nil {
		t.Errorf("own charts missing")
	}
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
