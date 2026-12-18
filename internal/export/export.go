// Package export pushes metrics to external time-series databases and renders
// the Prometheus exposition format.
package export

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"vitals/internal/cloud"
	"vitals/internal/engine"
	"vitals/internal/mongo"
	"vitals/internal/storage"
)

// Config configures one exporting connector.
type Config struct {
	Name string `yaml:"name" json:"name"`
	// Type: graphite | opentsdb | opentsdb-http | influxdb | json |
	// prometheus-remote-write | kinesis | pubsub | mongodb
	Type string `yaml:"type" json:"type"`
	// Destination: host:port for the TCP protocols (graphite, opentsdb, json),
	// or an http(s):// URL to send the same lines over HTTP; the URL of the
	// HTTP APIs; a mongodb:// URI.
	Destination string            `yaml:"destination" json:"destination"`
	Every       time.Duration     `yaml:"every" json:"every"`
	Prefix      string            `yaml:"prefix" json:"prefix"`
	Hosts       string            `yaml:"hosts" json:"hosts"`
	Charts      string            `yaml:"charts" json:"charts"`
	Headers     map[string]string `yaml:"headers" json:"headers,omitempty"`
	Username    string            `yaml:"username" json:"username,omitempty"`
	Password    string            `yaml:"password" json:"-"`
	Database    string            `yaml:"database" json:"database,omitempty"` // influx v1, mongodb
	Org         string            `yaml:"org" json:"org,omitempty"`           // influx v2
	Bucket      string            `yaml:"bucket" json:"bucket,omitempty"`     // influx v2
	Token       string            `yaml:"token" json:"-"`                     // influx v2

	// DataSource is what each sample holds: average (default) or sum over
	// the interval, or as-collected (the last value).
	DataSource string `yaml:"data_source" json:"data_source,omitempty"`
	// BufferOnFailures keeps the samples of this many failed cycles and
	// sends them with the next one (default 10; -1 to drop them).
	BufferOnFailures int `yaml:"buffer_on_failures" json:"buffer_on_failures,omitempty"`
	// SendLabels adds chart labels as tags/labels where the format has them.
	SendLabels bool `yaml:"send_labels" json:"send_labels,omitempty"`
	// Timeout of one send (default 20s).
	Timeout time.Duration `yaml:"timeout" json:"timeout,omitempty"`

	// AWS Kinesis
	Stream    string `yaml:"stream" json:"stream,omitempty"`
	Region    string `yaml:"region" json:"region,omitempty"`
	AccessKey string `yaml:"access_key" json:"-"`
	SecretKey string `yaml:"secret_key" json:"-"`
	// Google Cloud Pub/Sub
	Project         string `yaml:"project" json:"project,omitempty"`
	Topic           string `yaml:"topic" json:"topic,omitempty"`
	CredentialsFile string `yaml:"credentials_file" json:"credentials_file,omitempty"`
	// MongoDB
	Collection string `yaml:"collection" json:"collection,omitempty"`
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
	return CollectAs(e, hosts, charts, every, "average")
}

// CollectAs gathers one sample per dimension: the average or sum over
// (now-every, now], or the last value collected ("as-collected").
func CollectAs(e *engine.Engine, hosts, charts string, every int64, source string) []Sample {
	if source != "sum" && source != "as-collected" {
		source = "average"
	}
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
			var lastVals map[string]float64
			if source == "as-collected" {
				lastVals = c.LastValues()
			}
			for _, d := range c.Dims() {
				var v float64
				if lastVals != nil {
					v = lastVals[d.Def.ID]
				} else {
					v = e.Store.Query(d.Key, 0, g, source).Values[0]
				}
				if math.IsNaN(v) {
					continue
				}
				out = append(out, Sample{Host: info.GUID, Hostname: info.Hostname, Chart: def.ID, Context: def.Context, Family: def.Family,
					Dim: d.Def.Name, Units: def.Units, Labels: def.Labels, T: last, V: v})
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

	aws    *cloud.AWS
	google *cloud.Google
	mongo  *mongo.Client

	mu       sync.Mutex
	lastErr  string
	lastSent int64
	sent     int64
	lost     int64
	cycles   int64 // export cycles that had samples to send
	last     CycleStats
	pending  [][]Sample // samples of failed cycles, oldest first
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
	if cfg.BufferOnFailures == 0 {
		cfg.BufferOnFailures = 10
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}
	x := &Exporter{cfg: cfg, e: e, client: &http.Client{Timeout: cfg.Timeout}}
	switch cfg.Type {
	case "kinesis":
		x.aws = &cloud.AWS{AccessKey: cfg.AccessKey, SecretKey: cfg.SecretKey}
	case "pubsub":
		x.google = &cloud.Google{CredentialsFile: cfg.CredentialsFile, Scope: "https://www.googleapis.com/auth/pubsub"}
	}
	return x
}

// Status reports the exporter state.
func (x *Exporter) Status() map[string]any {
	x.mu.Lock()
	defer x.mu.Unlock()
	var pending int
	for _, p := range x.pending {
		pending += len(p)
	}
	return map[string]any{"name": x.cfg.Name, "type": x.cfg.Type, "destination": x.where(), "last_error": x.lastErr, "last_sent": x.lastSent,
		"samples_sent": x.sent, "samples_buffered": pending, "samples_lost": x.lost}
}

// where describes the destination for the status page, without passwords.
func (x *Exporter) where() string {
	switch x.cfg.Type {
	case "kinesis":
		return x.cfg.Stream + " (" + x.cfg.Region + ")"
	case "pubsub":
		return "projects/" + x.cfg.Project + "/topics/" + x.cfg.Topic
	}
	if u, err := url.Parse(x.cfg.Destination); err == nil && u.User != nil {
		return u.Redacted()
	}
	return x.cfg.Destination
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
		x.cycle(CollectAs(x.e, x.cfg.Hosts, x.cfg.Charts, every, x.cfg.DataSource))
	}
}

