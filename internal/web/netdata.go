package web

// Netdata's agent API, so that tools written for Netdata (scripts, Home
// Assistant, Nagios/Zabbix checks, embedded dashboard.js charts, badges,
// Prometheus) work with Vitals. It is served under /netdata/ on the
// dashboard port and, with netdata_api.listen, at the root of a second
// listener such as Netdata's own :19999. Like Netdata, nodes streamed to
// this agent are reached with a /host/<hostname or guid>/ prefix.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"html"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"vitals/internal/auth"
	"vitals/internal/engine"
	"vitals/internal/export"
	"vitals/internal/functions"
	"vitals/internal/health"
	"vitals/internal/model"
	"vitals/internal/pattern"
	"vitals/internal/storage"
	"vitals/internal/sysinfo"
)

// vint reads an integer query value.
func vint(q url.Values, k string, def int64) int64 {
	v := q.Get(k)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return int64(f)
}

// relativeMax is Netdata's API_RELATIVE_TIME_MAX: smaller after/before
// values are relative to now.
const relativeMax = 3 * 365 * 86400

// NetdataHandler serves Netdata's API at the root, for its own listener.
func (s *Server) NetdataHandler() http.Handler {
	return countRequests(securityHeaders(s.NetdataAPI("")))
}

// NetdataAPI serves Netdata's API. prefix is stripped from paths first.
func (s *Server) NetdataAPI(prefix string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, X-Auth-Token, Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, prefix)
		node := ""
		if rest, ok := strings.CutPrefix(p, "/host/"); ok {
			node, p, _ = strings.Cut(rest, "/")
			p = "/" + p
			if n, err := url.PathUnescape(node); err == nil {
				node = n
			}
		}
		rest, ok := strings.CutPrefix(p, "/api/v")
		if !ok || len(rest) < 2 || rest[1] != '/' {
			ndError(w, http.StatusNotFound, "Netdata-compatible API of Vitals: use /api/v1/..., /api/v2/... or /api/v3/...")
			return
		}
		ver, ep := rest[:1], rest[2:]
		if ver == "3" {
			ver = "2" // Netdata 2.x serves the v2 endpoints as v3
		}
		level := auth.RoleAnonymous
		switch ep {
		case "function", "functions":
			level = auth.RoleViewer
		case "manage/health":
			level = auth.RoleManager
			if t := r.Header.Get("X-Auth-Token"); t != "" && r.Header.Get("Authorization") == "" {
				r.Header.Set("Authorization", "Bearer "+t)
			}
		}
		id, err := s.check(r, level)
		if err != nil {
			code := http.StatusUnauthorized
			if he, ok := err.(httpError); ok {
				code = he.code
			}
			ndError(w, code, err.Error())
			return
		}
		h := s.E.Local()
		if node != "" {
			if h = s.E.Host(node); h == nil {
				ndError(w, http.StatusNotFound, "node not found: "+node)
				return
			}
		}
		nd := &ndReq{s: s, w: w, r: r, q: r.URL.Query(), h: h, id: id, scoped: node != ""}
		if ver == "1" {
			nd.v1(ep)
		} else if ver == "2" {
			nd.v2(ep)
		} else {
			ndError(w, http.StatusNotFound, "unknown API version")
		}
	})
}

type ndReq struct {
	s      *Server
	w      http.ResponseWriter
	r      *http.Request
	q      url.Values
	h      *engine.Host
	id     auth.Identity
	scoped bool // a /host/ prefix was given
}

func ndError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	fmt.Fprintln(w, msg)
}

