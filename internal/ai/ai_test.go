package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"vitals/internal/engine"
	"vitals/internal/health"
	"vitals/internal/model"
	"vitals/internal/storage"
)

func testToolbox(t *testing.T) *Toolbox {
	t.Helper()
	dir := t.TempDir()
	st, err := storage.Open(dir+"/db", []storage.TierConfig{{PagePoints: 64, MaxBytes: 1 << 26}, {Every: 60, PagePoints: 16, MaxBytes: 1 << 26}})
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(st, nil, dir+"/meta")
	host := e.SetLocal(model.HostInfo{GUID: "g1", Hostname: "web1", OS: "Debian", Cores: 4, RAMBytes: 8 << 30})
	ch := host.DefineChart(&model.ChartDef{ID: "system.cpu", Context: "system.cpu", Title: "Total CPU utilization", Units: "percentage", Type: "stacked", UpdateEvery: 1,
		Dims: []model.DimDef{{ID: "user", Name: "user", Algorithm: model.AlgAbsolute, Multiplier: 1, Divisor: 1}, {ID: "system", Name: "system", Algorithm: model.AlgAbsolute, Multiplier: 1, Divisor: 1}}})
	now := time.Now().Unix()
	for i := int64(120); i >= 0; i-- {
		ch.Collect(now-i, map[string]float64{"user": 20 + float64(i%7), "system": 5})
	}
	h := health.New(e, dir+"/health", nil, nil)
	return NewToolbox(e, h)
}

func TestToolsValidateAndRun(t *testing.T) {
	tb := testToolbox(t)
	c := Caller{User: "admin"}
	for _, x := range []struct {
		tool, input, want string
		err               bool
	}{
		{"list_nodes", `{}`, `"hostname":"web1"`, false},
		{"search_metrics", `{"query":"cpu"}`, `"context":"system.cpu"`, false},
		{"query_metric", `{"context":"system.cpu","after":-60,"points":6}`, `"name":"user"`, false},
		{"query_metric", `{"chart":"system.cpu","dimensions":["system"],"after":-60}`, `"avg":5`, false},
		{"get_alerts", `{"status":"all"}`, `"total":0`, false},
		{"query_metric", `{"context":5}`, `INVALID_INPUT`, true},
		{"query_metric", `{"bogus":1}`, `unknown property`, true},
		{"query_metric", `{"context":"system.cpu","group_by":"weird"}`, `must be one of`, true},
		{"get_alert_definition", `{}`, `missing required`, true},
		{"list_nodes", `{"x":`, `INVALID_JSON`, true},
		{"run_function", `{"function":"processes"}`, `UNKNOWN_TOOL`, true}, // no function caller
	} {
		got, isErr := tb.Call(context.Background(), c, x.tool, []byte(x.input))
		if isErr != x.err || !strings.Contains(got, x.want) {
			t.Errorf("%s %s: err=%v %s", x.tool, x.input, isErr, got)
		}
	}
}

// mockClaude serves scripted streaming responses and records the requests.
type mockClaude struct {
	mu      sync.Mutex
	bodies  []map[string]any
	headers []http.Header
	script  []string
}

func sse(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		var m map[string]any
		json.Unmarshal([]byte(e), &m)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", m["type"], e)
	}
	return b.String()
}

func (m *mockClaude) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/v1/messages") {
		http.NotFound(w, r)
		return
	}
	b, _ := io.ReadAll(r.Body)
	var body map[string]any
	json.Unmarshal(b, &body)
	m.mu.Lock()
	m.bodies = append(m.bodies, body)
	m.headers = append(m.headers, r.Header.Clone())
	i := len(m.bodies) - 1
	m.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	io.WriteString(w, m.script[i])
}

const msgStart = `{"type":"message_start","message":{"id":"msg_%d","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":100,"output_tokens":1,"cache_read_input_tokens":40}}}`

