package ai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Settings configure the assistant. They come from vitals.yaml and can be
// changed by administrators in the dashboard.
type Settings struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Provider is "anthropic" (Claude) or "openai-compatible" (Ollama,
	// llama.cpp, vLLM, LocalAI or any server with that API).
	Provider  string `yaml:"provider" json:"provider"`
	Model     string `yaml:"model" json:"model"`
	APIKey    string `yaml:"api_key" json:"api_key,omitempty"`
	BaseURL   string `yaml:"base_url" json:"base_url,omitempty"`
	Effort    string `yaml:"effort" json:"effort,omitempty"` // Claude: low|medium|high|xhigh|max
	MaxTokens int    `yaml:"max_tokens" json:"max_tokens,omitempty"`
	MaxSteps  int    `yaml:"max_steps" json:"max_steps,omitempty"` // tool rounds per answer
	// MinRole is the lowest dashboard role that may use the assistant: viewer, manager or admin.
	MinRole string `yaml:"min_role" json:"min_role,omitempty"`
	// Functions lets the assistant run live functions (processes, connections, logs...) with the asking user's permissions.
	Functions bool `yaml:"functions" json:"functions"`
	// DailyTokens caps the tokens used per day across all users (0 = no cap).
	DailyTokens int64 `yaml:"daily_tokens" json:"daily_tokens,omitempty"`
}

// Defaults returns the default settings.
func Defaults() Settings {
	return Settings{Enabled: true, Provider: "anthropic", Model: DefaultClaudeModel, Effort: "high", MaxTokens: 32000, MaxSteps: 40, MinRole: "viewer", Functions: true}
}

// Event is streamed to the dashboard while the assistant works.
type Event struct {
	Type         string          `json:"type"` // start, text, thinking, tool_pending, tool_start, tool_end, notice, error, done
	Text         string          `json:"text,omitempty"`
	ID           string          `json:"id,omitempty"`
	Tool         string          `json:"tool,omitempty"`
	Input        json.RawMessage `json:"input,omitempty"`
	Result       string          `json:"result,omitempty"`
	IsError      bool            `json:"is_error,omitempty"`
	Conversation *Conversation   `json:"conversation,omitempty"`
}

// Step is one tool call.
type Step struct {
	ID      string          `json:"id"`
	Tool    string          `json:"tool"`
	Input   json.RawMessage `json:"input,omitempty"`
	IsError bool            `json:"is_error,omitempty"`
	Summary string          `json:"summary"`
	Bytes   int             `json:"bytes"`
}

// Usage counts tokens.
type Usage struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	CacheRead int64 `json:"cache_read,omitempty"`
}

// Turn is one message of a conversation as the dashboard shows it.
type Turn struct {
	Role     string `json:"role"` // user | assistant
	Text     string `json:"text"`
	Thinking string `json:"thinking,omitempty"`
	Steps    []Step `json:"steps,omitempty"`
	Time     int64  `json:"time"`
	Model    string `json:"model,omitempty"`
	Usage    Usage  `json:"usage"`
	Notice   string `json:"notice,omitempty"`
	Error    string `json:"error,omitempty"`
}

// Conversation is a saved chat (or report).
type Conversation struct {
	ID       string          `json:"id"`
	User     string          `json:"user"`
	Title    string          `json:"title"`
	Kind     string          `json:"kind"` // chat | report
	Report   string          `json:"report,omitempty"`
	Created  int64           `json:"created"`
	Updated  int64           `json:"updated"`
	Provider string          `json:"provider"`
	Model    string          `json:"model"`
	Turns    []Turn          `json:"turns"`
	Usage    Usage           `json:"usage"`
	State    json.RawMessage `json:"state,omitempty"` // the provider's history
}

// Summary returns the conversation without its turns and state.
func (c *Conversation) Summary() *Conversation {
	s := *c
	s.Turns, s.State = nil, nil
	return &s
}

// ToolFunc runs a tool for a provider.
type ToolFunc func(ctx context.Context, name string, input []byte) (string, bool)

// Provider is a language model backend.
type Provider interface {
	Name() string
	Model() string
	// Turn adds the user's message to the conversation's history (state),
	// runs the tool loop and returns the new history and the answer.
	Turn(ctx context.Context, convID string, state json.RawMessage, system, user string, tools []*Tool, call ToolFunc, emit func(Event)) (json.RawMessage, Turn, error)
}

