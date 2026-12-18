package stream

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vitals/internal/engine"
	"vitals/internal/model"
	"vitals/internal/storage"
)

const key = "test-key"

type agent struct {
	guid string
	e    *engine.Engine
	ch   *engine.Chart
	recv *Receiver
	send *Sender
	srv  *httptest.Server

	block  atomic.Value // GUID whose requests are refused
	mu     sync.Mutex
	bodies map[string][]chan struct{}
}

// killBody fails reads once dead is closed, to cut a stream server-side.
type killBody struct {
	io.ReadCloser
	dead chan struct{}
}

func (k killBody) Read(p []byte) (int, error) {
	select {
	case <-k.dead:
		return 0, errors.New("cut")
	default:
	}
	return k.ReadCloser.Read(p)
}

func newAgent(t *testing.T, guid string, history int64) *agent {
	t.Helper()
	dir := t.TempDir()
	st, err := storage.Open(dir+"/db", []storage.TierConfig{{PagePoints: 64, MaxBytes: 1 << 26}})
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(st, nil, dir+"/meta")
	h := e.SetLocal(model.HostInfo{GUID: guid, Hostname: guid})
	a := &agent{guid: guid, e: e, bodies: map[string][]chan struct{}{}}
	a.block.Store("")
	a.ch = h.DefineChart(&model.ChartDef{ID: "test.load", Context: "test.load", Title: "Load", Units: "x", Type: "line", UpdateEvery: 1,
		Dims: []model.DimDef{{ID: "v", Name: "v", Algorithm: model.AlgAbsolute, Multiplier: 1, Divisor: 1}}})
	now := time.Now().Unix()
	for i := history; i > 0; i-- {
		a.ch.Collect(now-i, map[string]float64{"v": float64(now - i)})
	}
	router := NewRouter(func() string { return guid }, func(string, map[string]string) (any, error) { return "ok", nil })
	a.recv = NewReceiver(e, []string{key}, router)
	return a
}

// collect adds one point a second, the value being the time.
func (a *agent) collect(ctx context.Context) {
	go func() {
		tk := time.NewTicker(200 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				now := time.Now().Unix()
				if now > a.ch.LastT() {
					a.ch.Collect(now, map[string]float64{"v": float64(now)})
				}
			}
		}
	}()
}

func (a *agent) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/stream/handshake", a.recv.Handshake)
	mux.HandleFunc("POST /api/v1/stream", a.recv.Stream)
	mux.HandleFunc("GET /api/v1/stream/functions", a.recv.Poll)
	mux.HandleFunc("POST /api/v1/stream/function-result", a.recv.Result)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from := r.Header.Get("X-Vitals-GUID")
		if from != "" && from == a.block.Load().(string) {
			http.Error(w, "blocked", http.StatusServiceUnavailable)
			return
		}
		if r.Method == "POST" && r.URL.Path == "/api/v1/stream" {
			dead := make(chan struct{})
			a.mu.Lock()
			a.bodies[from] = append(a.bodies[from], dead)
			a.mu.Unlock()
			r.Body = killBody{r.Body, dead}
		}
		mux.ServeHTTP(w, r)
	})
}

// cut refuses guid from now on and ends its open streams.
func (a *agent) cut(guid string) {
	a.block.Store(guid)
	a.mu.Lock()
	for _, d := range a.bodies[guid] {
		close(d)
	}
	a.bodies[guid] = nil
	a.mu.Unlock()
}

func (a *agent) serve(t *testing.T, addr string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(a.handler())
	if addr != "" {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		srv.Listener.Close()
		srv.Listener = ln
	}
	srv.Start()
	a.srv = srv
	t.Cleanup(srv.Close)
}

func (a *agent) streamTo(ctx context.Context, dest string, failback time.Duration, forward bool) {
	a.send = NewSender(a.e, Config{Destination: dest, APIKey: key, Replay: 10 * time.Minute, Failback: failback, ForwardChildren: forward}, nil)
	a.send.router = NewRouter(func() string { return a.guid }, func(string, map[string]string) (any, error) { return "ok", nil })
	a.send.Upstream = a.recv.OwnerOf
	go a.send.Run(ctx)
}

