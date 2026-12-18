// Package web serves the REST API and the embedded dashboard.
package web

import (
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"vitals/internal/ai"
	"vitals/internal/auth"
	"vitals/internal/collectors"
	"vitals/internal/config"
	"vitals/internal/engine"
	"vitals/internal/export"
	"vitals/internal/functions"
	"vitals/internal/health"
	"vitals/internal/model"
	"vitals/internal/notify"
	"vitals/internal/plugind"
	"vitals/internal/state"
	"vitals/internal/stream"
	"vitals/internal/sysinfo"
)

//go:embed static
var staticFS embed.FS

// Server holds everything the API needs.
type Server struct {
	E            *engine.Engine
	Health       *health.Engine
	Notify       *notify.Dispatcher
	State        *state.Store
	Auth         *auth.Auth
	Router       *stream.Router
	Receiver     *stream.Receiver
	Sender       *stream.Sender
	Runner       *collectors.Runner
	Plugins      *plugind.Manager
	Exporters    []*export.Exporter
	Cfg          *config.Config
	CfgChannels  []notify.Channel
	ReloadAlerts func()
	Started      time.Time
	AI           *ai.Assistant
	Reports      *ai.Scheduler
	MCP          *ai.MCPServer
	Push         *notify.Pusher

	mux *http.ServeMux
}

type ctxKey struct{}

type handler func(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error)

type httpError struct {
	code int
	msg  string
}

func (e httpError) Error() string { return e.msg }

func bad(format string, a ...any) error { return httpError{400, fmt.Sprintf(format, a...)} }
func notFound(what string) error        { return httpError{404, what + " not found"} }

