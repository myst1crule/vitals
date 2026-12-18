// Package stream implements parent/child metric streaming.
//
// A child keeps a long-lived chunked, gzip-compressed HTTP POST open to its
// parent carrying newline-delimited JSON messages. On (re)connect the parent
// reports the latest timestamp it holds for each node and the child replays
// the gap from its own database before switching to live data. Parents can
// forward their children upstream (multi-level), and function requests are
// routed down the tree via long-polling.
//
// A child can list several parents: it streams to the first that accepts it,
// moves to the next when a connection fails, and returns to a preferred
// parent once it is back (failback). Parents may stream to each other
// (active-active clusters): each node is owned by one connection at a time,
// a node's own connection wins over a relayed copy, and a parent never sends
// a node back to the parent it receives that node from.
package stream

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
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
	// Destination lists one or more parents, separated by spaces or commas,
	// in order of preference: http(s)://host:port, host:port, or Netdata's
	// host:port:SSL.
	Destination     string        `yaml:"destination"`
	APIKey          string        `yaml:"api_key"`
	Replay          time.Duration `yaml:"replay"`
	ForwardChildren bool          `yaml:"forward_children"`
	// Failback: while streaming to a parent other than the first, check
	// this often whether a preferred one is back; 0 never.
	Failback time.Duration `yaml:"failback"`
	// TLS to the parents.
	TLSSkipVerify bool   `yaml:"tls_skip_verify"`
	CAFile        string `yaml:"ca_file"`
}

// Destinations parses Config.Destination into URLs.
func Destinations(s string) []string {
	var out []string
	for _, d := range strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == ',' || r == '\t' || r == '\n' }) {
		d = strings.TrimRight(d, "/")
		scheme := "http://"
		if i := strings.LastIndex(d, ":"); i > 0 && strings.EqualFold(d[i+1:], "ssl") {
			d, scheme = d[:i], "https://"
		}
		if strings.HasPrefix(d, "tcp:") {
			d = strings.TrimPrefix(d, "tcp:")
		}
		if !strings.HasPrefix(d, "http://") && !strings.HasPrefix(d, "https://") {
			d = scheme + d
		}
		out = append(out, d)
	}
	return out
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

// owner is the connection a node's data is taken from.
type owner struct {
	sender string // the connected agent's GUID
	gen    int64
	direct bool // the node is the connected agent itself
}

// Receiver accepts streams from children.
type Receiver struct {
	e      *engine.Engine
	keys   map[string]bool
	router *Router

	mu     sync.Mutex
	conns  map[string]int64 // sender guid -> generation
	gen    int64
	owners map[string]owner // node guid -> connection
}

// NewReceiver creates a receiver accepting the given API keys.
func NewReceiver(e *engine.Engine, keys []string, router *Router) *Receiver {
	m := map[string]bool{}
	for _, k := range keys {
		if k != "" {
			m[k] = true
		}
	}
	return &Receiver{e: e, keys: m, router: router, conns: map[string]int64{}, owners: map[string]owner{}}
}

// Enabled reports whether any API key is configured.
func (r *Receiver) Enabled() bool { return len(r.keys) > 0 }

