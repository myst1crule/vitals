package web

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"vitals/internal/auth"
	"vitals/internal/config"
	"vitals/internal/engine"
	"vitals/internal/functions"
	"vitals/internal/health"
	"vitals/internal/model"
	"vitals/internal/state"
	"vitals/internal/storage"
	"vitals/internal/stream"
)

// ndServer builds a server with a local node (web1) holding system.cpu,
// a streamed node (db1) holding disk.io, and one alert that is raised.
func ndServer(t *testing.T, authOn bool) (*Server, int64) {
	t.Helper()
	dir := t.TempDir()
	st, err := storage.Open(dir+"/db", []storage.TierConfig{{PagePoints: 64, MaxBytes: 1 << 26}, {Every: 60, PagePoints: 16, MaxBytes: 1 << 26}})
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(st, nil, dir+"/meta")
	host := e.SetLocal(model.HostInfo{GUID: "g1", Hostname: "web1", OS: "Debian GNU/Linux", Cores: 4, RAMBytes: 8 << 30})
	cpu := host.DefineChart(&model.ChartDef{ID: "system.cpu", Context: "system.cpu", Family: "cpu", Title: "Total CPU utilization",
		Units: "percentage", Type: "stacked", UpdateEvery: 1, Plugin: "proc", Module: "stat",
		Dims: []model.DimDef{{ID: "user", Name: "user", Algorithm: model.AlgAbsolute, Multiplier: 1, Divisor: 1},
			{ID: "system", Name: "system", Algorithm: model.AlgAbsolute, Multiplier: 1, Divisor: 1}}})
	remote := e.GetOrCreateHost(model.HostInfo{GUID: "g2", Hostname: "db1", OS: "Ubuntu"})
	io := remote.DefineChart(&model.ChartDef{ID: "disk.io", Context: "disk.io", Units: "KiB/s", Type: "area", UpdateEvery: 1,
		Dims: []model.DimDef{{ID: "reads", Name: "reads", Algorithm: model.AlgAbsolute, Multiplier: 1, Divisor: 1}}})
	now := time.Now().Unix()
	for i := int64(120); i >= 0; i-- {
		cpu.Collect(now-i, map[string]float64{"user": 20 + float64(i%7), "system": 5})
		io.Collect(now-i, map[string]float64{"reads": 100})
	}
	ss, err := state.Open(dir + "/state")
	if err != nil {
		t.Fatal(err)
	}
	h := health.New(e, dir+"/health", nil, ss.Silences)
	h.SetDefs([]*health.Def{{Name: "cpu_busy", On: "system.cpu", Calc: "$user", Units: "%", Every: "1s", Warn: "$this > 10", Summary: "CPU is busy"}})
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go h.Run(stop)
	run := func(name string, args map[string]string) (any, error) {
		switch name {
		case "__list":
			return []functions.Info{{Name: "processes", Description: "Running processes", Tags: "top", Source: "built-in"}}, nil
		case "processes":
			return functions.Table{Name: "processes", Info: "args " + args["sort"], Sort: "cpu",
				Columns: []functions.Column{{Key: "pid", Label: "PID", Type: "number"}, {Key: "cmd", Label: "Command", Type: "string"}},
				Rows:    [][]any{{1, "init"}, {42, "vitals"}}}, nil
		}
		return nil, errors.New("unknown function")
	}
	s := &Server{E: e, Health: h, State: ss, Auth: auth.New(ss, authOn, true), Router: stream.NewRouter(func() string { return "g1" }, run),
		Cfg: &config.Config{}, Started: time.Now()}
	// wait for the alert to be evaluated
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if in := h.Instances("g1", true); len(in) > 0 {
			return s, now
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the alert was not raised")
	return nil, 0
}

type ndClient struct {
	t *testing.T
	h http.Handler
}

func (c ndClient) get(path string, hdr ...string) (int, string, http.Header) {
	c.t.Helper()
	r := httptest.NewRequest("GET", path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	b, _ := io.ReadAll(w.Result().Body)
	return w.Code, string(b), w.Result().Header
}

func (c ndClient) json(path string, v any) {
	c.t.Helper()
	code, body, _ := c.get(path)
	if code != 200 {
		c.t.Fatalf("%s: %d %s", path, code, body)
	}
	if err := json.Unmarshal([]byte(body), v); err != nil {
		c.t.Fatalf("%s: %v\n%s", path, err, body)
	}
}

func TestNetdataV1(t *testing.T) {
	s, now := ndServer(t, false)
	c := ndClient{t, s.NetdataAPI("/netdata")}

	var info map[string]any
	c.json("/netdata/api/v1/info", &info)
	if !strings.HasSuffix(info["version"].(string), "-vitals") || info["uid"] != "g1" || info["cores_total"] != "4" {
		t.Errorf("info: %v", info)
	}
	if hosts := info["mirrored_hosts"].([]any); len(hosts) != 2 {
		t.Errorf("mirrored_hosts: %v", hosts)
	}
	if al := info["alarms"].(map[string]any); al["warning"] != 1.0 {
		t.Errorf("info alarms: %v", al)
	}

	var charts struct {
		Hostname string                    `json:"hostname"`
		Charts   map[string]map[string]any `json:"charts"`
		Count    int                       `json:"charts_count"`
	}
	c.json("/netdata/api/v1/charts", &charts)
	cpu := charts.Charts["system.cpu"]
	if charts.Hostname != "web1" || charts.Count != 1 || cpu == nil || cpu["units"] != "percentage" || cpu["type"] != "system" ||
		len(cpu["dimensions"].(map[string]any)) != 2 || cpu["alarms"].(map[string]any)["cpu_busy"] == nil {
		t.Errorf("charts: %+v", charts)
	}
	if code, _, _ := c.get("/netdata/api/v1/chart?chart=nope"); code != 404 {
		t.Errorf("unknown chart: %d", code)
	}
	var ctx map[string]any
	c.json("/netdata/api/v1/context?context=system.cpu", &ctx)
	if ctx["units"] != "percentage" || ctx["charts"].(map[string]any)["system.cpu"] == nil {
		t.Errorf("context: %v", ctx)
	}

	// data: newest first, 6 points of 10s each
	var d struct {
		Labels []string    `json:"labels"`
		Data   [][]float64 `json:"data"`
	}
	c.json("/netdata/api/v1/data?chart=system.cpu&after=-60&points=6", &d)
	if strings.Join(d.Labels, ",") != "time,user,system" || len(d.Data) != 6 || d.Data[0][0] <= d.Data[1][0] || d.Data[0][2] != 5 {
		t.Errorf("data: %+v", d)
	}
	if last := int64(d.Data[0][0]); last%10 != 0 || last <= now-10 || last > now {
		t.Errorf("newest row at %d, want the last 10s boundary before %d", last, now)
	}
	// relative after given as a positive number, flip: oldest first
	c.json("/netdata/api/v1/data?chart=system.cpu&after=60&points=6&options=flip", &d)
	if len(d.Data) != 6 || d.Data[0][0] >= d.Data[1][0] {
		t.Errorf("flip: %+v", d)
	}
	c.json("/netdata/api/v1/data?chart=system.cpu&after=-60&points=3&options=percentage", &d)
	for _, row := range d.Data {
		if math.Abs(row[1]+row[2]-100) > 1e-6 {
			t.Errorf("percentage row %v", row)
		}
	}
	// group methods over the last 70 seconds: user goes 20..26
	for _, x := range []struct {
		group string
		lo    float64
		hi    float64
	}{{"max", 26, 26}, {"min", 20, 20}, {"average", 22, 24}, {"median", 20, 26}, {"percentile95", 25, 26}, {"stddev", 1, 3}} {
		var r struct{ Data [][]float64 }
		c.json("/netdata/api/v1/data?chart=system.cpu&dimensions=user&after=-70&points=1&group="+x.group, &r)
		if len(r.Data) != 1 || r.Data[0][1] < x.lo || r.Data[0][1] > x.hi {
			t.Errorf("group %s: %v", x.group, r.Data)
		}
	}

	// sum adds the collected values of the window
	var sum struct {
		After, Before int64
		Result        struct{ Data [][]float64 }
	}
	c.json("/netdata/api/v1/data?chart=system.cpu&dimensions=system&after=-30&points=1&group=sum&options=jsonwrap", &sum)
	if n := float64(sum.Before - sum.After); len(sum.Result.Data) != 1 || sum.Result.Data[0][1] != 5*n {
		t.Errorf("sum over %d..%d: %v", sum.After, sum.Before, sum.Result.Data)
	}

	for _, x := range []struct{ q, prefix, ctype string }{
		{"format=csv&points=2", "time,user,system\r\n", "text/csv"},
		{"format=tsv&points=2", "time\tuser\tsystem\r\n", "text/tab-separated-values"},
		{"format=ssv&points=3&dimensions=system", "5 5 5", "text/plain"},
		{"format=ssvcomma&points=2&dimensions=system&options=percentage", "100 100", "text/plain"},
		{"format=array&points=2&dimensions=system", "[5, 5]", "application/json"},
		{"format=markdown&points=1", "time | user | system\n:---", "text/markdown"},
		{"format=html&points=1", "<html>", "text/html"},
		{"format=csvjsonarray&points=1", "[\n[\"time\",\"user\",\"system\"]", "application/json"},
		{"format=jsonp&callback=cb&points=1", "cb({\"labels\"", "application/javascript"},
		{"format=datasource&points=1&tqx=reqId:7", "google.visualization.Query.setResponse({version:'0.6',reqId:'7'", "application/javascript"},
	} {
		code, body, h := c.get("/netdata/api/v1/data?chart=system.cpu&after=-60&" + x.q)
		if code != 200 || !strings.HasPrefix(body, x.prefix) || !strings.HasPrefix(h.Get("Content-Type"), x.ctype) {
			t.Errorf("%s: %d %q %s", x.q, code, body, h.Get("Content-Type"))
		}
	}
	var dt struct {
		Cols []map[string]string `json:"cols"`
		Rows []struct {
			C []map[string]any `json:"c"`
		} `json:"rows"`
	}
	c.json("/netdata/api/v1/data?chart=system.cpu&after=-60&points=2&format=datatable", &dt)
	if len(dt.Cols) != 3 || len(dt.Rows) != 2 || !strings.HasPrefix(dt.Rows[0].C[0]["v"].(string), "Date(") {
		t.Errorf("datatable: %+v", dt)
	}

	var w struct {
		API      int       `json:"api"`
		ID       string    `json:"id"`
		Names    []string  `json:"dimension_names"`
		View     []float64 `json:"view_latest_values"`
		Latest   []float64 `json:"latest_values"`
		Points   int       `json:"points"`
		Format   string    `json:"format"`
		Min, Max float64
		Result   struct {
			Data [][]float64 `json:"data"`
		} `json:"result"`
	}
	c.json("/netdata/api/v1/data?chart=system.cpu&after=-60&points=6&options=jsonwrap|seconds", &w)
	if w.API != 1 || w.ID != "system.cpu" || len(w.Names) != 2 || w.Points != 6 || len(w.Result.Data) != 6 || w.Latest[1] != 5 ||
		w.Format != "json" || w.Min != 5 || w.Max < 20 {
		t.Errorf("jsonwrap: %+v", w)
	}
	var wcsv struct{ Result string }
	c.json("/netdata/api/v1/data?chart=system.cpu&after=-60&points=2&format=csv&options=jsonwrap", &wcsv)
	if !strings.HasPrefix(wcsv.Result, "time,user,system") {
		t.Errorf("jsonwrap csv: %q", wcsv.Result)
	}
	var objs struct{ Data []map[string]float64 }
	c.json("/netdata/api/v1/data?chart=system.cpu&after=-60&points=2&options=objectrows|ms", &objs)
	if len(objs.Data) != 2 || objs.Data[0]["system"] != 5 || objs.Data[0]["time"] < 1e12 {
		t.Errorf("objectrows: %+v", objs)
	}
	c.json("/netdata/api/v1/data?chart=system.cpu&after=-60&points=2&dimensions=sys*&options=match-names", &d)
	if strings.Join(d.Labels, ",") != "time,system" {
		t.Errorf("dimension pattern: %v", d.Labels)
	}

	// allmetrics
	var all map[string]struct {
		Dimensions map[string]struct {
			Value *float64 `json:"value"`
		} `json:"dimensions"`
	}
	c.json("/netdata/api/v1/allmetrics?format=json", &all)
	if v := all["system.cpu"].Dimensions["system"].Value; v == nil || *v != 5 {
		t.Errorf("allmetrics json: %+v", all)
	}
	_, sh, _ := c.get("/netdata/api/v1/allmetrics?format=shell")
	if !strings.Contains(sh, `NETDATA_SYSTEM_CPU_SYSTEM="5"`) || !strings.Contains(sh, `NETDATA_SYSTEM_CPU_VISIBLETOTAL="25"`) ||
		!strings.Contains(sh, `NETDATA_ALARM_SYSTEM_CPU_CPU_BUSY_STATUS="WARNING"`) {
		t.Errorf("allmetrics shell:\n%s", sh)
	}
	_, prom, _ := c.get("/netdata/api/v1/allmetrics?format=prometheus")
	if !strings.Contains(prom, "netdata_system_cpu_percentage{") || strings.Contains(prom, "disk_io") {
		t.Errorf("allmetrics prometheus:\n%s", prom)
	}
	_, prom, _ = c.get("/netdata/api/v1/allmetrics?format=prometheus_all_hosts&prefix=nd")
	if !strings.Contains(prom, "nd_disk_io_kib_persec{") {
		t.Errorf("allmetrics prometheus_all_hosts:\n%s", prom)
	}

	// alerts
	var alarms struct {
		Alarms map[string]map[string]any `json:"alarms"`
	}
	c.json("/netdata/api/v1/alarms", &alarms)
	a := alarms.Alarms["system.cpu.cpu_busy"]
	if a == nil || a["status"] != "WARNING" || a["value"] != 20.0 || a["summary"] != "CPU is busy" {
		t.Errorf("alarms: %+v", alarms)
	}
	var count []int
	c.json("/netdata/api/v1/alarm_count?status=WARNING", &count)
	if len(count) != 1 || count[0] != 1 {
		t.Errorf("alarm_count: %v", count)
	}
	c.json("/netdata/api/v1/alarm_count?context=disk.*", &count)
	if count[0] != 0 {
		t.Errorf("alarm_count by context: %v", count)
	}
	var log []map[string]any
	c.json("/netdata/api/v1/alarm_log", &log)
	if len(log) == 0 || log[0]["status"] != "WARNING" || log[0]["name"] != "cpu_busy" {
		t.Errorf("alarm_log: %v", log)
	}
	var vars map[string]any
	c.json("/netdata/api/v1/alarm_variables?chart=system.cpu", &vars)
	if vars["alerts"].(map[string]any)["cpu_busy"] != 20.0 || vars["dimensions_last_stored_values"].(map[string]any)["system"] != 5.0 {
		t.Errorf("alarm_variables: %v", vars)
	}

	// functions, in Netdata's table format
	var fns struct{ Functions map[string]map[string]any }
	c.json("/netdata/api/v1/functions", &fns)
	if fns.Functions["processes"]["help"] != "Running processes" {
		t.Errorf("functions: %+v", fns)
	}
	var tbl map[string]any
	c.json("/netdata/api/v1/function?function=processes%20sort:cpu", &tbl)
	if tbl["type"] != "table" || tbl["help"] != "args cpu" || len(tbl["data"].([]any)) != 2 ||
		tbl["columns"].(map[string]any)["pid"].(map[string]any)["type"] != "number" {
		t.Errorf("function: %v", tbl)
	}

	var wts struct {
		Method string                    `json:"method"`
		Charts map[string]map[string]any `json:"correlated_charts"`
	}
	c.json("/netdata/api/v1/weights?method=value&after=-60", &wts)
	if wts.Method != "value" || wts.Charts["system.cpu"] == nil {
		t.Errorf("weights: %+v", wts)
	}

	// a streamed node through /host/
	c.json("/netdata/host/db1/api/v1/data?chart=disk.io&after=-10&points=2", &d)
	if strings.Join(d.Labels, ",") != "time,reads" || d.Data[0][1] != 100 {
		t.Errorf("host data: %+v", d)
	}
	c.json("/netdata/host/g2/api/v1/charts", &charts)
	if charts.Hostname != "db1" || charts.Charts["disk.io"] == nil {
		t.Errorf("host charts: %+v", charts)
	}
	for _, x := range []struct {
		path string
		code int
	}{
		{"/netdata/host/nope/api/v1/info", 404},
		{"/netdata/api/v1/nothing", 404},
		{"/netdata/index.html", 404},
		{"/netdata/api/v1/data", 400},
		{"/netdata/api/v1/registry?action=hello", 200},
		{"/netdata/api/v1/aclk", 200},
		{"/netdata/api/v1/ml_info", 200},
		{"/netdata/api/v1/contexts", 200},
		{"/netdata/api/v1/alarms_values", 200},
	} {
		if code, body, _ := c.get(x.path); code != x.code {
			t.Errorf("%s: %d %s", x.path, code, body)
		}
	}
	code, body, h := c.get("/netdata/api/v1/badge.svg?chart=system.cpu&dimensions=system&after=-10")
	if code != 200 || !strings.Contains(h.Get("Content-Type"), "svg") || !strings.Contains(body, "<svg") {
		t.Errorf("badge: %d %s %.100s", code, h.Get("Content-Type"), body)
	}
	r := httptest.NewRequest("OPTIONS", "/netdata/api/v1/data", nil)
	rw := httptest.NewRecorder()
	c.h.ServeHTTP(rw, r)
	if rw.Code != 204 || rw.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("OPTIONS: %d %v", rw.Code, rw.Header())
	}
}

func TestNetdataV2(t *testing.T) {
	s, _ := ndServer(t, false)
	c := ndClient{t, s.NetdataAPI("")}

	var info map[string]any
	c.json("/api/v3/info", &info)
	if info["api"] != 2.0 || len(info["agents"].([]any)) != 1 {
		t.Errorf("v3 info: %v", info)
	}
	var nodes struct{ Nodes []map[string]any }
	c.json("/api/v2/nodes", &nodes)
	if len(nodes.Nodes) != 2 {
		t.Errorf("nodes: %+v", nodes)
	}
	c.json("/api/v2/nodes?scope_nodes=db*", &nodes)
	if len(nodes.Nodes) != 1 || nodes.Nodes[0]["nm"] != "db1" {
		t.Errorf("scoped nodes: %+v", nodes)
	}
	var ctxs struct{ Contexts map[string]any }
	c.json("/api/v2/contexts", &ctxs)
	if ctxs.Contexts["system.cpu"] == nil || ctxs.Contexts["disk.io"] == nil {
		t.Errorf("contexts: %+v", ctxs)
	}

	var d struct {
		View struct {
			Units      string
			Dimensions struct{ IDs []string }
		}
		Result struct {
			Labels []string
			Data   [][]json.RawMessage
		}
	}
	c.json("/api/v2/data?contexts=system.cpu&after=-60&points=6", &d)
	if d.View.Units != "percentage" || len(d.Result.Data) != 6 || len(d.Result.Labels) != 3 {
		t.Fatalf("v2 data: %+v", d)
	}
	t0, _ := strconv.ParseFloat(string(d.Result.Data[0][0]), 64)
	t1, _ := strconv.ParseFloat(string(d.Result.Data[1][0]), 64)
	var point []float64
	json.Unmarshal(d.Result.Data[0][1], &point)
	if t0 >= t1 || t0 < 1e12 || len(point) != 3 {
		t.Errorf("v2 rows: %s %s %v", d.Result.Data[0][0], d.Result.Data[1][0], point)
	}
	c.json("/api/v2/data?contexts=*&scope_nodes=db1&after=-60&points=2&group_by=node", &d)
	if len(d.Result.Data) != 2 || len(d.Result.Labels) != 2 {
		t.Errorf("v2 group by node: %+v", d)
	}
	if code, _, _ := c.get("/api/v2/data?after=-60"); code != 400 {
		t.Errorf("v2 data without contexts: %d", code)
	}
	_, csv, _ := c.get("/api/v2/data?contexts=system.cpu&after=-60&points=2&format=csv")
	if !strings.HasPrefix(csv, "time,") {
		t.Errorf("v2 csv: %q", csv)
	}

	var al struct {
		Alerts    []map[string]any `json:"alerts"`
		Instances []map[string]any `json:"alert_instances"`
	}
	c.json("/api/v2/alerts", &al)
	if len(al.Alerts) != 1 || al.Alerts[0]["wr"] != 1.0 || len(al.Instances) != 1 {
		t.Errorf("v2 alerts: %+v", al)
	}
	var tr struct{ Transitions []map[string]any }
	c.json("/api/v2/alert_transitions", &tr)
	if len(tr.Transitions) == 0 {
		t.Errorf("v2 transitions: %+v", tr)
	}
	var fns struct{ Functions []map[string]any }
	c.json("/api/v2/functions", &fns)
	if len(fns.Functions) != 1 || fns.Functions[0]["name"] != "processes" {
		t.Errorf("v2 functions: %+v", fns)
	}
}

func TestNetdataManageHealth(t *testing.T) {
	s, _ := ndServer(t, true)
	c := ndClient{t, s.NetdataAPI("")}

	// reads are anonymous, management is not
	if code, _, _ := c.get("/api/v1/info"); code != 200 {
		t.Errorf("anonymous info: %d", code)
	}
	if code, _, _ := c.get("/api/v1/manage/health?cmd=LIST"); code != 401 {
		t.Errorf("anonymous manage: %d", code)
	}
	if code, _, _ := c.get("/api/v1/function?function=processes"); code != 401 {
		t.Errorf("anonymous function: %d", code)
	}
	viewer, _, err := s.Auth.CreateToken("v", "viewer", "test")
	if err != nil {
		t.Fatal(err)
	}
	if code, _, _ := c.get("/api/v1/manage/health?cmd=LIST", "X-Auth-Token", viewer); code != 403 {
		t.Errorf("viewer manage: %d", code)
	}
	secret, _, err := s.Auth.CreateToken("m", "manager", "test")
	if err != nil {
		t.Fatal(err)
	}
	cmd := func(q string) (int, string) {
		code, body, _ := c.get("/api/v1/manage/health?"+q, "X-Auth-Token", secret)
		return code, body
	}
	list := func() map[string]any {
		_, body := cmd("cmd=LIST")
		var m map[string]any
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatalf("LIST: %v %s", err, body)
		}
		return m
	}
	if m := list(); m["all"] != false || m["type"] != "None" {
		t.Errorf("empty list: %v", m)
	}
	if code, body := cmd("cmd=SILENCE%20ALL"); code != 200 || !strings.Contains(body, "silenced") {
		t.Errorf("SILENCE ALL: %d %s", code, body)
	}
	if m := list(); m["all"] != true || m["type"] != "SILENCE" {
		t.Errorf("list after SILENCE ALL: %v", m)
	}
	// a silence that matches every alert from now on
	if sl := s.State.Silences(); len(sl) != 1 || !sl[0].Enabled || !sl[0].Matches("cpu_busy", "web1", "system.cpu", "WARNING", time.Now().Unix()) {
		t.Errorf("silence: %+v", sl)
	}
	if code, _ := cmd("cmd=SILENCE&chart=system.cpu"); code != 400 {
		t.Errorf("chart selector: %d", code)
	}
	if code, _ := cmd("cmd=SILENCE"); code != 400 {
		t.Errorf("no selector: %d", code)
	}
	if code, body := cmd("cmd=DISABLE&alarm=cpu_*&context=system.cpu"); code != 200 {
		t.Errorf("DISABLE: %d %s", code, body)
	}
	sil := list()["silencers"].([]any)
	if len(sil) != 2 || sil[1].(map[string]any)["alarm"] != "cpu_*" || sil[1].(map[string]any)["context"] != "system.cpu" {
		t.Errorf("silencers: %v", sil)
	}
	// a silence made elsewhere is not touched by RESET
	if _, err := s.State.PutSilence(health.Silence{Name: "maintenance", Alerts: "*", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if code, body := cmd("cmd=RESET"); code != 200 || !strings.Contains(body, "enabled") {
		t.Errorf("RESET: %d %s", code, body)
	}
	if m := list(); m["all"] != false || len(m["silencers"].([]any)) != 0 {
		t.Errorf("list after RESET: %v", m)
	}
	if left := s.State.Silences(); len(left) != 1 || left[0].Name != "maintenance" {
		t.Errorf("silences after RESET: %+v", left)
	}
	if code, _ := cmd("cmd=BOGUS"); code != 400 {
		t.Errorf("unknown command: %d", code)
	}
}

// TestNetdataRoutes checks the API through the dashboard's handler.
func TestNetdataRoutes(t *testing.T) {
	s, _ := ndServer(t, false)
	c := ndClient{t, s.Handler()}
	for _, p := range []string{"/netdata/api/v1/info", "/netdata/api/v3/info", "/host/db1/api/v1/charts", "/netdata/host/web1/api/v1/alarms"} {
		if code, body, _ := c.get(p); code != 200 || !strings.HasPrefix(body, "{") {
			t.Errorf("%s: %d %.200s", p, code, body)
		}
	}
	if code, body, _ := c.get("/"); code != 200 || !strings.Contains(body, "<html") {
		t.Errorf("dashboard: %d %.200s", code, body)
	}
}
