// Package export pushes metrics to external time-series databases and renders
// the Prometheus exposition format.
package export

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"vitals/internal/engine"
	"vitals/internal/storage"
)

// Config configures one exporting connector.
type Config struct {
	Name        string            `yaml:"name" json:"name"`
	Type        string            `yaml:"type" json:"type"` // graphite | opentsdb | opentsdb-http | influxdb | json | prometheus-remote-write
	Destination string            `yaml:"destination" json:"destination"`
	Every       time.Duration     `yaml:"every" json:"every"`
	Prefix      string            `yaml:"prefix" json:"prefix"`
	Hosts       string            `yaml:"hosts" json:"hosts"`
	Charts      string            `yaml:"charts" json:"charts"`
	Headers     map[string]string `yaml:"headers" json:"headers,omitempty"`
	Username    string            `yaml:"username" json:"username,omitempty"`
	Password    string            `yaml:"password" json:"-"`
	Database    string            `yaml:"database" json:"database,omitempty"` // influx v1
	Org         string            `yaml:"org" json:"org,omitempty"`           // influx v2
	Bucket      string            `yaml:"bucket" json:"bucket,omitempty"`     // influx v2
	Token       string            `yaml:"token" json:"-"`                     // influx v2
}

// Sample is one exported value.
type Sample struct {
	Host, Hostname, Chart, Context, Family, Dim, Units string
	Labels                                             map[string]string
	T                                                  int64
	V                                                  float64
}

func match(pattern, s string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || pattern == "*" {
		return true
	}
	for _, p := range strings.Fields(pattern) {
		neg := strings.HasPrefix(p, "!")
		p = strings.TrimPrefix(p, "!")
		if ok, _ := path.Match(p, s); ok {
			return !neg
		}
	}
	return false
}

// Collect gathers per-dimension averages over (now-every, now].
func Collect(e *engine.Engine, hosts, charts string, every int64) []Sample {
	var out []Sample
	now := time.Now().Unix()
	for _, h := range e.Hosts() {
		info := h.Info()
		if !match(hosts, info.Hostname) || (!h.Local && !h.Online()) {
			continue
		}
		for _, c := range h.Charts() {
			def := c.Def()
			if !match(charts, def.ID) {
				continue
			}
			last := c.LastT()
			if last < now-every-60 {
				continue
			}
			g := storage.Grid{First: last, Step: every, N: 1}
			for _, d := range c.Dims() {
				r := e.Store.Query(d.Key, 0, g, "average")
				if math.IsNaN(r.Values[0]) {
					continue
				}
				out = append(out, Sample{Host: info.GUID, Hostname: info.Hostname, Chart: def.ID, Context: def.Context, Family: def.Family,
					Dim: d.Def.Name, Units: def.Units, Labels: def.Labels, T: last, V: r.Values[0]})
			}
		}
	}
	return out
}

// Exporter runs one connector.
type Exporter struct {
	cfg    Config
	e      *engine.Engine
	client *http.Client

	mu       sync.Mutex
	lastErr  string
	lastSent int64
	sent     int64
	cycles   int64 // export cycles that had samples to send
	last     CycleStats
}

// CycleStats describes the latest export cycle, in samples.
type CycleStats struct {
	Name                 string
	Cycle                int64
	Buffered, Sent, Lost int64
}

// Stats returns the latest cycle's counts.
func (x *Exporter) Stats() CycleStats {
	x.mu.Lock()
	defer x.mu.Unlock()
	st := x.last
	st.Name, st.Cycle = x.cfg.Name, x.cycles
	return st
}

// New creates an exporter.
func New(e *engine.Engine, cfg Config) *Exporter {
	if cfg.Every <= 0 {
		cfg.Every = 10 * time.Second
	}
	if cfg.Prefix == "" {
		cfg.Prefix = "vitals"
	}
	if cfg.Name == "" {
		cfg.Name = cfg.Type
	}
	return &Exporter{cfg: cfg, e: e, client: &http.Client{Timeout: 20 * time.Second}}
}

// Status reports the exporter state.
func (x *Exporter) Status() map[string]any {
	x.mu.Lock()
	defer x.mu.Unlock()
	return map[string]any{"name": x.cfg.Name, "type": x.cfg.Type, "destination": x.cfg.Destination, "last_error": x.lastErr, "last_sent": x.lastSent, "samples_sent": x.sent}
}

