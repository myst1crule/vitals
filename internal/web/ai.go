package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"vitals/internal/ai"
	"vitals/internal/auth"
	"vitals/internal/config"
	"vitals/internal/notify"
	"vitals/internal/state"
)

// State keys for settings saved from the dashboard.
const (
	aiSettingsKey  = "ai"
	aiSchedulesKey = "ai_reports"
	aiRunsKey      = "ai_report_runs"
)

// EffectiveAISettings merges the settings saved in the dashboard over the
// configuration file. A key saved in neither is read from the environment
// by the assistant.
func EffectiveAISettings(cfg *config.Config, st *state.Store) ai.Settings {
	base := cfg.AI.Settings
	raw := st.Extra(aiSettingsKey)
	if len(raw) == 0 {
		return base
	}
	var saved ai.Settings
	if json.Unmarshal(raw, &saved) != nil {
		return base
	}
	if saved.APIKey == "" {
		saved.APIKey = base.APIKey
	}
	return saved
}

// ReportSchedules returns the configured and the dashboard's schedules.
func ReportSchedules(cfg *config.Config, st *state.Store) []ai.Schedule {
	out := append([]ai.Schedule(nil), cfg.AI.Reports...)
	return append(out, uiSchedules(st)...)
}

func uiSchedules(st *state.Store) []ai.Schedule {
	var ui []ai.Schedule
	_ = json.Unmarshal(st.Extra(aiSchedulesKey), &ui)
	for i := range ui {
		ui[i].Source = "ui"
	}
	return ui
}

// ReportRuns loads and saves the scheduled report run history.
func ReportRuns(st *state.Store) (load func() map[string]ai.Run, save func(map[string]ai.Run)) {
	load = func() map[string]ai.Run {
		m := map[string]ai.Run{}
		_ = json.Unmarshal(st.Extra(aiRunsKey), &m)
		return m
	}
	save = func(m map[string]ai.Run) { _ = st.PutExtra(aiRunsKey, m) }
	return
}

// DeliverReport sends a finished report to the schedule's channels.
func (s *Server) DeliverReport(sc ai.Schedule, conv *ai.Conversation) (sent, failed int) {
	msg := notify.Message{Title: "Vitals report: " + conv.Title, Text: ai.ReportText(conv)}
	if u := strings.TrimRight(s.Cfg.Web.PublicURL, "/"); u != "" {
		msg.Link = u + "/#/ai/" + conv.ID
	}
	all := s.AllChannels()
	for _, ref := range sc.Channels {
		for _, ch := range all {
			if (ch.ID == ref || ch.Name == ref) && ch.Enabled {
				if err := s.Notify.SendMessage(ch, msg); err != nil {
					failed++
				} else {
					sent++
				}
				break
			}
		}
	}
	return
}

func roleLevel(name string) int {
	switch name {
	case "admin":
		return auth.RoleAdmin
	case "manager":
		return auth.RoleManager
	}
	return auth.RoleViewer
}

func (s *Server) aiLevel() int {
	if s.AI == nil {
		return auth.RoleViewer
	}
	return roleLevel(s.AI.Settings().MinRole)
}

// aiCaller runs tools with the permissions of id.
func (s *Server) aiCaller(r *http.Request, id auth.Identity) ai.Caller {
	c := ai.Caller{User: id.User}
	if id.Level >= auth.RoleViewer {
		ip := ""
		if r != nil {
			ip = clientIP(r)
		}
		c.CallFunction = s.functionCaller(id.Level, id.User, ip)
	}
	return c
}

func (s *Server) functionCaller(level int, user, ip string) func(ctx context.Context, host, name string, args map[string]string) ([]byte, error) {
	return func(ctx context.Context, host, name string, args map[string]string) ([]byte, error) {
		a := map[string]string{}
		for k, v := range args {
			if !strings.HasPrefix(k, "__") {
				a[k] = v
			}
		}
		if name != "__list" {
			// the node checks plugin functions' access against the caller's role
			a["__level"] = strconv.Itoa(level)
			a["__user"] = user
		}
		raw, err := s.Router.Call(host, name, a, 2*time.Minute)
		if err == nil && (name == "logs" || name == "systemd-journal" || strings.HasSuffix(name, ":systemd-journal")) {
			hn := host
			if h := s.E.Host(host); h != nil {
				hn = h.Info().Hostname
			}
			s.State.Audit(state.AuditEntry{User: user, IP: ip, Action: "ai.function." + name, Target: hn, Detail: a["query"]})
		}
		return raw, err
	}
}

// ReportCaller runs the tools of scheduled reports, with viewer rights.
func (s *Server) ReportCaller() ai.Caller {
	return ai.Caller{User: ai.SharedUser, CallFunction: s.functionCaller(auth.RoleViewer, "ai-report", "")}
}