func (n *ndReq) json(v any) {
	n.w.Header().Set("Content-Type", "application/json")
	n.w.Header().Set("Cache-Control", "no-cache, no-store")
	enc := json.NewEncoder(n.w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func (n *ndReq) v1(ep string) {
	switch ep {
	case "info":
		n.json(n.info())
	case "charts":
		n.charts()
	case "chart":
		c := n.chart()
		if c == nil {
			return
		}
		n.json(n.s.ndChart(n.h, c))
	case "data":
		n.data()
	case "allmetrics":
		n.allmetrics()
	case "alarms":
		n.alarms()
	case "alarms_values":
		n.alarmsValues()
	case "alarm_log":
		n.alarmLog()
	case "alarm_count":
		n.alarmCount()
	case "alarm_variables":
		n.alarmVariables()
	case "badge.svg":
		q := n.r.URL.Query()
		q.Set("host", n.h.GUID())
		n.r.URL.RawQuery = q.Encode()
		n.s.badge(n.w, n.r)
	case "contexts":
		n.contexts()
	case "context":
		n.context()
	case "functions":
		n.functions()
	case "function":
		n.function()
	case "weights", "metric_correlations":
		n.weights(ep)
	case "registry":
		loc := n.s.E.Local().Info()
		n.json(map[string]any{"action": "hello", "status": "ok", "registry": "", "machine_guid": loc.GUID, "node_id": loc.GUID,
			"hostname": loc.Hostname, "url": n.s.Cfg.Web.PublicURL, "registry_enabled": false, "cloud_status": "disabled",
			"cloud_base_url": "", "anonymous_statistics": false, "agent": map[string]any{"mg": loc.GUID, "nm": loc.Hostname}})
	case "aclk":
		n.json(map[string]any{"aclk-available": false, "aclk-version": 2, "protocols-supported": []string{}, "agent-claimed": false,
			"claimed-id": nil, "online": false, "used-cloud-protocol": "None"})
	case "ml_info":
		st := n.s.E.ML.Stats()
		n.json(map[string]any{"machine-learning-enabled": n.s.E.ML.Enabled(), "stats": st})
	case "manage/health":
		n.manageHealth()
	default:
		ndError(n.w, http.StatusNotFound, "unknown endpoint /api/v1/"+ep)
	}
}

// ---- info, charts, contexts ----

func ndVersion() string { return "v" + strings.TrimPrefix(sysinfo.Version, "v") + "-vitals" }

func (n *ndReq) info() map[string]any {
	loc := n.h.Info()
	var mirrored []string
	var status []map[string]any
	for _, h := range n.s.E.Hosts() {
		i := h.Info()
		mirrored = append(mirrored, i.Hostname)
		hops := 1
		if h.Local {
			hops = 0
		}
		status = append(status, map[string]any{"hostname": i.Hostname, "guid": i.GUID, "node_id": i.GUID, "claim_id": nil,
			"reachable": h.Local || h.Online(), "hops": hops})
	}
	counts := map[string]int{"normal": 0, "warning": 0, "critical": 0}
	for _, a := range n.s.Health.Instances(n.h.GUID(), false) {
		switch a.Status {
		case "WARNING":
			counts["warning"]++
		case "CRITICAL":
			counts["critical"]++
		default:
			counts["normal"]++
		}
	}
	var collectors []map[string]string
	seen := map[string]bool{}
	charts, dims := 0, 0
	for _, c := range n.h.Charts() {
		d := c.Def()
		charts++
		dims += len(d.Dims)
		k := d.Plugin + "\x00" + d.Module
		if !seen[k] {
			seen[k] = true
			collectors = append(collectors, map[string]string{"plugin": d.Plugin, "module": d.Module})
		}
	}
	labels := map[string]string{}
	for k, v := range loc.Labels {
		labels[k] = v
	}
	virt := loc.Virtualization
	if virt == "" {
		virt = "none"
	}
	cont := loc.Container
	if cont == "" {
		cont = "none"
	}
	return map[string]any{
		"version": ndVersion(), "uid": loc.GUID, "mirrored_hosts": mirrored, "mirrored_hosts_status": status, "alarms": counts,
		"os_name": loc.OS, "os_id": strings.ToLower(strings.Fields(loc.OS + " linux")[0]), "os_version": loc.OSVersion, "os_detection": "vitals",
		"kernel_name": "Linux", "kernel_version": loc.Kernel, "architecture": loc.Arch, "virtualization": virt, "virt_detection": "vitals",
		"container": cont, "container_detection": "vitals", "is_k8s_node": strconv.FormatBool(labels["_is_k8s_node"] == "true"),
		"cores_total": strconv.Itoa(loc.Cores), "ram_total": strconv.FormatInt(loc.RAMBytes, 10), "total_disk_space": "", "cpu_freq": "",
		"host_labels": labels, "collectors": collectors, "functions": map[string]any{},
		"charts-count": charts, "metrics-count": dims, "hosts-available": len(mirrored),
		"memory-mode": "dbengine", "multidb-disk-quota": 0, "page-cache-size": 0, "stream-enabled": n.s.Sender != nil,
		"stream-compression": true, "https-enabled": n.s.Cfg.Web.TLSCert != "", "release-channel": "stable",
		"cloud-enabled": false, "cloud-available": false, "agent-claimed": false, "aclk-available": false,
		"ml-info":     map[string]any{"machine-learning-enabled": n.s.E.ML.Enabled()},
		"web-enabled": true, "anonymous-statistics": false, "buildinfo": "vitals",
	}
}

func chartType(id string) string {
	t, _, _ := strings.Cut(id, ".")
	return t
}

func every(def *model.ChartDef) int64 {
	if def.UpdateEvery > 0 {
		return int64(def.UpdateEvery)
	}
	return 1
}

// ndChart is a chart as /api/v1/charts describes it.
func (s *Server) ndChart(h *engine.Host, c *engine.Chart) map[string]any {
	def := c.Def()
	first, last := s.chartBounds(c)
	dims := map[string]any{}
	for _, d := range def.Dims {
		dims[d.ID] = map[string]string{"name": d.Name}
	}
	alarms := map[string]any{}
	for _, a := range s.Health.Instances(h.GUID(), false) {
		if a.Chart == def.ID {
			alarms[a.Name] = map[string]any{"id": ndID(a.ID), "status": a.Status, "units": a.Units, "update_every": a.Every}
		}
	}
	labels := map[string]string{}
	for k, v := range def.Labels {
		if !strings.HasPrefix(k, "_") {
			labels[k] = v
		}
	}
	return map[string]any{
		"id": def.ID, "name": def.ID, "type": chartType(def.ID), "family": def.Family, "context": def.Context,
		"title": def.Title + " (" + def.ID + ")", "priority": def.Priority, "plugin": def.Plugin, "module": def.Module,
		"enabled": true, "units": def.Units, "data_url": "/api/v1/data?chart=" + def.ID, "chart_type": def.Type,
		"duration": last - first, "first_entry": first, "last_entry": last, "update_every": every(def),
		"dimensions": dims, "chart_variables": map[string]any{}, "green": nil, "red": nil, "alarms": alarms, "chart_labels": labels,
	}
}

func (n *ndReq) charts() {
	info := n.h.Info()
	out := map[string]any{}
	dims, alarms := 0, 0
	for _, c := range n.h.Charts() {
		m := n.s.ndChart(n.h, c)
		out[c.Def().ID] = m
		dims += len(c.Def().Dims)
		alarms += len(m["alarms"].(map[string]any))
	}
	var hosts []map[string]string
	for _, h := range n.s.E.Hosts() {
		hosts = append(hosts, map[string]string{"hostname": h.Info().Hostname})
	}
	n.json(map[string]any{"hostname": info.Hostname, "version": ndVersion(), "release_channel": "stable", "os": "linux",
		"timezone": time.Local.String(), "update_every": 1, "history": n.s.E.Store.Retention(), "memory_mode": "dbengine",
		"custom_info": "", "charts": out, "charts_count": len(out), "dimensions_count": dims, "alarms_count": alarms,
		"rrd_memory_bytes": 0, "hosts_count": len(hosts), "hosts": hosts})
}

// chart finds the chart named by ?chart= (an id, or a name) or answers 404.
func (n *ndReq) chart() *engine.Chart {
	id := n.q.Get("chart")
	if id == "" {
		ndError(n.w, http.StatusBadRequest, "No chart id is given at the request.")
		return nil
	}
	if c := n.h.Chart(id); c != nil {
		return c
	}
	ndError(n.w, http.StatusNotFound, "Chart is not found: "+id)
	return nil
}

func (n *ndReq) contexts() {
	info := n.h.Info()
	out := map[string]map[string]any{}
	for _, c := range n.h.Charts() {
		def := c.Def()
		first, last := n.s.chartBounds(c)
		o := out[def.Context]
		if o == nil {
			o = map[string]any{"title": def.Title, "units": def.Units, "family": def.Family, "chart_type": def.Type, "priority": def.Priority,
				"first_time_t": first, "last_time_t": last, "charts": []string{}, "dimensions": []string{}, "live": true}
			out[def.Context] = o
		}
		if f := o["first_time_t"].(int64); first > 0 && (f == 0 || first < f) {
			o["first_time_t"] = first
		}
		if last > o["last_time_t"].(int64) {
			o["last_time_t"] = last
		}
		o["charts"] = append(o["charts"].([]string), def.ID)
		ds := o["dimensions"].([]string)
		for _, d := range def.Dims {
			if !contains(ds, d.Name) {
				ds = append(ds, d.Name)
			}
		}
		o["dimensions"] = ds
	}
	n.json(map[string]any{"hostname": info.Hostname, "machine_guid": info.GUID, "node_id": info.GUID, "claim_id": nil,
		"host_labels": info.Labels, "contexts": out})
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func (n *ndReq) context() {
	ctx := n.q.Get("context")
	charts := map[string]any{}
	var o map[string]any
	for _, c := range n.h.Charts() {
		def := c.Def()
		if def.Context != ctx {
			continue
		}
		m := n.s.ndChart(n.h, c)
		charts[def.ID] = m
		if o == nil {
			o = map[string]any{"title": def.Title, "units": def.Units, "family": def.Family, "chart_type": def.Type, "priority": def.Priority,
				"first_time_t": m["first_entry"], "last_time_t": m["last_entry"]}
		}
	}
	if o == nil {
		ndError(n.w, http.StatusNotFound, "Context is not found: "+ctx)
		return
	}
	o["charts"] = charts
	n.json(o)
}

// ---- data ----

// ndTime applies Netdata's rule: values under relativeMax are relative.
func ndTime(v string, def int64) int64 {
	if v == "" {
		return def
	}
	x, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	t := int64(x)
	if t > 0 && t < relativeMax {
		t = -t
	}
	return t
}

// ndGroup maps Netdata's grouping names to a reducer and its parameter.
func ndGroup(g string) (string, float64) {
	g = strings.ToLower(strings.TrimSpace(g))
	num := func(s string, def float64) float64 {
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			return f
		}
		return def
	}
	switch {
	case g == "", g == "average", g == "avg", g == "mean":
		return "average", 0
	case strings.HasPrefix(g, "percentile"):
		return "percentile", num(strings.TrimLeft(g[10:], "-_"), 95)
	case strings.HasPrefix(g, "trimmed-mean"), strings.HasPrefix(g, "trimmed_mean"):
		return "trimmed-mean", num(strings.TrimLeft(g[12:], "-_"), 5)
	case strings.HasPrefix(g, "trimmed-median"), strings.HasPrefix(g, "trimmed_median"):
		return "median", 0
	case g == "incremental_sum", g == "incremental-sum":
		return "incremental-sum", 0
	case g == "ema":
		return "ses", 0
	case g == "min", g == "max", g == "sum", g == "median", g == "stddev", g == "cv", g == "ses", g == "des", g == "countif", g == "extremes":
		return g, 0
	}
	return "average", 0
}

// countifOpt parses group_options for countif, like ">0" or "!=5".
func countifOpt(s string) (string, float64) {
	s = strings.TrimSpace(s)
	for _, op := range []string{">=", "<=", "!=", "<>", "==", ">", "<", "=", ":"} {
		if rest, ok := strings.CutPrefix(s, op); ok {
			v, _ := strconv.ParseFloat(strings.TrimSpace(rest), 64)
			switch op {
			case "<>":
				op = "!="
			case "=", ":":
				op = "=="
			}
			return op, v
		}
	}
	v, _ := strconv.ParseFloat(s, 64)
	return "==", v
}

type ndOpts map[string]bool

func parseOpts(s string) ndOpts {
	o := ndOpts{}
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == '|' || r == ',' || r == ' ' || r == '+' }) {
		f = strings.ToLower(f)
		switch f {
		case "flip":
			f = "reversed"
		case "absolute":
			f = "abs"
		case "milliseconds":
			f = "ms"
		}
		o[f] = true
	}
	return o
}