func waitFor(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// series returns node's stored values of test.load over [from, to].
func (a *agent) series(node string, from, to int64) []float64 {
	h := a.e.Host(node)
	if h == nil {
		return nil
	}
	c := h.Chart("test.load")
	if c == nil || len(c.Dims()) == 0 {
		return nil
	}
	r := a.e.Store.Query(c.Dims()[0].Key, 0, storage.Grid{First: from, Step: 1, N: int(to - from + 1)}, "average")
	return r.Values
}

func gaps(v []float64) int {
	n := 0
	for _, x := range v {
		if math.IsNaN(x) {
			n++
		}
	}
	return n
}

func fresh(a *agent, node string) bool {
	h := a.e.Host(node)
	if h == nil || !h.Online() {
		return false
	}
	c := h.Chart("test.load")
	return c != nil && c.LastT() >= time.Now().Unix()-2
}

func freeAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func TestDestinations(t *testing.T) {
	got := strings.Join(Destinations(" parent1:19990, https://p2/ p3:19999:SSL tcp:p4:1"), " ")
	if got != "http://parent1:19990 https://p2 https://p3:19999 http://p4:1" {
		t.Error(got)
	}
}

func TestFailoverAndFailback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	child := newAgent(t, "child", 300)
	p1, p2 := newAgent(t, "p1", 0), newAgent(t, "p2", 0)
	p2.serve(t, "")
	addr1 := freeAddr(t) // p1 is down at first
	start := time.Now().Unix()
	child.collect(ctx)
	child.streamTo(ctx, addr1+" "+p2.srv.URL, 300*time.Millisecond, false)

	waitFor(t, "the child on p2", 10*time.Second, func() bool { return fresh(p2, "child") })
	if st := child.send.Status(); st["current"] != 1 || st["status"] != "connected" {
		t.Fatalf("status %v", st)
	}
	if n := gaps(p2.series("child", start-290, start-1)); n != 0 {
		t.Errorf("p2 replay has %d gaps", n)
	}

	p1.serve(t, addr1)
	waitFor(t, "failback to p1", 10*time.Second, func() bool { return fresh(p1, "child") })
	if st := child.send.Status(); st["current"] != 0 {
		t.Fatalf("status %v", st)
	}
	now := time.Now().Unix()
	if n := gaps(p1.series("child", start-290, now-2)); n != 0 {
		t.Errorf("p1 has %d gaps after replay", n)
	}
	waitFor(t, "p2 to mark the child offline", 5*time.Second, func() bool { return !p2.e.Host("child").Online() })

	// p1 goes away: the child moves to p2 again and p2 is filled in
	p1.cut("child")
	time.Sleep(1500 * time.Millisecond)
	waitFor(t, "failover to p2", 10*time.Second, func() bool { return fresh(p2, "child") && child.send.Status()["current"] == 1 })
	now = time.Now().Unix()
	if n := gaps(p2.series("child", start-290, now-2)); n != 0 {
		t.Errorf("p2 has %d gaps after the second failover", n)
	}
}

func TestParentCluster(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, b, c := newAgent(t, "a", 0), newAgent(t, "b", 0), newAgent(t, "c", 120)
	a.serve(t, "")
	b.serve(t, "")
	a.collect(ctx)
	b.collect(ctx)
	c.collect(ctx)
	a.streamTo(ctx, b.srv.URL, 0, true)
	b.streamTo(ctx, a.srv.URL, 0, true)
	c.streamTo(ctx, a.srv.URL+" "+b.srv.URL, 0, false)

	waitFor(t, "c on a and, through a, on b", 10*time.Second, func() bool { return fresh(a, "c") && fresh(b, "c") })
	waitFor(t, "a on b and b on a", 10*time.Second, func() bool { return fresh(a, "b") && fresh(b, "a") })
	if o := a.recv.OwnerOf("c"); o != "c" {
		t.Errorf("owner of c on a: %q", o)
	}
	if o := b.recv.OwnerOf("c"); o != "a" {
		t.Errorf("owner of c on b: %q", o)
	}
	time.Sleep(time.Second)
	b.send.mu.Lock()
	echoed := b.send.announced["c"]
	b.send.mu.Unlock()
	if echoed {
		t.Error("b sends c back to a")
	}
	if o := a.recv.OwnerOf("a"); o != "" {
		t.Errorf("a received itself from %q", o)
	}

	// c can no longer reach a: it moves to b, and a gets c through b
	cutAt := time.Now().Unix()
	a.cut("c")
	waitFor(t, "c directly on b", 10*time.Second, func() bool { return b.recv.OwnerOf("c") == "c" })
	waitFor(t, "c on a through b", 10*time.Second, func() bool { return a.recv.OwnerOf("c") == "b" && fresh(a, "c") })
	time.Sleep(2 * time.Second)
	now := time.Now().Unix()
	if v := a.series("c", cutAt-30, now-2); gaps(v) != 0 {
		t.Errorf("a has %d gaps in c's data around the move: %v", gaps(v), v)
	}
	if v := b.series("c", cutAt-100, now-2); gaps(v) != 0 {
		t.Errorf("b has %d gaps in c's data", gaps(v))
	}
}