// Handler builds the HTTP handler.
func (s *Server) Handler() http.Handler {
	s.mux = http.NewServeMux()
	m := s.mux
	R, V, M, A := auth.RoleAnonymous, auth.RoleViewer, auth.RoleManager, auth.RoleAdmin

	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })

	// auth
	s.api("POST /api/v1/auth/login", auth.RoleNone, s.login)
	s.api("POST /api/v1/auth/logout", auth.RoleNone, s.logout)
	s.api("GET /api/v1/auth/me", auth.RoleNone, s.me)
	s.api("POST /api/v1/auth/password", V, s.changePassword)

	// metrics
	s.api("GET /api/v1/info", R, s.info)
	s.api("GET /api/v1/nodes", R, s.nodes)
	s.api("DELETE /api/v1/nodes/{guid}", A, s.removeNode)
	s.api("GET /api/v1/charts", R, s.charts)
	s.api("GET /api/v1/contexts", R, s.contexts)
	s.api("GET /api/v1/data", R, s.data)
	s.api("GET /api/v1/composite", R, s.composite)
	s.api("POST /api/v1/correlate", R, s.correlate)
	s.api("GET /api/v1/anomalies", R, s.anomalies)
	m.Handle("GET /api/v1/allmetrics", s.wrapRaw(R, s.allmetrics))
	m.Handle("GET /api/v1/badge.svg", s.wrapRaw(R, s.badge))

	// alerts
	s.api("GET /api/v1/alerts", R, s.alerts)
	s.api("GET /api/v1/alerts/log", R, s.alertLog)
	s.api("GET /api/v1/alerts/config", R, s.alertConfig)
	s.api("POST /api/v1/alerts/config", M, s.putAlert)
	s.api("DELETE /api/v1/alerts/config/{name}", M, s.deleteAlert)
	s.api("POST /api/v1/alerts/test", M, s.testAlert)
	s.api("GET /api/v1/alerts/silences", R, s.silences)
	s.api("POST /api/v1/alerts/silences", M, s.putSilence)
	s.api("DELETE /api/v1/alerts/silences/{id}", M, s.deleteSilence)

	// notifications
	s.api("GET /api/v1/notifications/types", R, func(http.ResponseWriter, *http.Request, auth.Identity) (any, error) {
		var out []notify.TypeInfo
		for _, t := range notify.Types {
			if !t.UIOnly {
				out = append(out, t)
			}
		}
		return out, nil
	})
	s.api("GET /api/v1/notifications/channels", M, s.channels)
	s.api("POST /api/v1/notifications/channels", M, s.putChannel)
	s.api("DELETE /api/v1/notifications/channels/{id}", M, s.deleteChannel)
	s.api("POST /api/v1/notifications/channels/{id}/test", M, s.testChannel)
	s.api("GET /api/v1/push", V, s.pushStatus)
	s.api("POST /api/v1/push/devices", V, s.putPushDevice)
	s.api("DELETE /api/v1/push/devices/{id}", V, s.deletePushDevice)
	s.api("POST /api/v1/push/devices/{id}/test", V, s.testPushDevice)
	s.api("GET /api/v1/notifications/history", M, func(http.ResponseWriter, *http.Request, auth.Identity) (any, error) { return s.Notify.History(), nil })

	// dashboards
	s.api("GET /api/v1/dashboards", R, func(http.ResponseWriter, *http.Request, auth.Identity) (any, error) { return s.State.Dashboards(), nil })
	s.api("POST /api/v1/dashboards", M, s.putDashboard)
	s.api("DELETE /api/v1/dashboards/{id}", M, s.deleteDashboard)

	// functions
	s.api("GET /api/v1/functions", V, s.functionList)
	s.api("GET /api/v1/function", V, s.function)

	// external plugins and their collector jobs
	s.api("GET /api/v1/plugins", M, func(http.ResponseWriter, *http.Request, auth.Identity) (any, error) {
		return map[string]any{"enabled": s.Plugins.Enabled(), "plugins": s.Plugins.Status(), "jobs": s.Plugins.Configs()}, nil
	})
	s.api("POST /api/v1/plugins/{name}/restart", A, s.restartPlugin)
	s.api("POST /api/v1/plugins/config", A, s.pluginConfigCommand)

	// users, tokens, audit
	s.api("GET /api/v1/users", A, s.users)
	s.api("POST /api/v1/users", A, s.putUser)
	s.api("DELETE /api/v1/users/{name}", A, s.deleteUser)
	s.api("GET /api/v1/tokens", A, s.tokens)
	s.api("POST /api/v1/tokens", A, s.createToken)
	s.api("DELETE /api/v1/tokens/{id}", A, s.deleteToken)
	s.api("GET /api/v1/audit", A, func(http.ResponseWriter, *http.Request, auth.Identity) (any, error) {
		return s.State.AuditLog(1000), nil
	})

	// AI assistant, reports and MCP
	s.api("GET /api/v1/ai/status", R, s.aiStatus)
	m.Handle("POST /api/v1/ai/chat", s.aiChat())
	m.Handle("POST /api/v1/ai/reports", s.aiReport())
	s.api("GET /api/v1/ai/conversations", V, s.aiConversations)
	s.api("GET /api/v1/ai/conversations/{id}", V, s.aiConversation)
	s.api("DELETE /api/v1/ai/conversations/{id}", V, s.deleteAIConversation)
	s.api("GET /api/v1/ai/settings", A, s.aiSettings)
	s.api("POST /api/v1/ai/settings", A, s.putAISettings)
	s.api("DELETE /api/v1/ai/settings", A, s.resetAISettings)
	s.api("GET /api/v1/ai/schedules", M, s.aiSchedules)
	s.api("POST /api/v1/ai/schedules", M, s.putAISchedule)
	s.api("DELETE /api/v1/ai/schedules/{id}", M, s.deleteAISchedule)
	s.api("POST /api/v1/ai/schedules/{id}/run", M, s.runAISchedule)
	m.HandleFunc("POST /mcp", s.mcp)
	m.HandleFunc("GET /mcp", s.mcp)
	m.HandleFunc("DELETE /mcp", s.mcp)

	// streaming
	if s.Receiver != nil && s.Receiver.Enabled() {
		m.HandleFunc("GET /api/v1/stream/handshake", s.Receiver.Handshake)
		m.HandleFunc("POST /api/v1/stream", s.Receiver.Stream)
		m.HandleFunc("GET /api/v1/stream/functions", s.Receiver.Poll)
		m.HandleFunc("POST /api/v1/stream/function-result", s.Receiver.Result)
	}

	// Netdata's API, for tools written for Netdata
	for _, method := range []string{"GET", "POST", "OPTIONS"} {
		m.Handle(method+" /netdata/", s.NetdataAPI("/netdata"))
		m.Handle(method+" /host/", s.NetdataAPI(""))
	}

	sub, _ := fs.Sub(staticFS, "static")
	files := http.FileServer(http.FS(sub))
	etag := `"` + staticVersion(sub) + `"`
	m.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		// browsers revalidate every file, so an upgraded agent never runs
		// with a mix of old and new modules; unchanged files answer 304
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", etag)
		files.ServeHTTP(w, r)
	})
	return countRequests(securityHeaders(m))
}

// staticVersion hashes the embedded dashboard files.
func staticVersion(fsys fs.FS) string {
	h := sha256.New()
	fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := fs.ReadFile(fsys, p)
			h.Write([]byte(p))
			h.Write(b)
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:20]
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		h.ServeHTTP(w, r)
	})
}

// ---- plumbing ----

type gzWriter struct {
	http.ResponseWriter
	w io.Writer
}

func (g gzWriter) Write(b []byte) (int, error) { return g.w.Write(b) }

func writeJSON(w http.ResponseWriter, r *http.Request, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	b, err := json.Marshal(v)
	if err != nil {
		code = 500
		b, _ = json.Marshal(map[string]string{"error": err.Error()})
	}
	if len(b) > 1024 && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(code)
		gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		gz.Write(b)
		gz.Close()
		return
	}
	w.WriteHeader(code)
	w.Write(b)
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) check(r *http.Request, level int) (auth.Identity, error) {
	id := s.Auth.Identify(r)
	if id.Level < level {
		if id.Level <= auth.RoleAnonymous {
			return id, httpError{401, "login required"}
		}
		return id, httpError{403, "your role (" + id.Role + ") is not allowed to do this"}
	}
	if r.Method != "GET" && r.Method != "HEAD" && level > auth.RoleNone {
		// CSRF protection: require a JSON body (forces CORS preflight) or a bearer token
		ct := r.Header.Get("Content-Type")
		if !strings.HasPrefix(ct, "application/json") && !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			return id, httpError{415, "Content-Type must be application/json"}
		}
	}
	return id, nil
}

