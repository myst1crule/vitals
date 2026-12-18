package collectors

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPrometheusHistogramHeatmap(t *testing.T) {
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k := float64(n.Add(1) - 1) // scrape number: every bucket grows with it
		fmt.Fprintf(w, `# HELP http_request_duration_seconds Request latency.
# TYPE http_request_duration_seconds histogram
http_request_duration_seconds_bucket{method="GET",le="0.005"} %g
http_request_duration_seconds_bucket{method="GET",le="0.05"} %g
http_request_duration_seconds_bucket{method="GET",le="0.5"} %g
http_request_duration_seconds_bucket{method="GET",le="+Inf"} %g
http_request_duration_seconds_sum{method="GET"} %g
http_request_duration_seconds_count{method="GET"} %g
http_request_duration_seconds_bucket{method="POST",le="0.05"} %g
http_request_duration_seconds_bucket{method="POST",le="+Inf"} %g
# TYPE up gauge
up 1
`, 10*k, 40*k, 45*k, 46*k, 3*k, 46*k, 2*k, 2*k)
	}))
	defer srv.Close()

	h := testHost(t)
	p := NewPrometheus(PromJob{Name: "app", URL: srv.URL, Every: 1})
	got := collect(t, h, p, 1000, 1001, 1002)

	hm := got["prometheus.http_request_duration_seconds_histogram"]
	if len(hm) != 2 {
		t.Fatalf("want a heatmap per method, got %d", len(hm))
	}
	for _, c := range hm {
		d := c.Def()
		if d.Type != "heatmap" || d.Units != "observations/s" {
			t.Errorf("%s: type %q units %q", d.ID, d.Type, d.Units)
		}
		if !strings.Contains(d.Title, "method=") {
			t.Errorf("%s: title %q does not name its labels", d.ID, d.Title)
		}
		var names []string
		for _, dd := range d.Dims {
			names = append(names, dd.Name)
		}
		if strings.Contains(d.ID, "GET") {
			if strings.Join(names, " ") != "5ms 50ms 500ms +Inf" {
				t.Errorf("GET buckets: %v", names)
			}
			// per scrape: 10 in the first bucket, 30 in the second, 5, then 1
			lv := c.LastValues()
			for le, want := range map[string]float64{"0.005": 10, "0.05": 30, "0.5": 5, "+Inf": 1} {
				if lv[le] != want {
					t.Errorf("GET bucket %s = %v, want %v", le, lv[le], want)
				}
			}
		}
	}
	if got["prometheus.http_request_duration_seconds_count"] == nil || got["prometheus.up"] == nil {
		t.Errorf("other families should stay charts of their own: %v", keys(got))
	}
}

func TestBucketNames(t *testing.T) {
	for _, c := range []struct {
		le, metric, want string
	}{
		{"0.0001", "x_seconds", "100µs"}, {"0.25", "x_seconds", "250ms"}, {"2.5", "x_seconds", "2.5s"}, {"120", "x_seconds", "2min"},
		{"1024", "x_bytes", "1 KiB"}, {"100", "x_bytes", "100 B"}, {"7", "x", "7"}, {"+Inf", "x_seconds", "+Inf"},
	} {
		if got := bucketName(c.le, leBound(c.le), c.metric); got != c.want {
			t.Errorf("%s %s: %q, want %q", c.le, c.metric, got, c.want)
		}
	}
}