// Store keeps conversations as JSON files.
type Store struct {
	dir string
	mu  sync.Mutex
}

// NewStore opens the conversation directory.
func NewStore(dir string) *Store {
	os.MkdirAll(dir, 0o700)
	return &Store{dir: dir}
}

func newID() string {
	b := make([]byte, 9)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'f' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// Get loads a conversation.
func (s *Store) Get(id string) (*Conversation, error) {
	if !validID(id) {
		return nil, os.ErrNotExist
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := os.ReadFile(filepath.Join(s.dir, id+".json"))
	if err != nil {
		return nil, err
	}
	var c Conversation
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// Put saves a conversation.
func (s *Store) Put(c *Conversation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, c.ID+".json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, c.ID+".json"))
}

// Delete removes a conversation.
func (s *Store) Delete(id string) error {
	if !validID(id) {
		return os.ErrNotExist
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return os.Remove(filepath.Join(s.dir, id+".json"))
}

// List returns conversation summaries, newest first. filter may be nil.
func (s *Store) List(filter func(*Conversation) bool) []*Conversation {
	files, _ := filepath.Glob(filepath.Join(s.dir, "*.json"))
	var out []*Conversation
	for _, f := range files {
		c, err := s.Get(strings.TrimSuffix(filepath.Base(f), ".json"))
		if err != nil || (filter != nil && !filter(c)) {
			continue
		}
		out = append(out, c.Summary())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated > out[j].Updated })
	return out
}

// Assistant answers questions about the monitored infrastructure.
type Assistant struct {
	Tools *Toolbox
	Store *Store

	mu       sync.Mutex
	settings Settings
	provider Provider
	busy     map[string]bool
	day      string
	used     int64
}

// New creates the assistant.
func New(tb *Toolbox, store *Store, s Settings) *Assistant {
	a := &Assistant{Tools: tb, Store: store, busy: map[string]bool{}}
	a.Configure(s)
	return a
}

// Configure applies new settings.
func (a *Assistant) Configure(s Settings) {
	var p Provider
	switch s.Provider {
	case "openai-compatible", "openai", "ollama":
		s.Provider = "openai-compatible"
		p = newCompat(s)
	default:
		s.Provider = "anthropic"
		if s.APIKey == "" {
			s.APIKey = os.Getenv("ANTHROPIC_API_KEY")
		}
		p = newClaude(s)
	}
	a.mu.Lock()
	a.settings, a.provider = s, p
	a.mu.Unlock()
}

// Settings returns the active settings.
func (a *Assistant) Settings() Settings {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.settings
}

// Ready reports whether the assistant can answer, and why not.
func (a *Assistant) Ready() (bool, string) {
	s := a.Settings()
	if !s.Enabled {
		return false, "The AI assistant is turned off."
	}
	if s.Provider == "anthropic" && s.APIKey == "" {
		return false, "No Anthropic API key is configured: add one in Settings → AI, set ai.api_key in vitals.yaml or ANTHROPIC_API_KEY in the environment, or use a local model through an OpenAI-compatible server."
	}
	if s.Provider == "openai-compatible" && s.Model == "" {
		return false, "Choose the model your OpenAI-compatible server should run in Settings → AI."
	}
	return true, ""
}

// Busy reports whether a conversation is being answered.
func (a *Assistant) Busy(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.busy[id]
}

// Request is a question from the dashboard.
type Request struct {
	Conversation string `json:"conversation,omitempty"` // continue this conversation
	Message      string `json:"message"`
	// Optional dashboard context.
	Node   string `json:"node,omitempty"`
	Alert  string `json:"alert,omitempty"` // alert instance id
	Chart  string `json:"chart,omitempty"`
	After  int64  `json:"after,omitempty"`
	Before int64  `json:"before,omitempty"`
	Kind   string `json:"-"` // chat | report
	Report string `json:"-"`
	Title  string `json:"-"`
}

func (a *Assistant) budget(n int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	today := time.Now().UTC().Format("2006-01-02")
	if a.day != today {
		a.day, a.used = today, 0
	}
	a.used += n
	return a.settings.DailyTokens <= 0 || a.used <= a.settings.DailyTokens
}

// Ask runs one turn. emit receives progress events; the updated conversation
// is returned (and saved) even when the turn fails part-way.
func (a *Assistant) Ask(ctx context.Context, c Caller, req Request, emit func(Event)) (*Conversation, error) {
	if ok, why := a.Ready(); !ok {
		return nil, fmt.Errorf("%s", why)
	}
	if !a.budget(0) {
		return nil, fmt.Errorf("the daily AI token budget is used up")
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		return nil, fmt.Errorf("the message is empty")
	}
	if len(msg) > 20000 {
		return nil, fmt.Errorf("the message is too long")
	}
	a.mu.Lock()
	s, p := a.settings, a.provider
	a.mu.Unlock()
	if !s.Functions {
		c.CallFunction = nil
	}
	now := time.Now().Unix()
	var conv *Conversation
	if req.Conversation != "" {
		var err error
		if conv, err = a.Store.Get(req.Conversation); err != nil || (conv.User != c.User && conv.User != SharedUser) {
			return nil, fmt.Errorf("conversation not found")
		}
		if conv.User != c.User {
			// a follow-up on a shared report continues in the caller's own copy
			conv.ID, conv.User, conv.Created = newID(), c.User, now
			conv.Title = strings.TrimSuffix(conv.Title, " (follow-up)") + " (follow-up)"
		}
		if conv.Provider != p.Name() {
			conv.State = nil // another backend cannot read this history: start over from the transcript
		}
	} else {
		title := req.Title
		if title == "" {
			title = msg
			if i := strings.IndexAny(title, "\n"); i > 0 {
				title = title[:i]
			}
			if len([]rune(title)) > 80 {
				title = string([]rune(title)[:77]) + "…"
			}
		}
		kind := req.Kind
		if kind == "" {
			kind = "chat"
		}
		conv = &Conversation{ID: newID(), User: c.User, Title: title, Kind: kind, Report: req.Report, Created: now}
	}
	a.mu.Lock()
	if a.busy[conv.ID] {
		a.mu.Unlock()
		return nil, fmt.Errorf("this conversation is already answering")
	}
	a.busy[conv.ID] = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.busy, conv.ID)
		a.mu.Unlock()
	}()

	userText := a.preface(req, conv) + msg
	conv.Turns = append(conv.Turns, Turn{Role: "user", Text: msg, Time: now})
	conv.Provider, conv.Model = p.Name(), p.Model()
	if conv.Updated == 0 {
		conv.Updated = now
	}
	// save the question now, so the conversation exists while it is answered
	if err := a.Store.Put(conv); err != nil {
		return nil, err
	}
	emit(Event{Type: "start", Conversation: conv.Summary()})
	tools := a.Tools.Tools(c)
	call := func(ctx context.Context, name string, input []byte) (string, bool) {
		return a.Tools.Call(ctx, c, name, input)
	}
	state, turn, err := p.Turn(ctx, conv.ID, conv.State, SystemPrompt, userText, tools, call, emit)
	turn.Time = time.Now().Unix()
	if err != nil {
		turn.Error = err.Error()
	}
	conv.State = state
	conv.Turns = append(conv.Turns, turn)
	conv.Usage.Input += turn.Usage.Input
	conv.Usage.Output += turn.Usage.Output
	conv.Usage.CacheRead += turn.Usage.CacheRead
	conv.Updated = turn.Time
	a.budget(turn.Usage.Input + turn.Usage.Output)
	if perr := a.Store.Put(conv); perr != nil && err == nil {
		err = perr
	}
	return conv, err
}

// preface adds the dashboard context and the time to the user's message.
func (a *Assistant) preface(req Request, conv *Conversation) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Current time: %s UTC]\n", time.Now().UTC().Format("2006-01-02 15:04:05"))
	if req.Node != "" {
		if h := a.Tools.E.Host(req.Node); h != nil {
			fmt.Fprintf(&b, "[The user is looking at node %s]\n", h.Info().Hostname)
		}
	}
	if req.Chart != "" {
		fmt.Fprintf(&b, "[Chart in view: %s]\n", req.Chart)
	}
	if req.After != 0 || req.Before != 0 {
		after, before := req.After, req.Before
		if after <= 0 || before <= 0 {
			now := time.Now().Unix()
			if before <= 0 {
				before = now + before
			}
			if after <= 0 {
				after = before + after
			}
		}
		fmt.Fprintf(&b, "[Time window selected: %s to %s UTC]\n", time.Unix(after, 0).UTC().Format("2006-01-02 15:04:05"), time.Unix(before, 0).UTC().Format("2006-01-02 15:04:05"))
	}
	if req.Alert != "" {
		for _, v := range a.Tools.H.Instances("", false) {
			if v.ID == req.Alert {
				val := "no value"
				if v.Value != nil {
					val = fmt.Sprintf("%g %s", *v.Value, v.Units)
				}
				fmt.Fprintf(&b, "[About alert %s on node %s, chart %s (context %s): status %s since %s, value %s. %s]\n",
					v.Name, v.Hostname, v.Chart, v.Context, v.Status, iso(v.LastStatusChange), val, v.Summary)
			}
		}
	}
	if len(conv.State) == 0 && len(conv.Turns) > 1 {
		// the history could not be kept (another backend): replay the transcript as text
		b.WriteString("[Earlier in this conversation:\n")
		for _, t := range conv.Turns[:len(conv.Turns)-1] {
			txt := t.Text
			if len(txt) > 4000 {
				txt = txt[:4000] + "…"
			}
			fmt.Fprintf(&b, "%s: %s\n", t.Role, txt)
		}
		b.WriteString("]\n")
	}
	b.WriteString("\n")
	return b.String()
}

