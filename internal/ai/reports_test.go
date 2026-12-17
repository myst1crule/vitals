package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func textReply(n int, text string) string {
	b, _ := json.Marshal(text)
	return sse(fmt.Sprintf(msgStart, n),
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":`+string(b)+`}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":20}}`,
		`{"type":"message_stop"}`)
}

func TestSchedulePrevNext(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 12, 16, 9, 30, 0, 0, loc) // a Wednesday
	for _, x := range []struct {
		s          Schedule
		prev, next string
	}{
		{Schedule{Type: "summary", Every: "daily", At: "07:00"}, "2026-12-16 07:00", "2026-12-17 07:00"},
		{Schedule{Type: "summary", Every: "daily", At: "10:00"}, "2026-12-15 10:00", "2026-12-16 10:00"},
		{Schedule{Type: "summary", Every: "weekly", Weekday: "monday", At: "08:15"}, "2026-12-14 08:15", "2026-12-21 08:15"},
		{Schedule{Type: "summary", Every: "weekly", Weekday: "wed", At: "09:30"}, "2026-12-16 09:30", "2026-12-23 09:30"},
		{Schedule{Type: "capacity", Every: "monthly", Day: 20, At: "06:00"}, "2026-11-20 06:00", "2026-12-20 06:00"},
	} {
		if err := x.s.Validate(); err != nil {
			t.Fatal(err)
		}
		p, n := x.s.Prev(now).Format("2006-01-02 15:04"), x.s.Next(now).Format("2006-01-02 15:04")
		if p != x.prev || n != x.next {
			t.Errorf("%+v: prev %s next %s, want %s %s", x.s, p, n, x.prev, x.next)
		}
	}
	for _, bad := range []Schedule{{Type: "nope"}, {Type: "summary", Every: "hourly"}, {Type: "summary", At: "25:00"}, {Type: "summary", Every: "monthly", Day: 31}, {Type: "summary", Every: "weekly", Weekday: "someday"}} {
		if bad.Validate() == nil {
			t.Errorf("%+v: no error", bad)
		}
	}
}

func TestScheduledReportRunsOnceAndDelivers(t *testing.T) {
	tb := testToolbox(t)
	mock := &mockClaude{script: []string{textReply(1, "Checked the nodes.\n# Infrastructure summary\n\nAll **healthy**.")}}
	srv := httptest.NewServer(mock)
	defer srv.Close()
	s := Defaults()
	s.APIKey, s.BaseURL = "k", srv.URL
	a := New(tb, NewStore(t.TempDir()), s)

	var mu sync.Mutex
	runs := map[string]Run{}
	delivered := make(chan *Conversation, 2)
	sched := Schedule{ID: "daily", Type: "summary", Every: "daily", At: "07:00", Enabled: true, Channels: []string{"ops"}}
	sc := &Scheduler{A: a, Schedules: func() []Schedule { return []Schedule{sched} },
		Deliver: func(s Schedule, c *Conversation) (int, int) { delivered <- c; return 1, 0 },
		LoadRuns: func() map[string]Run {
			mu.Lock()
			defer mu.Unlock()
			m := map[string]Run{}
			for k, v := range runs {
				m[k] = v
			}
			return m
		},
		SaveRuns: func(m map[string]Run) { mu.Lock(); runs = m; mu.Unlock() }}

	due := sched.Prev(time.Now())
	sc.tick(due.Add(2 * time.Minute))
	var conv *Conversation
	select {
	case conv = <-delivered:
	case <-time.After(5 * time.Second):
		t.Fatal("the report was not delivered")
	}
	if conv.User != SharedUser || conv.Kind != "report" || conv.Report != "summary" {
		t.Errorf("conversation %+v", conv.Summary())
	}
	if got := ReportText(conv); got != "# Infrastructure summary\n\nAll **healthy**." {
		t.Errorf("report text %q", got)
	}
	time.Sleep(50 * time.Millisecond)
	if r := sc.LastRuns()["daily"]; r.Conversation != conv.ID || r.Delivered != 1 || r.Error != "" {
		t.Errorf("run %+v", r)
	}
	// the same occurrence does not run again; one missed by more than an hour is skipped
	sc.tick(due.Add(5 * time.Minute))
	sc.tick(due.Add(26 * time.Hour))
	select {
	case <-delivered:
		t.Fatal("ran twice")
	case <-time.After(300 * time.Millisecond):
	}
	if len(mock.bodies) != 1 {
		t.Errorf("%d API calls", len(mock.bodies))
	}
	// the prompt names the period
	msgs := mock.bodies[0]["messages"].([]any)
	if txt := fmt.Sprint(msgs[0]); !strings.Contains(txt, "the last 24 hours") || !strings.Contains(txt, "Write an infrastructure health report") {
		t.Errorf("prompt %s", txt)
	}

	// a follow-up from a user continues in a private copy
	mock.script = append(mock.script, textReply(2, "Nothing else."))
	fork, err := a.Ask(context.Background(), Caller{User: "bob"}, Request{Conversation: conv.ID, Message: "Anything else?"}, func(Event) {})
	if err != nil {
		t.Fatal(err)
	}
	if fork.ID == conv.ID || fork.User != "bob" || len(fork.Turns) != 4 {
		t.Errorf("fork %s %s %d turns", fork.ID, fork.User, len(fork.Turns))
	}
	orig, _ := a.Store.Get(conv.ID)
	if len(orig.Turns) != 2 || orig.User != SharedUser {
		t.Errorf("the shared report changed: %d turns, %s", len(orig.Turns), orig.User)
	}
	if _, err := a.Ask(context.Background(), Caller{User: "eve"}, Request{Conversation: fork.ID, Message: "hi"}, func(Event) {}); err == nil {
		t.Error("another user continued bob's copy")
	}
}

func TestCutOffToolCallIsAnswered(t *testing.T) {
	tb := testToolbox(t)
	mock := &mockClaude{script: []string{
		sse(fmt.Sprintf(msgStart, 1),
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_cut","name":"query_metric","input":{}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"context\":\"sys"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"output_tokens":50}}`,
			`{"type":"message_stop"}`),
		textReply(2, "ok"),
	}}
	srv := httptest.NewServer(mock)
	defer srv.Close()
	s := Defaults()
	s.APIKey, s.BaseURL = "k", srv.URL
	a := New(tb, NewStore(t.TempDir()), s)
	conv, err := a.Ask(context.Background(), Caller{User: "u"}, Request{Message: "q1"}, func(Event) {})
	if err != nil || conv.Turns[1].Notice == "" {
		t.Fatalf("%v %+v", err, conv.Turns)
	}
	if _, err := a.Ask(context.Background(), Caller{User: "u"}, Request{Conversation: conv.ID, Message: "q2"}, func(Event) {}); err != nil {
		t.Fatal(err)
	}
	msgs := mock.bodies[1]["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)["content"].([]any)
	first := last[0].(map[string]any)
	if first["type"] != "tool_result" || first["tool_use_id"] != "toolu_cut" || first["is_error"] != true {
		t.Errorf("the cut-off call was not answered first: %v", last)
	}
	if last[len(last)-1].(map[string]any)["type"] != "text" {
		t.Errorf("the question is not last: %v", last)
	}
}