// ndRows is a query result: rows oldest first.
type ndRows struct {
	ids, names    []string
	times         []int64
	vals          [][]float64 // [dim][row]
	step, every   int64
	after, before int64
	tier          int
	group         string
	latest        []float64 // last collected value per dimension
}

// selectDims picks the dimensions a query asks for.
func selectDims(c *engine.Chart, filter []string, o ndOpts) []*engine.Dim {
	all := c.Dims()
	if len(filter) == 0 {
		var out []*engine.Dim
		for _, d := range all {
			if !d.Def.Hidden {
				out = append(out, d)
			}
		}
		return out
	}
	list := strings.Join(filter, " ")
	var out []*engine.Dim
	for _, d := range all {
		byID := !o["match-names"] && pattern.Match(list, d.Def.ID)
		byName := !o["match-ids"] && pattern.Match(list, d.Def.Name)
		if byID || byName {
			out = append(out, d)
		}
	}
	return out
}

func ndDimFilter(q url.Values) []string {
	return ndList(q["dimensions"], q["dimension"], q["dims"])
}

// ndList splits Netdata's "a|b,c" selector lists.
func ndList(vals ...[]string) []string {
	var out []string
	for _, vs := range vals {
		for _, v := range vs {
			for _, p := range strings.FieldsFunc(v, func(r rune) bool { return r == '|' || r == ',' }) {
				if p = strings.TrimSpace(p); p != "" {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

func (s *Server) ndQuery(c *engine.Chart, q url.Values, o ndOpts) *ndRows {
	def := c.Def()
	ev := every(def)
	res := &ndRows{every: ev}
	dims := selectDims(c, ndDimFilter(q), o)
	after, before := engine.ResolveTimes(ndTime(q.Get("after"), -600), ndTime(q.Get("before"), 0), c.LastT())
	points := int(vint(q, "points", 0))
	if g := vint(q, "gtime", 0); g > 0 {
		points = int((before - after) / g)
	}
	if points <= 0 {
		points = int((before - after) / ev)
	}
	if points > 20000 {
		points = 20000
	}
	st := s.E.Store
	tier := int(vint(q, "tier", -1))
	ref := ""
	if len(dims) > 0 {
		ref = dims[0].Key
	} else if all := c.Dims(); len(all) > 0 {
		ref = all[0].Key
	}
	method, param := ndGroup(q.Get("group"))
	linear := method == "average" || method == "min" || method == "max" || method == "sum"
	if tier < 0 || tier >= st.Tiers() {
		tier = 0
		if ref != "" {
			want := points
			if !linear && !o["anomaly-bit"] {
				// medians, percentiles and deviations need the finest
				// points that cover the window, not averages of them
				want = int(min((before-after)/ev, 100000))
			}
			tier = st.ChooseTier(ref, after, before, want)
		}
	}
	te := st.TierEvery(tier)
	if ref != "" {
		if _, _, e := st.Bounds(ref, tier); e > 0 {
			te = e
		}
	}
	if te < ev && tier == 0 {
		te = ev
	}
	if te <= 0 {
		te = 1
	}
	g := storage.MakeGrid(after, before, points, te)
	res.group = method
	res.after, res.before, res.step, res.tier = g.First-g.Step, g.End(g.N-1), g.Step, tier
	res.times = make([]int64, g.N)
	for i := range res.times {
		res.times[i] = g.End(i)
	}
	lastVals := c.LastValues()
	for _, d := range dims {
		res.ids = append(res.ids, d.Def.ID)
		res.names = append(res.names, d.Def.Name)
		res.latest = append(res.latest, lastVals[d.Def.ID])
		var v []float64
		switch {
		case o["anomaly-bit"]:
			v = st.Query(d.Key, tier, g, "average").Anomaly
		case linear:
			v = st.Query(d.Key, tier, g, method).Values
		default:
			// reduce the points of each bucket with the method
			k := int(g.Step / te)
			if k < 1 {
				k = 1
			}
			base := storage.Grid{First: g.First - g.Step + te, Step: te, N: g.N * k}
			raw := st.Query(d.Key, tier, base, "average").Values
			cmp, cv := "", 0.0
			if method == "countif" {
				cmp, cv = countifOpt(q.Get("group_options"))
			}
			if p, err := strconv.ParseFloat(q.Get("group_options"), 64); err == nil && method != "countif" && p > 0 {
				param = p
			}
			v = make([]float64, g.N)
			for i := range v {
				end := (i + 1) * k
				if end > len(raw) {
					end = len(raw)
				}
				v[i] = engine.Reduce(raw[i*k:end], method, param, cmp, cv)
			}
		}
		res.vals = append(res.vals, v)
	}
	s.ndTransform(res, o)
	return res
}

// ndTransform applies the value options.
func (s *Server) ndTransform(res *ndRows, o ndOpts) {
	rows := len(res.times)
	if o["percentage"] {
		for i := 0; i < rows; i++ {
			var total float64
			for d := range res.vals {
				if v := res.vals[d][i]; !math.IsNaN(v) {
					total += math.Abs(v)
				}
			}
			for d := range res.vals {
				if total > 0 && !math.IsNaN(res.vals[d][i]) {
					res.vals[d][i] = res.vals[d][i] * 100 / total
				}
			}
		}
	}
	for d := range res.vals {
		for i := range res.vals[d] {
			v := res.vals[d][i]
			if o["abs"] && !math.IsNaN(v) {
				res.vals[d][i] = math.Abs(v)
			}
			if o["null2zero"] && math.IsNaN(v) {
				res.vals[d][i] = 0
			}
		}
	}
	if o["nonzero"] {
		var ids, names []string
		var vals [][]float64
		var latest []float64
		for d := range res.vals {
			keep := false
			for _, v := range res.vals[d] {
				if !math.IsNaN(v) && v != 0 {
					keep = true
					break
				}
			}
			if keep || len(res.vals) == 1 {
				ids, names, vals, latest = append(ids, res.ids[d]), append(names, res.names[d]), append(vals, res.vals[d]), append(latest, res.latest[d])
			}
		}
		res.ids, res.names, res.vals, res.latest = ids, names, vals, latest
	}
}

// rowValue reduces a row to one number: the sum of its dimensions, or
// max - min with min2max.
func (res *ndRows) rowValue(i int, o ndOpts) float64 {
	sum, mn, mx, n := 0.0, math.Inf(1), math.Inf(-1), 0
	for d := range res.vals {
		v := res.vals[d][i]
		if math.IsNaN(v) {
			continue
		}
		sum += v
		mn, mx = math.Min(mn, v), math.Max(mx, v)
		n++
	}
	if n == 0 {
		if o["null2zero"] {
			return 0
		}
		return math.NaN()
	}
	if o["min2max"] {
		return mx - mn
	}
	return sum
}

// order returns row indexes in output order: newest first unless reversed.
func (res *ndRows) order(o ndOpts) []int {
	idx := make([]int, len(res.times))
	for i := range idx {
		if o["reversed"] {
			idx[i] = i
		} else {
			idx[i] = len(idx) - 1 - i
		}
	}
	return idx
}

func ndNum(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "null"
	}
	r := math.Round(v*1e7) / 1e7
	if math.Abs(v) > 1e12 {
		r = v
	}
	return strconv.FormatFloat(r, 'f', -1, 64)
}

func ndTimeStr(t int64, o ndOpts, human bool) string {
	switch {
	case o["ms"]:
		return strconv.FormatInt(t*1000, 10)
	case o["seconds"] || !human:
		return strconv.FormatInt(t, 10)
	}
	return time.Unix(t, 0).Format("2006-01-02 15:04:05")
}

func jsonStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// format renders res; it returns the body and its content type.
func (res *ndRows) format(f string, o ndOpts, q url.Values) (string, string) {
	var b strings.Builder
	order := res.order(o)
	switch f {
	case "csv", "tsv", "tsv-excel", "csvjsonarray":
		sep, quote := ",", ""
		if f != "csv" && f != "csvjsonarray" {
			sep = "\t"
		}
		if f == "csvjsonarray" {
			sep, quote = ",", "\""
			b.WriteString("[\n")
		}
		header := []string{"time"}
		header = append(header, res.names...)
		if f == "csvjsonarray" {
			b.WriteString("[")
			for i, h := range header {
				if i > 0 {
					b.WriteString(sep)
				}
				b.WriteString(jsonStr(h))
			}
			b.WriteString("]")
		} else {
			b.WriteString(strings.Join(header, sep))
		}
		for _, i := range order {
			if f == "csvjsonarray" {
				b.WriteString(",\n[" + quote + ndTimeStr(res.times[i], o, true) + quote)
			} else {
				b.WriteString("\r\n" + ndTimeStr(res.times[i], o, true))
			}
			for d := range res.vals {
				b.WriteString(sep + ndNum(res.vals[d][i]))
			}
			if f == "csvjsonarray" {
				b.WriteString("]")
			}
		}
		if f == "csvjsonarray" {
			b.WriteString("\n]\n")
			return b.String(), "application/json"
		}
		b.WriteString("\r\n")
		if f == "csv" {
			return b.String(), "text/csv; charset=utf-8"
		}
		return b.String(), "text/tab-separated-values; charset=utf-8"
	case "ssv", "ssvcomma":
		for k, i := range order {
			if k > 0 {
				b.WriteString(" ")
			}
			v := ndNum(res.rowValue(i, o))
			if f == "ssvcomma" {
				v = strings.Replace(v, ".", ",", 1)
			}
			b.WriteString(v)
		}
		return b.String(), "text/plain; charset=utf-8"
	case "array":
		b.WriteString("[")
		for k, i := range order {
			if k > 0 {
				b.WriteString(", ")
			}
			b.WriteString(ndNum(res.rowValue(i, o)))
		}
		b.WriteString("]")
		return b.String(), "application/json"
	case "html":
		b.WriteString("<html>\n<center>\n<table border=\"0\" cellpadding=\"5\" cellspacing=\"5\">\n<tr><td>time</td>")
		for _, nm := range res.names {
			b.WriteString("<td>" + html.EscapeString(nm) + "</td>")
		}
		b.WriteString("</tr>\n")
		for _, i := range order {
			b.WriteString("<tr><td>" + ndTimeStr(res.times[i], o, true) + "</td>")
			for d := range res.vals {
				b.WriteString("<td>" + ndNum(res.vals[d][i]) + "</td>")
			}
			b.WriteString("</tr>\n")
		}
		b.WriteString("</table>\n</center>\n</html>\n")
		return b.String(), "text/html; charset=utf-8"
	case "markdown":
		b.WriteString("time")
		for _, nm := range res.names {
			b.WriteString(" | " + nm)
		}
		b.WriteString("\n:---")
		for range res.names {
			b.WriteString(" | :---")
		}
		for _, i := range order {
			b.WriteString("\n" + ndTimeStr(res.times[i], o, true))
			for d := range res.vals {
				b.WriteString(" | " + ndNum(res.vals[d][i]))
			}
		}
		b.WriteString("\n")
		return b.String(), "text/markdown; charset=utf-8"
	case "datatable", "datasource":
		b.WriteString(`{"cols":[{"id":"","label":"time","pattern":"","type":"datetime"}`)
		for _, nm := range res.names {
			b.WriteString(`,{"id":"","label":` + jsonStr(nm) + `,"pattern":"","type":"number"}`)
		}
		b.WriteString(`],"rows":[`)
		for k, i := range order {
			if k > 0 {
				b.WriteString(",")
			}
			t := time.Unix(res.times[i], 0)
			fmt.Fprintf(&b, `{"c":[{"v":"Date(%d,%d,%d,%d,%d,%d)"}`, t.Year(), int(t.Month())-1, t.Day(), t.Hour(), t.Minute(), t.Second())
			for d := range res.vals {
				b.WriteString(`,{"v":` + ndNum(res.vals[d][i]) + `}`)
			}
			b.WriteString("]}")
		}
		b.WriteString("]}")
		if f == "datasource" {
			reqID := "0"
			for _, kv := range strings.Split(q.Get("tqx"), ";") {
				if v, ok := strings.CutPrefix(kv, "reqId:"); ok {
					reqID = v
				}
			}
			return "google.visualization.Query.setResponse({version:'0.6',reqId:'" + strings.Trim(jsonStr(reqID), `"`) +
				"',status:'ok',sig:'" + strconv.FormatInt(res.before, 10) + "',table:" + b.String() + "});", "application/javascript"
		}
		return b.String(), "application/json"
	}
	// json (and jsonp)
	b.WriteString(`{"labels":["time"`)
	for _, nm := range res.names {
		b.WriteString("," + jsonStr(nm))
	}
	b.WriteString(`],"data":[`)
	for k, i := range order {
		if k > 0 {
			b.WriteString(",")
		}
		if o["objectrows"] {
			b.WriteString(`{"time":` + ndTimeStr(res.times[i], o, false))
			for d := range res.vals {
				b.WriteString("," + jsonStr(res.names[d]) + ":" + ndNum(res.vals[d][i]))
			}
			b.WriteString("}")
			continue
		}
		b.WriteString("[" + ndTimeStr(res.times[i], o, false))
		for d := range res.vals {
			b.WriteString("," + ndNum(res.vals[d][i]))
		}
		b.WriteString("]")
	}
	b.WriteString("]}")
	return b.String(), "application/json"
}

func (n *ndReq) data() {
	c := n.chart()
	if c == nil {
		return
	}
	o := parseOpts(n.q.Get("options"))
	res := n.s.ndQuery(c, n.q, o)
	f := strings.ToLower(n.q.Get("format"))
	if f == "" {
		f = "json"
	}
	body, ct := res.format(f, o, n.q)
	if o["jsonwrap"] {
		body, ct = n.wrap(c, res, f, o, body), "application/json"
	}
	if f == "jsonp" || n.q.Get("callback") != "" && (f == "json" || o["jsonwrap"]) {
		cb := n.q.Get("callback")
		if cb == "" {
			cb = "callback"
		}
		cb = strings.Map(func(r rune) rune {
			if r == '_' || r == '.' || r == '$' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
				return r
			}
			return -1
		}, cb)
		body, ct = cb+"("+body+");", "application/javascript"
	}
	if fn := n.q.Get("filename"); fn != "" {
		n.w.Header().Set("Content-Disposition", `attachment; filename="`+strings.ReplaceAll(fn, `"`, "")+`"`)
	}
	n.w.Header().Set("Content-Type", ct)
	n.w.Header().Set("Cache-Control", "no-cache, no-store")
	n.w.Write([]byte(body))
}

// wrap builds Netdata's jsonwrap envelope around a formatted result.
func (n *ndReq) wrap(c *engine.Chart, res *ndRows, f string, o ndOpts, body string) string {
	def := c.Def()
	first, last := n.s.chartBounds(c)
	result := body
	if !strings.HasPrefix(strings.TrimSpace(body), "{") && !strings.HasPrefix(strings.TrimSpace(body), "[") {
		result = jsonStr(body)
	}
	var opts []string
	for k := range o {
		opts = append(opts, k)
	}
	sort.Strings(opts)
	mn, mx := math.Inf(1), math.Inf(-1)
	view := make([]string, len(res.vals))
	for d := range res.vals {
		view[d] = "null"
		for i := len(res.vals[d]) - 1; i >= 0; i-- {
			if v := res.vals[d][i]; !math.IsNaN(v) {
				view[d] = ndNum(v)
				break
			}
		}
		for _, v := range res.vals[d] {
			if !math.IsNaN(v) {
				mn, mx = math.Min(mn, v), math.Max(mx, v)
			}
		}
	}
	if math.IsInf(mn, 0) {
		mn, mx = 0, 0
	}
	latest := make([]string, len(res.latest))
	for i, v := range res.latest {
		latest[i] = ndNum(v)
	}
	strs := func(xs []string) string {
		b, _ := json.Marshal(xs)
		if xs == nil {
			return "[]"
		}
		return string(b)
	}
	format := f
	if format == "jsonp" {
		format = "json"
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, `{"api":1,"id":%s,"name":%s,"view_update_every":%d,"update_every":%d,"first_entry":%d,"last_entry":%d,"before":%d,"after":%d,`,
		jsonStr(def.ID), jsonStr(def.ID), res.step, res.every, first, last, res.before, res.after)
	fmt.Fprintf(&b, `"group":%s,"options":%s,"dimension_names":%s,"dimension_ids":%s,"latest_values":[%s],"view_latest_values":[%s],`,
		jsonStr(res.group), jsonStr(strings.Join(opts, " ")), strs(res.names), strs(res.ids), strings.Join(latest, ","), strings.Join(view, ","))
	fmt.Fprintf(&b, `"dimensions":%d,"points":%d,"format":%s,"db_points_per_tier":[%d],"tier":%d,"result":%s,"min":%s,"max":%s}`,
		len(res.ids), len(res.times), jsonStr(format), len(res.times), res.tier, result, ndNum(mn), ndNum(mx))
	return b.String()
}

// ---- allmetrics ----

func shellName(s string) string {
	return strings.ToUpper(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, s))
}

func (n *ndReq) allmetrics() {
	f := n.q.Get("format")
	switch f {
	case "json":
		out := map[string]any{}
		for _, c := range n.h.Charts() {
			def := c.Def()
			vals := c.LastValues()
			dims := map[string]any{}
			for _, d := range def.Dims {
				var v any
				if x, ok := vals[d.ID]; ok && !math.IsNaN(x) {
					v = x
				}
				dims[d.ID] = map[string]any{"name": d.Name, "value": v}
			}
			out[def.ID] = map[string]any{"name": def.ID, "family": def.Family, "context": def.Context, "units": def.Units,
				"last_updated": c.LastT(), "dimensions": dims}
		}
		n.json(out)
	case "shell":
		n.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		var b strings.Builder
		for _, c := range n.h.Charts() {
			def := c.Def()
			vals := c.LastValues()
			fmt.Fprintf(&b, "\n# chart: %s (name: %s)\n", def.ID, def.ID)
			total := 0.0
			for _, d := range def.Dims {
				v := vals[d.ID]
				if math.IsNaN(v) {
					continue
				}
				if !d.Hidden {
					total += v
				}
				fmt.Fprintf(&b, "NETDATA_%s_%s=\"%d\"      # %s\n", shellName(def.ID), shellName(d.Name), int64(math.Round(v)), def.Units)
			}
			fmt.Fprintf(&b, "NETDATA_%s_VISIBLETOTAL=\"%d\"      # %s\n", shellName(def.ID), int64(math.Round(total)), def.Units)
		}
		b.WriteString("\n# NETDATA ALARMS RUNNING\n")
		for _, a := range n.s.Health.Instances(n.h.GUID(), false) {
			fmt.Fprintf(&b, "NETDATA_ALARM_%s_%s_STATUS=\"%s\"\n", shellName(a.Chart), shellName(a.Name), a.Status)
			if a.Value != nil {
				fmt.Fprintf(&b, "NETDATA_ALARM_%s_%s_VALUE=\"%d\"\n", shellName(a.Chart), shellName(a.Name), int64(math.Round(*a.Value)))
			}
		}
		n.w.Write([]byte(b.String()))
	default:
		prefix := n.q.Get("prefix")
		if prefix == "" {
			prefix = "netdata"
		}
		hosts := n.h.GUID()
		if f == "prometheus_all_hosts" {
			hosts = "*"
		}
		n.w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		export.WritePrometheus(n.w, n.s.E, prefix, hosts, n.q.Get("timestamps") != "no")
	}
}

// ---- alerts ----

// ndID turns a Vitals id into a stable number, as Netdata's ids are.
func ndID(s string) uint32 { return crc32.ChecksumIEEE([]byte(s)) }

func ndStatusCode(st string) int {
	switch st {
	case "REMOVED":
		return -2
	case "UNDEFINED":
		return -1
	case "UNINITIALIZED":
		return 0
	case "CLEAR":
		return 1
	case "WARNING":
		return 3
	case "CRITICAL":
		return 4
	}
	return -1
}

func (s *Server) ndAlarm(a health.View) map[string]any {
	var val any
	vs := "-"
	if a.Value != nil {
		val = *a.Value
		vs = fmtNum(*a.Value, 2) + unitSuffix(a.Units)
	}
	family := ""
	if h := s.E.Host(a.Host); h != nil {
		if c := h.Chart(a.Chart); c != nil {
			family = c.Def().Family
		}
	}
	return map[string]any{
		"id": ndID(a.ID), "config_hash_id": "", "name": a.Name, "chart": a.Chart, "context": a.Context, "family": family,
		"class": a.Class, "component": a.Component, "type": a.Type, "processed": true, "enabled": true, "status": a.Status,
		"silenced": a.Silenced, "disabled": false, "exec": "", "recipient": "", "source": a.Source, "units": a.Units,
		"summary": a.Summary, "info": a.Info, "value_string": vs, "last_status_change": a.LastStatusChange,
		"last_updated": a.LastUpdated, "next_update": a.LastUpdated + a.Every, "update_every": a.Every,
		"delay_up_duration": 0, "delay_down_duration": 0, "delay_max_duration": 0, "delay_multiplier": 1, "delay": 0,
		"delay_up_to_timestamp": 0, "warn_repeat_every": "0", "crit_repeat_every": "0", "value": val, "last_repeat": "0",
		"times_repeat": 0, "lookup": a.Lookup, "calc": a.Calc, "warn": a.Warn, "crit": a.Crit,
	}
}

func (n *ndReq) alarms() {
	_, all := n.q["all"]
	out := map[string]any{}
	for _, a := range n.s.Health.Instances(n.h.GUID(), !all) {
		out[a.Chart+"."+a.Name] = n.s.ndAlarm(a)
	}
	var latest int64
	if l := n.s.Health.Log(0, 1, n.h.GUID()); len(l) > 0 {
		latest = l[len(l)-1].ID
	}
	n.json(map[string]any{"hostname": n.h.Info().Hostname, "latest_alarm_log_unique_id": latest, "status": true,
		"now": time.Now().Unix(), "alarms": out})
}

func (n *ndReq) alarmsValues() {
	_, all := n.q["all"]
	out := map[string]any{}
	for _, a := range n.s.Health.Instances(n.h.GUID(), !all) {
		var v any
		if a.Value != nil {
			v = *a.Value
		}
		out[a.Chart+"."+a.Name] = map[string]any{"id": ndID(a.ID), "value": v, "last_updated": a.LastUpdated, "status": a.Status}
	}
	n.json(map[string]any{"hostname": n.h.Info().Hostname, "alarms": out})
}

func (n *ndReq) alarmLog() {
	evs := n.s.Health.Log(vint(n.q, "after", 0), 1000, n.h.GUID())
	out := make([]map[string]any, 0, len(evs))
	for i := len(evs) - 1; i >= 0; i-- { // newest first, as Netdata
		ev := evs[i]
		var val, old any
		if !math.IsNaN(ev.Value) {
			val = ev.Value
		}
		if !math.IsNaN(ev.OldValue) {
			old = ev.OldValue
		}
		ncd := ev.Duration
		if ev.OldStatus == "CLEAR" {
			ncd = 0
		}
		out = append(out, map[string]any{
			"hostname": ev.Hostname, "utc_offset": 0, "timezone": "UTC", "unique_id": ev.ID, "alarm_id": ndID(ev.Instance),
			"alarm_event_id": ev.ID, "config_hash_id": "", "transition_id": strconv.FormatInt(ev.ID, 10), "name": ev.Alert,
			"chart": ev.Chart, "context": ev.Context, "family": "", "class": ev.Class, "component": ev.Component, "type": ev.Type,
			"processed": true, "updated": false, "exec_run": ev.When, "exec_failed": false, "exec": "", "recipient": ev.To,
			"exec_code": 0, "source": "", "command": "", "units": ev.Units, "when": ev.When, "duration": ev.Duration,
			"non_clear_duration": ncd, "status": ev.Status, "old_status": ev.OldStatus, "delay": 0,
			"delay_up_to_timestamp": ev.DelayUntil, "updated_by_id": 0, "updates_id": 0, "value_string": ev.ValueStr,
			"old_value_string": "", "last_repeat": "0", "silenced": strconv.FormatBool(ev.Silenced), "summary": ev.Summary,
			"info": ev.Info, "no_clear_notification": false, "value": val, "old_value": old,
		})
	}
	n.json(out)
}

func (n *ndReq) alarmCount() {
	want := strings.ToUpper(n.q.Get("status"))
	if want == "" {
		want = "RAISED"
	}
	ctxs := strings.Join(ndList(n.q["context"], n.q["contexts"]), " ")
	count := 0
	for _, a := range n.s.Health.Instances(n.h.GUID(), false) {
		if ctxs != "" && !pattern.Match(ctxs, a.Context) {
			continue
		}
		switch want {
		case "RAISED":
			if a.Status == "WARNING" || a.Status == "CRITICAL" {
				count++
			}
		default:
			if a.Status == want {
				count++
			}
		}
	}
	n.json([]int{count})
}

func (n *ndReq) alarmVariables() {
	c := n.chart()
	if c == nil {
		return
	}
	def := c.Def()
	vals := c.LastValues()
	stored, collected := map[string]any{}, map[string]any{}
	for _, d := range def.Dims {
		if v, ok := vals[d.ID]; ok && !math.IsNaN(v) {
			stored[d.Name] = v
			collected[d.ID] = v
		}
	}
	alerts := map[string]any{}
	for _, a := range n.s.Health.Instances(n.h.GUID(), false) {
		if a.Chart == def.ID && a.Value != nil {
			alerts[a.Name] = *a.Value
		}
	}
	n.json(map[string]any{"chart": def.ID, "chart_name": def.ID, "chart_context": def.Context, "family": def.Family,
		"host": n.h.Info().Hostname,
		"current_alert_values": map[string]any{"this": nil, "after": nil, "before": nil, "now": time.Now().Unix(), "status": nil,
			"REMOVED": -2, "UNDEFINED": -1, "UNINITIALIZED": 0, "CLEAR": 1, "WARNING": 3, "CRITICAL": 4},
		"dimensions_last_stored_values": stored, "dimensions_last_collected_values": collected,
		"dimensions_last_collected_time": map[string]any{},
		"chart_variables":                map[string]any{"update_every": every(def), "last_collected_t": c.LastT()},
		"family_variables":               map[string]any{}, "host_variables": map[string]any{}, "alerts": alerts})
}

// manageHealth implements Netdata's health management API with silences:
// SILENCE and DISABLE both mute notifications (alerts keep being evaluated).
func (n *ndReq) manageHealth() {
	cmd := strings.ToUpper(strings.TrimSpace(n.q.Get("cmd")))
	const prefix = "netdata-api: "
	mine := func() []health.Silence {
		var out []health.Silence
		for _, x := range n.s.State.Silences() {
			if strings.HasPrefix(x.Name, prefix) {
				out = append(out, x)
			}
		}
		return out
	}
	text := func(s string) {
		n.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(n.w, s)
	}
	put := func(x health.Silence) bool {
		x.Enabled = true
		x.CreatedBy = n.id.User
		out, err := n.s.State.PutSilence(x)
		if err != nil {
			ndError(n.w, http.StatusInternalServerError, err.Error())
			return false
		}
		b, _ := json.Marshal(out)
		n.s.audit(n.r, n.id, "silence.save", out.Name, string(b))
		return true
	}
	sel := func(k string) string {
		return strings.Join(ndList(n.q[k]), " ")
	}
	switch cmd {
	case "RESET":
		for _, x := range mine() {
			n.s.State.DeleteSilence(x.ID)
		}
		n.s.audit(n.r, n.id, "silence.reset", "netdata-api", "")
		text("All health checks and notifications are enabled")
	case "SILENCE ALL", "DISABLE ALL":
		if put(health.Silence{Name: prefix + strings.ToLower(cmd), Alerts: "*", Comment: "set through Netdata's /api/v1/manage/health"}) {
			if cmd == "DISABLE ALL" {
				text("All health checks are disabled")
			} else {
				text("All alarm notifications are silenced")
			}
		}
	case "SILENCE", "DISABLE":
		alerts, ctxs, hosts := sel("alarm")+" "+sel("template"), sel("context"), sel("host")
		alerts = strings.TrimSpace(alerts)
		if sel("chart") != "" || sel("family") != "" {
			ndError(n.w, http.StatusBadRequest, "chart and family selectors are not supported; use alarm, template, context or host")
			return
		}
		if alerts == "" && ctxs == "" && hosts == "" {
			ndError(n.w, http.StatusBadRequest, "give at least one selector: alarm, template, context or host")
			return
		}
		if alerts == "" {
			alerts = "*"
		}
		name := prefix + strings.ToLower(cmd) + " " + strings.TrimSpace(alerts+" "+ctxs+" "+hosts)
		if put(health.Silence{Name: name, Alerts: alerts, Contexts: ctxs, Hosts: hosts, Comment: "set through Netdata's /api/v1/manage/health"}) {
			text("Alarm notifications for the selected alerts are silenced")
		}
	case "LIST":
		var list []map[string]string
		all, typ := false, "None"
		for _, x := range mine() {
			typ = "SILENCE"
			if x.Alerts == "*" && x.Contexts == "" && x.Hosts == "" {
				all = true
			}
			list = append(list, map[string]string{"alarm": x.Alerts, "context": x.Contexts, "host": x.Hosts})
		}
		if list == nil {
			list = []map[string]string{}
		}
		n.json(map[string]any{"all": all, "type": typ, "silencers": list})
	default:
		ndError(n.w, http.StatusBadRequest, "unknown command; use RESET, SILENCE ALL, DISABLE ALL, SILENCE, DISABLE or LIST")
	}
}

// ---- functions ----

func (n *ndReq) catalog() ([]functions.Info, error) {
	raw, err := n.s.Router.Call(n.h.GUID(), "__list", nil, 15*time.Second)
	if err != nil {
		return nil, err
	}
	var list []functions.Info
	err = json.Unmarshal(raw, &list)
	return list, err
}

func (n *ndReq) functions() {
	list, err := n.catalog()
	if err != nil {
		ndError(n.w, http.StatusBadGateway, err.Error())
		return
	}
	out := map[string]any{}
	for i, f := range list {
		out[f.Name] = map[string]any{"help": f.Description, "timeout": 60, "options": []string{}, "priority": 100 + i,
			"tags": f.Tags, "access": []string{}, "source": f.Source}
	}
	n.json(map[string]any{"functions": out})
}

// function runs a function given Netdata's way: "name key:value ...".
func (n *ndReq) function() {
	spec := strings.Fields(n.q.Get("function"))
	if len(spec) == 0 {
		ndError(n.w, http.StatusBadRequest, "function is required")
		return
	}
	args := map[string]string{}
	for _, a := range spec[1:] {
		k, v, _ := strings.Cut(a, ":")
		args[k] = v
	}
	args["__level"] = strconv.Itoa(n.id.Level)
	args["__user"] = n.id.User
	timeout := time.Duration(vint(n.q, "timeout", 120)) * time.Second
	if timeout <= 0 || timeout > 10*time.Minute {
		timeout = 2 * time.Minute
	}
	raw, err := n.s.Router.Call(n.h.GUID(), spec[0], args, timeout)
	if err != nil {
		ndError(n.w, http.StatusBadGateway, err.Error())
		return
	}
	var t functions.Table
	if json.Unmarshal(raw, &t) != nil || len(t.Columns) == 0 {
		n.w.Header().Set("Content-Type", "application/json")
		n.w.Write(raw)
		return
	}
	// a table in Netdata's function format
	cols := map[string]any{}
	for i, c := range t.Columns {
		typ := "string"
		switch c.Type {
		case "number", "percent", "duration":
			typ = "number"
		case "time":
			typ = "timestamp"
		}
		cols[c.Key] = map[string]any{"index": i, "unique_key": i == 0, "name": c.Label, "type": typ, "visible": true,
			"units": c.Unit, "sortable": true, "sticky": i == 0, "filter": "multiselect"}
	}
	rows := t.Rows
	if rows == nil {
		rows = [][]any{}
	}
	n.json(map[string]any{"status": 200, "type": "table", "has_history": t.Logs != nil, "help": t.Info, "update_every": 1,
		"columns": cols, "data": rows, "default_sort_column": t.Sort, "expires": time.Now().Unix() + 1})
}

// ---- weights ----

func (n *ndReq) weights(ep string) {
	method := strings.ToLower(n.q.Get("method"))
	if method == "" {
		method = "anomaly-rate"
		if ep == "metric_correlations" {
			method = "ks2"
		}
	}
	after, before := engine.ResolveTimes(ndTime(n.q.Get("after"), -300), ndTime(n.q.Get("before"), 0), 0)
	start := time.Now()
	hosts := []string{n.h.GUID()}
	var res []engine.Scored
	switch method {
	case "ks2", "volume":
		ba, bb := ndTime(n.q.Get("baseline_after"), 0), ndTime(n.q.Get("baseline_before"), 0)
		if ba < 0 {
			ba = before + ba
		}
		if bb < 0 {
			bb = before + bb
		}
		res = n.s.E.Correlate(engine.CorrelateRequest{Hosts: hosts, After: after, Before: before, BaseAfter: ba, BaseBefore: bb, Method: method, Source: "values"})
	case "anomaly-rate":
		res = n.s.E.AnomalyAdvisor(hosts, after, before)
	case "value":
		for _, c := range n.h.Charts() {
			def := c.Def()
			d := c.Data(engine.DataRequest{After: after, Before: before, Points: 1, Tier: -1})
			for _, se := range d.Series {
				if len(se.Values) > 0 && !math.IsNaN(se.Values[0]) {
					res = append(res, engine.Scored{Host: n.h.GUID(), Chart: def.ID, Context: def.Context, Dim: se.Name, Score: se.Values[0]})
				}
			}
		}
	default:
		ndError(n.w, http.StatusBadRequest, "unknown method; use ks2, volume, anomaly-rate or value")
		return
	}
	ctxs := strings.Join(ndList(n.q["context"], n.q["contexts"]), " ")
	charts := map[string]map[string]any{}
	count := 0
	for _, r := range res {
		if ctxs != "" && !pattern.Match(ctxs, r.Context) {
			continue
		}
		ch := charts[r.Chart]
		if ch == nil {
			ch = map[string]any{"context": r.Context, "dimensions": map[string]float64{}}
			charts[r.Chart] = ch
		}
		ch["dimensions"].(map[string]float64)[r.Dim] = r.Score
		count++
	}
	total := 0
	for _, c := range n.h.Charts() {
		total += len(c.Dims())
	}
	n.json(map[string]any{"after": after, "before": before, "duration": before - after, "points": vint(n.q, "points", 500),
		"baseline_after": n.q.Get("baseline_after"), "baseline_before": n.q.Get("baseline_before"), "group": "average",
		"method": method, "options": []string{}, "statistics": map[string]any{"query_time_ms": float64(time.Since(start).Microseconds()) / 1000},
		"correlated_charts": charts, "correlated_dimensions": count, "total_dimensions_count": total})
}

// ---- v2 ----

func (n *ndReq) agents() []map[string]any {
	loc := n.s.E.Local().Info()
	return []map[string]any{{"mg": loc.GUID, "nd": loc.GUID, "nm": loc.Hostname, "now": time.Now().Unix(), "ai": 0,
		"application": map[string]any{"package": map[string]any{"version": ndVersion()}}}}
}

func (n *ndReq) versions() map[string]any {
	var charts, alerts uint64
	for _, h := range n.s.E.Hosts() {
		charts += uint64(len(h.Charts()))
	}
	for _, a := range n.s.Health.Instances("", false) {
		alerts += uint64(ndID(a.ID + a.Status))
	}
	return map[string]any{"routing_hard_hash": 1, "nodes_hard_hash": len(n.s.E.Hosts()), "contexts_hard_hash": charts,
		"contexts_soft_hash": charts, "alerts_hard_hash": alerts, "alerts_soft_hash": alerts}
}

// nodes returns the nodes a v2 request covers (scope_nodes / nodes).
func (n *ndReq) nodes() []*engine.Host {
	if n.scoped {
		return []*engine.Host{n.h}
	}
	pat := strings.TrimSpace(strings.ReplaceAll(n.q.Get("scope_nodes")+" "+n.q.Get("nodes"), "|", " "))
	var out []*engine.Host
	for _, h := range n.s.E.Hosts() {
		i := h.Info()
		if pat == "" || pat == "*" || pattern.Match(pat, i.Hostname) || pattern.Match(pat, i.GUID) {
			out = append(out, h)
		}
	}
	return out
}

func (n *ndReq) v2Node(i int, h *engine.Host) map[string]any {
	info := h.Info()
	state := "reachable"
	if !h.Local && !h.Online() {
		state = "stale"
	}
	return map[string]any{"mg": info.GUID, "nd": info.GUID, "nm": info.Hostname, "ni": i, "v": ndVersion(), "state": state,
		"labels": info.Labels, "hw": map[string]any{"architecture": info.Arch, "cpus": info.Cores, "memory": info.RAMBytes,
			"virtualization": info.Virtualization, "container": info.Container},
		"os": map[string]any{"id": info.OS, "nm": info.OS, "v": info.OSVersion, "kernel": map[string]any{"nm": "Linux", "v": info.Kernel}}}
}

func (n *ndReq) v2(ep string) {
	switch ep {
	case "info":
		n.json(map[string]any{"api": 2, "agents": n.agents()})
	case "versions":
		n.json(n.versions())
	case "nodes", "node_instances":
		var out []map[string]any
		for i, h := range n.nodes() {
			out = append(out, n.v2Node(i, h))
		}
		n.json(map[string]any{"api": 2, "agents": n.agents(), "versions": n.versions(), "nodes": out})
	case "contexts", "q":
		pat := strings.ReplaceAll(n.q.Get("scope_contexts")+" "+n.q.Get("contexts"), "|", " ")
		out := map[string]map[string]any{}
		for _, h := range n.nodes() {
			for _, c := range h.Charts() {
				def := c.Def()
				if strings.TrimSpace(pat) != "" && !pattern.Match(pat, def.Context) {
					continue
				}
				first, last := n.s.chartBounds(c)
				o := out[def.Context]
				if o == nil {
					o = map[string]any{"family": def.Family, "priority": def.Priority, "first_entry": first, "last_entry": last, "live": true}
					out[def.Context] = o
				}
				if first > 0 && first < o["first_entry"].(int64) {
					o["first_entry"] = first
				}
				if last > o["last_entry"].(int64) {
					o["last_entry"] = last
				}
			}
		}
		n.json(map[string]any{"api": 2, "agents": n.agents(), "versions": n.versions(), "contexts": out})
	case "alerts", "alert_transitions":
		n.v2Alerts(ep)
	case "functions":
		list, err := n.catalog()
		if err != nil {
			ndError(n.w, http.StatusBadGateway, err.Error())
			return
		}
		var out []map[string]any
		for i, f := range list {
			out = append(out, map[string]any{"name": f.Name, "help": f.Description, "ni": []int{0}, "priority": 100 + i, "tags": f.Tags})
		}
		n.json(map[string]any{"api": 2, "agents": n.agents(), "versions": n.versions(), "functions": out})
	case "function":
		n.function()
	case "data":
		n.v2Data()
	case "weights":
		n.weights("weights")
	case "badge.svg":
		n.v1("badge.svg")
	default:
		ndError(n.w, http.StatusNotFound, "unknown endpoint /api/v2/"+ep)
	}
}

func (n *ndReq) v2Alerts(ep string) {
	nodes := n.nodes()
	idx := map[string]int{}
	for i, h := range nodes {
		idx[h.GUID()] = i
	}
	if ep == "alert_transitions" {
		var out []map[string]any
		for _, h := range nodes {
			for _, ev := range n.s.Health.Log(vint(n.q, "after", 0), int(vint(n.q, "last", 100)), h.GUID()) {
				out = append(out, map[string]any{"gi": strconv.FormatInt(ev.ID, 10), "transition_id": strconv.FormatInt(ev.ID, 10),
					"ni": idx[h.GUID()], "alert": ev.Alert, "instance": ev.Chart, "context": ev.Context, "component": ev.Component,
					"classification": ev.Class, "type": ev.Type, "when": ev.When, "info": ev.Info, "summary": ev.Summary, "units": ev.Units,
					"new": map[string]any{"status": ev.Status, "value": ev.ValueStr}, "old": map[string]any{"status": ev.OldStatus, "duration": ev.Duration}})
			}
		}
		n.json(map[string]any{"api": 2, "agents": n.agents(), "versions": n.versions(), "transitions": out})
		return
	}
	_, all := n.q["all"]
	statuses := strings.ToUpper(n.q.Get("status"))
	var inst []map[string]any
	type sum struct{ cr, wr, cl, other int }
	byName := map[string]*sum{}
	var names []string
	for _, h := range nodes {
		for _, a := range n.s.Health.Instances(h.GUID(), !all && statuses == "") {
			if statuses != "" && !strings.Contains(statuses, a.Status) {
				continue
			}
			var v any
			if a.Value != nil {
				v = *a.Value
			}
			inst = append(inst, map[string]any{"ni": idx[h.GUID()], "nm": a.Name, "ch": a.Chart, "ctx": a.Context, "cl": a.Class,
				"cp": a.Component, "tp": a.Type, "sum": a.Summary, "info": a.Info, "units": a.Units, "st": a.Status, "v": v,
				"t": a.LastUpdated, "sc": a.LastStatusChange, "silenced": a.Silenced, "src": a.Source})
			sm := byName[a.Name]
			if sm == nil {
				sm = &sum{}
				byName[a.Name] = sm
				names = append(names, a.Name)
			}
			switch a.Status {
			case "CRITICAL":
				sm.cr++
			case "WARNING":
				sm.wr++
			case "CLEAR":
				sm.cl++
			default:
				sm.other++
			}
		}
	}
	sort.Strings(names)
	var alerts []map[string]any
	for _, nm := range names {
		sm := byName[nm]
		alerts = append(alerts, map[string]any{"nm": nm, "cr": sm.cr, "wr": sm.wr, "cl": sm.cl, "er": 0, "in": sm.cr + sm.wr + sm.cl + sm.other})
	}
	n.json(map[string]any{"api": 2, "agents": n.agents(), "versions": n.versions(), "alerts": alerts, "alert_instances": inst})
}

// v2Data answers /api/v2/data with Netdata's json2 format (or the v1
// formats) from a multi-node query.
func (n *ndReq) v2Data() {
	q := n.q
	o := parseOpts(q.Get("options"))
	ctxPat := strings.TrimSpace(strings.ReplaceAll(q.Get("scope_contexts")+" "+q.Get("contexts"), "|", " "))
	nodes := n.nodes()
	var guids []string
	for _, h := range nodes {
		guids = append(guids, h.GUID())
	}
	var ctxs []string
	seen := map[string]bool{}
	for _, h := range nodes {
		for _, c := range h.Charts() {
			cx := c.Def().Context
			if !seen[cx] && (ctxPat == "" || pattern.Match(ctxPat, cx)) {
				seen[cx] = true
				ctxs = append(ctxs, cx)
			}
		}
	}
	if len(ctxs) == 0 {
		ndError(n.w, http.StatusNotFound, "no metrics match the query")
		return
	}
	if ctxPat == "" && len(ctxs) > 1 {
		ndError(n.w, http.StatusBadRequest, "give contexts (or scope_contexts)")
		return
	}
	sort.Strings(ctxs)
	groupBy := strings.ToLower(strings.Split(q.Get("group_by"), ",")[0])
	switch groupBy {
	case "", "dimension":
		groupBy = "dimension"
	case "node", "instance":
	default:
		groupBy = "dimension"
	}
	agg := strings.ToLower(q.Get("aggregation"))
	if agg == "avg" || agg == "mean" {
		agg = "average"
	}
	tg, _ := ndGroup(q.Get("time_group"))
	if tg != "average" && tg != "min" && tg != "max" && tg != "sum" {
		tg = "average"
	}
	points := int(vint(q, "points", 0))
	after, before := ndTime(q.Get("after"), -600), ndTime(q.Get("before"), 0)
	var insts []string
	for _, p := range strings.FieldsFunc(q.Get("scope_instances")+"|"+q.Get("instances"), func(r rune) bool { return r == '|' || r == ',' || r == ' ' }) {
		if i := strings.LastIndex(p, "@"); i > 0 {
			p = p[:i] // instance@node
		}
		insts = append(insts, p)
	}
	var dimsF []string
	for _, p := range strings.FieldsFunc(q.Get("dimensions"), func(r rune) bool { return r == '|' || r == ',' }) {
		dimsF = append(dimsF, strings.TrimSpace(p))
	}
	var resp *engine.DataResponse
	var units, title, ctype string
	for _, cx := range ctxs {
		r := n.s.E.Composite(engine.CompositeRequest{Context: cx, Hosts: guids, Instances: insts, Dims: dimsF, After: after, Before: before,
			Points: points, Group: tg, Agg: agg, GroupBy: groupBy, Tier: int(vint(q, "tier", -1))})
		if resp == nil {
			resp = r
			units, title, ctype = r.Units, r.Title, r.ChartType
			continue
		}
		if len(r.Times) == len(resp.Times) {
			resp.Series = append(resp.Series, r.Series...)
		}
	}
	rows := &ndRows{times: resp.Times, step: resp.Step, every: resp.Step, after: resp.After, before: resp.Before, tier: resp.Tier, group: tg}
	var arps [][]float64
	for _, se := range resp.Series {
		id := se.ID
		if id == "" {
			id = se.Name
		}
		rows.ids = append(rows.ids, id)
		rows.names = append(rows.names, se.Name)
		rows.vals = append(rows.vals, append([]float64(nil), se.Values...))
		rows.latest = append(rows.latest, math.NaN())
		arps = append(arps, se.Anomaly)
	}
	n.s.ndTransform(rows, o)
	f := strings.ToLower(q.Get("format"))
	if f != "" && f != "json2" {
		body, ct := rows.format(f, o, q)
		n.w.Header().Set("Content-Type", ct)
		n.w.Write([]byte(body))
		return
	}
	// json2: rows of [time, [value, anomaly rate, annotations], ...]
	if !o["seconds"] {
		o["ms"] = true
	}
	var b bytes.Buffer
	b.WriteString(`{"labels":["time"`)
	for _, id := range rows.ids {
		b.WriteString("," + jsonStr(id))
	}
	b.WriteString(`],"point":{"value":0,"arp":1,"pa":2},"data":[`)
	order := rows.order(ndOpts{"reversed": !o["newest"]}) // json2 is oldest first
	mn, mx := math.Inf(1), math.Inf(-1)
	for k, i := range order {
		if k > 0 {
			b.WriteString(",")
		}
		b.WriteString("[" + ndTimeStr(rows.times[i], o, false))
		for d := range rows.vals {
			v := rows.vals[d][i]
			arp := 0.0
			if d < len(arps) && i < len(arps[d]) && !math.IsNaN(arps[d][i]) {
				arp = arps[d][i]
			}
			if !math.IsNaN(v) {
				mn, mx = math.Min(mn, v), math.Max(mx, v)
			}
			b.WriteString(",[" + ndNum(v) + "," + ndNum(arp) + ",0]")
		}
		b.WriteString("]")
	}
	b.WriteString("]}")
	if math.IsInf(mn, 0) {
		mn, mx = 0, 0
	}
	var nodesOut []map[string]any
	for i, h := range nodes {
		nodesOut = append(nodesOut, map[string]any{"mg": h.GUID(), "nd": h.GUID(), "nm": h.Info().Hostname, "ni": i,
			"st": map[string]any{"ai": 0, "code": 200, "msg": ""}})
	}
	units2 := make([]string, len(rows.ids))
	prio := make([]int, len(rows.ids))
	for i := range units2 {
		units2[i], prio[i] = units, i
	}
	view := map[string]any{"title": title, "update_every": rows.step, "after": rows.after, "before": rows.before, "units": units,
		"chart_type": ctype, "min": mn, "max": mx,
		"dimensions": map[string]any{"grouped_by": []string{groupBy}, "ids": rows.ids, "names": rows.names, "units": units2, "priorities": prio}}
	envelope := map[string]any{"api": 2, "agents": n.agents(), "versions": n.versions(),
		"summary": map[string]any{"nodes": nodesOut, "contexts": ctxs},
		"totals":  map[string]any{"nodes": map[string]int{"sl": len(nodes), "qr": len(nodes)}, "contexts": map[string]int{"sl": len(ctxs), "qr": len(ctxs)}},
		"db":      map[string]any{"tiers": n.s.E.Store.Tiers(), "update_every": rows.step, "units": units, "first_entry": rows.after, "last_entry": rows.before},
		"view":    view, "result": json.RawMessage(b.Bytes()),
		"timings": map[string]any{}}
	n.json(envelope)
}