func (s *Server) api(pattern string, level int, h handler) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		id, err := s.check(r, level)
		if err == nil {
			var v any
			v, err = h(w, r, id)
			if err == nil {
				if v == nil {
					v = map[string]bool{"ok": true}
				}
				writeJSON(w, r, 200, v)
				return
			}
		}
		code := 500
		var he httpError
		if errors.As(err, &he) {
			code = he.code
		}
		writeJSON(w, r, code, map[string]string{"error": err.Error()})
	})
}

func (s *Server) wrapRaw(level int, h func(w http.ResponseWriter, r *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.check(r, level); err != nil {
			http.Error(w, err.Error(), err.(httpError).code)
			return
		}
		h(w, r)
	})
}

func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(v); err != nil {
		return bad("invalid JSON body: %v", err)
	}
	return nil
}

func (s *Server) audit(r *http.Request, id auth.Identity, action, target, detail string) {
	s.State.Audit(state.AuditEntry{User: id.User, IP: clientIP(r), Action: action, Target: target, Detail: detail})
}

func qint(r *http.Request, k string, def int64) int64 {
	v := r.URL.Query().Get(k)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return def
		}
		return int64(f)
	}
	return n
}

func qlist(r *http.Request, k string) []string {
	v := strings.TrimSpace(r.URL.Query().Get(k))
	if v == "" {
		return nil
	}
	var out []string
	for _, p := range strings.FieldsFunc(v, func(c rune) bool { return c == ',' || c == '|' }) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) host(r *http.Request) (*engine.Host, error) {
	h := s.E.Host(r.URL.Query().Get("host"))
	if h == nil {
		return nil, notFound("node")
	}
	return h, nil
}

// ---- auth handlers ----

func (s *Server) login(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	var req struct{ Username, Password string }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if !s.Auth.Enabled {
		return map[string]string{"user": "admin", "role": "admin"}, nil
	}
	tok, err := s.Auth.Login(req.Username, req.Password, clientIP(r))
	if err != nil {
		s.State.Audit(state.AuditEntry{User: req.Username, IP: clientIP(r), Action: "login.failed"})
		return nil, httpError{401, err.Error()}
	}
	http.SetCookie(w, &http.Cookie{Name: "vitals_session", Value: tok, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: r.TLS != nil, MaxAge: 7 * 86400})
	u, _ := s.State.User(req.Username)
	s.State.Audit(state.AuditEntry{User: req.Username, IP: clientIP(r), Action: "login"})
	return map[string]string{"user": u.Username, "role": u.Role}, nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	if c, err := r.Cookie("vitals_session"); err == nil {
		s.Auth.Logout(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: "vitals_session", Value: "", Path: "/", MaxAge: -1})
	return nil, nil
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	id := s.Auth.Identify(r)
	return map[string]any{"user": id.User, "role": id.Role, "level": id.Level, "auth_enabled": s.Auth.Enabled, "anonymous_read": s.Auth.AnonymousRead}, nil
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	var req struct{ Old, New string }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if len(req.New) < 8 {
		return nil, bad("password must be at least 8 characters")
	}
	if _, err := s.Auth.Login(id.User, req.Old, clientIP(r)); err != nil {
		return nil, httpError{403, "current password is wrong"}
	}
	if err := s.Auth.SetPassword(id.User, req.New); err != nil {
		return nil, err
	}
	s.audit(r, id, "user.password", id.User, "")
	return nil, nil
}

// ---- metrics handlers ----

func (s *Server) info(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	loc := s.E.Local()
	out := map[string]any{
		"version": sysinfo.Version, "local": loc.Info(), "started": s.Started.Unix(), "now": time.Now().Unix(),
		"retention": s.E.Store.Retention(), "ml": s.E.ML.Stats(), "ml_enabled": s.E.ML.Enabled(),
		"collectors": s.Runner.Statuses(), "plugins": s.Plugins.Status(),
		"parent": s.Receiver != nil && s.Receiver.Enabled(), "public_url": s.Cfg.Web.PublicURL,
		"me": map[string]any{"user": id.User, "role": id.Role, "level": id.Level}, "auth_enabled": s.Auth.Enabled,
	}
	if s.Sender != nil {
		out["stream"] = s.Sender.Status()
	}
	var ex []map[string]any
	for _, x := range s.Exporters {
		ex = append(ex, x.Status())
	}
	out["exporters"] = ex
	return out, nil
}

type nodeOut struct {
	model.HostInfo
	Local     bool   `json:"local"`
	Online    bool   `json:"online"`
	Since     int64  `json:"since"`
	LastSeen  int64  `json:"last_seen"`
	Via       string `json:"via,omitempty"`
	Virtual   string `json:"virtual,omitempty"` // plugin that defines this virtual node
	Charts    int    `json:"charts"`
	Warning   int    `json:"alerts_warning"`
	Critical  int    `json:"alerts_critical"`
	Functions bool   `json:"functions"`
}