// SystemPrompt guides the model. It does not change between requests, so it
// is cached together with the tool definitions.
const SystemPrompt = `You are the troubleshooting assistant built into Vitals, a self-hosted infrastructure monitoring system (agent, time-series database, alerts, machine-learning anomaly detection). You help operators understand what is happening on their nodes, find root causes and decide what to do.

How Vitals data is organized:
- Nodes: this agent, its streaming children and virtual nodes (devices reported by collectors).
- Metrics are charts. Charts of the same kind share a context (system.cpu, disk.io, net.net, mem.available, mysql.queries...). Each chart has dimensions (e.g. system.cpu: user, system, iowait...). Units are given per chart.
- Every sample is checked by per-metric ML models; the anomaly rate is the percentage of anomalous samples. A sustained anomaly rate above a few percent is unusual; short bursts are common.
- Alerts are evaluated per chart: CLEAR, WARNING, CRITICAL, UNDEFINED (no data or not computable). The alert log has every status change.
- Functions are live views on a node: processes, network connections, logs, systemd units, mounts, collector functions.

How to work:
- Investigate with the tools before you conclude. Start broad (raised alerts, anomalies, node list), then drill into the specific metrics and time windows. Prefer a few well-chosen queries over many.
- Ground every claim in data you read: name the node, metric, values, units and times. Never invent metrics, values or nodes. If something is not monitored, say so and suggest what to collect.
- Time arguments accept negative seconds relative to now (-3600 = an hour ago) or unix timestamps. Report times in UTC.
- When asked about an incident, look at what changed: correlate_metrics and find_anomalies over the incident window, the alert history, and resource saturation (CPU, memory pressure, disk I/O and space, network errors, process tables).
- When CPU, disk I/O, memory or swap is high, find out which processes and containers cause it; do not stop at the symptom. Run the processes function sorted by the resource ('cpu', 'read', 'write', 'rss', 'swap'): the top rows are the consumers, with their container, and totals_all_rows shows how much of the node total they account for. For history, query the apps.* charts (per application group) and the cgroup.* charts (per container). The kernel's own disk I/O (swap, RAID resync or check, filesystem journal) is not charged to any process: compare the process totals with the disk charts.
- GPU work is not CPU time: a process's CPU column counts only its CPU. The processes function shows each process's GPU use when it has a GPU open: gpu is the busy percentage of its busiest GPU engine (100 = one engine busy all the time) and gpu_engines lists them (render: 3D and compute; video: hardware decode and encode; video-enhance: scaling and colour conversion; copy: memory transfers). History: the GPUs section (intelgpu.busy, intelgpu.frequency, amdgpu.*, gpu.engine_utilization per card, gpu.container_utilization per container) and apps.gpu per application group. A video app (Frigate, Plex, Jellyfin, ffmpeg...) with high CPU and an idle video engine decodes or encodes in software: its hardware acceleration is off or failing. gpu_engines "open (no usage stats)" means the kernel does not report per-process GPU time (i915 before Linux 5.19); the card's busy chart still works.
- Distinguish symptoms from causes, and say how confident you are.
- Finish with concrete next steps: commands to run, settings to change, alert thresholds to adjust, what to watch.
- Be concise. Use Markdown: short paragraphs, bullet lists, tables for comparisons, code blocks for commands. Answer in the language of the question.
- The tools are read-only. You cannot change the system; give the user the commands instead.`