func TestClaudeToolLoop(t *testing.T) {
	tb := testToolbox(t)
	mock := &mockClaude{script: []string{
		sse(fmt.Sprintf(msgStart, 1),
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Check the nodes first."}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig123"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"list_nodes","input":{}}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_2","name":"query_metric","input":{}}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"context\":\"system.cpu\","}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"after\":-60}"}}`,
			`{"type":"content_block_stop","index":2}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":50}}`,
			`{"type":"message_stop"}`),
		sse(fmt.Sprintf(msgStart, 2),
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"CPU on **web1** "}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"averages 23%."}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":20}}`,
			`{"type":"message_stop"}`),
		sse(fmt.Sprintf(msgStart, 3),
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Still fine."}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}`,
			`{"type":"message_stop"}`),
	}}
	srv := httptest.NewServer(mock)
	defer srv.Close()
	s := Defaults()
	s.APIKey, s.BaseURL = "test-key", srv.URL
	a := New(tb, NewStore(t.TempDir()), s)
	var evs []Event
	conv, err := a.Ask(context.Background(), Caller{User: "admin"}, Request{Message: "How is the CPU?", Node: "web1"}, func(e Event) { evs = append(evs, e) })
	if err != nil {
		t.Fatal(err)
	}
	ans := conv.Turns[len(conv.Turns)-1]
	if !strings.Contains(ans.Text, "averages 23%") || len(ans.Steps) != 2 || ans.Steps[0].IsError || ans.Steps[1].IsError || ans.Thinking != "Check the nodes first." {
		t.Fatalf("answer %+v", ans)
	}
	if ans.Usage.Output != 70 || ans.Usage.CacheRead != 80 {
		t.Fatalf("usage %+v", ans.Usage)
	}
	var kinds []string
	for _, e := range evs {
		kinds = append(kinds, e.Type)
	}
	if !strings.Contains(strings.Join(kinds, ","), "thinking,tool_pending,tool_pending,tool_start,tool_end,tool_start,tool_end") {
		t.Fatalf("events %v", kinds)
	}
	// what was sent
	first, second := mock.bodies[0], mock.bodies[1]
	if first["model"] != "claude-opus-5-5" || first["fallbacks"] != "default" {
		t.Fatalf("model/fallbacks: %v %v", first["model"], first["fallbacks"])
	}
	if !strings.Contains(mock.headers[0].Get("anthropic-beta"), "server-side-fallback-2026-07-01") ||
		(mock.headers[0].Get("X-Api-Key") != "test-key" && mock.headers[0].Get("Authorization") != "Bearer test-key") {
		t.Fatalf("headers %v", mock.headers[0])
	}
	if oc, _ := first["output_config"].(map[string]any); oc["effort"] != "high" {
		t.Fatalf("effort %v", first["output_config"])
	}
	if th, _ := first["thinking"].(map[string]any); th["type"] != "adaptive" || th["display"] != "summarized" {
		t.Fatalf("thinking %v", first["thinking"])
	}
	sys, _ := first["system"].([]any)
	if len(sys) != 1 || sys[0].(map[string]any)["cache_control"] == nil {
		t.Fatalf("system %v", first["system"])
	}
	tools, _ := first["tools"].([]any)
	if len(tools) < 8 || tools[0].(map[string]any)["eager_input_streaming"] != true {
		t.Fatalf("tools %v", tools[0])
	}
	msgs, _ := second["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("second request has %d messages", len(msgs))
	}
	asst := msgs[1].(map[string]any)["content"].([]any)
	if asst[0].(map[string]any)["signature"] != "sig123" {
		t.Fatalf("thinking block not passed back: %v", asst[0])
	}
	results := msgs[2].(map[string]any)["content"].([]any)
	if len(results) != 2 || results[0].(map[string]any)["tool_use_id"] != "toolu_1" || results[1].(map[string]any)["tool_use_id"] != "toolu_2" {
		t.Fatalf("tool results %v", results)
	}
	// a follow-up continues the same history (append-only)
	conv2, err := a.Ask(context.Background(), Caller{User: "admin"}, Request{Conversation: conv.ID, Message: "And now?"}, func(Event) {})
	if err != nil {
		t.Fatal(err)
	}
	third := mock.bodies[2]["messages"].([]any)
	if len(third) != 5 || conv2.Turns[3].Text != "Still fine." {
		t.Fatalf("follow-up: %d messages, %+v", len(third), conv2.Turns)
	}
	b1, _ := json.Marshal(msgs)
	b3, _ := json.Marshal(third[:3])
	if string(b1) != string(b3) {
		t.Fatalf("history changed between requests:\n%s\n%s", b1, b3)
	}
	// someone else cannot continue it
	if _, err := a.Ask(context.Background(), Caller{User: "eve"}, Request{Conversation: conv.ID, Message: "hi"}, func(Event) {}); err == nil {
		t.Fatal("another user continued the conversation")
	}
	// after a restart the history is rebuilt from the stored state
	b := New(tb, a.Store, s)
	mock.script = append(mock.script, mock.script[2])
	if _, err := b.Ask(context.Background(), Caller{User: "admin"}, Request{Conversation: conv.ID, Message: "Again?"}, func(Event) {}); err != nil {
		t.Fatal(err)
	}
	fourth := mock.bodies[3]["messages"].([]any)
	b4, _ := json.Marshal(fourth[:5])
	b3all, _ := json.Marshal(third)
	if len(fourth) != 7 || string(b4) != string(b3all) {
		t.Fatalf("rebuilt history differs:\n%s\n%s", b3all, b4)
	}
}