func (s *Server) nodes(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	counts := s.Health.Counts()
	var out []nodeOut
	for _, h := range s.E.Hosts() {
		on, since, last, via := h.Status()
		c := counts[h.GUID()]
		info := h.Info()
		virtual := h.Virtual()
		if virtual == "" && info.Labels["_virtual_node"] == "true" {
			// a child's virtual node, streamed to this parent
			virtual = info.Labels["_collected_by"]
		}
		out = append(out, nodeOut{HostInfo: info, Local: h.Local, Online: on || h.Local, Since: since, LastSeen: last, Via: via,
			Virtual: virtual, Charts: len(h.Charts()), Warning: c[0], Critical: c[1], Functions: s.Router.Reachable(h.GUID())})
	}
	return out, nil
}

func (s *Server) removeNode(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	g := r.PathValue("guid")
	if !s.E.RemoveHost(g) {
		return nil, bad("only offline, non-local nodes can be removed")
	}
	s.audit(r, id, "node.remove", g, "")
	return nil, nil
}

type chartOut struct {
	*model.ChartDef
	FirstT int64 `json:"first_t"`
	LastT  int64 `json:"last_t"`
}

func (s *Server) chartBounds(c *engine.Chart) (int64, int64) {
	dims := c.Dims()
	if len(dims) == 0 {
		return 0, 0
	}
	var first int64
	for ti := 0; ti < s.E.Store.Tiers(); ti++ {
		if f, _, _ := s.E.Store.Bounds(dims[0].Key, ti); f > 0 && (first == 0 || f < first) {
			first = f
		}
	}
	return first, c.LastT()
}

func (s *Server) charts(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	h, err := s.host(r)
	if err != nil {
		return nil, err
	}
	var out []chartOut
	for _, c := range h.Charts() {
		f, l := s.chartBounds(c)
		out = append(out, chartOut{c.Def(), f, l})
	}
	return map[string]any{"host": h.GUID(), "hostname": h.Info().Hostname, "charts": out}, nil
}

type ctxOut struct {
	Context   string   `json:"context"`
	Title     string   `json:"title"`
	Units     string   `json:"units"`
	ChartType string   `json:"chart_type"`
	Section   string   `json:"section"`
	Family    string   `json:"family"`
	Priority  int      `json:"priority"`
	Instances int      `json:"instances"`
	Nodes     []string `json:"nodes"`
	Dims      []string `json:"dimensions"`
	LastT     int64    `json:"last_t"`
	FirstT    int64    `json:"first_t"`
}

func (s *Server) contexts(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	want := map[string]bool{}
	for _, h := range qlist(r, "hosts") {
		want[h] = true
	}
	m := map[string]*ctxOut{}
	for _, h := range s.E.Hosts() {
		if len(want) > 0 && !want[h.GUID()] {
			continue
		}
		for _, c := range h.Charts() {
			def := c.Def()
			o := m[def.Context]
			if o == nil {
				o = &ctxOut{Context: def.Context, Title: def.Title, Units: def.Units, ChartType: def.Type, Section: def.Section, Family: def.Family, Priority: def.Priority}
				m[def.Context] = o
			}
			if def.Priority < o.Priority {
				o.Priority = def.Priority
			}
			o.Instances++
			found := false
			for _, n := range o.Nodes {
				if n == h.GUID() {
					found = true
				}
			}
			if !found {
				o.Nodes = append(o.Nodes, h.GUID())
			}
			for _, d := range def.Dims {
				has := false
				for _, x := range o.Dims {
					if x == d.Name {
						has = true
						break
					}
				}
				if !has {
					o.Dims = append(o.Dims, d.Name)
				}
			}
			f, l := s.chartBounds(c)
			if l > o.LastT {
				o.LastT = l
			}
			if f > 0 && (o.FirstT == 0 || f < o.FirstT) {
				o.FirstT = f
			}
			if o.Instances > 1 && def.Family != o.Family {
				o.Family = ""
			}
		}
	}
	out := make([]*ctxOut, 0, len(m))
	for _, o := range m {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].Context < out[j].Context
	})
	return out, nil
}

func points(r *http.Request) int {
	p := int(qint(r, "points", 300))
	if p <= 0 {
		p = 300
	}
	if p > 5000 {
		p = 5000
	}
	return p
}

func (s *Server) data(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	h, err := s.host(r)
	if err != nil {
		return nil, err
	}
	c := h.Chart(r.URL.Query().Get("chart"))
	if c == nil {
		return nil, notFound("chart")
	}
	return c.Data(engine.DataRequest{After: qint(r, "after", -600), Before: qint(r, "before", 0), Points: points(r),
		Group: r.URL.Query().Get("group"), Tier: int(qint(r, "tier", -1)), Dims: qlist(r, "dims")}), nil
}

func (s *Server) composite(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	ctx := r.URL.Query().Get("context")
	if ctx == "" {
		return nil, bad("context is required")
	}
	return s.E.Composite(engine.CompositeRequest{Context: ctx, Hosts: qlist(r, "hosts"), Instances: qlist(r, "instances"), Dims: qlist(r, "dims"),
		After: qint(r, "after", -600), Before: qint(r, "before", 0), Points: points(r), Group: r.URL.Query().Get("group"),
		Agg: r.URL.Query().Get("agg"), GroupBy: r.URL.Query().Get("group_by"), Tier: int(qint(r, "tier", -1))}), nil
}