// Run exports periodically until ctx ends.
func (x *Exporter) Run(ctx context.Context) {
	every := int64(x.cfg.Every.Seconds())
	tk := time.NewTicker(x.cfg.Every)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
		samples := Collect(x.e, x.cfg.Hosts, x.cfg.Charts, every)
		err := x.send(samples)
		x.mu.Lock()
		if len(samples) > 0 {
			x.cycles++
			n := int64(len(samples))
			x.last = CycleStats{Buffered: n, Sent: n}
			if err != nil {
				x.last.Sent, x.last.Lost = 0, n
			}
		}
		if err != nil {
			x.lastErr = err.Error()
			log.Printf("export %s: %v", x.cfg.Name, err)
		} else {
			x.lastErr = ""
			x.lastSent = time.Now().Unix()
			x.sent += int64(len(samples))
		}
		x.mu.Unlock()
	}
}

func clean(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func (x *Exporter) tcp(payload []byte) error {
	conn, err := net.DialTimeout("tcp", x.cfg.Destination, 10*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	_, err = conn.Write(payload)
	return err
}

func (x *Exporter) httpPost(u, ct string, body []byte, extra map[string]string) error {
	req, err := http.NewRequest("POST", u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", ct)
	for k, v := range x.cfg.Headers {
		req.Header.Set(k, v)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	if x.cfg.Username != "" {
		req.SetBasicAuth(x.cfg.Username, x.cfg.Password)
	}
	resp, err := x.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func ff(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func (x *Exporter) send(samples []Sample) error {
	if len(samples) == 0 {
		return nil
	}
	var b bytes.Buffer
	p := x.cfg.Prefix
	switch x.cfg.Type {
	case "graphite":
		for _, s := range samples {
			fmt.Fprintf(&b, "%s.%s.%s.%s %s %d\n", p, clean(s.Hostname), clean(s.Chart), clean(s.Dim), ff(s.V), s.T)
		}
		return x.tcp(b.Bytes())
	case "opentsdb":
		for _, s := range samples {
			fmt.Fprintf(&b, "put %s.%s.%s %d %s host=%s\n", p, clean(s.Context), clean(s.Dim), s.T, ff(s.V), clean(s.Hostname))
		}
		return x.tcp(b.Bytes())
	case "opentsdb-http":
		var arr []map[string]any
		for _, s := range samples {
			arr = append(arr, map[string]any{"metric": p + "." + clean(s.Context) + "." + clean(s.Dim), "timestamp": s.T, "value": s.V,
				"tags": map[string]string{"host": clean(s.Hostname), "chart": clean(s.Chart)}})
		}
		js, _ := json.Marshal(arr)
		return x.httpPost(strings.TrimRight(x.cfg.Destination, "/")+"/api/put", "application/json", js, nil)
	case "influxdb":
		for _, s := range samples {
			fmt.Fprintf(&b, "%s_%s,host=%s,chart=%s,dimension=%s value=%s %d\n", p, strings.ReplaceAll(clean(s.Context), ".", "_"),
				esc(s.Hostname), esc(s.Chart), esc(s.Dim), ff(s.V), s.T)
		}
		u := strings.TrimRight(x.cfg.Destination, "/")
		var hdr map[string]string
		if x.cfg.Bucket != "" {
			u += "/api/v2/write?precision=s&org=" + qe(x.cfg.Org) + "&bucket=" + qe(x.cfg.Bucket)
			hdr = map[string]string{"Authorization": "Token " + x.cfg.Token}
		} else {
			db := x.cfg.Database
			if db == "" {
				db = "vitals"
			}
			u += "/write?precision=s&db=" + qe(db)
		}
		return x.httpPost(u, "text/plain; charset=utf-8", b.Bytes(), hdr)
	case "json":
		var arr []map[string]any
		for _, s := range samples {
			arr = append(arr, map[string]any{"prefix": p, "host": s.Hostname, "host_id": s.Host, "chart": s.Chart, "context": s.Context, "family": s.Family,
				"dimension": s.Dim, "units": s.Units, "timestamp": s.T, "value": s.V, "labels": s.Labels})
		}
		js, _ := json.Marshal(arr)
		return x.httpPost(x.cfg.Destination, "application/json", js, nil)
	case "prometheus-remote-write":
		body := snappyLiteral(remoteWrite(p, samples))
		return x.httpPost(x.cfg.Destination, "application/x-protobuf", body, map[string]string{"Content-Encoding": "snappy", "X-Prometheus-Remote-Write-Version": "0.1.0"})
	}
	return fmt.Errorf("unknown exporter type %q", x.cfg.Type)
}

func esc(s string) string {
	return strings.NewReplacer(",", `\,`, " ", `\ `, "=", `\=`).Replace(s)
}

func qe(s string) string {
	return strings.NewReplacer(" ", "%20", "&", "%26", "=", "%3D", "?", "%3F").Replace(s)
}

// ---- Prometheus remote write (hand-rolled protobuf + uncompressed snappy framing) ----

func pbVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func pbBytes(b []byte, field int, data []byte) []byte {
	b = pbVarint(b, uint64(field<<3|2))
	b = pbVarint(b, uint64(len(data)))
	return append(b, data...)
}

func remoteWrite(prefix string, samples []Sample) []byte {
	var out []byte
	for _, s := range samples {
		labels := [][2]string{{"__name__", PromName(prefix, s.Context, s.Units)}, {"chart", s.Chart}, {"dimension", s.Dim}, {"family", s.Family}, {"instance", s.Hostname}}
		sort.Slice(labels, func(i, j int) bool { return labels[i][0] < labels[j][0] })
		var ts []byte
		for _, l := range labels {
			var lb []byte
			lb = pbBytes(lb, 1, []byte(l[0]))
			lb = pbBytes(lb, 2, []byte(l[1]))
			ts = pbBytes(ts, 1, lb)
		}
		var sm []byte
		sm = pbVarint(sm, 1<<3|1) // double value
		sm = binary.LittleEndian.AppendUint64(sm, math.Float64bits(s.V))
		sm = pbVarint(sm, 2<<3|0) // int64 timestamp ms
		sm = pbVarint(sm, uint64(s.T*1000))
		ts = pbBytes(ts, 2, sm)
		out = pbBytes(out, 1, ts)
	}
	return out
}

// snappyLiteral encodes data as a valid snappy block made of literal chunks only.
func snappyLiteral(data []byte) []byte {
	out := pbVarint(nil, uint64(len(data)))
	for len(data) > 0 {
		n := len(data)
		if n > 65536 {
			n = 65536
		}
		l := n - 1
		switch {
		case l < 60:
			out = append(out, byte(l<<2))
		case l < 1<<8:
			out = append(out, 60<<2, byte(l))
		default:
			out = append(out, 61<<2, byte(l), byte(l>>8))
		}
		out = append(out, data[:n]...)
		data = data[n:]
	}
	return out
}

// PromName builds a Prometheus metric name for a context.
func PromName(prefix, context, units string) string {
	n := prefix + "_" + strings.ReplaceAll(clean(context), "-", "_")
	u := strings.ToLower(units)
	switch {
	case u == "percentage" || u == "%":
		n += "_percentage"
	case strings.Contains(u, "/s"):
		n += "_" + strings.ReplaceAll(clean(strings.ReplaceAll(u, "/s", "")), "-", "_") + "_persec"
	case u != "":
		n += "_" + strings.ReplaceAll(clean(u), "-", "_")
	}
	n = strings.ReplaceAll(strings.ToLower(n), ".", "_")
	for strings.Contains(n, "__") {
		n = strings.ReplaceAll(n, "__", "_")
	}
	return strings.TrimSuffix(n, "_")
}

// WritePrometheus renders the latest values of all (or selected) hosts.
func WritePrometheus(w io.Writer, e *engine.Engine, prefix, hosts string, withTS bool) {
	type line struct{ labels, val string }
	byName := map[string][]line{}
	help := map[string]string{}
	var names []string
	for _, h := range e.Hosts() {
		info := h.Info()
		if !match(hosts, info.Hostname) && !match(hosts, info.GUID) {
			continue
		}
		for _, c := range h.Charts() {
			def := c.Def()
			lt := c.LastT()
			if lt < time.Now().Unix()-300 {
				continue
			}
			name := PromName(prefix, def.Context, def.Units)
			if _, ok := byName[name]; !ok {
				names = append(names, name)
				help[name] = def.Title + " (" + def.Units + ")"
			}
			vals := c.LastValues()
			for _, d := range c.Dims() {
				v := vals[d.Def.ID]
				if math.IsNaN(v) {
					continue
				}
				lbl := fmt.Sprintf(`instance="%s",chart="%s",family="%s",dimension="%s"`, pe(info.Hostname), pe(def.ID), pe(def.Family), pe(d.Def.Name))
				keys := make([]string, 0, len(def.Labels))
				for k := range def.Labels {
					if !strings.HasPrefix(k, "_") {
						keys = append(keys, k)
					}
				}
				sort.Strings(keys)
				for _, k := range keys {
					lbl += fmt.Sprintf(`,%s="%s"`, clean(k), pe(def.Labels[k]))
				}
				val := ff(v)
				if withTS {
					val += " " + strconv.FormatInt(lt*1000, 10)
				}
				byName[name] = append(byName[name], line{lbl, val})
			}
		}
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", n, strings.ReplaceAll(help[n], "\n", " "), n)
		for _, l := range byName[n] {
			fmt.Fprintf(w, "%s{%s} %s\n", n, l.labels, l.val)
		}
	}
}

func pe(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}
