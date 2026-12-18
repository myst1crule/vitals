package web

import (
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vitals/internal/collectors"
)

// webStats counts API and dashboard traffic for the agent's own charts.
type webStats struct {
	clients, requests, in, out atomic.Int64

	mu       sync.Mutex
	sum, max time.Duration
	n        int64
}

var stats webStats

type countingWriter struct {
	http.ResponseWriter
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n += int64(n)
	return n, err
}

func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *countingWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// countRequests wraps h to record request counts, traffic and response times.
// Long-lived streams (children streaming, live AI answers) are counted as
// clients and traffic but kept out of response times.
func countRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stats.clients.Add(1)
		start := time.Now()
		cw := &countingWriter{ResponseWriter: w}
		defer func() {
			stats.clients.Add(-1)
			stats.requests.Add(1)
			if r.ContentLength > 0 {
				stats.in.Add(r.ContentLength)
			}
			stats.out.Add(cw.n)
			p := r.URL.Path
			if strings.HasPrefix(p, "/api/v1/stream") || strings.HasPrefix(p, "/stream") || strings.HasPrefix(p, "/api/v1/ai/") || p == "/mcp" {
				return
			}
			d := time.Since(start)
			stats.mu.Lock()
			stats.sum += d
			stats.n++
			if d > stats.max {
				stats.max = d
			}
			stats.mu.Unlock()
		}()
		h.ServeHTTP(cw, r)
	})
}

// WebState reports request statistics; response times cover the period
// since the previous call.
func WebState() collectors.WebState {
	stats.mu.Lock()
	avg := 0.0
	if stats.n > 0 {
		avg = float64(stats.sum.Microseconds()) / 1000 / float64(stats.n)
	}
	mx := float64(stats.max.Microseconds()) / 1000
	stats.sum, stats.max, stats.n = 0, 0, 0
	stats.mu.Unlock()
	return collectors.WebState{Clients: float64(stats.clients.Load()), Requests: float64(stats.requests.Load()),
		BytesIn: float64(stats.in.Load()), BytesOut: float64(stats.out.Load()), AvgMs: avg, MaxMs: mx}
}