func (s *Server) correlate(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	var req struct {
		Hosts      []string `json:"hosts"`
		After      int64    `json:"after"`
		Before     int64    `json:"before"`
		BaseAfter  int64    `json:"baseline_after"`
		BaseBefore int64    `json:"baseline_before"`
		Method     string   `json:"method"`
		Source     string   `json:"source"`
		Limit      int      `json:"limit"`
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if req.Before <= req.After || req.After <= 0 {
		return nil, bad("after/before must be absolute timestamps with after < before")
	}
	start := time.Now()
	res := s.E.Correlate(engine.CorrelateRequest{Hosts: req.Hosts, After: req.After, Before: req.Before, BaseAfter: req.BaseAfter, BaseBefore: req.BaseBefore,
		Method: req.Method, Source: req.Source})
	total := len(res)
	if req.Limit <= 0 {
		req.Limit = 300
	}
	if len(res) > req.Limit {
		res = res[:req.Limit]
	}
	return map[string]any{"results": res, "total": total, "duration_ms": time.Since(start).Milliseconds()}, nil
}

func (s *Server) anomalies(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	after, before := qint(r, "after", -900), qint(r, "before", 0)
	after, before = engine.ResolveTimes(after, before, 0)
	res := s.E.AnomalyAdvisor(qlist(r, "hosts"), after, before)
	if len(res) > 300 {
		res = res[:300]
	}
	return map[string]any{"after": after, "before": before, "results": res}, nil
}

func (s *Server) allmetrics(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	if prefix == "" {
		prefix = "vitals"
	}
	hosts := q.Get("hosts")
	if hosts == "" {
		hosts = q.Get("host")
	}
	if hosts == "" {
		hosts = s.E.Local().Info().Hostname
	}
	switch q.Get("format") {
	case "json":
		out := map[string]map[string]map[string]any{}
		for _, h := range s.E.Hosts() {
			info := h.Info()
			if hosts != "*" && hosts != info.Hostname && hosts != info.GUID {
				continue
			}
			hm := map[string]map[string]any{}
			for _, c := range h.Charts() {
				vals := c.LastValues()
				dm := map[string]any{}
				for _, d := range c.Dims() {
					if v := vals[d.Def.ID]; !math.IsNaN(v) {
						dm[d.Def.Name] = v
					}
				}
				hm[c.Def().ID] = map[string]any{"units": c.Def().Units, "last_updated": c.LastT(), "dimensions": dm}
			}
			out[info.Hostname] = hm
		}
		writeJSON(w, r, 200, out)
	case "shell":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		h := s.E.Local()
		for _, c := range h.Charts() {
			vals := c.LastValues()
			for _, d := range c.Dims() {
				if v := vals[d.Def.ID]; !math.IsNaN(v) {
					name := strings.ToUpper(strings.NewReplacer(".", "_", "-", "_", " ", "_", "/", "_").Replace("VITALS_" + c.Def().ID + "_" + d.Def.Name))
					fmt.Fprintf(w, "%s=\"%d\"\n", name, int64(math.Round(v)))
				}
			}
		}
	default:
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		export.WritePrometheus(w, s.E, prefix, hosts, q.Get("timestamps") != "no")
	}
}

// ---- alerts ----

func (s *Server) alerts(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	host := ""
	if q := r.URL.Query().Get("host"); q != "" {
		h := s.E.Host(q)
		if h == nil {
			return nil, notFound("node")
		}
		host = h.GUID()
	}
	list := s.Health.Instances(host, r.URL.Query().Get("all") == "")
	return map[string]any{"alerts": list, "counts": s.Health.Counts()}, nil
}

func (s *Server) alertLog(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	return s.Health.Log(qint(r, "after", 0), int(qint(r, "limit", 500)), r.URL.Query().Get("host")), nil
}

func (s *Server) alertConfig(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	defs, errs := s.Health.Defs()
	counts := s.Health.InstanceCounts()
	type out struct {
		*health.Def
		Enabled   bool   `json:"enabled"`
		Key       string `json:"key"`
		Instances int    `json:"instances"` // charts the definition is bound to now
	}
	var list []out
	for _, d := range defs {
		list = append(list, out{d, d.IsEnabled(), d.Key(), counts[d.Key()]})
	}
	return map[string]any{"alerts": list, "errors": errs}, nil
}

func (s *Server) putAlert(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	var d health.Def
	if err := decode(r, &d); err != nil {
		return nil, err
	}
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" {
		return nil, bad("name is required")
	}
	for _, c := range d.Name {
		if !(c == '_' || c == '-' || c == '.' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return nil, bad("alert names may only contain letters, digits, '_', '-' and '.'")
		}
	}
	if _, err := health.CompileDef(&d); err != nil {
		return nil, bad("%v", err)
	}
	if err := s.State.PutAlert(&d); err != nil {
		return nil, err
	}
	s.ReloadAlerts()
	b, _ := json.Marshal(d)
	s.audit(r, id, "alert.save", d.Name, string(b))
	return d, nil
}

func (s *Server) deleteAlert(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	name := r.PathValue("name")
	if err := s.State.DeleteAlert(name); err != nil {
		return nil, err
	}
	s.ReloadAlerts()
	s.audit(r, id, "alert.delete", name, "")
	return nil, nil
}

