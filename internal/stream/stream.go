// Package stream implements parent/child metric streaming.
//
// A child keeps a long-lived chunked, gzip-compressed HTTP POST open to its
// parent carrying newline-delimited JSON messages. On (re)connect the parent
// reports the latest timestamp it holds for each node and the child replays
// the gap from its own database before switching to live data. Parents can
// forward their children upstream (multi-level), and function requests are
// routed down the tree via long-polling.
package stream

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vitals/internal/engine"
	"vitals/internal/model"
	"vitals/internal/storage"
)

// Msg is one protocol message.
type Msg struct {
	Type   string          `json:"type"`
	H      string          `json:"h,omitempty"`
	Host   *model.HostInfo `json:"host,omitempty"`
	Chart  *model.ChartDef `json:"chart,omitempty"`
	C      string          `json:"c,omitempty"`
	T      int64           `json:"t,omitempty"`
	Every  int64           `json:"e,omitempty"`
	V      model.Floats    `json:"v,omitempty"`
	A      string          `json:"a,omitempty"`
	VV     []model.Floats  `json:"vv,omitempty"`
	AA     []string        `json:"aa,omitempty"`
	Online *bool           `json:"online,omitempty"`
}

// Config configures the child side.
type Config struct {
	Destination     string        `yaml:"destination"`
	APIKey          string        `yaml:"api_key"`
	Replay          time.Duration `yaml:"replay"`
	ForwardChildren bool          `yaml:"forward_children"`
}

// ---- function routing ----

// FnReq is a function call routed to a node.
type FnReq struct {
	ID   string            `json:"id"`
	Host string            `json:"host"`
	Name string            `json:"name"`
	Args map[string]string `json:"args"`
}

type fnResult struct {
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
}

// Router routes function calls to the node that can execute them.
type Router struct {
	local func() string
	run   func(name string, args map[string]string) (any, error)
	// IsLocal reports nodes other than the local one whose functions run
	// here (virtual nodes defined by local collectors). Optional.
	IsLocal func(guid string) bool

	mu      sync.Mutex
	routes  map[string]string // node guid -> connection (sender guid)
	queues  map[string]chan FnReq
	waiting map[string]chan fnResult
}

// NewRouter creates a router; run executes functions locally.
func NewRouter(local func() string, run func(string, map[string]string) (any, error)) *Router {
	return &Router{local: local, run: run, routes: map[string]string{}, queues: map[string]chan FnReq{}, waiting: map[string]chan fnResult{}}
}

func (r *Router) queue(conn string) chan FnReq {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := r.queues[conn]
	if q == nil {
		q = make(chan FnReq, 100)
		r.queues[conn] = q
	}
	return q
}

func (r *Router) setRoute(host, conn string) {
	r.mu.Lock()
	r.routes[host] = conn
	r.mu.Unlock()
}

func (r *Router) dropConn(conn string) {
	r.mu.Lock()
	for h, c := range r.routes {
		if c == conn {
			delete(r.routes, h)
		}
	}
	r.mu.Unlock()
}

// Reachable reports whether functions can be run on host.
func (r *Router) Reachable(host string) bool {
	if host == r.local() || r.IsLocal != nil && r.IsLocal(host) {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.routes[host]
	return ok
}

// Call runs a function on host and returns its JSON result.
func (r *Router) Call(host, name string, args map[string]string, timeout time.Duration) (json.RawMessage, error) {
	if host == "" || host == r.local() || r.IsLocal != nil && r.IsLocal(host) {
		// tell the runner which node the call is for (this agent or one of
		// its virtual nodes)
		a := make(map[string]string, len(args)+1)
		for k, v := range args {
			a[k] = v
		}
		if host == "" {
			host = r.local()
		}
		a["__host"] = host
		v, err := r.run(name, a)
		if err != nil {
			return nil, err
		}
		return json.Marshal(v)
	}
	r.mu.Lock()
	conn, ok := r.routes[host]
	r.mu.Unlock()
	if !ok {
		return nil, errors.New("node is not connected to this parent")
	}
	b := make([]byte, 8)
	rand.Read(b)
	req := FnReq{ID: hex.EncodeToString(b), Host: host, Name: name, Args: args}
	ch := make(chan fnResult, 1)
	r.mu.Lock()
	r.waiting[req.ID] = ch
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.waiting, req.ID)
		r.mu.Unlock()
	}()
	select {
	case r.queue(conn) <- req:
	default:
		return nil, errors.New("function queue full")
	}
	select {
	case res := <-ch:
		if res.Error != "" {
			return nil, errors.New(res.Error)
		}
		return res.Data, nil
	case <-time.After(timeout):
		return nil, errors.New("timeout waiting for node to answer")
	}
}