// AuditMCP records the MCP tool calls that read logs.
func (s *Server) AuditMCP(c ai.Caller, tool string, input []byte, isErr bool) {
	if tool != "run_function" {
		return
	}
	var in struct {
		Node     string `json:"node"`
		Function string `json:"function"`
	}
	_ = json.Unmarshal(input, &in)
	s.State.Audit(state.AuditEntry{User: c.User, Action: "mcp." + tool, Target: in.Node, Detail: in.Function})
}

// ---- status and settings ----

func (s *Server) aiStatus(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	out := map[string]any{"available": s.AI != nil}
	if s.AI == nil {
		return out, nil
	}
	st := s.AI.Settings()
	ready, why := s.AI.Ready()
	out["enabled"] = st.Enabled
	out["ready"] = ready
	out["reason"] = why
	out["provider"] = st.Provider
	out["model"] = st.Model
	out["functions"] = st.Functions
	out["min_role"] = st.MinRole
	out["can_use"] = id.Level >= roleLevel(st.MinRole)
	out["can_manage_reports"] = id.Level >= auth.RoleManager
	out["report_types"] = ai.ReportTypes
	out["mcp"] = s.MCP != nil
	if !ready && id.Level < auth.RoleAdmin && st.Enabled {
		out["reason"] = "The AI assistant is not configured yet; ask an administrator to set it up in Settings → AI."
	}
	return out, nil
}

func (s *Server) keySource(saved ai.Settings, hasSaved bool) string {
	switch {
	case hasSaved && saved.APIKey != "":
		return "dashboard"
	case s.Cfg.AI.APIKey != "":
		return "config"
	case os.Getenv("ANTHROPIC_API_KEY") != "":
		return "environment"
	}
	return ""
}

func (s *Server) aiSettings(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	if s.AI == nil {
		return nil, notFound("AI assistant")
	}
	var saved ai.Settings
	raw := s.State.Extra(aiSettingsKey)
	hasSaved := len(raw) > 0 && json.Unmarshal(raw, &saved) == nil
	cur := EffectiveAISettings(s.Cfg, s.State)
	src := s.keySource(saved, hasSaved)
	cur.APIKey = ""
	return map[string]any{
		"settings":       cur,
		"api_key_set":    src != "",
		"api_key_source": src,
		"saved":          hasSaved,
		"defaults":       ai.Defaults(),
		"efforts":        []string{"low", "medium", "high", "xhigh", "max"},
	}, nil
}