// OwnerOf returns the GUID of the agent whose connection node's data comes
// from, or "" when the node is not streamed to us.
func (r *Receiver) OwnerOf(node string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.owners[node].sender
}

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
	out := map[string]any{"server": "vitals", "protocol": 1, "last": last}
	if loc := r.e.Local(); loc != nil {
		out["guid"] = loc.GUID()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

// conn is one child connection.
type conn struct {
	sender, via string
	gen         int64
	hosts       map[string]*engine.Host   // nodes this connection owns
	announced   map[string]model.HostInfo // nodes it has sent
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
	if loc := r.e.Local(); loc != nil && loc.GUID() == sender {
		http.Error(w, "an agent cannot stream to itself", http.StatusConflict)
		return
	}
	r.mu.Lock()
	r.gen++
	cn := &conn{sender: sender, via: req.RemoteAddr, gen: r.gen, hosts: map[string]*engine.Host{}, announced: map[string]model.HostInfo{}}
	r.conns[sender] = cn.gen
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
	log.Printf("stream: child %s connected from %s", sender, cn.via)
	dec := json.NewDecoder(body)
	var err error
	for {
		var m Msg
		if err = dec.Decode(&m); err != nil {
			break
		}
		r.mu.Lock()
		stale := r.conns[sender] != cn.gen
		r.mu.Unlock()
		if stale {
			err = errors.New("superseded by a newer connection")
			break
		}
		r.handle(&m, cn)
	}
	var gone []*engine.Host
	r.mu.Lock()
	if r.conns[sender] == cn.gen {
		delete(r.conns, sender)
		r.router.dropConn(sender)
	}
	for g, h := range cn.hosts {
		if o, ok := r.owners[g]; ok && o.gen == cn.gen {
			delete(r.owners, g)
			gone = append(gone, h)
		}
	}
	r.mu.Unlock()
	for _, h := range gone {
		h.SetOnline(false, cn.via)
	}
	r.e.SaveMeta(false)
	log.Printf("stream: child %s disconnected: %v", sender, err)
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		// we are ending a stream the child is still sending: close the
		// connection rather than let the server drain an endless body
		if c, _, herr := http.NewResponseController(w).Hijack(); herr == nil {
			c.Close()
		}
	}
}

func bitsToBools(s string, n int) []bool {
	out := make([]bool, n)
	for i := 0; i < n && i < len(s); i++ {
		out[i] = s[i] == '1'
	}
	return out
}

// claim makes cn the owner of node if nobody else streams it, if cn is the
// node itself and the owner only relays it, or if the owner is an older
// connection of the same agent. The caller holds r.mu.
func (r *Receiver) claim(cn *conn, node string) bool {
	direct := node == cn.sender
	o, ok := r.owners[node]
	if ok && o.gen != cn.gen && o.sender != cn.sender && (o.direct || !direct) {
		return false
	}
	r.owners[node] = owner{sender: cn.sender, gen: cn.gen, direct: direct}
	return true
}

// host returns the node cn may write to, claiming it if it has no owner.
func (r *Receiver) host(cn *conn, node string) *engine.Host {
	r.mu.Lock()
	o, owned := r.owners[node]
	if h := cn.hosts[node]; h != nil && owned && o.gen == cn.gen {
		r.mu.Unlock()
		return h
	}
	delete(cn.hosts, node)
	info, announced := cn.announced[node]
	if !announced || owned {
		r.mu.Unlock()
		return nil
	}
	r.claim(cn, node)
	r.mu.Unlock()
	return r.adopt(cn, info)
}

func (r *Receiver) adopt(cn *conn, info model.HostInfo) *engine.Host {
	h := r.e.GetOrCreateHost(info)
	r.mu.Lock()
	cn.hosts[info.GUID] = h
	r.mu.Unlock()
	h.SetOnline(true, cn.via)
	r.router.setRoute(info.GUID, cn.sender)
	return h
}