// cycle sends this cycle's samples together with those kept from failed
// cycles; on failure it keeps them, up to BufferOnFailures cycles.
func (x *Exporter) cycle(samples []Sample) {
	x.mu.Lock()
	batch := samples
	if len(x.pending) > 0 {
		var all []Sample
		for _, p := range x.pending {
			all = append(all, p...)
		}
		batch = append(all, samples...)
	}
	x.mu.Unlock()
	err := x.send(batch)
	x.mu.Lock()
	defer x.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	x.cycles++
	n := int64(len(batch))
	x.last = CycleStats{Buffered: n, Sent: n}
	if err != nil {
		x.lastErr = err.Error()
		log.Printf("export %s: %v", x.cfg.Name, err)
		x.last.Sent = 0
		if x.cfg.BufferOnFailures > 0 && len(samples) > 0 {
			x.pending = append(x.pending, samples)
		}
		var lost int64
		for x.cfg.BufferOnFailures >= 0 && len(x.pending) > x.cfg.BufferOnFailures {
			lost += int64(len(x.pending[0]))
			x.pending = x.pending[1:]
		}
		if x.cfg.BufferOnFailures < 0 {
			lost = int64(len(samples))
		}
		x.last.Lost = lost
		x.lost += lost
		return
	}
	x.pending = nil
	x.lastErr = ""
	x.lastSent = time.Now().Unix()
	x.sent += n
}