func (s *Server) putAISettings(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	if s.AI == nil {
		return nil, notFound("AI assistant")
	}
	var req struct {
		ai.Settings
		ClearAPIKey bool `json:"clear_api_key"`
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	n := req.Settings
	n.Provider = strings.TrimSpace(n.Provider)
	n.Model = strings.TrimSpace(n.Model)
	n.BaseURL = strings.TrimSpace(n.BaseURL)
	switch n.Provider {
	case "anthropic":
		if n.Effort != "" && !strings.Contains(" low medium high xhigh max ", " "+n.Effort+" ") {
			return nil, bad("effort must be low, medium, high, xhigh or max")
		}
	case "openai-compatible":
		if n.Model == "" {
			return nil, bad("choose the model your server runs")
		}
		if n.BaseURL == "" {
			return nil, bad("the server URL is required, e.g. http://127.0.0.1:11434/v1 for Ollama")
		}
	default:
		return nil, bad("provider must be anthropic or openai-compatible")
	}
	if n.BaseURL != "" {
		u, err := url.Parse(n.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, bad("the server URL must be an http(s) URL")
		}
	}
	if n.MaxTokens != 0 && (n.MaxTokens < 1024 || n.MaxTokens > 128000) {
		return nil, bad("max tokens must be between 1024 and 128000")
	}
	if n.MaxSteps != 0 && (n.MaxSteps < 1 || n.MaxSteps > 200) {
		return nil, bad("max steps must be between 1 and 200")
	}
	if n.DailyTokens < 0 {
		return nil, bad("the daily token budget cannot be negative")
	}
	switch n.MinRole {
	case "":
		n.MinRole = "viewer"
	case "viewer", "manager", "admin":
	default:
		return nil, bad("min_role must be viewer, manager or admin")
	}
	// an empty key keeps the saved one
	var saved ai.Settings
	if raw := s.State.Extra(aiSettingsKey); len(raw) > 0 {
		_ = json.Unmarshal(raw, &saved)
	}
	if n.APIKey == "" && !req.ClearAPIKey {
		n.APIKey = saved.APIKey
	}
	if err := s.State.PutExtra(aiSettingsKey, n); err != nil {
		return nil, err
	}
	s.AI.Configure(EffectiveAISettings(s.Cfg, s.State))
	s.audit(r, id, "ai.settings", n.Provider, n.Model)
	return s.aiSettings(w, r, id)
}

func (s *Server) resetAISettings(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	if s.AI == nil {
		return nil, notFound("AI assistant")
	}
	if err := s.State.PutExtra(aiSettingsKey, nil); err != nil {
		return nil, err
	}
	s.AI.Configure(EffectiveAISettings(s.Cfg, s.State))
	s.audit(r, id, "ai.settings.reset", "", "")
	return s.aiSettings(w, r, id)
}

// ---- conversations ----

func (s *Server) aiConversations(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	if s.AI == nil {
		return []any{}, nil
	}
	kind := r.URL.Query().Get("kind")
	list := s.AI.Store.List(func(c *ai.Conversation) bool {
		if kind != "" && c.Kind != kind {
			return false
		}
		return c.User == id.User || c.User == ai.SharedUser
	})
	if list == nil {
		list = []*ai.Conversation{}
	}
	return list, nil
}

func (s *Server) conversation(r *http.Request, id auth.Identity) (*ai.Conversation, error) {
	if s.AI == nil {
		return nil, notFound("conversation")
	}
	c, err := s.AI.Store.Get(r.PathValue("id"))
	if err != nil || (c.User != id.User && c.User != ai.SharedUser) {
		return nil, notFound("conversation")
	}
	return c, nil
}

func (s *Server) aiConversation(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	c, err := s.conversation(r, id)
	if err != nil {
		return nil, err
	}
	c.State = nil
	return struct {
		*ai.Conversation
		Busy bool `json:"busy,omitempty"`
	}{c, s.AI.Busy(c.ID)}, nil
}

func (s *Server) deleteAIConversation(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	c, err := s.conversation(r, id)
	if err != nil {
		return nil, err
	}
	if c.User == ai.SharedUser && id.Level < auth.RoleManager {
		return nil, httpError{403, "only managers can delete scheduled reports"}
	}
	if err := s.AI.Store.Delete(c.ID); err != nil {
		return nil, err
	}
	s.audit(r, id, "ai.conversation.delete", c.ID, c.Title)
	return nil, nil
}

// ---- streaming answers ----

type sse struct {
	mu sync.Mutex
	w  http.ResponseWriter
	f  http.Flusher
}

func (e *sse) send(v any) {
	b, _ := json.Marshal(v)
	e.mu.Lock()
	defer e.mu.Unlock()
	fmt.Fprintf(e.w, "data: %s\n\n", b)
	if e.f != nil {
		e.f.Flush()
	}
}

func (e *sse) ping() {
	e.mu.Lock()
	defer e.mu.Unlock()
	fmt.Fprint(e.w, ": keep-alive\n\n")
	if e.f != nil {
		e.f.Flush()
	}
}

// aiStream authenticates, then streams the events of run as server-sent
// events, ending with a "done" or "error" event that carries the conversation.
func (s *Server) aiStream(body any, run func(ctx context.Context, c ai.Caller, id auth.Identity, emit func(ai.Event)) (*ai.Conversation, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		fail := func(err error) {
			code := 500
			if he, ok := err.(httpError); ok {
				code = he.code
			}
			writeJSON(w, r, code, map[string]string{"error": err.Error()})
		}
		if s.AI == nil {
			fail(notFound("AI assistant"))
			return
		}
		id, err := s.check(r, s.aiLevel())
		if err != nil {
			fail(err)
			return
		}
		if ok, why := s.AI.Ready(); !ok {
			fail(httpError{409, why})
			return
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(body); err != nil {
			fail(bad("invalid JSON body: %v", err))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(200)
		f, _ := w.(http.Flusher)
		out := &sse{w: w, f: f}
		out.ping()
		done := make(chan struct{})
		go func() {
			t := time.NewTicker(15 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					out.ping()
				}
			}
		}()
		conv, err := run(r.Context(), s.aiCaller(r, id), id, func(ev ai.Event) { out.send(ev) })
		close(done)
		var sum *ai.Conversation
		if conv != nil {
			sum = conv.Summary()
		}
		if err != nil {
			out.send(ai.Event{Type: "error", Text: err.Error(), Conversation: sum})
			return
		}
		out.send(ai.Event{Type: "done", Conversation: sum})
	}
}

func (s *Server) aiChat() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req ai.Request
		s.aiStream(&req, func(ctx context.Context, c ai.Caller, id auth.Identity, emit func(ai.Event)) (*ai.Conversation, error) {
			conv, err := s.AI.Ask(ctx, c, req, emit)
			if conv != nil && req.Conversation == "" {
				s.audit(r, id, "ai.chat", conv.ID, "")
			}
			return conv, err
		})(w, r)
	}
}

