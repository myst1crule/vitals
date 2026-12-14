package collectors

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"vitals/internal/model"
)

// ServiceJob configures one application/service collector instance.
type ServiceJob struct {
	Name          string   `yaml:"name" json:"name"`
	URL           string   `yaml:"url" json:"url,omitempty"`
	Address       string   `yaml:"address" json:"address,omitempty"`
	Password      string   `yaml:"password" json:"-"`
	Every         int      `yaml:"update_every" json:"update_every,omitempty"`
	Timeout       string   `yaml:"timeout" json:"timeout,omitempty"`
	ExpectStatus  []int    `yaml:"status_accepted" json:"status_accepted,omitempty"`
	ExpectBody    string   `yaml:"response_match" json:"response_match,omitempty"`
	Ports         []int    `yaml:"ports" json:"ports,omitempty"`
	Server        string   `yaml:"server" json:"server,omitempty"` // dnsquery: resolver address
	Domains       []string `yaml:"domains" json:"domains,omitempty"`
	TLSSkipVerify bool     `yaml:"tls_skip_verify" json:"tls_skip_verify,omitempty"`
}

func (j ServiceJob) timeout() time.Duration {
	if d, err := time.ParseDuration(j.Timeout); err == nil && d > 0 {
		return d
	}
	return 2 * time.Second
}

// svc is a small framework shared by the service collectors.
type svc struct {
	kind    string
	job     ServiceJob
	section string
	prio    int
	charts  map[string]*model.ChartDef
}

func newSvc(kind, section string, prio int, job ServiceJob) svc {
	if job.Every <= 0 {
		job.Every = 1
	}
	return svc{kind: kind, job: job, section: section, prio: prio, charts: map[string]*model.ChartDef{}}
}

func (s *svc) Name() string         { return s.kind + "/" + s.job.Name }
func (s *svc) Every() time.Duration { return time.Duration(s.job.Every) * time.Second }

func (s *svc) emit(b *Batch, metric, title, units, typ string, off int, d []model.DimDef, vals map[string]float64) {
	id := s.kind + "_" + sanitize(s.job.Name) + "." + metric
	ctx := s.kind + "." + metric
	if s.kind == "portcheck" {
		ctx = s.kind + "." + metric[:strings.LastIndexByte(metric, '_')]
	}
	c := s.charts[id]
	if c == nil {
		c = &model.ChartDef{ID: id, Section: s.section, Family: s.job.Name, Context: ctx, Title: title, Units: units, Type: typ,
			Priority: s.prio + off, UpdateEvery: s.job.Every, Plugin: s.kind, Module: s.job.Name, Dims: d}
		s.charts[id] = c
	}
	b.Emit(c, vals)
}

var httpClient = &http.Client{Timeout: 3 * time.Second}

func httpGet(url string, timeout time.Duration) (string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return string(b), resp.StatusCode, err
}

// ---- nginx ----

type Nginx struct{ svc }

func NewNginx(j ServiceJob) *Nginx { return &Nginx{newSvc("nginx", "Web Servers", 50000, j)} }

var reNginx = regexp.MustCompile(`(?s)Active connections:\s*(\d+).*?\n\s*(\d+)\s+(\d+)\s+(\d+).*Reading:\s*(\d+)\s*Writing:\s*(\d+)\s*Waiting:\s*(\d+)`)

func (n *Nginx) read() ([]float64, error) {
	body, code, err := httpGet(n.job.URL, n.job.timeout())
	if err != nil {
		return nil, err
	}
	m := reNginx.FindStringSubmatch(body)
	if code != 200 || m == nil {
		return nil, fmt.Errorf("not an nginx stub_status page")
	}
	out := make([]float64, 7)
	for i := range out {
		out[i] = pf(m[i+1])
	}
	return out, nil
}

func (n *Nginx) Init() error { _, err := n.read(); return err }

func (n *Nginx) Collect(b *Batch) error {
	v, err := n.read()
	if err != nil {
		return err
	}
	n.emit(b, "connections", "Active client connections", "connections", "line", 0, dims(model.AlgAbsolute, 1, 1, "active"), map[string]float64{"active": v[0]})
	n.emit(b, "connections_status", "Active connections per status", "connections", "stacked", 1, dims(model.AlgAbsolute, 1, 1, "reading", "writing", "idle"),
		map[string]float64{"reading": v[4], "writing": v[5], "idle": v[6]})
	n.emit(b, "connections_accepted_handled", "Accepted and handled connections", "connections/s", "line", 2, dims(model.AlgIncremental, 1, 1, "accepted", "handled"),
		map[string]float64{"accepted": v[1], "handled": v[2]})
	n.emit(b, "requests", "Client requests", "requests/s", "line", 3, dims(model.AlgIncremental, 1, 1, "requests"), map[string]float64{"requests": v[3]})
	return nil
}