func (s *Server) testAlert(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	var d health.Def
	if err := decode(r, &d); err != nil {
		return nil, err
	}
	if d.Name == "" {
		d.Name = "draft"
	}
	res, err := s.Health.Test(&d)
	if err != nil {
		return nil, bad("%v", err)
	}
	return res, nil
}

func (s *Server) silences(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	return s.State.Silences(), nil
}

func (s *Server) putSilence(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	var x health.Silence
	if err := decode(r, &x); err != nil {
		return nil, err
	}
	if x.Name == "" {
		return nil, bad("name is required")
	}
	if x.CreatedBy == "" {
		x.CreatedBy = id.User
	}
	out, err := s.State.PutSilence(x)
	if err == nil {
		b, _ := json.Marshal(out)
		s.audit(r, id, "silence.save", out.Name, string(b))
	}
	return out, err
}

func (s *Server) deleteSilence(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	if err := s.State.DeleteSilence(r.PathValue("id")); err != nil {
		return nil, err
	}
	s.audit(r, id, "silence.delete", r.PathValue("id"), "")
	return nil, nil
}

// ---- notifications ----

func secretKeys(typ string) map[string]bool {
	m := map[string]bool{}
	for _, t := range notify.Types {
		if t.Type == typ {
			for _, f := range t.Fields {
				if f.Secret {
					m[f.Key] = true
				}
			}
		}
	}
	return m
}

func masked(c notify.Channel) notify.Channel {
	sk := secretKeys(c.Type)
	out := c
	out.Settings = map[string]string{}
	for k, v := range c.Settings {
		if sk[k] && v != "" {
			v = "********"
		}
		out.Settings[k] = v
	}
	return out
}

// AllChannels returns config-file channels followed by UI channels.
func (s *Server) AllChannels() []notify.Channel {
	return append(append([]notify.Channel(nil), s.CfgChannels...), s.State.Channels()...)
}

func (s *Server) channels(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	var out []notify.Channel
	for _, c := range s.AllChannels() {
		out = append(out, masked(c))
	}
	return out, nil
}

func (s *Server) putChannel(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	var c notify.Channel
	if err := decode(r, &c); err != nil {
		return nil, err
	}
	if strings.HasPrefix(c.ID, "config-") {
		return nil, bad("channels from the config file can only be changed in the config file")
	}
	valid := false
	for _, t := range notify.Types {
		if t.Type == c.Type && !t.UIOnly {
			valid = true
		}
	}
	if !valid {
		return nil, bad("unsupported channel type %q", c.Type)
	}
	if c.Name == "" {
		c.Name = c.Type
	}
	out, err := s.State.PutChannel(c)
	if err != nil {
		return nil, err
	}
	s.audit(r, id, "channel.save", out.Name, out.Type)
	return masked(out), nil
}

func (s *Server) deleteChannel(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	if err := s.State.DeleteChannel(r.PathValue("id")); err != nil {
		return nil, err
	}
	s.audit(r, id, "channel.delete", r.PathValue("id"), "")
	return nil, nil
}

func (s *Server) testChannel(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	for _, c := range s.AllChannels() {
		if c.ID == r.PathValue("id") {
			if err := s.Notify.Test(c); err != nil {
				return nil, bad("delivery failed: %v", err)
			}
			return map[string]string{"result": "sent"}, nil
		}
	}
	return nil, notFound("channel")
}

// ---- dashboards ----

func (s *Server) putDashboard(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	var d state.Dashboard
	if err := decode(r, &d); err != nil {
		return nil, err
	}
	if strings.TrimSpace(d.Name) == "" {
		return nil, bad("name is required")
	}
	if d.Owner == "" {
		d.Owner = id.User
	}
	out, err := s.State.PutDashboard(d)
	if err == nil {
		s.audit(r, id, "dashboard.save", out.Name, out.ID)
	}
	return out, err
}

func (s *Server) deleteDashboard(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	if err := s.State.DeleteDashboard(r.PathValue("id")); err != nil {
		return nil, err
	}
	s.audit(r, id, "dashboard.delete", r.PathValue("id"), "")
	return nil, nil
}

// ---- functions ----

func (s *Server) functionList(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	h, err := s.host(r)
	if err != nil {
		return nil, err
	}
	raw, err := s.Router.Call(h.GUID(), "__list", nil, 15*time.Second)
	if err != nil {
		return nil, httpError{502, err.Error()}
	}
	return json.RawMessage(raw), nil
}

func (s *Server) function(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	h, err := s.host(r)
	if err != nil {
		return nil, err
	}
	args := map[string]string{}
	for k, v := range r.URL.Query() {
		if k != "host" && k != "name" && len(v) > 0 && !strings.HasPrefix(k, "__") {
			args[k] = v[0]
		}
	}
	// the node checks plugin functions' access against the caller's role
	args["__level"] = strconv.Itoa(id.Level)
	args["__user"] = id.User
	name := r.URL.Query().Get("name")
	raw, err := s.Router.Call(h.GUID(), name, args, 2*time.Minute+10*time.Second)
	if err != nil {
		return nil, httpError{502, err.Error()}
	}
	if name == "logs" || name == "systemd-journal" || strings.HasSuffix(name, ":systemd-journal") {
		s.audit(r, id, "function."+name, h.Info().Hostname, args["query"])
	}
	return json.RawMessage(raw), nil
}

