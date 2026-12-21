package plugind

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"vitals/internal/engine"
	"vitals/internal/ml"
	"vitals/internal/model"
	"vitals/internal/storage"
)

func TestSplitParams(t *testing.T) {
	cases := map[string][]string{
		`CHART 'redis_local.ops' '' 'Operations' 'ops/s' 'ops' 'redis.ops' 'line' '70000' '1' '' 'go.d.plugin' 'redis'`: {
			"CHART", "redis_local.ops", "", "Operations", "ops/s", "ops", "redis.ops", "line", "70000", "1", "", "go.d.plugin", "redis"},
		`SET user = 10`:      {"SET", "user", "=", "10"},
		"SET\tuser\t=\t10\r": {"SET", "user", "=", "10"},
		`DIMENSION a "A b" incremental 1 1 "hidden type=float"`: {"DIMENSION", "a", "A b", "incremental", "1", "1", "hidden type=float"},
		`CLABEL path "C:\dir\x" 1`:                              {"CLABEL", "path", `C:\dir\x`, "1"},
		`X "quote \" inside" end`:                               {"X", `quote \" inside`, "end"},
		`X it's`:                                                {"X", "it's"},
		`   `:                                                   nil,
	}
	for in, want := range cases {
		if got := splitParams(in); !reflect.DeepEqual(got, want) {
			t.Errorf("splitParams(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValues(t *testing.T) {
	if v, ok := parseFloatValue("@D/4AAAAAAAA"); !ok || v != 1.5 {
		t.Fatalf("@D/4AAAAAAAA = %v %v, want 1.5", v, ok)
	}
	for _, v := range []float64{0, 1, -2.25, 1e300, math.Pi, -0.000123} {
		if got, ok := decodeFloatBits(encodeFloatBits(v)); !ok || got != v {
			t.Errorf("round trip %v -> %q -> %v", v, encodeFloatBits(v), got)
		}
	}
	if v, ok := parseIntValue("0x10"); !ok || v != 16 {
		t.Fatalf("0x10 = %v", v)
	}
	if v, ok := parseIntValue("-9223372036854775808"); !ok || v != -9223372036854775808 {
		t.Fatalf("min int64 = %v", v)
	}
	if _, ok := parseIntValue("abc"); ok {
		t.Fatal("abc parsed")
	}
}

func TestLayout(t *testing.T) {
	cases := map[string]layout{
		"/usr/libexec/netdata/plugins.d":             {"/etc/netdata", "/usr/lib/netdata/conf.d", "/usr/share/netdata", true},
		"/usr/lib/netdata/plugins.d":                 {"/etc/netdata", "/usr/lib/netdata/conf.d", "/usr/share/netdata", true},
		"/opt/netdata/usr/libexec/netdata/plugins.d": {"/opt/netdata/etc/netdata", "/opt/netdata/usr/lib/netdata/conf.d", "/opt/netdata/usr/share/netdata", true},
		"/usr/local/libexec/netdata/plugins.d":       {"/usr/local/etc/netdata", "/usr/local/lib/netdata/conf.d", "/usr/local/share/netdata", true},
		"/etc/netdata/custom-plugins.d":              {"/etc/netdata", "/usr/lib/netdata/conf.d", "/usr/share/netdata", true},
		"/opt/netdata/etc/netdata/custom-plugins.d/": {"/opt/netdata/etc/netdata", "/opt/netdata/usr/lib/netdata/conf.d", "/opt/netdata/usr/share/netdata", true},
		"/etc/vitals/plugins.d":                      {},
	}
	for dir, want := range cases {
		if got := layoutFor(dir); got != want {
			t.Errorf("layoutFor(%s) = %+v, want %+v", dir, got, want)
		}
	}
	for f, want := range map[string]string{"go.d.plugin": "go.d", "otel-plugin": "otel", "x_plugin": "x", ".plugin": "", "alarm-notify.sh": ""} {
		if got := pluginName(f); got != want {
			t.Errorf("pluginName(%s) = %q, want %q", f, got, want)
		}
	}
}

func TestNetdataConf(t *testing.T) {
	p := filepath.Join(t.TempDir(), "netdata.conf")
	os.WriteFile(p, []byte(`
[global]
	hostname = x
[plugins]
	# python.d = yes
	enable running new plugins = no
	go.d = yes
	charts.d = no
[plugin:go.d]
	update every = 5s
	command options = -d
`), 0o644)
	nc := readNetdataConf(p)
	if nc == nil || nc.runNew == nil || *nc.runNew || !nc.enabled["go.d"] || nc.enabled["charts.d"] {
		t.Fatalf("plugins section: %+v", nc)
	}
	if _, ok := nc.enabled["python.d"]; ok {
		t.Fatal("commented setting was read")
	}
	if nc.every["go.d"] != 5 || nc.options["go.d"] != "-d" {
		t.Fatalf("plugin:go.d section: every=%d options=%q", nc.every["go.d"], nc.options["go.d"])
	}
	m := &Manager{ndconf: nc}
	if !m.wantEnabled("go.d") || m.wantEnabled("charts.d") || m.wantEnabled("ebpf") {
		t.Fatal("netdata.conf enablement not applied")
	}
	yes := true
	m.opt.Config.Plugin = map[string]PluginConfig{"charts.d": {Enabled: &yes, UpdateEvery: 2}}
	if !m.wantEnabled("charts.d") {
		t.Fatal("Vitals setting must win over netdata.conf")
	}
	if every, opts := m.settings("go.d"); every != 5 || len(opts) != 1 || opts[0] != "-d" {
		t.Fatalf("settings(go.d) = %d %v", every, opts)
	}
	if every, _ := m.settings("charts.d"); every != 2 {
		t.Fatalf("settings(charts.d) = %d", every)
	}
}

func TestAccess(t *testing.T) {
	if l := levelForAccess(parseAccess("any")); l != levelAnonymous {
		t.Fatalf("any -> %d", l)
	}
	if l := levelForAccess(parseAccess("member")); l != levelViewer {
		t.Fatalf("member -> %d", l)
	}
	if l := levelForAccess(parseAccess("admin")); l != levelAdmin {
		t.Fatalf("admin -> %d", l)
	}
	if l := levelForAccess(parseAccess("0x0013")); l != levelViewer {
		t.Fatalf("0x0013 -> %d", l)
	}
	if AccessForLevel(levelAdmin) != accessAll {
		t.Fatal("admins must get every permission")
	}
}

// ---- protocol tests ----

type harness struct {
	t     *testing.T
	eng   *engine.Engine
	local *engine.Host
	m     *Manager
	s     *session
	in    *bufio.Reader // what the session writes to the plugin
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	store, err := storage.Open(filepath.Join(dir, "db"), []storage.TierConfig{{PagePoints: 64, MaxBytes: 1 << 26}, {Every: 60, PagePoints: 16, MaxBytes: 1 << 26}, {Every: 3600, PagePoints: 16, MaxBytes: 1 << 26}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	cfg := ml.DefaultConfig()
	cfg.Enabled = false
	eng := engine.New(store, ml.New(cfg, store), filepath.Join(dir, "meta"))
	local := eng.SetLocal(model.HostInfo{GUID: "local-guid", Hostname: "local"})
	m := New(eng, local, Options{DataDir: dir})
	m.ctx, m.cancel = context.WithCancel(context.Background())
	t.Cleanup(m.cancel)
	pr, pw := io.Pipe()
	p := &Plugin{Name: "test", Path: "/x/test.plugin", every: 1}
	s := newSession(m, p, pw)
	t.Cleanup(func() { s.close(); pr.Close() })
	return &harness{t: t, eng: eng, local: local, m: m, s: s, in: bufio.NewReader(pr)}
}

func (h *harness) feed(lines string) {
	for _, l := range strings.Split(lines, "\n") {
		if h.s.result != nil {
			h.s.resultLine(l)
			continue
		}
		h.s.handle(l)
	}
}

// readCall reads one command the session sent to the plugin.
func (h *harness) readCall() []string {
	h.t.Helper()
	ch := make(chan string, 1)
	go func() {
		l, _ := h.in.ReadString('\n')
		ch <- l
	}()
	select {
	case l := <-ch:
		return splitParams(strings.TrimSpace(l))
	case <-time.After(3 * time.Second):
		h.t.Fatal("no command was sent to the plugin")
	}
	return nil
}

func TestChartsAndData(t *testing.T) {
	h := newHarness(t)
	h.feed(`CHART 'web_local.requests' '' 'Requests' 'requests/s' 'requests' 'web.requests' 'stacked' '70000' '1' '' 'go.d.plugin' 'web'
DIMENSION 'ok' 'success' 'incremental' '1' '1' ''
DIMENSION 'err' 'errors' 'incremental' '1' '1' ''
DIMENSION 'gone' 'gone' 'absolute' '1' '1' 'obsolete'
CLABEL '_collect_job' 'local' '1'
CLABEL 'instance' 'a=b,c' '1'
CLABEL_COMMIT
CHART cpu.ratio '' 'Ratio' 'percentage' 'ratio' 'example.ratio' 'line' 100 1
DIMENSION a '' percentage-of-absolute-row 1 1
DIMENSION b '' percentage-of-absolute-row 1 1
DIMENSION f 'float' absolute 1 1000 'type=float'
BEGIN web_local.requests
SET ok = 1000
SET err = 1000000000
END 1700000000 0
BEGIN web_local.requests 2000000
SET ok = 1600
SET err = 5
END 1700000002 0
BEGIN cpu.ratio
SET a = 30
SET b = 10
SET f = @D/4AAAAAAAA
END 1700000002 0`)
	c := h.local.Chart("web_local.requests")
	if c == nil {
		t.Fatal("chart not defined")
	}
	d := c.Def()
	if d.Context != "web.requests" || d.Family != "requests" || d.Type != "stacked" || d.Priority != 70000 || d.Plugin != "go.d.plugin" || d.Module != "web" {
		t.Fatalf("chart metadata: %+v", d)
	}
	if d.Section != "Web" {
		t.Fatalf("section = %q", d.Section)
	}
	if len(d.Dims) != 2 || d.Dims[0].Name != "success" {
		t.Fatalf("dims: %+v", d.Dims)
	}
	if d.Labels["_collect_job"] != "local" || d.Labels["instance"] != "a:b.c" {
		t.Fatalf("labels: %v", d.Labels)
	}
	v := c.LastValues()
	if v["ok"] != 300 {
		t.Fatalf("incremental rate with BEGIN microseconds: ok=%v, want 300", v["ok"])
	}
	if !math.IsNaN(v["err"]) {
		t.Fatalf("a counter that drops far from its limit was reset and has no rate: err=%v", v["err"])
	}
	r := h.local.Chart("cpu.ratio").LastValues()
	if r["a"] != 75 || r["b"] != 25 {
		t.Fatalf("percentage-of-absolute-row: %v", r)
	}
	if math.Abs(r["f"]-0.0015) > 1e-12 {
		t.Fatalf("float dimension with divisor: %v", r["f"])
	}
	if c.LastT() != 1700000002 {
		t.Fatalf("collection time from END: %d", c.LastT())
	}
	if !h.s.wasUseful() {
		t.Fatal("END must count as useful output")
	}

	// a 32-bit counter close to its limit wraps
	h.feed(`CHART wrap.c '' 'W' 'x' '' '' line 1 1
DIMENSION v '' incremental 1 1
BEGIN wrap.c
SET v = 4294967000
END 1700000010
BEGIN wrap.c 1000000
SET v = 200
END 1700000011`)
	if got := h.local.Chart("wrap.c").LastValues()["v"]; got != 496 {
		t.Fatalf("32-bit wrap: %v, want 496", got)
	}

	// FLUSH discards values; an empty SET leaves a gap
	h.feed(`BEGIN cpu.ratio
SET a = 1
FLUSH
BEGIN cpu.ratio
SET a = 5
SET b =
END 1700000003 0`)
	r = h.local.Chart("cpu.ratio").LastValues()
	if r["a"] != 100 || !math.IsNaN(r["b"]) {
		t.Fatalf("FLUSH/empty SET: %v", r)
	}

	// re-defining a chart as obsolete marks it
	h.feed(`CHART 'web_local.requests' '' 'Requests' 'requests/s' 'requests' 'web.requests' 'stacked' '70000' '1' 'obsolete' 'go.d.plugin' 'web'
BEGIN cpu.ratio
END`)
	if !h.local.Chart("web_local.requests").Def().Obsolete {
		t.Fatal("obsolete option not applied")
	}
}

func TestVariablesAndLabels(t *testing.T) {
	h := newHarness(t)
	h.feed(`VARIABLE GLOBAL max_conn = 151
CHART db.conn '' 'Connections' 'conns' '' '' line 1 1
DIMENSION used '' absolute 1 1
VARIABLE local_limit = 100
VARIABLE HOST other = 2.5
BEGIN db.conn
SET used = 7
END
VARIABLE after_end = 1
LABEL "_cloud_provider_type" "aws" 1
OVERWRITE labels`)
	if v, ok := h.local.Var("max_conn"); !ok || v != 151 {
		t.Fatalf("global variable: %v %v", v, ok)
	}
	if v, ok := h.local.Chart("db.conn").Var("local_limit"); !ok || v != 100 {
		t.Fatalf("chart variable after DIMENSION: %v %v", v, ok)
	}
	if v, ok := h.local.Var("other"); !ok || v != 2.5 {
		t.Fatalf("explicit host variable: %v %v", v, ok)
	}
	if _, ok := h.local.Var("after_end"); !ok {
		t.Fatal("a variable after END is global")
	}
	if h.local.Info().Labels["_cloud_provider_type"] != "aws" {
		t.Fatalf("host labels: %v", h.local.Info().Labels)
	}
}

func TestVirtualNodes(t *testing.T) {
	h := newHarness(t)
	h.feed(`HOST_DEFINE 11111111-2222-3333-4444-555555555555 switch-01
HOST_LABEL _os_name "Cisco IOS"
HOST_LABEL _node_stale_after_seconds 600
HOST_LABEL rack r12
HOST_DEFINE_END
HOST 11111111-2222-3333-4444-555555555555
CHART snmp.traffic '' 'Traffic' 'kilobits/s' '' 'snmp.traffic' area 1 1
DIMENSION in '' incremental 8 1000
BEGIN snmp.traffic
SET in = 1000
END
FUNCTION "snmp:interfaces" 10 "Interfaces of the device" "" "member" 100 3
FUNCTION GLOBAL "snmp:devices" 10 "All devices" "" "member" 100 3
HOST localhost
CHART local.x '' 'X' 'x' '' '' line 1 1
DIMENSION v '' absolute 1 1
BEGIN local.x
SET v = 3
END
FUNCTION "local-fn" 10 "On the agent" "" "member" 100 3
HOST 99999999-0000-0000-0000-000000000000
FUNCTION "lost" 10 "On a node never defined" "" "member" 100 3
HOST localhost`)
	vh := h.eng.Host("11111111-2222-3333-4444-555555555555")
	if vh == nil || vh.Virtual() != "test" || !vh.Online() {
		t.Fatal("virtual node not created or not online")
	}
	info := vh.Info()
	if info.Hostname != "switch-01" || info.OS != "Cisco IOS" || info.Labels["rack"] != "r12" {
		t.Fatalf("virtual node info: %+v", info)
	}
	if vh.Chart("snmp.traffic") == nil || h.local.Chart("snmp.traffic") != nil {
		t.Fatal("chart went to the wrong node")
	}
	if h.local.Chart("local.x") == nil {
		t.Fatal("HOST localhost did not switch back")
	}
	// functions belong to the node selected by HOST, GLOBAL ones to the agent
	names := func(host string) (out []string) {
		for _, f := range h.m.FunctionsOn(host) {
			out = append(out, f.Name)
		}
		sort.Strings(out)
		return out
	}
	vguid := "11111111-2222-3333-4444-555555555555"
	if got := names(vguid); !reflect.DeepEqual(got, []string{"snmp:interfaces"}) {
		t.Fatalf("virtual node functions: %v", got)
	}
	if got := names(""); !reflect.DeepEqual(got, []string{"local-fn", "snmp:devices"}) {
		t.Fatalf("agent functions: %v", got)
	}
	if !reflect.DeepEqual(names(h.local.GUID()), names("")) {
		t.Fatal("the agent's GUID and the empty scope must agree")
	}
	if !h.m.HasFunction(vguid, "snmp:interfaces") || h.m.HasFunction("", "snmp:interfaces") || h.m.HasFunction(vguid, "local-fn") {
		t.Fatal("HasFunction ignores the node")
	}
	h.feed(`HOST ` + vguid + `
FUNCTION_DEL "snmp:interfaces"
HOST localhost`)
	if len(names(vguid)) != 0 {
		t.Fatal("FUNCTION_DEL on a virtual node did not remove its function")
	}
	h.s.close()
	if vh.Online() {
		t.Fatal("virtual node must go offline when its plugin stops")
	}
}

func TestFunctions(t *testing.T) {
	h := newHarness(t)
	h.feed(`FUNCTION GLOBAL "top-things" 10 "Shows the top things" "top" "member" 120 3
FUNCTION GLOBAL "secret" 10 "Admin stuff" "" "admin" 100 0`)
	fs := h.m.Functions()
	if len(fs) != 2 || fs[0].Name != "secret" || fs[1].Name != "top-things" || fs[1].Timeout != 10 || fs[1].MinLevel != levelViewer || fs[0].MinLevel != levelAdmin {
		t.Fatalf("functions: %+v", fs)
	}
	if _, err := h.m.CallFunction("", "secret", nil, levelViewer, "role=viewer"); err == nil {
		t.Fatal("a viewer ran an admin function")
	}
	type out struct {
		r   *Result
		err error
	}
	done := make(chan out, 1)
	go func() {
		r, err := h.m.CallFunction("", "top-things", map[string]string{"after": "-60", "info": ""}, levelViewer, "role=viewer,user=bob")
		done <- out{r, err}
	}()
	w := h.readCall()
	if len(w) != 6 || w[0] != "FUNCTION" || w[2] != "10" || w[3] != "top-things after:-60 info" || w[4] != "0x21f" || !strings.Contains(w[5], "user=bob") {
		t.Fatalf("call sent to the plugin: %q", w)
	}
	h.feed("FUNCTION_PROGRESS " + w[1] + " 1 2\nFUNCTION_RESULT_BEGIN " + w[1] + " 200 application/json 0\n{\"status\":200,\n \"type\":\"table\"}\nFUNCTION_RESULT_END")
	o := <-done
	if o.err != nil || o.r.Code != 200 || string(o.r.Body) != "{\"status\":200,\n \"type\":\"table\"}" {
		t.Fatalf("result: %+v %v", o.r, o.err)
	}
	h.feed(`FUNCTION_DEL GLOBAL "top-things"`)
	if h.m.HasFunction("", "top-things") {
		t.Fatal("FUNCTION_DEL did not remove the function")
	}
}

func TestDynCfgEnable(t *testing.T) {
	h := newHarness(t)
	// a module template is not enabled (go.d rejects that): the first command
	// the plugin gets is for the job
	h.feed(`CONFIG go.d:collector:nginx create accepted template /collectors/jobs internal internal 'schema|add|enable|disable|test|userconfig' 0x0000 0x0000`)
	h.feed(`CONFIG go.d:collector:nginx:local create accepted job /collectors/jobs stock 'type=stock,module=nginx,job=local' 'schema get enable disable update restart test userconfig' 0x0000 0x0000`)
	w := h.readCall()
	if w[0] != "FUNCTION" || w[3] != "config go.d:collector:nginx:local enable" || w[4] != "0x7ff" {
		t.Fatalf("job enable: %q", w)
	}
	h.feed("FUNCTION_RESULT_BEGIN " + w[1] + " 202 application/json 0\n{\"status\":202,\"message\":\"\"}\nFUNCTION_RESULT_END\nCONFIG go.d:collector:nginx:local status running")
	var job ConfigEntity
	for _, c := range h.m.Configs() {
		if c.ID == "go.d:collector:nginx:local" {
			job = c
		}
	}
	if job.Status != "running" || job.Type != "job" || !job.Enabled || len(job.Commands) != 8 {
		t.Fatalf("job: %+v", job)
	}

	// the user disables the job: the choice is sent and remembered
	done := make(chan error, 1)
	go func() {
		_, err := h.m.ConfigCommand("go.d:collector:nginx:local", "disable", nil, "role=admin")
		done <- err
	}()
	w = h.readCall()
	if w[3] != "config go.d:collector:nginx:local disable" {
		t.Fatalf("disable: %q", w)
	}
	h.feed("FUNCTION_RESULT_BEGIN " + w[1] + " 200 application/json 0\n{\"status\":200}\nFUNCTION_RESULT_END")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(h.m.intentPath())
	var intent map[string]bool
	if json.Unmarshal(b, &intent) != nil || intent["go.d:collector:nginx:local"] {
		t.Fatalf("disable not saved: %s", b)
	}
	// when the plugin announces the job again (after a restart) it is told to keep it disabled
	h.feed(`CONFIG go.d:collector:nginx:local create accepted job /collectors/jobs stock 'type=stock' 'schema get enable disable' 0x0000 0x0000`)
	if w = h.readCall(); w[3] != "config go.d:collector:nginx:local disable" {
		t.Fatalf("replay of the user's choice: %q", w)
	}
	if _, err := h.m.ConfigCommand("go.d:collector:nginx:local", "add", nil, "role=admin"); err == nil {
		t.Fatal("an unsupported command was accepted")
	}
}

func TestDynCfgModuleToggle(t *testing.T) {
	h := newHarness(t)
	tpl := "go.d:collector:nginx"
	job := func(name string) {
		h.feed(`CONFIG ` + tpl + `:` + name + ` create accepted job /collectors/jobs stock 'type=stock' 'schema get enable disable update restart test userconfig' 0x0000 0x0000`)
	}
	h.feed(`CONFIG ` + tpl + ` create accepted template /collectors/jobs internal internal 'schema add enable disable test userconfig' 0x0000 0x0000`)
	job("a")
	job("b")
	for i := 0; i < 2; i++ {
		w := h.readCall()
		if !strings.HasSuffix(w[3], " enable") {
			t.Fatalf("startup: %q", w)
		}
		h.reply(w[1], 202)
	}
	type out struct {
		r   *Result
		err error
	}
	// run starts a command; answer replies to what it sends to the plugin
	run := func(id, cmd string) chan out {
		ch := make(chan out, 1)
		go func() { r, err := h.m.ConfigCommand(id, cmd, nil, "role=admin"); ch <- out{r, err} }()
		return ch
	}
	answer := func(want ...string) {
		t.Helper()
		var got []string
		for range want {
			w := h.readCall()
			got = append(got, w[3])
			h.reply(w[1], 200)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("sent %q, want %q", got, want)
		}
	}

	// the user turns job b off by itself, then the whole module off
	ch := run(tpl+":b", "disable")
	answer("config " + tpl + ":b disable")
	if o := <-ch; o.err != nil {
		t.Fatal(o.err)
	}
	ch = run(tpl, "disable")
	answer("config "+tpl+":a disable", "config "+tpl+":b disable")
	if o := <-ch; o.err != nil || o.r.Code != 200 || !strings.Contains(responseMessage(o.r), "2 job(s)") {
		t.Fatalf("module disable: %+v", o)
	}
	for _, c := range h.m.Configs() {
		if c.Enabled {
			t.Fatalf("%s still enabled", c.ID)
		}
	}
	if o := <-run(tpl+":a", "enable"); o.err == nil || !strings.Contains(o.err.Error(), "module nginx is disabled") {
		t.Fatalf("a job of a disabled module was enabled: %+v", o)
	}
	// a job announced again (the plugin restarted) stays off with its module
	job("a")
	answer("config " + tpl + ":a disable")

	// turning the module back on leaves b, which the user turned off, off
	ch = run(tpl, "enable")
	answer("config "+tpl+":a enable", "config "+tpl+":b disable")
	if o := <-ch; o.err != nil {
		t.Fatal(o.err)
	}
	for _, c := range h.m.Configs() {
		if want := c.ID != tpl+":b"; c.Enabled != want {
			t.Fatalf("%s enabled %v", c.ID, c.Enabled)
		}
	}
}

// ---- process tests ----

func writePlugin(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestPluginProcesses(t *testing.T) {
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("needs bash")
	}
	h := newHarness(t)
	pdir := t.TempDir()
	// a collector that, like go.d.plugin, announces a job and collects only after it is enabled
	writePlugin(t, pdir, "jobs.plugin", `#!/bin/bash
echo "CONFIG test:collector:demo:local create accepted job /collectors/jobs user 'file' 'schema get enable disable restart' 0x0000 0x0000"
read -r kw tx timeout cmd rest
echo "FUNCTION_RESULT_BEGIN $tx 202 application/json 0"
echo '{"status":202}'
echo "FUNCTION_RESULT_END"
echo "CONFIG test:collector:demo:local status running"
echo "CHART demo_local.value '' 'Value' 'units' '' 'demo.value' line 1 $1"
echo "DIMENSION v '' absolute 1 1"
echo "PLUGIN_KEEPALIVE"
i=0
while true; do
  i=$((i+1))
  echo "BEGIN demo_local.value"
  echo "SET v = $i"
  echo "END"
  sleep 0.2
done
`)
	// a plugin that cannot run
	writePlugin(t, pdir, "broken.plugin", "#!/bin/bash\necho 'cannot find the service' >&2\nexit 1\n")
	// a plugin that disables itself
	writePlugin(t, pdir, "quitter.plugin", "#!/bin/bash\necho DISABLE\nsleep 30\n")
	// a file that is not a plugin
	writePlugin(t, pdir, "helper.sh", "#!/bin/bash\nexit 0\n")

	no := false
	h.m.opt.Config = Config{Directories: []string{pdir}, AutodetectNetdata: &no, ReadNetdataConf: &no, UpdateEvery: 1}
	h.m.opt.DataDir = t.TempDir()
	h.m.Start(context.Background())
	defer h.m.Stop()

	waitFor(t, "data from jobs.plugin", 10*time.Second, func() bool {
		c := h.local.Chart("demo_local.value")
		return c != nil && c.LastValues()["v"] > 0
	})
	waitFor(t, "broken and quitter to be disabled", 10*time.Second, func() bool {
		st := map[string]PluginStatus{}
		for _, p := range h.m.Status() {
			st[p.Name] = p
		}
		return st["broken"].State == "disabled" && st["quitter"].State == "disabled"
	})
	st := map[string]PluginStatus{}
	for _, p := range h.m.Status() {
		st[p.Name] = p
	}
	if len(st) != 3 {
		t.Fatalf("plugins found: %v", st)
	}
	if !strings.Contains(st["broken"].Reason, "code 1 before collecting anything") || len(st["broken"].Log) == 0 || st["broken"].Log[0] != "cannot find the service" {
		t.Fatalf("broken: %+v", st["broken"])
	}
	if st["quitter"].Reason != "the plugin disabled itself" {
		t.Fatalf("quitter: %+v", st["quitter"])
	}
	j := st["jobs"]
	if j.State != "running" || j.Jobs != 1 || j.JobsRunning != 1 || j.Charts != 1 || j.PID == 0 {
		t.Fatalf("jobs: %+v", j)
	}

	// restart: the plugin is asked to quit, then started again after update_every
	first := j.PID
	if err := h.m.RestartPlugin("jobs"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "jobs.plugin to restart", 15*time.Second, func() bool {
		for _, p := range h.m.Status() {
			if p.Name == "jobs" && p.State == "running" && p.PID != first && p.PID != 0 {
				return true
			}
		}
		return false
	})
}

// readAny reads one command the session sent, with its payload if it has one.
func (h *harness) readAny() (words []string, payload string) {
	h.t.Helper()
	words = h.readCall()
	if len(words) > 0 && words[0] == "FUNCTION_PAYLOAD" {
		var lines []string
		for {
			l, err := h.in.ReadString('\n')
			if err != nil {
				h.t.Fatal(err)
			}
			if strings.TrimSpace(l) == "FUNCTION_PAYLOAD_END" {
				break
			}
			lines = append(lines, strings.TrimRight(l, "\n"))
		}
		payload = strings.Join(lines, "\n")
	}
	return words, payload
}

func (h *harness) reply(tx string, code int) {
	h.feed(fmt.Sprintf("FUNCTION_RESULT_BEGIN %s %d application/json 0\n{\"status\":%d}\nFUNCTION_RESULT_END", tx, code, code))
}

func TestDynCfgAddUpdateRestore(t *testing.T) {
	h := newHarness(t)
	tpl := "go.d:collector:nginx"
	h.feed(`CONFIG ` + tpl + ` create accepted template /collectors/jobs internal internal 'schema|add|enable|disable|test|userconfig' 0x0000 0x0000`)

	// add a job: the name goes with the command, the configuration as payload
	done := make(chan error, 1)
	go func() {
		r, err := h.m.ConfigCommand(tpl, "add", []byte(`{"url":"http://10.0.0.2/stub_status"}`), "role=admin", "web2")
		if err == nil && r.Code != 200 {
			err = fmt.Errorf("code %d", r.Code)
		}
		done <- err
	}()
	w, p := h.readAny()
	if w[0] != "FUNCTION_PAYLOAD" || w[3] != "config "+tpl+" add web2" || !strings.Contains(p, "10.0.0.2") {
		t.Fatalf("add: %q %q", w, p)
	}
	h.reply(w[1], 200)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.ConfigCommand(tpl, "add", nil, "role=admin", "bad name"); err == nil {
		t.Fatal("a name with a space was accepted")
	}
	h.feed(`CONFIG ` + tpl + `:web2 create accepted job /collectors/jobs dyncfg 'type=dyncfg' 'schema get enable disable update restart test userconfig remove' 0x0000 0x0000`)
	w = h.readCall()
	if w[3] != "config "+tpl+":web2 enable" {
		t.Fatalf("added job enable: %q", w)
	}
	h.reply(w[1], 202)
	if _, err := h.m.ConfigCommand(tpl, "add", nil, "role=admin", "web2"); err == nil {
		t.Fatal("a duplicate job was accepted")
	}

	// edit a job that comes from a file
	h.feed(`CONFIG ` + tpl + `:local create accepted job /collectors/jobs stock 'type=stock' 'schema get enable disable update restart test userconfig' 0x0000 0x0000`)
	w = h.readCall()
	h.reply(w[1], 202)
	go func() {
		_, err := h.m.ConfigCommand(tpl+":local", "update", []byte(`{"url":"http://127.0.0.1:8080/status"}`), "role=admin")
		done <- err
	}()
	w, p = h.readAny()
	if w[3] != "config "+tpl+":local update" || !strings.Contains(p, "8080") {
		t.Fatalf("update: %q %q", w, p)
	}
	h.reply(w[1], 200)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// the plugin restarts: it announces its module and its file jobs again
	h.feed("CONFIG " + tpl + ":web2 delete\nCONFIG " + tpl + ":local delete")
	h.feed(`CONFIG ` + tpl + ` create accepted template /collectors/jobs internal internal 'schema|add|enable|disable|test|userconfig' 0x0000 0x0000`)
	w, p = h.readAny()
	if w[0] != "FUNCTION_PAYLOAD" || w[3] != "config "+tpl+" add web2" || !strings.Contains(p, "10.0.0.2") {
		t.Fatalf("not restored after restart: %q %q", w, p)
	}
	h.reply(w[1], 200)
	h.feed(`CONFIG ` + tpl + `:local create accepted job /collectors/jobs stock 'type=stock' 'schema get enable disable update restart test userconfig' 0x0000 0x0000`)
	w, p = h.readAny()
	if w[3] != "config "+tpl+":local update" || !strings.Contains(p, "8080") {
		t.Fatalf("the edit was not given back: %q %q", w, p)
	}
	h.reply(w[1], 200)
	if w = h.readCall(); w[3] != "config "+tpl+":local enable" {
		t.Fatalf("enable after restore: %q", w)
	}
	h.reply(w[1], 202)

	// removing the added job forgets it
	h.feed(`CONFIG ` + tpl + `:web2 create accepted job /collectors/jobs dyncfg 'type=dyncfg' 'schema get enable disable update restart test userconfig remove' 0x0000 0x0000`)
	w = h.readCall()
	h.reply(w[1], 202)
	go func() {
		_, err := h.m.ConfigCommand(tpl+":web2", "remove", nil, "role=admin")
		done <- err
	}()
	w = h.readCall()
	h.reply(w[1], 200)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, ok := h.m.loadDyncfg(tpl + ":web2"); ok {
		t.Fatal("removed job still saved")
	}
	if st, err := os.Stat(h.m.dyncfgPath(tpl + ":local")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("saved edit: %v %v", st, err)
	}
}