// ---- apache ----

type Apache struct{ svc }

func NewApache(j ServiceJob) *Apache { return &Apache{newSvc("apache", "Web Servers", 50100, j)} }

func (a *Apache) read() (map[string]float64, error) {
	body, code, err := httpGet(a.job.URL, a.job.timeout())
	if err != nil {
		return nil, err
	}
	if code != 200 || !strings.Contains(body, "BusyWorkers") {
		return nil, fmt.Errorf("not an apache server-status?auto page")
	}
	m := map[string]float64{}
	for _, l := range strings.Split(body, "\n") {
		if i := strings.Index(l, ":"); i > 0 {
			m[strings.TrimSpace(l[:i])] = pf(strings.TrimSpace(l[i+1:]))
		}
	}
	return m, nil
}

func (a *Apache) Init() error { _, err := a.read(); return err }

func (a *Apache) Collect(b *Batch) error {
	m, err := a.read()
	if err != nil {
		return err
	}
	a.emit(b, "workers", "Workers", "workers", "stacked", 0, dims(model.AlgAbsolute, 1, 1, "idle", "busy"), map[string]float64{"idle": m["IdleWorkers"], "busy": m["BusyWorkers"]})
	if _, ok := m["Total Accesses"]; ok {
		a.emit(b, "requests", "Requests", "requests/s", "line", 1, dims(model.AlgIncremental, 1, 1, "requests"), map[string]float64{"requests": m["Total Accesses"]})
		a.emit(b, "net", "Bandwidth", "kilobits/s", "area", 2, dims(model.AlgIncremental, 8, 1, "sent"), map[string]float64{"sent": m["Total kBytes"]})
	}
	if v, ok := m["ConnsTotal"]; ok {
		a.emit(b, "connections", "Connections", "connections", "line", 3, dims(model.AlgAbsolute, 1, 1, "connections"), map[string]float64{"connections": v})
	}
	return nil
}

// ---- redis ----

type Redis struct{ svc }

func NewRedis(j ServiceJob) *Redis { return &Redis{newSvc("redis", "Databases", 51000, j)} }

func (r *Redis) info() (map[string]string, error) {
	conn, err := net.DialTimeout("tcp", r.job.Address, r.job.timeout())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(r.job.timeout()))
	br := bufio.NewReader(conn)
	if r.job.Password != "" {
		fmt.Fprintf(conn, "AUTH %s\r\n", r.job.Password)
		l, _ := br.ReadString('\n')
		if !strings.HasPrefix(l, "+OK") {
			return nil, fmt.Errorf("redis auth failed")
		}
	}
	fmt.Fprint(conn, "INFO\r\n")
	head, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(head, "$") {
		return nil, fmt.Errorf("unexpected redis reply: %q", strings.TrimSpace(head))
	}
	n, _ := strconv.Atoi(strings.TrimSpace(head[1:]))
	buf := make([]byte, n)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, l := range strings.Split(string(buf), "\n") {
		if i := strings.Index(l, ":"); i > 0 {
			m[l[:i]] = strings.TrimSpace(l[i+1:])
		}
	}
	return m, nil
}

func (r *Redis) Init() error { _, err := r.info(); return err }

func (r *Redis) Collect(b *Batch) error {
	m, err := r.info()
	if err != nil {
		return err
	}
	f := func(k string) float64 { return pf(m[k]) }
	r.emit(b, "operations", "Operations", "operations/s", "line", 0, dims(model.AlgIncremental, 1, 1, "commands"), map[string]float64{"commands": f("total_commands_processed")})
	r.emit(b, "hit_rate", "Keyspace lookups hit rate", "percentage", "stacked", 1, dims(model.AlgPctOfIncRow, 1, 1, "hits", "misses"),
		map[string]float64{"hits": f("keyspace_hits"), "misses": f("keyspace_misses")})
	r.emit(b, "memory", "Memory usage", "MiB", "area", 2, dims(model.AlgAbsolute, 1, 1<<20, "used", "rss", "peak"),
		map[string]float64{"used": f("used_memory"), "rss": f("used_memory_rss"), "peak": f("used_memory_peak")})
	net := dims(model.AlgIncremental, 8, 1000, "received", "sent")
	net[1].Multiplier = -8
	r.emit(b, "net", "Bandwidth", "kilobits/s", "area", 3, net, map[string]float64{"received": f("total_net_input_bytes"), "sent": f("total_net_output_bytes")})
	r.emit(b, "clients", "Clients", "clients", "line", 4, dims(model.AlgAbsolute, 1, 1, "connected", "blocked"),
		map[string]float64{"connected": f("connected_clients"), "blocked": f("blocked_clients")})
	r.emit(b, "connections", "Connections", "connections/s", "line", 5, dims(model.AlgIncremental, 1, 1, "accepted", "rejected"),
		map[string]float64{"accepted": f("total_connections_received"), "rejected": f("rejected_connections")})
	keys := 0.0
	for k, v := range m {
		if strings.HasPrefix(k, "db") && strings.HasPrefix(v, "keys=") {
			keys += pf(strings.SplitN(strings.TrimPrefix(v, "keys="), ",", 2)[0])
		}
	}
	r.emit(b, "keys", "Keys", "keys", "line", 6, dims(model.AlgAbsolute, 1, 1, "keys"), map[string]float64{"keys": keys})
	r.emit(b, "evictions", "Evicted and expired keys", "keys/s", "line", 7, dims(model.AlgIncremental, 1, 1, "evicted", "expired"),
		map[string]float64{"evicted": f("evicted_keys"), "expired": f("expired_keys")})
	return nil
}