func (s *Server) restartPlugin(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	name := r.PathValue("name")
	if err := s.Plugins.RestartPlugin(name); err != nil {
		return nil, bad("%s", err.Error())
	}
	s.audit(r, id, "plugin.restart", name, "")
	return nil, nil
}

// pluginConfigCommand runs a dynamic configuration command (enable, disable,
// restart, get, schema, ...) on a collector job or module of a plugin.
func (s *Server) pluginConfigCommand(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	cfgID, cmd := r.URL.Query().Get("id"), r.URL.Query().Get("cmd")
	if cfgID == "" || cmd == "" || strings.ContainsAny(cfgID+cmd, " \t\n\"'") {
		return nil, bad("id and cmd are required")
	}
	var payload []byte
	if r.ContentLength > 0 {
		b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return nil, bad("%s", err.Error())
		}
		if !json.Valid(b) {
			return nil, bad("the payload must be JSON")
		}
		payload = b
	}
	var extra []string
	if name := r.URL.Query().Get("name"); name != "" {
		extra = append(extra, name)
	}
	res, err := s.Plugins.ConfigCommand(cfgID, cmd, payload, "role=admin,user="+id.User, extra...)
	if err != nil {
		return nil, bad("%s", err.Error())
	}
	if cmd != "get" && cmd != "schema" && cmd != "userconfig" && cmd != "test" {
		s.audit(r, id, "plugin.config."+cmd, cfgID, r.URL.Query().Get("name"))
	}
	out := map[string]any{"status": res.Code, "content_type": res.ContentType}
	if json.Valid(res.Body) {
		out["body"] = json.RawMessage(res.Body)
	} else {
		out["body"] = string(res.Body)
	}
	return out, nil
}

// LocalFunctions returns the function runner of this node: the built-in
// functions, plus the functions registered by external plugins.
func LocalFunctions(pm *plugind.Manager, localGUID string) func(string, map[string]string) (any, error) {
	return func(name string, args map[string]string) (any, error) {
		level, _ := strconv.Atoi(args["__level"])
		if level == 0 {
			level = auth.RoleViewer
		}
		user, host := args["__user"], args["__host"]
		for k := range args {
			if strings.HasPrefix(k, "__") {
				delete(args, k)
			}
		}
		// a virtual node has only the functions its plugin registered on it:
		// the built-in ones would describe this machine, not that node
		virtual := host != "" && host != localGUID
		if name == "__list" {
			return functionCatalog(pm, host, virtual), nil
		}
		if functions.IsBuiltin(name) && !virtual {
			return functions.Run(name, args)
		}
		if pm == nil {
			return nil, fmt.Errorf("unknown function %q", name)
		}
		return runPluginFunction(pm, host, virtual, name, args, level, user)
	}
}

// functionCatalog lists the functions of a node: the built-in ones (not on
// virtual nodes) and those plugins registered on it. A plugin function whose
// name a built-in one already uses is listed as "plugin:name".
func functionCatalog(pm *plugind.Manager, host string, virtual bool) []functions.Info {
	out := []functions.Info{}
	if !virtual {
		out = functions.List()
	}
	for i := range out {
		out[i].Source = "built-in"
		out[i].MinRole = "viewer"
		switch out[i].Name {
		case "processes", "network-connections":
			out[i].Refresh = 5
		case "systemd-services", "mount-points":
			out[i].Refresh = 15
		}
	}
	if pm == nil {
		return out
	}
	for _, f := range pm.FunctionsOn(host) {
		name := f.Name
		if functions.IsBuiltin(name) && !virtual {
			name = f.Plugin + ":" + name
		}
		refresh := 0
		if strings.Contains(f.Tags, "top") {
			refresh = 10
		}
		tags := f.Tags
		if functions.IsLogsFunction(f.Name, tags) && !strings.Contains(tags, "logs") {
			tags = strings.TrimPrefix(tags+",logs", ",")
		}
		out = append(out, functions.Info{Name: name, Title: functionTitle(f.Name), Description: f.Help, Source: f.Plugin + ".plugin",
			Tags: tags, MinRole: roleName(f.MinLevel), Refresh: refresh})
	}
	return out
}

func roleName(level int) string {
	switch {
	case level >= auth.RoleAdmin:
		return "admin"
	case level >= auth.RoleManager:
		return "manager"
	}
	return "viewer"
}

// functionTitle makes "mysql:top-queries" read "MySQL: top queries".
func functionTitle(name string) string {
	mod, rest, ok := strings.Cut(name, ":")
	human := func(s string) string {
		s = strings.NewReplacer("-", " ", "_", " ").Replace(s)
		if s == "" {
			return s
		}
		return strings.ToUpper(s[:1]) + s[1:]
	}
	if !ok {
		return human(name)
	}
	return model.SectionForContext(mod) + ": " + strings.ToLower(human(rest)[:1]) + human(rest)[1:]
}

