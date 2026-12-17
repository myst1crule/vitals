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