// ---- memcached ----

type Memcached struct{ svc }

func NewMemcached(j ServiceJob) *Memcached {
	return &Memcached{newSvc("memcached", "Databases", 52000, j)}
}

func (mc *Memcached) stats() (map[string]float64, error) {
	conn, err := net.DialTimeout("tcp", mc.job.Address, mc.job.timeout())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(mc.job.timeout()))
	fmt.Fprint(conn, "stats\r\n")
	sc := bufio.NewScanner(conn)
	m := map[string]float64{}
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "END" {
			return m, nil
		}
		f := strings.Fields(l)
		if len(f) == 3 && f[0] == "STAT" {
			m[f[1]] = pf(f[2])
		}
	}
	return nil, fmt.Errorf("unexpected memcached reply")
}

func (mc *Memcached) Init() error { _, err := mc.stats(); return err }

func (mc *Memcached) Collect(b *Batch) error {
	m, err := mc.stats()
	if err != nil {
		return err
	}
	mc.emit(b, "cache", "Cache size", "MiB", "stacked", 0, dims(model.AlgAbsolute, 1, 1<<20, "available", "used"),
		map[string]float64{"available": m["limit_maxbytes"] - m["bytes"], "used": m["bytes"]})
	net := dims(model.AlgIncremental, 8, 1000, "in", "out")
	net[1].Multiplier = -8
	mc.emit(b, "net", "Network", "kilobits/s", "area", 1, net, map[string]float64{"in": m["bytes_read"], "out": m["bytes_written"]})
	mc.emit(b, "connections", "Connections", "connections", "line", 2, dims(model.AlgAbsolute, 1, 1, "current"), map[string]float64{"current": m["curr_connections"]})
	mc.emit(b, "items", "Items", "items", "line", 3, dims(model.AlgAbsolute, 1, 1, "current"), map[string]float64{"current": m["curr_items"]})
	mc.emit(b, "get", "Get requests", "requests/s", "line", 4, dims(model.AlgIncremental, 1, 1, "hits", "misses"), map[string]float64{"hits": m["get_hits"], "misses": m["get_misses"]})
	mc.emit(b, "evictions", "Evictions", "evictions/s", "line", 5, dims(model.AlgIncremental, 1, 1, "evictions"), map[string]float64{"evictions": m["evictions"]})
	return nil
}

// ---- httpcheck ----

type HTTPCheck struct {
	svc
	re *regexp.Regexp
}

func NewHTTPCheck(j ServiceJob) *HTTPCheck {
	h := &HTTPCheck{svc: newSvc("httpcheck", "Synthetic Checks", 53000, j)}
	if j.ExpectBody != "" {
		h.re, _ = regexp.Compile(j.ExpectBody)
	}
	return h
}

func (h *HTTPCheck) Init() error {
	if h.job.URL == "" {
		return fmt.Errorf("url is required")
	}
	return nil
}

func (h *HTTPCheck) Collect(b *Batch) error {
	client := &http.Client{Timeout: h.job.timeout(), Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: h.job.TLSSkipVerify}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	start := time.Now()
	resp, err := client.Get(h.job.URL)
	elapsed := float64(time.Since(start).Microseconds()) / 1000
	st := map[string]float64{"success": 0, "timeout": 0, "bad_status": 0, "bad_content": 0, "no_connection": 0}
	var length float64
	if err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			st["timeout"] = 1
		} else {
			st["no_connection"] = 1
		}
		elapsed = 0
	} else {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		length = float64(len(body))
		ok := resp.StatusCode >= 200 && resp.StatusCode < 300
		if len(h.job.ExpectStatus) > 0 {
			ok = false
			for _, s := range h.job.ExpectStatus {
				if s == resp.StatusCode {
					ok = true
				}
			}
		}
		switch {
		case !ok:
			st["bad_status"] = 1
		case h.re != nil && !h.re.Match(body):
			st["bad_content"] = 1
		default:
			st["success"] = 1
		}
	}
	h.emit(b, "status", "HTTP check status", "boolean", "line", 0, dims(model.AlgAbsolute, 1, 1, "success", "timeout", "bad_status", "bad_content", "no_connection"), st)
	h.emit(b, "response_time", "HTTP response time", "ms", "line", 1, dims(model.AlgAbsolute, 1, 1, "time"), map[string]float64{"time": elapsed})
	h.emit(b, "response_length", "HTTP response body length", "bytes", "line", 2, dims(model.AlgAbsolute, 1, 1, "length"), map[string]float64{"length": length})
	return nil
}