func runPluginFunction(pm *plugind.Manager, host string, virtual bool, name string, args map[string]string, level int, user string) (any, error) {
	fname := name
	if !pm.HasFunction(host, fname) && !virtual {
		if _, rest, ok := strings.Cut(name, ":"); ok && functions.IsBuiltin(rest) {
			fname = rest
		}
	}
	who := "role=" + roleName(level)
	if user != "" {
		who += ",user=" + user
	}
	tags := ""
	for _, f := range pm.FunctionsOn(host) {
		if f.Name == fname {
			tags = f.Tags
		}
	}
	isLogs := functions.IsLogsFunction(fname, tags)
	if src, ok := args["source"]; ok && isLogs {
		// Netdata's log explorers name their sources parameter __logs_sources
		delete(args, "source")
		args["__logs_sources"] = src
	}
	res, err := pm.CallFunction(host, fname, args, level, who)
	if err != nil {
		if errors.Is(err, plugind.ErrNoFunction) {
			return nil, fmt.Errorf("unknown function %q", name)
		}
		return nil, err
	}
	t, convErr := functions.FromNetdata(name, res.Code, res.ContentType, res.Body)
	if convErr != nil && len(args) == 0 {
		// the function may need parameters: ask for them and use their defaults
		info, err := pm.CallFunction(host, fname, map[string]string{"info": ""}, level, who)
		if err == nil {
			if sel := functions.RequiredSelectors(info.Body); len(sel) > 0 {
				args = functions.DefaultArgs(sel)
				if res2, err := pm.CallFunction(host, fname, args, level, who); err == nil {
					t, convErr = functions.FromNetdata(name, res2.Code, res2.ContentType, res2.Body)
					if t != nil && len(t.Selectors) == 0 {
						t.Selectors = sel
					}
				}
			}
		}
	}
	if convErr != nil {
		return nil, convErr
	}
	for i := range t.Selectors {
		if v, ok := args[t.Selectors[i].ID]; ok {
			t.Selectors[i].Selected = v
		}
	}
	if t.Logs == nil || !isLogs {
		t.Title = functionTitle(fname)
	}
	if t.Logs != nil && t.Logs.Source == "" {
		t.Logs.Source = args["__logs_sources"]
	}
	t.Source = "plugin"
	t.Updated = time.Now().Unix()
	return t, nil
}

// ---- users & tokens ----

func (s *Server) users(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	var out []state.User
	for _, u := range s.State.Users() {
		u.Hash, u.Salt = "", ""
		out = append(out, u)
	}
	return out, nil
}

var validRoles = map[string]bool{"admin": true, "manager": true, "viewer": true}

func (s *Server) putUser(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	var req struct {
		Username string `json:"username"`
		Role     string `json:"role"`
		Password string `json:"password"`
		Disabled bool   `json:"disabled"`
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if req.Username == "" || !validRoles[req.Role] {
		return nil, bad("username and a valid role (admin, manager, viewer) are required")
	}
	existing, exists := s.State.User(req.Username)
	if !exists && len(req.Password) < 8 {
		return nil, bad("password must be at least 8 characters")
	}
	if req.Username == id.User && (req.Role != "admin" || req.Disabled) {
		return nil, bad("you cannot demote or disable yourself")
	}
	u := state.User{Username: req.Username, Role: req.Role, Disabled: req.Disabled}
	if exists {
		u.Hash, u.Salt = existing.Hash, existing.Salt
	}
	if req.Password != "" {
		if len(req.Password) < 8 {
			return nil, bad("password must be at least 8 characters")
		}
		u.Hash, u.Salt = auth.HashPassword(req.Password)
	}
	if err := s.State.PutUser(u); err != nil {
		return nil, err
	}
	if req.Disabled || req.Password != "" {
		s.Auth.DropUserSessions(req.Username)
	}
	s.audit(r, id, "user.save", req.Username, "role="+req.Role)
	u.Hash, u.Salt = "", ""
	return u, nil
}

func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	name := r.PathValue("name")
	if name == id.User {
		return nil, bad("you cannot delete yourself")
	}
	if err := s.State.DeleteUser(name); err != nil {
		return nil, err
	}
	s.Auth.DropUserSessions(name)
	s.audit(r, id, "user.delete", name, "")
	return nil, nil
}

func (s *Server) tokens(w http.ResponseWriter, r *http.Request, _ auth.Identity) (any, error) {
	var out []state.Token
	for _, t := range s.State.Tokens() {
		t.Hash = ""
		out = append(out, t)
	}
	return out, nil
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	var req struct{ Name, Role string }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if req.Name == "" || !validRoles[req.Role] {
		return nil, bad("name and a valid role are required")
	}
	secret, t, err := s.Auth.CreateToken(req.Name, req.Role, id.User)
	if err != nil {
		return nil, err
	}
	s.audit(r, id, "token.create", req.Name, "role="+req.Role)
	t.Hash = ""
	return map[string]any{"token": t, "secret": secret}, nil
}

func (s *Server) deleteToken(w http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	if err := s.State.DeleteToken(r.PathValue("id")); err != nil {
		return nil, err
	}
	s.audit(r, id, "token.delete", r.PathValue("id"), "")
	return nil, nil
}

var _ sync.Mutex