// ---- receiver (parent) ----

// Receiver accepts streams from children.
type Receiver struct {
	e      *engine.Engine
	keys   map[string]bool
	router *Router

	mu    sync.Mutex
	conns map[string]int64 // sender guid -> generation
	gen   int64
}

// NewReceiver creates a receiver accepting the given API keys.
func NewReceiver(e *engine.Engine, keys []string, router *Router) *Receiver {
	m := map[string]bool{}
	for _, k := range keys {
		if k != "" {
			m[k] = true
		}
	}
	return &Receiver{e: e, keys: m, router: router, conns: map[string]int64{}}
}

// Enabled reports whether any API key is configured.
func (r *Receiver) Enabled() bool { return len(r.keys) > 0 }

func (r *Receiver) authorized(req *http.Request) bool {
	k := req.Header.Get("X-Vitals-Key")
	for key := range r.keys {
		if subtle.ConstantTimeCompare([]byte(k), []byte(key)) == 1 {
			return true
		}
	}
	return false
}

// Handshake returns the latest stored time per node.
func (r *Receiver) Handshake(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(req) {
		http.Error(w, "invalid api key", http.StatusUnauthorized)
		return
	}
	last := map[string]int64{}
	for _, h := range r.e.Hosts() {
		if h.Local {
			continue
		}
		var lt int64
		for _, c := range h.Charts() {
			if t := c.LastT(); t > lt {
				lt = t
			}
		}
		last[h.GUID()] = lt
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"server": "vitals", "protocol": 1, "last": last})
}