func isURL(s string) bool { return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") }

// labelPairs returns a chart's labels, without Vitals' internal ones, sorted.
func labelPairs(l map[string]string) [][2]string {
	var out [][2]string
	for k, v := range l {
		if !strings.HasPrefix(k, "_") {
			out = append(out, [2]string{k, v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

// jsonRecord is one sample in the JSON formats (json, kinesis, pubsub).
func (x *Exporter) jsonRecord(s Sample) map[string]any {
	return map[string]any{"prefix": x.cfg.Prefix, "host": s.Hostname, "host_id": s.Host, "chart": s.Chart, "context": s.Context, "family": s.Family,
		"dimension": s.Dim, "units": s.Units, "timestamp": s.T, "value": s.V, "labels": s.Labels}
}

// jsonChunks renders samples as JSON lines, cut into chunks of at most max bytes.
func (x *Exporter) jsonChunks(samples []Sample, max int) [][]byte {
	var out [][]byte
	var cur bytes.Buffer
	for _, s := range samples {
		js, _ := json.Marshal(x.jsonRecord(s))
		if cur.Len() > 0 && cur.Len()+len(js)+1 > max {
			out = append(out, append([]byte(nil), cur.Bytes()...))
			cur.Reset()
		}
		cur.Write(js)
		cur.WriteByte('\n')
	}
	if cur.Len() > 0 {
		out = append(out, cur.Bytes())
	}
	return out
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
			fmt.Fprintf(&b, "%s.%s.%s.%s", p, clean(s.Hostname), clean(s.Chart), clean(s.Dim))
			if x.cfg.SendLabels { // Graphite 1.1 tags
				for _, l := range labelPairs(s.Labels) {
					fmt.Fprintf(&b, ";%s=%s", clean(l[0]), strings.NewReplacer(";", "_", " ", "_", "~", "_").Replace(l[1]))
				}
			}
			fmt.Fprintf(&b, " %s %d\n", ff(s.V), s.T)
		}
		if isURL(x.cfg.Destination) {
			return x.httpPost(x.cfg.Destination, "text/plain; charset=utf-8", b.Bytes(), nil)
		}
		return x.tcp(b.Bytes())
	case "opentsdb":
		for _, s := range samples {
			fmt.Fprintf(&b, "put %s.%s.%s %d %s host=%s", p, clean(s.Context), clean(s.Dim), s.T, ff(s.V), clean(s.Hostname))
			if x.cfg.SendLabels {
				for _, l := range labelPairs(s.Labels) {
					fmt.Fprintf(&b, " %s=%s", clean(l[0]), clean(l[1]))
				}
			}
			b.WriteByte('\n')
		}
		if isURL(x.cfg.Destination) { // the same samples through the HTTP API
			return x.openTSDBHTTP(samples)
		}
		return x.tcp(b.Bytes())
	case "opentsdb-http":
		return x.openTSDBHTTP(samples)
	case "influxdb":
		for _, s := range samples {
			fmt.Fprintf(&b, "%s_%s,host=%s,chart=%s,dimension=%s", p, strings.ReplaceAll(clean(s.Context), ".", "_"), esc(s.Hostname), esc(s.Chart), esc(s.Dim))
			if x.cfg.SendLabels {
				for _, l := range labelPairs(s.Labels) {
					if v := esc(l[1]); v != "" {
						fmt.Fprintf(&b, ",%s=%s", esc(l[0]), v)
					}
				}
			}
			fmt.Fprintf(&b, " value=%s %d\n", ff(s.V), s.T)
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
		if !isURL(x.cfg.Destination) { // Netdata's json connector: one object per line over TCP
			for _, c := range x.jsonChunks(samples, 1<<30) {
				b.Write(c)
			}
			return x.tcp(b.Bytes())
		}
		var arr []map[string]any
		for _, s := range samples {
			arr = append(arr, x.jsonRecord(s))
		}
		js, _ := json.Marshal(arr)
		return x.httpPost(x.cfg.Destination, "application/json", js, nil)
	case "prometheus-remote-write":
		body := snappyLiteral(remoteWrite(p, samples, x.cfg.SendLabels))
		return x.httpPost(x.cfg.Destination, "application/x-protobuf", body, map[string]string{"Content-Encoding": "snappy", "X-Prometheus-Remote-Write-Version": "0.1.0"})
	case "kinesis":
		return x.kinesis(samples)
	case "pubsub":
		return x.pubsub(samples)
	case "mongodb":
		return x.mongodb(samples)
	}
	return fmt.Errorf("unknown exporter type %q", x.cfg.Type)
}

func (x *Exporter) openTSDBHTTP(samples []Sample) error {
	var arr []map[string]any
	for _, s := range samples {
		tags := map[string]string{"host": clean(s.Hostname), "chart": clean(s.Chart)}
		if x.cfg.SendLabels {
			for _, l := range labelPairs(s.Labels) {
				tags[clean(l[0])] = clean(l[1])
			}
		}
		arr = append(arr, map[string]any{"metric": x.cfg.Prefix + "." + clean(s.Context) + "." + clean(s.Dim), "timestamp": s.T, "value": s.V, "tags": tags})
	}
	js, _ := json.Marshal(arr)
	return x.httpPost(strings.TrimRight(x.cfg.Destination, "/")+"/api/put", "application/json", js, nil)
}

// kinesis puts the samples, as JSON lines, into a Kinesis data stream
// (PutRecords: at most 500 records and 5 MiB per call, 1 MiB per record).
func (x *Exporter) kinesis(samples []Sample) error {
	if x.cfg.Stream == "" || x.cfg.Region == "" {
		return fmt.Errorf("kinesis needs stream and region")
	}
	u := x.cfg.Destination
	if u == "" {
		u = "https://kinesis." + x.cfg.Region + ".amazonaws.com/"
	}
	chunks := x.jsonChunks(samples, 512<<10)
	ctx, cancel := context.WithTimeout(context.Background(), x.cfg.Timeout)
	defer cancel()
	for len(chunks) > 0 {
		n := min(len(chunks), 8) // 8 x 512 KiB stays under the 5 MiB call limit
		var recs []map[string]string
		for i, c := range chunks[:n] {
			recs = append(recs, map[string]string{"Data": base64.StdEncoding.EncodeToString(c), "PartitionKey": fmt.Sprintf("%s-%d", samples[0].Hostname, i)})
		}
		chunks = chunks[n:]
		body, _ := json.Marshal(map[string]any{"StreamName": x.cfg.Stream, "Records": recs})
		resp, err := x.aws.Do(ctx, x.client, "POST", u, x.cfg.Region, "kinesis", body,
			map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Kinesis_20131202.PutRecords"})
		if err != nil {
			return err
		}
		var r struct {
			FailedRecordCount int
			Records           []struct{ ErrorCode, ErrorMessage string }
		}
		json.Unmarshal(resp, &r)
		if r.FailedRecordCount > 0 {
			for _, rec := range r.Records {
				if rec.ErrorCode != "" {
					return fmt.Errorf("kinesis: %d of %d records failed: %s %s", r.FailedRecordCount, len(recs), rec.ErrorCode, rec.ErrorMessage)
				}
			}
			return fmt.Errorf("kinesis: %d of %d records failed", r.FailedRecordCount, len(recs))
		}
	}
	return nil
}

// pubsub publishes the samples, as JSON lines, to a Pub/Sub topic.
func (x *Exporter) pubsub(samples []Sample) error {
	project := x.cfg.Project
	if project == "" {
		project = x.google.ProjectID()
	}
	if project == "" || x.cfg.Topic == "" {
		return fmt.Errorf("pubsub needs project and topic")
	}
	base := strings.TrimRight(x.cfg.Destination, "/")
	if base == "" || base == "pubsub.googleapis.com" {
		base = "https://pubsub.googleapis.com"
	}
	ctx, cancel := context.WithTimeout(context.Background(), x.cfg.Timeout)
	defer cancel()
	tok, err := x.google.Token(ctx)
	if err != nil {
		return err
	}
	u := base + "/v1/projects/" + url.PathEscape(project) + "/topics/" + url.PathEscape(x.cfg.Topic) + ":publish"
	chunks := x.jsonChunks(samples, 1<<20)
	for len(chunks) > 0 {
		n := min(len(chunks), 6) // a publish call takes up to 10 MB
		var msgs []map[string]any
		for _, c := range chunks[:n] {
			msgs = append(msgs, map[string]any{"data": base64.StdEncoding.EncodeToString(c), "attributes": map[string]string{"source": "vitals", "host": samples[0].Hostname}})
		}
		chunks = chunks[n:]
		body, _ := json.Marshal(map[string]any{"messages": msgs})
		if err := x.httpPost(u, "application/json", body, map[string]string{"Authorization": "Bearer " + tok}); err != nil {
			return fmt.Errorf("pubsub: %v", err)
		}
	}
	return nil
}

// mongodb inserts one document per sample.
func (x *Exporter) mongodb(samples []Sample) error {
	if x.mongo == nil {
		o, err := mongo.ParseURI(x.cfg.Destination)
		if err != nil {
			return err
		}
		x.mongo = mongo.New(o)
		if x.cfg.Database == "" {
			x.cfg.Database = o.Database
		}
	}
	db, coll := x.cfg.Database, x.cfg.Collection
	if db == "" {
		db = "vitals"
	}
	if coll == "" {
		coll = "metrics"
	}
	docs := make([]mongo.D, 0, len(samples))
	for _, s := range samples {
		d := mongo.Doc("prefix", x.cfg.Prefix, "host", s.Hostname, "host_id", s.Host, "chart", s.Chart, "context", s.Context, "family", s.Family,
			"dimension", s.Dim, "units", s.Units, "timestamp", s.T, "time", time.Unix(s.T, 0), "value", s.V)
		if x.cfg.SendLabels {
			l := mongo.D{}
			for _, kv := range labelPairs(s.Labels) {
				l = append(l, mongo.E{Key: kv[0], Value: kv[1]})
			}
			d = append(d, mongo.E{Key: "labels", Value: l})
		}
		docs = append(docs, d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), x.cfg.Timeout)
	defer cancel()
	_, err := x.mongo.Insert(ctx, db, coll, docs)
	return err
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

func remoteWrite(prefix string, samples []Sample, withLabels bool) []byte {
	var out []byte
	for _, s := range samples {
		labels := [][2]string{{"__name__", PromName(prefix, s.Context, s.Units)}, {"chart", s.Chart}, {"dimension", s.Dim}, {"family", s.Family}, {"instance", s.Hostname}}
		if withLabels {
			for _, l := range labelPairs(s.Labels) {
				switch k := clean(l[0]); k {
				case "__name__", "chart", "dimension", "family", "instance":
				default:
					labels = append(labels, [2]string{k, l[1]})
				}
			}
		}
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