func (r *Receiver) handle(m *Msg, cn *conn) {
	switch m.Type {
	case "host":
		if m.Host == nil || m.Host.GUID == "" {
			return
		}
		if loc := r.e.Local(); loc != nil && loc.GUID() == m.Host.GUID {
			return // never let a child overwrite ourselves
		}
		r.mu.Lock()
		cn.announced[m.Host.GUID] = *m.Host
		ok := r.claim(cn, m.Host.GUID)
		if !ok {
			delete(cn.hosts, m.Host.GUID)
		}
		r.mu.Unlock()
		if ok {
			r.adopt(cn, *m.Host)
		}
	case "status":
		if m.Online == nil {
			return
		}
		if *m.Online {
			if h := r.host(cn, m.H); h != nil {
				h.SetOnline(true, cn.via)
			}
			return
		}
		// a relayed node went away: let another connection take it
		r.mu.Lock()
		h := cn.hosts[m.H]
		o, ok := r.owners[m.H]
		mine := h != nil && ok && o.gen == cn.gen
		if mine {
			delete(r.owners, m.H)
		}
		delete(cn.hosts, m.H)
		r.mu.Unlock()
		if mine {
			h.SetOnline(false, cn.via)
		}
	case "chart":
		if h := r.host(cn, m.H); h != nil && m.Chart != nil {
			h.DefineChart(m.Chart)
		}
	case "data":
		if h := r.host(cn, m.H); h != nil {
			if c := h.Chart(m.C); c != nil {
				c.Ingest(m.T, m.V, bitsToBools(m.A, len(m.V)))
			}
		}
	case "replay":
		h := r.host(cn, m.H)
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

// destState is what the sender knows about one parent.
type destState struct {
	URL       string `json:"url"`
	State     string `json:"state"` // connecting, replaying, connected, failed, standby
	Error     string `json:"error,omitempty"`
	LastTry   int64  `json:"last_attempt,omitempty"`
	Connected int64  `json:"connected_since,omitempty"`
}

// Sender streams this node (and optionally its children) to a parent.
type Sender struct {
	e      *engine.Engine
	cfg    Config
	router *Router
	client *http.Client
	short  *http.Client // handshakes and probes
	// Upstream returns the GUID of the agent a node is received from (the
	// receiver's OwnerOf). Nodes received from the current parent are not
	// sent back to it.
	Upstream func(node string) string

	queue  chan *Msg
	active atomic.Bool
	parent atomic.Value // GUID of the connected parent

	mu        sync.Mutex
	dests     []destState
	cur       int
	sentBytes atomic.Int64
	announced map[string]bool // nodes sent in this session
}

// NewSender creates a sender.
func NewSender(e *engine.Engine, cfg Config, router *Router) *Sender {
	if cfg.Replay <= 0 {
		cfg.Replay = time.Hour
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.TLSSkipVerify || cfg.CAFile != "" {
		tc := &tls.Config{InsecureSkipVerify: cfg.TLSSkipVerify}
		if cfg.CAFile != "" {
			pool, _ := x509.SystemCertPool()
			if pool == nil {
				pool = x509.NewCertPool()
			}
			if pem, err := os.ReadFile(cfg.CAFile); err != nil || !pool.AppendCertsFromPEM(pem) {
				log.Printf("stream: cannot use ca_file %s: %v", cfg.CAFile, err)
			}
			tc.RootCAs = pool
		}
		tr.TLSClientConfig = tc
	}
	s := &Sender{e: e, cfg: cfg, router: router, client: &http.Client{Transport: tr}, short: &http.Client{Transport: tr, Timeout: 15 * time.Second},
		queue: make(chan *Msg, 100000), announced: map[string]bool{}}
	s.parent.Store("")
	for _, d := range Destinations(cfg.Destination) {
		s.dests = append(s.dests, destState{URL: d, State: "standby"})
	}
	if len(s.dests) == 0 {
		s.dests = []destState{{URL: "http://localhost:19990", State: "standby"}}
	}
	e.AddListener(s)
	e.OnHostStatus(func(h *engine.Host, online bool) {
		if !s.active.Load() {
			return
		}
		if online {
			if s.wants(h) {
				s.announce(h)
				s.enqueue(&Msg{Type: "status", H: h.GUID(), Online: ptr(true)})
			}
			return
		}
		// tell the parent about nodes it has from us, and announce them
		// again if they come back
		s.mu.Lock()
		sent := s.announced[h.GUID()]
		delete(s.announced, h.GUID())
		s.mu.Unlock()
		if sent {
			s.enqueue(&Msg{Type: "status", H: h.GUID(), Online: ptr(false)})
		}
	})
	return s
}

func ptr[T any](v T) *T { return &v }

func (s *Sender) wants(h *engine.Host) bool {
	if h.Local || h.Virtual() != "" {
		return true
	}
	if !s.cfg.ForwardChildren || !h.Online() {
		return false
	}
	if s.Upstream != nil {
		if p := s.parent.Load().(string); p != "" && s.Upstream(h.GUID()) == p {
			return false // the parent sent it to us
		}
	}
	return true
}

// announce sends a node's description and charts once per session, before
// its first data.
func (s *Sender) announce(h *engine.Host) {
	s.mu.Lock()
	done := s.announced[h.GUID()]
	s.announced[h.GUID()] = true
	s.mu.Unlock()
	if done {
		return
	}
	s.enqueue(&Msg{Type: "host", Host: ptr(h.Info())})
	for _, c := range h.Charts() {
		s.enqueue(&Msg{Type: "chart", H: h.GUID(), Chart: c.Def()})
	}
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
		s.announce(h)
		s.enqueue(&Msg{Type: "chart", H: h.GUID(), Chart: def})
	}
}

// Values implements engine.Listener.
func (s *Sender) Values(h *engine.Host, chartID string, t int64, vals []float64, anom []bool) {
	if !s.active.Load() || !s.wants(h) {
		return
	}
	s.announce(h)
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
	d := s.dests[s.cur]
	return map[string]any{"destination": d.URL, "status": d.State, "error": d.Error, "connected_since": d.Connected,
		"sent_bytes": s.sentBytes.Load(), "destinations": append([]destState(nil), s.dests...), "current": s.cur}
}

func (s *Sender) setStatus(i int, st, err string) {
	s.mu.Lock()
	d := &s.dests[i]
	d.State, d.Error = st, err
	switch st {
	case "connecting":
		d.LastTry = time.Now().Unix()
	case "connected":
		d.Connected = time.Now().Unix()
	case "failed", "standby":
		d.Connected = 0
	}
	s.mu.Unlock()
}

func (s *Sender) current() (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur, s.dests[s.cur].URL
}

// errFailback ends a session to move to a preferred parent.
type errFailback int

func (e errFailback) Error() string { return "a preferred parent is available" }

// Run keeps the stream connected until ctx ends.
func (s *Sender) Run(ctx context.Context) {
	go s.pollFunctions(ctx)
	backoff := time.Second
	failed := 0 // parents that failed in a row
	for ctx.Err() == nil {
		i, dest := s.current()
		start := time.Now()
		s.setStatus(i, "connecting", "")
		err := s.session(ctx, i)
		s.active.Store(false)
		s.parent.Store("")
		if ctx.Err() != nil {
			return
		}
		next := (i + 1) % len(s.dests)
		var fb errFailback
		if errors.As(err, &fb) {
			s.setStatus(i, "standby", "")
			log.Printf("stream: %s: moving back to %s", dest, s.dests[int(fb)].URL)
			s.mu.Lock()
			s.cur = int(fb)
			s.mu.Unlock()
			failed, backoff = 0, time.Second
			continue
		}
		msg := "disconnected"
		if err != nil {
			msg = err.Error()
		}
		s.setStatus(i, "failed", msg)
		if time.Since(start) > time.Minute {
			failed, backoff = 0, time.Second
		}
		failed++
		s.mu.Lock()
		s.cur = next
		s.mu.Unlock()
		wait := 200 * time.Millisecond // try the next parent at once
		if failed >= len(s.dests) {
			wait = backoff // every parent failed: back off
			if backoff < 30*time.Second {
				backoff *= 2
			}
			failed = 0
		}
		if len(s.dests) > 1 {
			log.Printf("stream: %s: %s (next: %s in %s)", dest, msg, s.dests[next].URL, wait)
		} else {
			log.Printf("stream: %s: %s (retrying in %s)", dest, msg, wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (s *Sender) newReq(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	_, dest := s.current()
	return s.newReqTo(ctx, dest, method, path, body)
}

func (s *Sender) newReqTo(ctx context.Context, dest, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, dest+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Vitals-Key", s.cfg.APIKey)
	req.Header.Set("X-Vitals-GUID", s.e.Local().GUID())
	return req, nil
}

type handshake struct {
	GUID string           `json:"guid"`
	Last map[string]int64 `json:"last"`
}

func (s *Sender) handshake(ctx context.Context, dest string) (*handshake, error) {
	req, err := s.newReqTo(ctx, dest, "GET", "/api/v1/stream/handshake", nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.short.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return nil, fmt.Errorf("handshake: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var hs handshake
	if err := json.NewDecoder(resp.Body).Decode(&hs); err != nil {
		return nil, fmt.Errorf("handshake: %v", err)
	}
	if hs.GUID != "" && hs.GUID == s.e.Local().GUID() {
		return nil, errors.New("handshake: the destination is this agent")
	}
	return &hs, nil
}

// watchFailback reports the first preferred parent (index < cur) that
// answers a handshake.
func (s *Sender) watchFailback(ctx context.Context, cur int, out chan<- int) {
	if cur == 0 || s.cfg.Failback <= 0 {
		return
	}
	tk := time.NewTicker(s.cfg.Failback)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
		for j := 0; j < cur; j++ {
			if _, err := s.handshake(ctx, s.dests[j].URL); err == nil {
				select {
				case out <- j:
				case <-ctx.Done():
				}
				return
			}
		}
	}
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

func (s *Sender) session(ctx context.Context, i int) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dest := s.dests[i].URL
	hs, err := s.handshake(ctx, dest)
	if err != nil {
		return err
	}
	s.parent.Store(hs.GUID)

	pr, pw := io.Pipe()
	sreq, _ := s.newReqTo(ctx, dest, "POST", "/api/v1/stream", pr)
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
	// a failed write means the request ended: report why
	why := func(err error) error {
		select {
		case e := <-done:
			return e
		case <-time.After(2 * time.Second):
			return err
		}
	}

	// discard stale queued messages; replay covers them
	for len(s.queue) > 0 {
		<-s.queue
	}
	s.mu.Lock()
	s.announced = map[string]bool{}
	s.mu.Unlock()
	var hosts []*engine.Host
	for _, h := range s.e.Hosts() {
		if s.wants(h) {
			hosts = append(hosts, h)
		}
	}
	s.mu.Lock()
	for _, h := range hosts {
		s.announced[h.GUID()] = true
	}
	s.mu.Unlock()
	s.active.Store(true)
	now := time.Now().Unix()
	for _, h := range hosts {
		if err := enc.Encode(&Msg{Type: "host", Host: ptr(h.Info())}); err != nil {
			return why(err)
		}
		for _, c := range h.Charts() {
			if err := enc.Encode(&Msg{Type: "chart", H: h.GUID(), Chart: c.Def()}); err != nil {
				return why(err)
			}
		}
	}
	s.setStatus(i, "replaying", "")
	for _, h := range hosts {
		from := now - int64(s.cfg.Replay.Seconds())
		if lt := hs.Last[h.GUID()]; lt > from {
			from = lt
		}
		if err := s.replay(enc, h, from, now); err != nil {
			return why(err)
		}
		gz.Flush()
	}
	s.setStatus(i, "connected", "")
	fb := make(chan int, 1)
	go s.watchFailback(ctx, i, fb)
	tk := time.NewTicker(time.Second)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			return err
		case j := <-fb:
			gz.Close()
			return errFailback(j)
		case m := <-s.queue:
			if err := enc.Encode(m); err != nil {
				return why(err)
			}
		case <-tk.C:
			if err := gz.Flush(); err != nil {
				return why(err)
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
	client := &http.Client{Transport: s.client.Transport, Timeout: 40 * time.Second}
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