// Stream ingests a child's stream until it disconnects.
func (r *Receiver) Stream(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(req) {
		http.Error(w, "invalid api key", http.StatusUnauthorized)
		return
	}
	sender := req.Header.Get("X-Vitals-GUID")
	if sender == "" {
		http.Error(w, "missing X-Vitals-GUID", http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.gen++
	gen := r.gen
	r.conns[sender] = gen
	r.mu.Unlock()
	var body io.Reader = req.Body
	if req.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(req.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		body = gz
	}
	via := req.RemoteAddr
	log.Printf("stream: child %s connected from %s", sender, via)
	hosts := map[string]*engine.Host{}
	dec := json.NewDecoder(body)
	var err error
	for {
		var m Msg
		if err = dec.Decode(&m); err != nil {
			break
		}
		r.mu.Lock()
		stale := r.conns[sender] != gen
		r.mu.Unlock()
		if stale {
			err = errors.New("superseded by a newer connection")
			break
		}
		r.handle(&m, hosts, sender, via)
	}
	r.mu.Lock()
	if r.conns[sender] == gen {
		delete(r.conns, sender)
		r.router.dropConn(sender)
	}
	r.mu.Unlock()
	for _, h := range hosts {
		h.SetOnline(false, via)
	}
	r.e.SaveMeta(false)
	log.Printf("stream: child %s disconnected: %v", sender, err)
}

func bitsToBools(s string, n int) []bool {
	out := make([]bool, n)
	for i := 0; i < n && i < len(s); i++ {
		out[i] = s[i] == '1'
	}
	return out
}

func (r *Receiver) handle(m *Msg, hosts map[string]*engine.Host, sender, via string) {
	switch m.Type {
	case "host":
		if m.Host == nil || m.Host.GUID == "" {
			return
		}
		if loc := r.e.Local(); loc != nil && loc.GUID() == m.Host.GUID {
			return // never let a child overwrite ourselves
		}
		h := r.e.GetOrCreateHost(*m.Host)
		hosts[m.Host.GUID] = h
		h.SetOnline(true, via)
		r.router.setRoute(m.Host.GUID, sender)
	case "status":
		if h := hosts[m.H]; h != nil && m.Online != nil {
			h.SetOnline(*m.Online, via)
		}
	case "chart":
		if h := hosts[m.H]; h != nil && m.Chart != nil {
			h.DefineChart(m.Chart)
		}
	case "data":
		if h := hosts[m.H]; h != nil {
			if c := h.Chart(m.C); c != nil {
				c.Ingest(m.T, m.V, bitsToBools(m.A, len(m.V)))
			}
		}
	case "replay":
		h := hosts[m.H]
		if h == nil || len(m.VV) == 0 {
			return
		}
		c := h.Chart(m.C)
		if c == nil {
			return
		}
		n := len(m.VV[0])
		anoms := make([][]bool, len(m.VV))
		for d := range m.VV {
			if d < len(m.AA) {
				anoms[d] = bitsToBools(m.AA[d], len(m.VV[d]))
			}
		}
		vals := make([]float64, len(m.VV))
		an := make([]bool, len(m.VV))
		for i := 0; i < n; i++ {
			all := true
			for d := range m.VV {
				if i < len(m.VV[d]) {
					vals[d] = m.VV[d][i]
					if !math.IsNaN(vals[d]) {
						all = false
					}
				} else {
					vals[d] = math.NaN()
				}
				an[d] = anoms[d] != nil && i < len(anoms[d]) && anoms[d][i]
			}
			if all {
				continue
			}
			c.Ingest(m.T+int64(i)*m.Every, append([]float64(nil), vals...), append([]bool(nil), an...))
		}
	}
}

// Poll long-polls pending function requests for a connected child.
func (r *Receiver) Poll(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(req) {
		http.Error(w, "invalid api key", http.StatusUnauthorized)
		return
	}
	q := r.router.queue(req.Header.Get("X-Vitals-GUID"))
	var out []FnReq
	select {
	case fr := <-q:
		out = append(out, fr)
	drain:
		for {
			select {
			case fr := <-q:
				out = append(out, fr)
			default:
				break drain
			}
		}
	case <-time.After(25 * time.Second):
	case <-req.Context().Done():
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

// Result accepts a function result from a child.
func (r *Receiver) Result(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(req) {
		http.Error(w, "invalid api key", http.StatusUnauthorized)
		return
	}
	var res fnResult
	if err := json.NewDecoder(io.LimitReader(req.Body, 64<<20)).Decode(&res); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.router.mu.Lock()
	ch := r.router.waiting[req.URL.Query().Get("id")]
	r.router.mu.Unlock()
	if ch != nil {
		select {
		case ch <- res:
		default:
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- sender (child) ----

// Sender streams this node (and optionally its children) to a parent.
type Sender struct {
	e      *engine.Engine
	cfg    Config
	router *Router
	client *http.Client

	queue  chan *Msg
	active atomic.Bool

	mu        sync.Mutex
	status    string
	lastErr   string
	since     int64
	sentBytes atomic.Int64
}

// NewSender creates a sender.
func NewSender(e *engine.Engine, cfg Config, router *Router) *Sender {
	if cfg.Replay <= 0 {
		cfg.Replay = time.Hour
	}
	cfg.Destination = strings.TrimRight(cfg.Destination, "/")
	if !strings.HasPrefix(cfg.Destination, "http://") && !strings.HasPrefix(cfg.Destination, "https://") {
		cfg.Destination = "http://" + cfg.Destination
	}
	s := &Sender{e: e, cfg: cfg, router: router, client: &http.Client{}, queue: make(chan *Msg, 100000), status: "connecting"}
	e.AddListener(s)
	e.OnHostStatus(func(h *engine.Host, online bool) {
		if s.wants(h) && s.active.Load() {
			on := online
			s.enqueue(&Msg{Type: "status", H: h.GUID(), Online: &on})
			if online {
				s.enqueue(&Msg{Type: "host", Host: ptr(h.Info())})
			}
		}
	})
	return s
}

func ptr[T any](v T) *T { return &v }

func (s *Sender) wants(h *engine.Host) bool {
	return h.Local || h.Virtual() != "" || (s.cfg.ForwardChildren && h.Online())
}

func (s *Sender) enqueue(m *Msg) {
	select {
	case s.queue <- m:
	default:
	}
}

// ChartDefined implements engine.Listener.
func (s *Sender) ChartDefined(h *engine.Host, def *model.ChartDef) {
	if s.active.Load() && s.wants(h) {
		s.enqueue(&Msg{Type: "chart", H: h.GUID(), Chart: def})
	}
}

// Values implements engine.Listener.
func (s *Sender) Values(h *engine.Host, chartID string, t int64, vals []float64, anom []bool) {
	if !s.active.Load() || !s.wants(h) {
		return
	}
	var b strings.Builder
	any := false
	for _, a := range anom {
		if a {
			b.WriteByte('1')
			any = true
		} else {
			b.WriteByte('0')
		}
	}
	m := &Msg{Type: "data", H: h.GUID(), C: chartID, T: t, V: append(model.Floats(nil), vals...)}
	if any {
		m.A = b.String()
	}
	s.enqueue(m)
}

// Status describes the sender.
func (s *Sender) Status() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{"destination": s.cfg.Destination, "status": s.status, "error": s.lastErr, "connected_since": s.since, "sent_bytes": s.sentBytes.Load()}
}

func (s *Sender) setStatus(st, err string) {
	s.mu.Lock()
	s.status, s.lastErr = st, err
	if st == "connected" {
		s.since = time.Now().Unix()
	}
	s.mu.Unlock()
}

// Run keeps the stream connected until ctx ends.
func (s *Sender) Run(ctx context.Context) {
	go s.pollFunctions(ctx)
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := s.session(ctx)
		s.active.Store(false)
		if ctx.Err() != nil {
			return
		}
		msg := "disconnected"
		if err != nil {
			msg = err.Error()
		}
		s.setStatus("disconnected", msg)
		log.Printf("stream: %s: %s (retrying in %s)", s.cfg.Destination, msg, backoff)
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (s *Sender) newReq(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.cfg.Destination+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Vitals-Key", s.cfg.APIKey)
	req.Header.Set("X-Vitals-GUID", s.e.Local().GUID())
	return req, nil
}

type countWriter struct {
	w io.Writer
	n *atomic.Int64
}

func (c countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}

func (s *Sender) session(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, _ := s.newReq(ctx, "GET", "/api/v1/stream/handshake", nil)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	var hs struct {
		Last map[string]int64 `json:"last"`
	}
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		resp.Body.Close()
		return fmt.Errorf("handshake: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	err = json.NewDecoder(resp.Body).Decode(&hs)
	resp.Body.Close()
	if err != nil {
		return fmt.Errorf("handshake: %v", err)
	}

	pr, pw := io.Pipe()
	sreq, _ := s.newReq(ctx, "POST", "/api/v1/stream", pr)
	sreq.Header.Set("Content-Encoding", "gzip")
	sreq.Header.Set("Content-Type", "application/x-ndjson")
	done := make(chan error, 1)
	go func() {
		resp, err := s.client.Do(sreq)
		if err == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
			resp.Body.Close()
			err = fmt.Errorf("parent closed the stream: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(b)))
		}
		pr.CloseWithError(err)
		done <- err
	}()
	gz, _ := gzip.NewWriterLevel(countWriter{pw, &s.sentBytes}, gzip.BestSpeed)
	enc := json.NewEncoder(gz)
	defer pw.Close()

	// discard stale queued messages; replay covers them
	for len(s.queue) > 0 {
		<-s.queue
	}
	s.active.Store(true)
	now := time.Now().Unix()
	for _, h := range s.e.Hosts() {
		if !s.wants(h) {
			continue
		}
		if err := enc.Encode(&Msg{Type: "host", Host: ptr(h.Info())}); err != nil {
			return err
		}
		for _, c := range h.Charts() {
			if err := enc.Encode(&Msg{Type: "chart", H: h.GUID(), Chart: c.Def()}); err != nil {
				return err
			}
		}
	}
	s.setStatus("replaying", "")
	for _, h := range s.e.Hosts() {
		if !s.wants(h) {
			continue
		}
		from := now - int64(s.cfg.Replay.Seconds())
		if lt := hs.Last[h.GUID()]; lt > from {
			from = lt
		}
		if err := s.replay(enc, h, from, now); err != nil {
			return err
		}
		gz.Flush()
	}
	s.setStatus("connected", "")
	tk := time.NewTicker(time.Second)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			return err
		case m := <-s.queue:
			if err := enc.Encode(m); err != nil {
				return err
			}
		case <-tk.C:
			if err := gz.Flush(); err != nil {
				return err
			}
		}
	}
}

// replay sends stored tier-0 data of host's charts in (from, to].
func (s *Sender) replay(enc *json.Encoder, h *engine.Host, from, to int64) error {
	st := s.e.Store
	for _, c := range h.Charts() {
		def := c.Def()
		dims := c.Dims()
		if len(dims) == 0 {
			continue
		}
		every := int64(def.UpdateEvery)
		if every <= 0 {
			every = 1
		}
		start := from - from%every
		for chunkStart := start; chunkStart < to; chunkStart += 600 * every {
			chunkEnd := chunkStart + 600*every
			if chunkEnd > to {
				chunkEnd = to
			}
			g := storage.Grid{First: chunkStart + every, Step: every, N: int((chunkEnd - chunkStart) / every)}
			if g.N <= 0 {
				continue
			}
			m := &Msg{Type: "replay", H: h.GUID(), C: def.ID, T: g.First, Every: every}
			has := false
			for _, d := range dims {
				r := st.Query(d.Key, 0, g, "average")
				var bits strings.Builder
				for i, v := range r.Values {
					if !math.IsNaN(v) {
						has = true
					}
					if r.Anomaly[i] > 0 {
						bits.WriteByte('1')
					} else {
						bits.WriteByte('0')
					}
				}
				m.VV = append(m.VV, r.Values)
				m.AA = append(m.AA, bits.String())
			}
			if !has {
				continue
			}
			if err := enc.Encode(m); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Sender) pollFunctions(ctx context.Context) {
	client := &http.Client{Timeout: 40 * time.Second}
	for ctx.Err() == nil {
		if !s.active.Load() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		req, _ := s.newReq(ctx, "GET", "/api/v1/stream/functions", nil)
		resp, err := client.Do(req)
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		var reqs []FnReq
		json.NewDecoder(resp.Body).Decode(&reqs)
		resp.Body.Close()
		for _, fr := range reqs {
			go func(fr FnReq) {
				data, err := s.router.Call(fr.Host, fr.Name, fr.Args, 25*time.Second)
				res := fnResult{Data: data}
				if err != nil {
					res.Error = err.Error()
				}
				b, _ := json.Marshal(res)
				r, _ := s.newReq(ctx, "POST", "/api/v1/stream/function-result?id="+fr.ID, bytes.NewReader(b))
				r.Header.Set("Content-Type", "application/json")
				if resp, err := client.Do(r); err == nil {
					resp.Body.Close()
				}
			}(fr)
		}
	}
}