func (s *Server) aiReport() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req ai.ReportRequest
		s.aiStream(&req, func(ctx context.Context, c ai.Caller, id auth.Identity, emit func(ai.Event)) (*ai.Conversation, error) {
			conv, err := s.AI.Report(ctx, c, req, emit)
			if conv != nil {
				s.audit(r, id, "ai.report", conv.ID, req.Type)
			}
			return conv, err
		})(w, r)
	}
}

// ---- scheduled reports ----

func (s *Server) aiSchedules(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	if s.Reports == nil {
		return []any{}, nil
	}
	runs := s.Reports.LastRuns()
	now := time.Now()
	type item struct {
		ai.Schedule
		Next    int64   `json:"next,omitempty"`
		LastRun *ai.Run `json:"last_run,omitempty"`
	}
	out := []item{}
	for _, sc := range ReportSchedules(s.Cfg, s.State) {
		it := item{Schedule: sc}
		if sc.Enabled && sc.Validate() == nil {
			it.Next = sc.Next(now).Unix()
		}
		if run, ok := runs[sc.ID]; ok {
			it.LastRun = &run
		}
		out = append(out, it)
	}
	return out, nil
}

func (s *Server) putAISchedule(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	var sc ai.Schedule
	if err := decode(r, &sc); err != nil {
		return nil, err
	}
	if err := sc.Validate(); err != nil {
		return nil, bad("%s", err.Error())
	}
	for _, c := range s.Cfg.AI.Reports {
		if c.ID == sc.ID {
			return nil, bad("this schedule is defined in the configuration file")
		}
	}
	all := s.AllChannels()
	for _, ref := range sc.Channels {
		ok := false
		for _, ch := range all {
			if ch.ID == ref || ch.Name == ref {
				if !notify.MessageTypes[ch.Type] {
					return nil, bad("channel %q (%s) cannot carry reports", ch.Name, ch.Type)
				}
				ok = true
			}
		}
		if !ok {
			return nil, bad("no notification channel %q", ref)
		}
	}
	list := uiSchedules(s.State)
	if sc.ID == "" {
		sc.ID = state.NewID()
	}
	sc.Source = ""
	replaced := false
	for i := range list {
		if list[i].ID == sc.ID {
			list[i], replaced = sc, true
		}
	}
	if !replaced {
		list = append(list, sc)
	}
	for i := range list {
		list[i].Source = ""
	}
	if err := s.State.PutExtra(aiSchedulesKey, list); err != nil {
		return nil, err
	}
	s.audit(r, id, "ai.schedule.save", sc.ID, sc.Type)
	sc.Source = "ui"
	return sc, nil
}

func (s *Server) deleteAISchedule(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	list := uiSchedules(s.State)
	out := list[:0]
	found := false
	for _, sc := range list {
		if sc.ID == r.PathValue("id") {
			found = true
			continue
		}
		sc.Source = ""
		out = append(out, sc)
	}
	if !found {
		return nil, notFound("schedule")
	}
	if err := s.State.PutExtra(aiSchedulesKey, out); err != nil {
		return nil, err
	}
	s.audit(r, id, "ai.schedule.delete", r.PathValue("id"), "")
	return nil, nil
}

func (s *Server) runAISchedule(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	if s.Reports == nil || s.AI == nil {
		return nil, notFound("AI assistant")
	}
	if ok, why := s.AI.Ready(); !ok {
		return nil, httpError{409, why}
	}
	for _, sc := range ReportSchedules(s.Cfg, s.State) {
		if sc.ID == r.PathValue("id") {
			if err := sc.Validate(); err != nil {
				return nil, bad("%s", err.Error())
			}
			go s.Reports.RunNow(sc)
			s.audit(r, id, "ai.schedule.run", sc.ID, sc.Type)
			return map[string]string{"status": "started"}, nil
		}
	}
	return nil, notFound("schedule")
}

// ---- MCP ----

func (s *Server) mcp(w http.ResponseWriter, r *http.Request) {
	if s.MCP == nil {
		http.NotFound(w, r)
		return
	}
	// browsers may only call it from the dashboard's own origin (DNS rebinding)
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || u.Host != r.Host {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
	}
	id := s.Auth.Identify(r)
	if id.Level < auth.RoleViewer {
		w.Header().Set("WWW-Authenticate", `Bearer realm="vitals"`)
		http.Error(w, "an API token is required (Authorization: Bearer <token>); create one in Settings → API tokens", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodPost && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	c := ai.Caller{User: id.User}
	if s.AI == nil || s.AI.Settings().Functions {
		c.CallFunction = s.functionCaller(id.Level, id.User, clientIP(r))
	}
	s.MCP.ServeHTTP(w, r, c)
}
