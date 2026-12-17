package notify

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClip(t *testing.T) {
	m := Message{Text: strings.Repeat("line ünïcode\n", 100), Link: "https://v/#/ai/1"}
	got := clip(m, 200)
	if len(got) > 200 || !strings.HasSuffix(got, "(continued: https://v/#/ai/1)") || !strings.HasPrefix(got, "line ünïcode\n") {
		t.Errorf("%d %q", len(got), got)
	}
	if clip(Message{Text: "short"}, 200) != "short" {
		t.Error("short text changed")
	}
}

func TestSendMessage(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		json.Unmarshal(b, &m)
		got = append(got, m)
	}))
	defer srv.Close()
	d := New(func() []Channel { return nil }, "")
	msg := Message{Title: "Vitals report: Summary", Text: "# Summary\n\nAll fine.", Link: "https://v/#/ai/1"}
	for _, c := range []Channel{{Name: "w", Type: "webhook", Settings: map[string]string{"url": srv.URL}}, {Name: "s", Type: "slack", Settings: map[string]string{"url": srv.URL}}} {
		if err := d.SendMessage(c, msg); err != nil {
			t.Fatal(err)
		}
	}
	if got[0]["type"] != "report" || got[0]["message"] != msg.Text || got[0]["link"] != msg.Link {
		t.Errorf("webhook %v", got[0])
	}
	if txt, _ := got[1]["text"].(string); !strings.Contains(txt, "*Vitals report: Summary*") || !strings.Contains(txt, "All fine.") {
		t.Errorf("slack %v", got[1])
	}
	if err := d.SendMessage(Channel{Type: "pagerduty", Settings: map[string]string{"routing_key": "x"}}, msg); err == nil {
		t.Error("pagerduty accepted a report")
	}
	if h := d.History(); len(h) != 3 || h[0].Status == "" {
		t.Errorf("history %+v", h)
	}
}