func mcpCall(t *testing.T, m *MCPServer, c Caller, method, body string, hdr map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, "/mcp", bytes.NewBufferString(body))
	r.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	m.ServeHTTP(w, r, c)
	var out map[string]any
	json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

func TestMCPServer(t *testing.T) {
	m := &MCPServer{Tools: testToolbox(t), Version: "test"}
	c := Caller{User: "tok"}

	_, out := mcpCall(t, m, c, "POST", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`, nil)
	res := out["result"].(map[string]any)
	if res["protocolVersion"] != "2025-06-18" || res["serverInfo"].(map[string]any)["name"] != "vitals" || res["capabilities"].(map[string]any)["tools"] == nil {
		t.Errorf("initialize: %v", out)
	}
	_, out = mcpCall(t, m, c, "POST", `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`, nil)
	if out["result"].(map[string]any)["protocolVersion"] != MCPVersions[0] {
		t.Errorf("unknown version not answered with the latest: %v", out)
	}
	w, _ := mcpCall(t, m, c, "POST", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	if w.Code != 202 || w.Body.Len() != 0 {
		t.Errorf("notification: %d %q", w.Code, w.Body.String())
	}
	_, out = mcpCall(t, m, c, "POST", `{"jsonrpc":"2.0","id":"a","method":"tools/list"}`, map[string]string{"Mcp-Protocol-Version": "2025-06-18"})
	tools := out["result"].(map[string]any)["tools"].([]any)
	names := map[string]bool{}
	for _, x := range tools {
		tm := x.(map[string]any)
		names[tm["name"].(string)] = true
		if tm["inputSchema"].(map[string]any)["type"] != "object" || tm["annotations"].(map[string]any)["readOnlyHint"] != true {
			t.Errorf("tool %v", tm)
		}
	}
	if !names["query_metric"] || names["run_function"] {
		t.Errorf("tools %v", names)
	}
	_, out = mcpCall(t, m, c, "POST", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_nodes","arguments":{}}}`, nil)
	res = out["result"].(map[string]any)
	if res["isError"] != false || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "web1") {
		t.Errorf("tools/call: %v", out)
	}
	_, out = mcpCall(t, m, c, "POST", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"query_metric","arguments":{"context":7}}}`, nil)
	if out["result"].(map[string]any)["isError"] != true {
		t.Errorf("bad arguments are a tool error: %v", out)
	}
	_, out = mcpCall(t, m, c, "POST", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"run_function","arguments":{"function":"processes"}}}`, nil)
	if out["error"].(map[string]any)["code"].(float64) != -32602 {
		t.Errorf("hidden tool: %v", out)
	}
	_, out = mcpCall(t, m, c, "POST", `{"jsonrpc":"2.0","id":6,"method":"resources/list"}`, nil)
	if out["error"].(map[string]any)["code"].(float64) != -32601 {
		t.Errorf("unknown method: %v", out)
	}
	w, _ = mcpCall(t, m, c, "POST", `[{"jsonrpc":"2.0","id":7,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/x"}]`, nil)
	var batch []map[string]any
	if json.Unmarshal(w.Body.Bytes(), &batch) != nil || len(batch) != 1 || batch[0]["id"].(float64) != 7 {
		t.Errorf("batch: %s", w.Body.String())
	}
	if w, _ := mcpCall(t, m, c, "GET", ``, nil); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", w.Code)
	}
	if w, _ := mcpCall(t, m, c, "POST", `{"jsonrpc":"2.0","id":8,"method":"ping"}`, map[string]string{"Mcp-Protocol-Version": "2000-01-01"}); w.Code != 400 {
		t.Errorf("bad version header: %d", w.Code)
	}
	_, out = mcpCall(t, m, c, "POST", `{nope`, nil)
	if out["error"].(map[string]any)["code"].(float64) != -32700 {
		t.Errorf("parse error: %v", out)
	}

	// with a function caller the function tools appear and run with it
	called := ""
	c.CallFunction = func(ctx context.Context, host, name string, args map[string]string) ([]byte, error) {
		called = name
		return []byte(`{"status":200,"type":"table","columns":{"pid":{"index":0,"name":"PID"}},"data":[[1]]}`), nil
	}
	_, out = mcpCall(t, m, c, "POST", `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"run_function","arguments":{"function":"processes"}}}`, nil)
	if out["result"] == nil || called != "processes" {
		t.Errorf("run_function: %v (called %q)", out, called)
	}
}