// ---- portcheck ----

type PortCheck struct{ svc }

func NewPortCheck(j ServiceJob) *PortCheck {
	return &PortCheck{newSvc("portcheck", "Synthetic Checks", 53500, j)}
}

func (p *PortCheck) Init() error {
	if p.job.Address == "" || len(p.job.Ports) == 0 {
		return fmt.Errorf("address and ports are required")
	}
	return nil
}

func (p *PortCheck) Collect(b *Batch) error {
	for i, port := range p.job.Ports {
		addr := net.JoinHostPort(p.job.Address, strconv.Itoa(port))
		start := time.Now()
		conn, err := net.DialTimeout("tcp", addr, p.job.timeout())
		lat := float64(time.Since(start).Microseconds()) / 1000
		st := map[string]float64{"success": 0, "timeout": 0, "failed": 0}
		if err != nil {
			lat = 0
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				st["timeout"] = 1
			} else {
				st["failed"] = 1
			}
		} else {
			conn.Close()
			st["success"] = 1
		}
		ps := strconv.Itoa(port)
		p.emit(b, "status_"+ps, "TCP port "+ps+" check status", "boolean", "line", i*2, dims(model.AlgAbsolute, 1, 1, "success", "timeout", "failed"), st)
		p.emit(b, "latency_"+ps, "TCP port "+ps+" connect latency", "ms", "line", i*2+1, dims(model.AlgAbsolute, 1, 1, "time"), map[string]float64{"time": lat})
	}
	return nil
}

// ---- x509 certificate expiry ----

type X509Check struct{ svc }

func NewX509Check(j ServiceJob) *X509Check {
	if j.Every <= 0 {
		j.Every = 60
	}
	return &X509Check{newSvc("x509check", "Synthetic Checks", 54000, j)}
}

func (x *X509Check) Init() error {
	if x.job.Address == "" {
		return fmt.Errorf("address (host:port) is required")
	}
	return nil
}

func (x *X509Check) Collect(b *Batch) error {
	host, _, _ := net.SplitHostPort(x.job.Address)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: x.job.timeout()}, "tcp", x.job.Address, &tls.Config{ServerName: host, InsecureSkipVerify: true})
	if err != nil {
		return err
	}
	defer conn.Close()
	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return fmt.Errorf("no certificate")
	}
	left := time.Until(certs[0].NotAfter).Hours() / 24
	x.emit(b, "time_until_expiration", "Time until certificate expiration", "days", "line", 0, dims(model.AlgAbsolute, 1, 1, "expiry"), map[string]float64{"expiry": left})
	return nil
}

// ---- DNS query ----

type DNSQuery struct{ svc }

func NewDNSQuery(j ServiceJob) *DNSQuery {
	if j.Every <= 0 {
		j.Every = 5
	}
	return &DNSQuery{newSvc("dnsquery", "Synthetic Checks", 54500, j)}
}

func (d *DNSQuery) Init() error {
	if len(d.job.Domains) == 0 {
		return fmt.Errorf("domains are required")
	}
	return nil
}

func (d *DNSQuery) Collect(b *Batch) error {
	r := net.DefaultResolver
	if d.job.Server != "" {
		srv := d.job.Server
		if !strings.Contains(srv, ":") {
			srv += ":53"
		}
		r = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dl net.Dialer
			return dl.DialContext(ctx, network, srv)
		}}
	}
	vals := map[string]float64{}
	ids := make([]string, 0, len(d.job.Domains))
	for _, dom := range d.job.Domains {
		ctx, cancel := context.WithTimeout(context.Background(), d.job.timeout())
		start := time.Now()
		_, err := r.LookupHost(ctx, dom)
		cancel()
		id := sanitize(dom)
		ids = append(ids, id)
		if err == nil {
			vals[id] = float64(time.Since(start).Microseconds()) / 1000
		}
	}
	d.emit(b, "query_time", "DNS query time", "ms", "line", 0, dims(model.AlgAbsolute, 1, 1, ids...), vals)
	return nil
}