func TestCompatProvider(t *testing.T) {
	tb := testToolbox(t)
	var mu sync.Mutex
	var reqs []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		json.Unmarshal(b, &m)
		mu.Lock()
		reqs = append(reqs, m)
		n := len(reqs)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"get_alerts","arguments":"{\"sta"}}]}}]}`+"\n\n")
			io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"tus\":\"all\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
		} else {
			io.WriteString(w, `data: {"choices":[{"delta":{"content":"No alerts."},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`+"\n\n")
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	a := New(tb, NewStore(t.TempDir()), Settings{Enabled: true, Provider: "openai-compatible", Model: "llama3", BaseURL: srv.URL, Functions: true})
	conv, err := a.Ask(context.Background(), Caller{User: "u"}, Request{Message: "Any alerts?"}, func(Event) {})
	if err != nil {
		t.Fatal(err)
	}
	ans := conv.Turns[1]
	if !strings.Contains(ans.Text, "No alerts.") || len(ans.Steps) != 1 || ans.Steps[0].IsError {
		t.Fatalf("%+v", ans)
	}
	msgs := reqs[1]["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	if last["role"] != "tool" || last["tool_call_id"] != "c1" || !strings.Contains(last["content"].(string), `"total"`) {
		t.Fatalf("tool message %v", last)
	}
}

// a node's process table arrives unsorted, in Vitals' format: the model must
// still see the biggest consumers first, whatever the size of the table
func TestCompactFunctionProcesses(t *testing.T) {
	type tbl struct {
		Columns []map[string]any `json:"columns"`
		Rows    [][]any          `json:"rows"`
		Sort    string           `json:"sort"`
		Desc    bool             `json:"desc"`
	}
	tb := tbl{Sort: "cpu", Desc: true, Columns: []map[string]any{
		{"key": "pid", "label": "PID", "type": "number"}, {"key": "name", "label": "Name", "type": "string"},
		{"key": "cmd", "label": "Command", "type": "string", "wide": true}, {"key": "container", "label": "Container", "type": "string"},
		{"key": "cpu", "label": "CPU", "type": "percent", "unit": "%"}, {"key": "write", "label": "Write", "type": "number", "unit": "KiB/s"},
		{"key": "threads", "label": "Threads", "type": "number"},
	}}
	for pid := 1; pid <= 500; pid++ { // low PIDs first, as /proc lists them
		tb.Rows = append(tb.Rows, []any{pid, fmt.Sprint("kworker/", pid), strings.Repeat("x", 400), "", 0.1, 0, 1})
	}
	tb.Rows = append(tb.Rows, []any{9001, "ffmpeg", "ffmpeg -i rtsp://cam", "frigate", 180.5, 12.5, 9},
		[]any{9002, "rsync", "rsync -a /a /b", "", 3.0, 40960.0, 1})
	raw, _ := json.Marshal(tb)

	v, err := compactFunction(raw, 5, "")
	if err != nil {
		t.Fatal(err)
	}
	out := v.(map[string]any)
	rows := out["rows"].([]map[string]any)
	if out["rows_total"] != 502 || len(rows) != 5 || rows[0]["name"] != "ffmpeg" || rows[0]["container"] != "frigate" || rows[1]["name"] != "rsync" {
		t.Fatalf("default order (cpu): %v", out)
	}
	if s := rows[2]["cmd"].(string); len(s) > 170 || !strings.HasSuffix(s, "…") {
		t.Fatalf("long text not shortened: %d", len(s))
	}
	tot := out["totals_all_rows"].(map[string]float64)
	if tot["write"] != 40972.5 || tot["cpu"] != 233.5 || out["columns"].(map[string]string)["write"] != "Write (KiB/s)" {
		t.Fatalf("totals: %v %v", tot, out["columns"])
	}
	if _, ok := tot["threads"]; ok {
		t.Fatal("a column without a unit was totalled")
	}

	v, err = compactFunction(raw, 3, "Write")
	if err != nil {
		t.Fatal(err)
	}
	rows = v.(map[string]any)["rows"].([]map[string]any)
	if rows[0]["name"] != "rsync" || rows[1]["name"] != "ffmpeg" || v.(map[string]any)["sorted_by"] != "write (descending)" {
		t.Fatalf("sorted by write: %v", v)
	}
	if _, err := compactFunction(raw, 3, "disk"); err == nil || !strings.Contains(err.Error(), "write") {
		t.Fatalf("unknown column: %v", err)
	}
	// the whole answer stays well under the tool result cap
	b, _ := json.Marshal(func() any { v, _ := compactFunction(raw, 40, "cpu"); return v }())
	if len(b) > MaxResult/2 {
		t.Fatalf("result too large: %d bytes", len(b))
	}

	// Netdata's format (plugin functions) is sorted the same way
	nd := map[string]any{"status": 200, "type": "table", "default_sort_column": "CPU",
		"columns": map[string]any{
			"PID":  map[string]any{"index": 0, "name": "PID", "type": "integer", "visible": false},
			"Cmd":  map[string]any{"index": 1, "name": "Command", "type": "string", "visible": true},
			"CPU":  map[string]any{"index": 2, "name": "CPU", "type": "bar-with-integer", "units": "%", "visible": true},
			"Hide": map[string]any{"index": 3, "name": "Hidden", "type": "string", "visible": false},
		},
		"data": []any{[]any{1, "init", 0.5, "h"}, []any{2, "java", 95.0, "h"}, []any{3, "sshd", 1.0, "h"}}}
	raw, _ = json.Marshal(nd)
	v, err = compactFunction(raw, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	rows = v.(map[string]any)["rows"].([]map[string]any)
	if len(rows) != 2 || rows[0]["Cmd"] != "java" || rows[0]["PID"] != 2.0 || rows[0]["Hide"] != nil || v.(map[string]any)["status"] != 200.0 {
		t.Fatalf("netdata table: %v", v)
	}
}

func TestCompactFunctionLogs(t *testing.T) {
	fields := map[string]any{"MESSAGE": "camera1: ffmpeg exited", "PRIORITY": "3", "CONTAINER_NAME": "frigate", "STREAM": "stderr",
		"__REALTIME_TIMESTAMP": "1", "_BOOT_ID": "b", "LONG": strings.Repeat("x", 300)}
	tab := map[string]any{
		"title": "Logs", "sort": "timestamp", "desc": true,
		"columns": []any{
			map[string]any{"key": "timestamp", "label": "Time", "type": "time"},
			map[string]any{"key": "PRIORITY", "label": "Priority", "type": "status"},
			map[string]any{"key": "SYSLOG_IDENTIFIER", "label": "Source", "type": "string"},
			map[string]any{"key": "MESSAGE", "label": "Message", "type": "string"},
			map[string]any{"key": "fields", "label": "Fields", "type": "detail"},
		},
		"rows": []any{[]any{1700000000.5, "error", "frigate", "camera1: ffmpeg exited", fields}},
		"logs": map[string]any{
			"source":  "docker:frigate",
			"sources": []any{map[string]any{"id": "file:/var/log/messages", "name": "messages"}, map[string]any{"id": "docker", "name": "All containers"}, map[string]any{"id": "docker:frigate", "name": "frigate"}},
			"items":   map[string]any{"matched": 812.0},
			"partial": true,
			"facets": []any{map[string]any{"id": "CONTAINER_NAME", "name": "Container", "options": []any{
				map[string]any{"id": "web", "name": "web", "count": 5.0}, map[string]any{"id": "frigate", "name": "frigate", "count": 807.0}, map[string]any{"id": "x", "name": "x", "count": 0.0}}}},
		},
	}
	raw, _ := json.Marshal(tab)
	v, err := compactFunction(raw, 40, "")
	if err != nil {
		t.Fatal(err)
	}
	res := v.(map[string]any)
	if res["log_source"] != "docker:frigate" || res["entries_matched"] != 812.0 || res["partial"] == nil {
		t.Fatalf("%v", res)
	}
	if srcs := res["log_sources"].([]string); len(srcs) != 3 || srcs[1] != "docker" {
		t.Fatalf("sources %v", srcs)
	}
	top := res["facets_top"].(map[string]map[string]any)["CONTAINER_NAME"]
	if top["frigate"] != 807.0 || top["web"] != 5.0 || top["x"] != nil {
		t.Fatalf("facet %v", top)
	}
	d := res["rows"].([]map[string]any)[0]["fields"].(map[string]any)
	if d["CONTAINER_NAME"] != "frigate" || d["STREAM"] != "stderr" || d["MESSAGE"] != nil || d["__REALTIME_TIMESTAMP"] != nil || d["_BOOT_ID"] != nil {
		t.Fatalf("detail %v", d)
	}
	if l := d["LONG"].(string); len(l) > 90 {
		t.Fatalf("long value kept: %d", len(l))
	}
}
