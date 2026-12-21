// Package ai is Vitals' troubleshooting assistant: a set of read-only tools
// over the monitoring data (nodes, metrics, alerts, anomalies, correlations,
// functions), an agent loop that lets a language model use them, saved
// conversations and reports. The same tools are served to external AI
// clients over MCP.
package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"vitals/internal/engine"
	"vitals/internal/health"
)

// Caller is the person (or token) on whose behalf tools run.
type Caller struct {
	User string
	// CallFunction runs a function on a node with the caller's permissions
	// (raw JSON result). Nil hides the function tools.
	CallFunction func(ctx context.Context, host, name string, args map[string]string) ([]byte, error)
}

// Tool is one capability offered to the model.
type Tool struct {
	Name        string
	Description string
	Properties  map[string]any
	Required    []string
	needsFn     bool
	run         func(ctx context.Context, tb *Toolbox, c Caller, in args) (any, error)
}

// Schema returns the tool's JSON input schema.
func (t *Tool) Schema() map[string]any {
	s := map[string]any{"type": "object", "properties": t.Properties, "additionalProperties": false}
	if len(t.Required) > 0 {
		s["required"] = t.Required
	}
	return s
}

// Toolbox holds the data sources the tools read.
type Toolbox struct {
	E     *engine.Engine
	H     *health.Engine
	tools []*Tool
}

// MaxResult caps a tool result, in bytes.
const MaxResult = 24000

// NewToolbox builds the tool set.
func NewToolbox(e *engine.Engine, h *health.Engine) *Toolbox {
	tb := &Toolbox{E: e, H: h}
	tb.tools = allTools()
	return tb
}

// Tools returns the tools available to c, in a stable order.
func (tb *Toolbox) Tools(c Caller) []*Tool {
	var out []*Tool
	for _, t := range tb.tools {
		if t.needsFn && c.CallFunction == nil {
			continue
		}
		out = append(out, t)
	}
	return out
}

// Call validates the input and runs a tool. The result is JSON text; isErr
// marks failures the model should see as errors.
func (tb *Toolbox) Call(ctx context.Context, c Caller, name string, input []byte) (result string, isErr bool) {
	var tool *Tool
	for _, t := range tb.Tools(c) {
		if t.Name == name {
			tool = t
		}
	}
	if tool == nil {
		return errJSON("UNKNOWN_TOOL", "no tool named "+name), true
	}
	in := args{}
	if len(strings.TrimSpace(string(input))) > 0 {
		if err := json.Unmarshal(input, &in.m); err != nil {
			return errJSON("INVALID_JSON", "the tool input is not a JSON object: "+err.Error()), true
		}
	}
	if in.m == nil {
		in.m = map[string]any{}
	}
	if err := validate(tool, in.m); err != nil {
		return errJSON("INVALID_INPUT", err.Error()), true
	}
	v, err := tool.run(ctx, tb, c, in)
	if err != nil {
		return errJSON("TOOL_ERROR", err.Error()), true
	}
	b, err := json.Marshal(v)
	if err != nil {
		return errJSON("TOOL_ERROR", err.Error()), true
	}
	if len(b) > MaxResult {
		cut := string(b[:MaxResult])
		b, _ = json.Marshal(map[string]any{"truncated": true, "note": "the result was cut to fit; narrow the query (node, time range, dimensions, limit) for the rest", "partial": cut})
	}
	return string(b), false
}

func errJSON(code, msg string) string {
	b, _ := json.Marshal(map[string]string{code: msg})
	return string(b)
}

// validate checks an input object against the tool's schema: required
// properties, no unknown properties, JSON types and enums.
func validate(t *Tool, m map[string]any) error {
	for _, r := range t.Required {
		if _, ok := m[r]; !ok {
			return fmt.Errorf("missing required property %q", r)
		}
	}
	for k, v := range m {
		p, ok := t.Properties[k].(map[string]any)
		if !ok {
			return fmt.Errorf("unknown property %q", k)
		}
		if v == nil {
			continue
		}
		if err := checkType(k, p, v); err != nil {
			return err
		}
	}
	return nil
}

func checkType(k string, p map[string]any, v any) error {
	typ, _ := p["type"].(string)
	switch typ {
	case "string":
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("%s must be a string", k)
		}
		if enum, ok := p["enum"].([]string); ok {
			for _, e := range enum {
				if e == s {
					return nil
				}
			}
			return fmt.Errorf("%s must be one of %s", k, strings.Join(enum, ", "))
		}
	case "integer":
		f, ok := v.(float64)
		if !ok || f != math.Trunc(f) {
			return fmt.Errorf("%s must be an integer", k)
		}
	case "number":
		if _, ok := v.(float64); !ok {
			return fmt.Errorf("%s must be a number", k)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("%s must be a boolean", k)
		}
	case "array":
		a, ok := v.([]any)
		if !ok {
			return fmt.Errorf("%s must be an array", k)
		}
		if it, ok := p["items"].(map[string]any); ok {
			for i, x := range a {
				if err := checkType(fmt.Sprintf("%s[%d]", k, i), it, x); err != nil {
					return err
				}
			}
		}
	case "object":
		o, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s must be an object", k)
		}
		for kk, x := range o {
			if _, ok := x.(string); !ok {
				return fmt.Errorf("%s.%s must be a string", k, kk)
			}
		}
	}
	return nil
}

// args reads validated tool inputs.
type args struct{ m map[string]any }

func (a args) str(k string) string {
	s, _ := a.m[k].(string)
	return strings.TrimSpace(s)
}

func (a args) num(k string, def int64) int64 {
	if f, ok := a.m[k].(float64); ok {
		return int64(f)
	}
	return def
}

func (a args) strs(k string) []string {
	var out []string
	if l, ok := a.m[k].([]any); ok {
		for _, x := range l {
			if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

func (a args) obj(k string) map[string]string {
	out := map[string]string{}
	if o, ok := a.m[k].(map[string]any); ok {
		for kk, v := range o {
			if s, ok := v.(string); ok {
				out[kk] = s
			}
		}
	}
	return out
}

// window resolves after/before (unix seconds, or <= 0 for seconds relative to now).
func (a args) window(defAfter int64) (int64, int64) {
	return engine.ResolveTimes(a.num("after", defAfter), a.num("before", 0), 0)
}

// num is a float rounded for compact JSON; NaN and Inf become null.
type num float64

func (n num) MarshalJSON() ([]byte, error) {
	f := float64(n)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return []byte("null"), nil
	}
	return []byte(strconv.FormatFloat(f, 'g', 5, 64)), nil
}

func iso(t int64) string {
	if t <= 0 {
		return ""
	}
	return time.Unix(t, 0).UTC().Format(time.RFC3339)
}

func (tb *Toolbox) host(node string) (*engine.Host, error) {
	if node == "" {
		return tb.E.Local(), nil
	}
	h := tb.E.Host(node)
	if h == nil {
		return nil, fmt.Errorf("no node %q; list_nodes shows the node names", node)
	}
	return h, nil
}

func (tb *Toolbox) hostGUIDs(node string) ([]string, error) {
	if node == "" {
		return nil, nil
	}
	h, err := tb.host(node)
	if err != nil {
		return nil, err
	}
	return []string{h.GUID()}, nil
}

func (tb *Toolbox) hostname(guid string) string {
	if h := tb.E.Host(guid); h != nil {
		return h.Info().Hostname
	}
	return guid
}

var (
	pNode   = map[string]any{"type": "string", "description": "Node hostname or id (see list_nodes). Omit for all nodes where that makes sense, or this agent's own node."}
	pAfter  = map[string]any{"type": "integer", "description": "Window start: unix seconds, or a negative number of seconds relative to now (e.g. -3600 for an hour ago)."}
	pBefore = map[string]any{"type": "integer", "description": "Window end: unix seconds, or 0/negative seconds relative to now. Default now."}
	pLimit  = map[string]any{"type": "integer", "description": "Maximum number of results."}
)

func allTools() []*Tool {
	return []*Tool{
		{
			Name:        "list_nodes",
			Description: "List the monitored nodes (this agent, its streaming children and virtual nodes) with their status, operating system, hardware, labels, number of charts and raised alerts. Start here to learn the infrastructure.",
			Properties:  map[string]any{},
			run:         listNodes,
		},
		{
			Name: "search_metrics",
			Description: "Find metrics (charts) by keywords matched against chart ids, contexts, titles, families, units and dimension names, e.g. 'disk io', 'memory', 'mysql queries', 'tcp retransmits'. " +
				"Returns contexts with their nodes, chart instances and dimensions; use them with query_metric.",
			Properties: map[string]any{
				"query": map[string]any{"type": "string", "description": "Keywords; empty lists the most common contexts."},
				"node":  pNode,
				"limit": pLimit,
			},
			run: searchMetrics,
		},
		{
			Name: "query_metric",
			Description: "Read a metric over a time window. Give a context (all its charts, aggregated per dimension, node or instance) or one chart id. " +
				"Returns per series min/avg/max/first/last, the linear trend per day, the average anomaly rate (percentage of anomalous samples per the ML models) and evenly spaced points. " +
				"Long windows (days, weeks) are served from downsampled tiers.",
			Properties: map[string]any{
				"context":    map[string]any{"type": "string", "description": "Context, e.g. system.cpu, disk.io, net.net."},
				"chart":      map[string]any{"type": "string", "description": "A chart id, e.g. disk_space._ or net.eth0 (instead of context)."},
				"node":       pNode,
				"after":      pAfter,
				"before":     pBefore,
				"dimensions": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Only these dimensions (names)."},
				"group_by":   map[string]any{"type": "string", "enum": []string{"dimension", "node", "instance", "node-dimension"}, "description": "How a context's series are split (default dimension)."},
				"points":     map[string]any{"type": "integer", "description": "Number of points per series (default 24, max 120)."},
			},
			run: queryMetric,
		},
		{
			Name:        "get_alerts",
			Description: "Current alerts: by default the raised ones (WARNING and CRITICAL) on all nodes, with value, thresholds, description and since when.",
			Properties: map[string]any{
				"node":    pNode,
				"status":  map[string]any{"type": "string", "enum": []string{"raised", "all", "critical", "warning", "clear", "undefined"}, "description": "Which alerts (default raised)."},
				"name":    map[string]any{"type": "string", "description": "Only alerts with this name."},
				"context": map[string]any{"type": "string", "description": "Only alerts on this context."},
				"limit":   pLimit,
			},
			run: getAlerts,
		},
		{
			Name:        "get_alert_history",
			Description: "Alert status changes (the alert log) in a time window: when alerts were raised, escalated and recovered, newest first.",
			Properties: map[string]any{
				"node":   pNode,
				"after":  pAfter,
				"before": pBefore,
				"name":   map[string]any{"type": "string", "description": "Only this alert."},
				"limit":  pLimit,
			},
			run: alertHistory,
		},
		{
			Name:        "get_alert_definition",
			Description: "The configuration of an alert by name: what it looks up, its warning and critical conditions, delays, description and where it is defined.",
			Properties:  map[string]any{"name": map[string]any{"type": "string", "description": "Alert name."}},
			Required:    []string{"name"},
			run:         alertDefinition,
		},
		{
			Name: "find_anomalies",
			Description: "Rank the metrics with the highest anomaly rate (share of samples the ML models flagged as anomalous) in a time window, across nodes. " +
				"Use it to find what behaved unusually around an incident.",
			Properties: map[string]any{"node": pNode, "after": pAfter, "before": pBefore, "limit": pLimit},
			run:        findAnomalies,
		},
		{
			Name: "correlate_metrics",
			Description: "Metric correlations: rank the metrics that changed the most in a highlighted window compared with a baseline window before it. " +
				"Use it to find which metrics moved together with a spike or drop.",
			Properties: map[string]any{
				"node":            pNode,
				"after":           pAfter,
				"before":          pBefore,
				"baseline_after":  map[string]any{"type": "integer", "description": "Baseline start (unix seconds or relative); default four times the window, ending where the window starts."},
				"baseline_before": map[string]any{"type": "integer", "description": "Baseline end."},
				"method":          map[string]any{"type": "string", "enum": []string{"ks2", "volume"}, "description": "ks2 compares distributions (default), volume compares averages."},
				"source":          map[string]any{"type": "string", "enum": []string{"values", "anomaly"}, "description": "Correlate the values (default) or the anomaly rates."},
				"limit":           pLimit,
			},
			run: correlateMetrics,
		},
		{
			Name:        "list_functions",
			Description: "List the live functions a node offers (processes, network connections, logs, systemd units, mounts, block devices and collector functions such as database top queries).",
			Properties:  map[string]any{"node": pNode},
			needsFn:     true,
			run:         listFunctions,
		},
		{
			Name: "run_function",
			Description: "Run a live function on a node and read its table, e.g. 'processes' (every process with CPU, memory, swap, disk read and write per second, " +
				"the container it runs in and, when processes have a GPU open, gpu (% busy of its busiest GPU engine), gpu_engines and gpu_mem), 'network-connections', 'logs', 'systemd-services', 'mount-points'. Read-only. " +
				"logs reads one source at a time, newest first, and lists the node's sources in log_sources: the systemd journal, log files ('file:/var/log/messages') " +
				"and container logs ('docker' for all containers, 'docker:<name>' for one); args like {\"source\":\"docker:frigate\",\"after\":\"-3600\",\"query\":\"error\"}, " +
				"and {\"PRIORITY\":\"0,1,2,3\"} for errors and worse; facets_top counts entries by field (priority, container, unit...) over the whole range. " +
				"Rows are sorted (largest first for numbers) and capped; totals_all_rows sums the measured columns over every row. To find what uses CPU, disk or memory, " +
				"sort processes by 'cpu', 'gpu', 'read', 'write', 'rss' or 'swap'.",
			Properties: map[string]any{
				"node":     pNode,
				"function": map[string]any{"type": "string", "description": "Function name from list_functions."},
				"args":     map[string]any{"type": "object", "description": "Function arguments as strings, e.g. {\"after\":\"-3600\",\"query\":\"oom\"}."},
				"limit":    map[string]any{"type": "integer", "description": "Maximum rows (default 40)."},
				"sort":     map[string]any{"type": "string", "description": "Column key or label to sort by, e.g. 'write'; numbers largest first. Default: the table's own order."},
			},
			Required: []string{"function"},
			needsFn:  true,
			run:      runFunction,
		},
	}
}

func listNodes(_ context.Context, tb *Toolbox, _ Caller, _ args) (any, error) {
	counts := tb.H.Counts()
	type node struct {
		Hostname   string            `json:"hostname"`
		ID         string            `json:"id"`
		Online     bool              `json:"online"`
		Role       string            `json:"role"`
		OS         string            `json:"os,omitempty"`
		Kernel     string            `json:"kernel,omitempty"`
		Arch       string            `json:"arch,omitempty"`
		Virt       string            `json:"virtualization,omitempty"`
		Container  string            `json:"container,omitempty"`
		Cores      int               `json:"cpu_cores,omitempty"`
		RAMGiB     num               `json:"ram_gib,omitempty"`
		Version    string            `json:"agent_version,omitempty"`
		Labels     map[string]string `json:"labels,omitempty"`
		Charts     int               `json:"charts"`
		Warnings   int               `json:"raised_warnings"`
		Criticals  int               `json:"raised_criticals"`
		BootTime   string            `json:"boot_time,omitempty"`
		ML         bool              `json:"ml_enabled"`
		CPUModel   string            `json:"cpu_model,omitempty"`
		OSVersion  string            `json:"os_version,omitempty"`
		VirtualFor string            `json:"collected_by,omitempty"`
	}
	var out []node
	for _, h := range tb.E.Hosts() {
		info := h.Info()
		c := counts[h.GUID()]
		role := "child"
		if h.Local {
			role = "this agent"
		}
		n := node{Hostname: info.Hostname, ID: info.GUID, Online: h.Local || h.Online(), Role: role, OS: info.OS, OSVersion: info.OSVersion, Kernel: info.Kernel,
			Arch: info.Arch, Virt: info.Virtualization, Container: info.Container, Cores: info.Cores, RAMGiB: num(float64(info.RAMBytes) / (1 << 30)),
			Version: info.AgentVersion, Charts: len(h.Charts()), Warnings: c[0], Criticals: c[1], BootTime: iso(info.BootTime), ML: info.MLEnabled, CPUModel: info.CPUModel}
		if info.Labels["_virtual_node"] == "true" {
			n.Role = "virtual node"
			n.VirtualFor = info.Labels["_collected_by"]
		}
		for k, v := range info.Labels {
			if !strings.HasPrefix(k, "_") {
				if n.Labels == nil {
					n.Labels = map[string]string{}
				}
				n.Labels[k] = v
			}
		}
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Role == "this agent") != (out[j].Role == "this agent") {
			return out[i].Role == "this agent"
		}
		return out[i].Hostname < out[j].Hostname
	})
	return map[string]any{"now": iso(time.Now().Unix()), "nodes": out}, nil
}

func searchMetrics(_ context.Context, tb *Toolbox, _ Caller, a args) (any, error) {
	words := strings.Fields(strings.ToLower(strings.NewReplacer(".", " ", "_", " ", "-", " ").Replace(a.str("query"))))
	limit := int(a.num("limit", 30))
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	hosts := tb.E.Hosts()
	if n := a.str("node"); n != "" {
		h, err := tb.host(n)
		if err != nil {
			return nil, err
		}
		hosts = []*engine.Host{h}
	}
	type ctxOut struct {
		Context   string   `json:"context"`
		Title     string   `json:"title"`
		Units     string   `json:"units"`
		Family    string   `json:"family,omitempty"`
		Nodes     []string `json:"nodes"`
		Charts    []string `json:"charts"`
		ChartsN   int      `json:"charts_total"`
		Dims      []string `json:"dimensions"`
		score     int
		nodesSeen map[string]bool
		dimsSeen  map[string]bool
	}
	byCtx := map[string]*ctxOut{}
	for _, h := range hosts {
		hn := h.Info().Hostname
		for _, ch := range h.Charts() {
			def := ch.Def()
			text := strings.ToLower(strings.Join([]string{def.ID, def.Context, def.Title, def.Family, def.Units, def.Plugin, def.Module}, " "))
			for _, d := range def.Dims {
				text += " " + strings.ToLower(d.ID+" "+d.Name)
			}
			text = strings.NewReplacer(".", " ", "_", " ", "-", " ").Replace(text)
			score := 0
			for _, w := range words {
				if strings.Contains(text, w) {
					score++
				}
			}
			if len(words) > 0 && score == 0 {
				continue
			}
			c := byCtx[def.Context]
			if c == nil {
				c = &ctxOut{Context: def.Context, Title: def.Title, Units: def.Units, Family: def.Family, nodesSeen: map[string]bool{}, dimsSeen: map[string]bool{}}
				byCtx[def.Context] = c
			}
			if score > c.score {
				c.score = score
			}
			if !c.nodesSeen[hn] {
				c.nodesSeen[hn] = true
				c.Nodes = append(c.Nodes, hn)
			}
			c.ChartsN++
			if len(c.Charts) < 8 {
				c.Charts = append(c.Charts, def.ID)
			}
			for _, d := range def.Dims {
				nm := d.Name
				if nm == "" {
					nm = d.ID
				}
				if !c.dimsSeen[nm] && len(c.Dims) < 16 {
					c.dimsSeen[nm] = true
					c.Dims = append(c.Dims, nm)
				}
			}
		}
	}
	list := make([]*ctxOut, 0, len(byCtx))
	for _, c := range byCtx {
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		if list[i].ChartsN != list[j].ChartsN && len(words) == 0 {
			return list[i].ChartsN > list[j].ChartsN
		}
		return list[i].Context < list[j].Context
	})
	total := len(list)
	if len(list) > limit {
		list = list[:limit]
	}
	return map[string]any{"matches": total, "contexts": list}, nil
}

type seriesOut struct {
	Name    string `json:"name"`
	Node    string `json:"node,omitempty"`
	Chart   string `json:"chart,omitempty"`
	Min     num    `json:"min"`
	Avg     num    `json:"avg"`
	Max     num    `json:"max"`
	First   num    `json:"first"`
	Last    num    `json:"last"`
	Anomaly num    `json:"anomaly_rate_pct"`
	// Trend is the least-squares slope in units per day (for capacity planning).
	Trend  num   `json:"trend_per_day"`
	Points []num `json:"points"`
}

func summarize(name string, vals, anom []float64, points int, span int64) seriesOut {
	s := seriesOut{Name: name, Min: num(math.NaN()), Max: num(math.NaN()), Avg: num(math.NaN()), First: num(math.NaN()), Last: num(math.NaN()), Anomaly: num(math.NaN()), Trend: num(math.NaN())}
	var sum, n, as, an float64
	var sx, sy, sxx, sxy float64
	mn, mx := math.Inf(1), math.Inf(-1)
	for i, v := range vals {
		if i < len(anom) && !math.IsNaN(anom[i]) {
			as += anom[i]
			an++
		}
		if math.IsNaN(v) {
			continue
		}
		if n == 0 {
			s.First = num(v)
		}
		s.Last = num(v)
		sum += v
		n++
		x := float64(i)
		sx, sy, sxx, sxy = sx+x, sy+v, sxx+x*x, sxy+x*v
		mn, mx = math.Min(mn, v), math.Max(mx, v)
	}
	if n > 0 {
		s.Min, s.Max, s.Avg = num(mn), num(mx), num(sum/n)
	}
	if d := n*sxx - sx*sx; n >= 3 && d != 0 && span > 0 && len(vals) > 1 {
		perPoint := (n*sxy - sx*sy) / d
		s.Trend = num(perPoint * float64(len(vals)-1) / float64(span) * 86400)
	}
	if an > 0 {
		s.Anomaly = num(as / an)
	}
	s.Points = resample(vals, points)
	return s
}

// resample averages vals into n buckets.
func resample(vals []float64, n int) []num {
	if len(vals) <= n {
		out := make([]num, len(vals))
		for i, v := range vals {
			out[i] = num(v)
		}
		return out
	}
	out := make([]num, n)
	for i := 0; i < n; i++ {
		a, b := i*len(vals)/n, (i+1)*len(vals)/n
		var s, c float64
		for _, v := range vals[a:b] {
			if !math.IsNaN(v) {
				s += v
				c++
			}
		}
		if c == 0 {
			out[i] = num(math.NaN())
		} else {
			out[i] = num(s / c)
		}
	}
	return out
}

func queryMetric(_ context.Context, tb *Toolbox, _ Caller, a args) (any, error) {
	after, before := a.window(-3600)
	points := int(a.num("points", 24))
	if points <= 0 {
		points = 24
	}
	if points > 120 {
		points = 120
	}
	fetch := points * 4
	if fetch < 120 {
		fetch = 120
	}
	var resp *engine.DataResponse
	switch {
	case a.str("chart") != "":
		id := a.str("chart")
		var ch *engine.Chart
		if n := a.str("node"); n != "" {
			h, err := tb.host(n)
			if err != nil {
				return nil, err
			}
			ch = h.Chart(id)
		} else {
			for _, h := range tb.E.Hosts() {
				if c := h.Chart(id); c != nil && (ch == nil || h.Local) {
					ch = c
				}
			}
		}
		if ch == nil {
			return nil, fmt.Errorf("no chart %q; use search_metrics to find chart ids", id)
		}
		resp = ch.Data(engine.DataRequest{After: after, Before: before, Points: fetch, Group: "average", Tier: -1, Dims: a.strs("dimensions")})
		resp.Host = ch.Host().Info().Hostname
	case a.str("context") != "":
		hosts, err := tb.hostGUIDs(a.str("node"))
		if err != nil {
			return nil, err
		}
		gb := a.str("group_by")
		if gb == "" {
			gb = "dimension"
		}
		req := engine.CompositeRequest{Context: a.str("context"), Hosts: hosts, Dims: a.strs("dimensions"), After: after, Before: before, Points: fetch, Group: "average", Agg: "sum", GroupBy: gb, Tier: -1}
		resp = tb.E.Composite(req)
		if resp != nil && (strings.Contains(resp.Units, "%") || strings.Contains(strings.ToLower(resp.Units), "percent")) {
			req.Agg = "average"
			resp = tb.E.Composite(req)
		}
	default:
		return nil, fmt.Errorf("give a context or a chart")
	}
	if resp == nil || len(resp.Series) == 0 {
		return nil, fmt.Errorf("no data for this metric in the window (check the name with search_metrics)")
	}
	out := map[string]any{"title": resp.Title, "units": resp.Units, "from": iso(resp.After), "to": iso(resp.Before), "points_each": "evenly spaced from 'from' to 'to'"}
	if resp.Host != "" {
		out["node"] = resp.Host
	}
	if resp.Chart != "" {
		out["chart"] = resp.Chart
	}
	if resp.Instances > 0 {
		out["instances"] = resp.Instances
	}
	if resp.Nodes > 0 {
		out["nodes"] = resp.Nodes
	}
	var series []seriesOut
	for _, se := range resp.Series {
		if se.Hidden {
			continue
		}
		s := summarize(se.Name, se.Values, se.Anomaly, points, resp.Before-resp.After)
		if se.Host != "" {
			s.Node = tb.hostname(se.Host)
		}
		s.Chart = se.Chart
		series = append(series, s)
		if len(series) >= 40 {
			out["note"] = "only the first 40 series are shown; filter with dimensions or node"
			break
		}
	}
	out["series"] = series
	return out, nil
}

func getAlerts(_ context.Context, tb *Toolbox, _ Caller, a args) (any, error) {
	host := ""
	if n := a.str("node"); n != "" {
		h, err := tb.host(n)
		if err != nil {
			return nil, err
		}
		host = h.GUID()
	}
	status := a.str("status")
	if status == "" {
		status = "raised"
	}
	limit := int(a.num("limit", 60))
	if limit <= 0 {
		limit = 60
	}
	type alertOut struct {
		Name      string `json:"name"`
		Node      string `json:"node"`
		Chart     string `json:"chart"`
		Context   string `json:"context"`
		Status    string `json:"status"`
		Value     *num   `json:"value"`
		Units     string `json:"units,omitempty"`
		Summary   string `json:"summary,omitempty"`
		Info      string `json:"info,omitempty"`
		Since     string `json:"status_since,omitempty"`
		Class     string `json:"class,omitempty"`
		Component string `json:"component,omitempty"`
		Warn      string `json:"warn,omitempty"`
		Crit      string `json:"crit,omitempty"`
		Silenced  bool   `json:"silenced,omitempty"`
		Error     string `json:"error,omitempty"`
	}
	var out []alertOut
	total := 0
	for _, v := range tb.H.Instances(host, status == "raised") {
		if (status == "critical" || status == "warning" || status == "clear" || status == "undefined") && !strings.EqualFold(v.Status, status) {
			continue
		}
		if n := a.str("name"); n != "" && v.Name != n {
			continue
		}
		if c := a.str("context"); c != "" && v.Context != c {
			continue
		}
		total++
		if len(out) >= limit {
			continue
		}
		o := alertOut{Name: v.Name, Node: v.Hostname, Chart: v.Chart, Context: v.Context, Status: v.Status, Units: v.Units, Summary: v.Summary, Info: v.Info,
			Since: iso(v.LastStatusChange), Class: v.Class, Component: v.Component, Warn: v.Warn, Crit: v.Crit, Silenced: v.Silenced, Error: v.Error}
		if v.Value != nil {
			n := num(*v.Value)
			o.Value = &n
		}
		out = append(out, o)
	}
	return map[string]any{"total": total, "alerts": out}, nil
}

func alertHistory(_ context.Context, tb *Toolbox, _ Caller, a args) (any, error) {
	host := ""
	if n := a.str("node"); n != "" {
		h, err := tb.host(n)
		if err != nil {
			return nil, err
		}
		host = h.GUID()
	}
	after, before := a.window(-86400)
	limit := int(a.num("limit", 80))
	if limit <= 0 {
		limit = 80
	}
	type evOut struct {
		Time    string `json:"time"`
		Alert   string `json:"alert"`
		Node    string `json:"node"`
		Chart   string `json:"chart"`
		From    string `json:"from"`
		To      string `json:"to"`
		Value   string `json:"value"`
		Summary string `json:"summary,omitempty"`
		Lasted  int64  `json:"previous_status_lasted_s,omitempty"`
	}
	evs := tb.H.Log(0, 0, host)
	var out []evOut
	total := 0
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		if e.When < after || e.When > before || (a.str("name") != "" && e.Alert != a.str("name")) || e.Repeat {
			continue
		}
		total++
		if len(out) < limit {
			out = append(out, evOut{Time: iso(e.When), Alert: e.Alert, Node: e.Hostname, Chart: e.Chart, From: e.OldStatus, To: e.Status, Value: e.ValueStr, Summary: e.Summary, Lasted: e.Duration})
		}
	}
	return map[string]any{"from": iso(after), "to": iso(before), "total": total, "events": out}, nil
}

func alertDefinition(_ context.Context, tb *Toolbox, _ Caller, a args) (any, error) {
	defs, errs := tb.H.Defs()
	var out []*health.Def
	for _, d := range defs {
		if d.Name == a.str("name") {
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		if e, ok := errs[a.str("name")]; ok {
			return nil, fmt.Errorf("the definition does not compile: %s", e)
		}
		return nil, fmt.Errorf("no alert definition named %q", a.str("name"))
	}
	return map[string]any{"definitions": out}, nil
}

func scoredOut(tb *Toolbox, res []engine.Scored, limit int, scoreName string) []map[string]any {
	var out []map[string]any
	for i, r := range res {
		if i >= limit {
			break
		}
		out = append(out, map[string]any{"node": tb.hostname(r.Host), "chart": r.Chart, "context": r.Context, "dimension": r.Dim, scoreName: num(r.Score)})
	}
	return out
}

func findAnomalies(_ context.Context, tb *Toolbox, _ Caller, a args) (any, error) {
	hosts, err := tb.hostGUIDs(a.str("node"))
	if err != nil {
		return nil, err
	}
	after, before := a.window(-900)
	limit := int(a.num("limit", 30))
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	res := tb.E.AnomalyAdvisor(hosts, after, before)
	return map[string]any{"from": iso(after), "to": iso(before), "metrics_with_anomalies": len(res),
		"note": "anomaly_rate_pct is the percentage of samples in the window flagged anomalous", "top": scoredOut(tb, res, limit, "anomaly_rate_pct")}, nil
}

func correlateMetrics(_ context.Context, tb *Toolbox, _ Caller, a args) (any, error) {
	hosts, err := tb.hostGUIDs(a.str("node"))
	if err != nil {
		return nil, err
	}
	after, before := a.window(-300)
	var ba, bb int64
	if _, ok := a.m["baseline_after"]; ok {
		ba, bb = engine.ResolveTimes(a.num("baseline_after", 0), a.num("baseline_before", 0), 0)
	}
	limit := int(a.num("limit", 30))
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	res := tb.E.Correlate(engine.CorrelateRequest{Hosts: hosts, After: after, Before: before, BaseAfter: ba, BaseBefore: bb, Method: a.str("method"), Source: a.str("source")})
	return map[string]any{"window": map[string]string{"from": iso(after), "to": iso(before)}, "metrics_compared": len(res),
		"note": "score is 0..1, higher means the metric changed more between the baseline and the window", "top": scoredOut(tb, res, limit, "score")}, nil
}

func listFunctions(ctx context.Context, tb *Toolbox, c Caller, a args) (any, error) {
	h, err := tb.host(a.str("node"))
	if err != nil {
		return nil, err
	}
	raw, err := c.CallFunction(ctx, h.GUID(), "__list", nil)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

func runFunction(ctx context.Context, tb *Toolbox, c Caller, a args) (any, error) {
	h, err := tb.host(a.str("node"))
	if err != nil {
		return nil, err
	}
	name := a.str("function")
	if strings.HasPrefix(name, "__") {
		return nil, fmt.Errorf("unknown function %q", name)
	}
	fargs := a.obj("args")
	for k := range fargs {
		if strings.HasPrefix(k, "__") {
			delete(fargs, k)
		}
	}
	raw, err := c.CallFunction(ctx, h.GUID(), name, fargs)
	if err != nil {
		return nil, err
	}
	limit := int(a.num("limit", 40))
	if limit <= 0 || limit > 300 {
		limit = 40
	}
	return compactFunction(raw, limit, a.str("sort"))
}

// fnColumn and fnTable are a function's table in either of the two formats a
// node can return: Vitals' own ({"columns":[...],"rows":[...]}) or Netdata's
// ({"columns":{key:{...}},"data":[...]}).
type fnColumn struct {
	key, label, unit, typ string
}

type fnTable struct {
	cols []fnColumn
	idx  []int // where each column's value is in a row
	rows [][]any
	sort string
	desc bool
}

func parseFnTable(raw []byte) (*fnTable, map[string]any, bool) {
	var r map[string]any
	if json.Unmarshal(raw, &r) != nil {
		return nil, nil, false
	}
	t := &fnTable{}
	rows := func(v any) {
		list, _ := v.([]any)
		for _, x := range list {
			if row, ok := x.([]any); ok {
				t.rows = append(t.rows, row)
			}
		}
	}
	switch cols := r["columns"].(type) {
	case []any: // Vitals
		for i, c := range cols {
			m, _ := c.(map[string]any)
			key, _ := m["key"].(string)
			label, _ := m["label"].(string)
			unit, _ := m["unit"].(string)
			typ, _ := m["type"].(string)
			t.cols = append(t.cols, fnColumn{key, label, unit, typ})
			t.idx = append(t.idx, i)
		}
		rows(r["rows"])
		t.sort, _ = r["sort"].(string)
		t.desc, _ = r["desc"].(bool)
	case map[string]any: // Netdata
		type nc struct {
			c   fnColumn
			idx int
		}
		var list []nc
		for k, v := range cols {
			m, _ := v.(map[string]any)
			idx, _ := m["index"].(float64)
			if vis, ok := m["visible"].(bool); ok && !vis && k != "PID" && k != "Message" && k != "MESSAGE" {
				continue
			}
			name, _ := m["name"].(string)
			unit, _ := m["units"].(string)
			typ, _ := m["type"].(string)
			if name == "" {
				name = k
			}
			list = append(list, nc{fnColumn{k, name, unit, typ}, int(idx)})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].idx < list[j].idx })
		for _, x := range list {
			t.cols = append(t.cols, x.c)
			t.idx = append(t.idx, x.idx)
		}
		rows(r["data"])
		t.sort, _ = r["default_sort_column"].(string)
		t.desc = true
	default:
		return nil, r, false
	}
	return t, r, len(t.cols) > 0
}

func (t *fnTable) column(name string) int {
	for i, c := range t.cols {
		if strings.EqualFold(c.key, name) || strings.EqualFold(c.label, name) {
			return i
		}
	}
	return -1
}

func (t *fnTable) numeric(i int) bool {
	switch t.cols[i].typ {
	case "number", "percent", "duration", "bar-with-integer", "integer", "bar":
		return true
	}
	return false
}

// compactFunction keeps a function's table readable for a model: the rows
// sorted (by sortBy, else the table's own order column; numbers largest
// first), the first limit of them as objects with long text shortened, and
// the totals of the measured columns over all rows, so the top consumers of
// CPU, memory or disk are always in view.
func compactFunction(raw []byte, limit int, sortBy string) (any, error) {
	t, r, ok := parseFnTable(raw)
	if !ok {
		if r != nil {
			return r, nil
		}
		return json.RawMessage(raw), nil
	}
	by, desc := t.sort, t.desc
	if sortBy != "" {
		if t.column(sortBy) < 0 {
			var names []string
			for _, c := range t.cols {
				names = append(names, c.key)
			}
			return nil, fmt.Errorf("no column %q; columns: %s", sortBy, strings.Join(names, ", "))
		}
		by, desc = sortBy, true
	}
	sorted := ""
	if ci := t.column(by); ci >= 0 {
		if !t.numeric(ci) && sortBy != "" {
			desc = false
		}
		at := t.idx[ci]
		val := func(row []any) any {
			if at < len(row) {
				return row[at]
			}
			return nil
		}
		sort.SliceStable(t.rows, func(i, j int) bool {
			a, b := val(t.rows[i]), val(t.rows[j])
			fa, oka := a.(float64)
			fb, okb := b.(float64)
			switch {
			case oka && okb:
				if desc {
					return fa > fb
				}
				return fa < fb
			case oka != okb:
				return oka // values before blanks
			}
			sa, sb := fmt.Sprint(a), fmt.Sprint(b)
			if desc {
				return sa > sb
			}
			return sa < sb
		})
		order := "ascending"
		if desc {
			order = "descending"
		}
		sorted = t.cols[ci].key + " (" + order + ")"
	}
	legend := map[string]string{}
	totals := map[string]float64{}
	for i, c := range t.cols {
		l := c.label
		if c.unit != "" {
			l += " (" + c.unit + ")"
		}
		legend[c.key] = l
		if c.unit != "" && c.typ != "duration" && t.numeric(i) {
			totals[c.key] = 0
		}
	}
	out := []map[string]any{}
	for n, row := range t.rows {
		for i, c := range t.cols {
			if _, ok := totals[c.key]; ok && t.idx[i] < len(row) {
				if f, ok := row[t.idx[i]].(float64); ok {
					totals[c.key] += f
				}
			}
		}
		if n >= limit {
			continue
		}
		o := map[string]any{}
		for i, c := range t.cols {
			if t.idx[i] >= len(row) || row[t.idx[i]] == nil {
				continue
			}
			v := row[t.idx[i]]
			if s, ok := v.(string); ok && len(s) > 160 {
				v = s[:160] + "…"
			}
			if m, ok := v.(map[string]any); ok && c.typ == "detail" {
				v = compactDetail(m, t)
			}
			o[c.key] = v
		}
		out = append(out, o)
	}
	for k, v := range totals {
		totals[k] = math.Round(v*10) / 10
	}
	res := map[string]any{"rows_total": len(t.rows), "rows": out, "columns": legend}
	if sorted != "" {
		res["sorted_by"] = sorted
	}
	if len(totals) > 0 && len(t.rows) > 0 {
		res["totals_all_rows"] = totals
	}
	for _, k := range []string{"help", "status", "errorMessage", "error_message", "info"} {
		if v, ok := r[k]; ok && v != "" {
			res[k] = v
		}
	}
	if lg, ok := r["logs"].(map[string]any); ok {
		compactLogs(lg, res)
	}
	return res, nil
}

// compactLogs adds what the log explorer said besides its rows: the source
// read, the other sources (files, containers, the journal) and the most
// frequent values of each facet over every matching entry.
func compactLogs(lg map[string]any, res map[string]any) {
	if v, ok := lg["source"].(string); ok && v != "" {
		res["log_source"] = v
	}
	if srcs, ok := lg["sources"].([]any); ok {
		var ids []string
		for _, s := range srcs {
			if m, ok := s.(map[string]any); ok {
				if id, ok := m["id"].(string); ok {
					ids = append(ids, id)
				}
			}
		}
		if len(ids) > 80 {
			ids = append(ids[:80], fmt.Sprintf("… %d more", len(ids)-80))
		}
		res["log_sources"] = ids
	}
	if items, ok := lg["items"].(map[string]any); ok {
		res["entries_matched"] = items["matched"]
	}
	if p, ok := lg["partial"].(bool); ok && p {
		res["partial"] = "the range has more entries than one query reads; narrow it to see older ones"
	}
	facets, _ := lg["facets"].([]any)
	top := map[string]map[string]any{}
	for _, f := range facets {
		fm, _ := f.(map[string]any)
		id, _ := fm["id"].(string)
		opts, _ := fm["options"].([]any)
		if id == "" || len(opts) == 0 {
			continue
		}
		type opt struct {
			name  string
			count float64
		}
		var vals []opt
		for _, o := range opts {
			om, _ := o.(map[string]any)
			c, _ := om["count"].(float64)
			n, _ := om["name"].(string)
			if n == "" {
				n, _ = om["id"].(string)
			}
			if c > 0 {
				vals = append(vals, opt{n, c})
			}
		}
		sort.Slice(vals, func(i, j int) bool { return vals[i].count > vals[j].count })
		m := map[string]any{}
		for i, o := range vals {
			if i == 8 {
				m["(others)"] = len(vals) - 8
				break
			}
			m[o.name] = o.count
		}
		if len(m) > 0 {
			top[id] = m
		}
		if len(top) == 12 {
			break
		}
	}
	if len(top) > 0 {
		res["facets_top"] = top
	}
}

// compactDetail keeps the telling fields of a row's detail (a log entry's
// fields): not those already in columns, nor the journal's bookkeeping, each
// value cut short, at most 12.
func compactDetail(m map[string]any, t *fnTable) map[string]any {
	shown := map[string]bool{}
	for _, c := range t.cols {
		shown[c.key] = true
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		if shown[k] || strings.HasPrefix(k, "__") || strings.HasPrefix(k, "_SOURCE_") || strings.HasPrefix(k, "_CAP_") ||
			k == "_BOOT_ID" || k == "_MACHINE_ID" || k == "_STREAM_ID" || k == "_SYSTEMD_INVOCATION_ID" || k == "INVOCATION_ID" ||
			k == "SYSLOG_TIMESTAMP" || k == "SYSLOG_RAW" || k == "CODE_LINE" || k == "_SELINUX_CONTEXT" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := map[string]any{}
	for _, k := range keys {
		if len(out) == 12 {
			break
		}
		v := m[k]
		if s, ok := v.(string); ok && len(s) > 80 {
			v = s[:80] + "…"
		}
		out[k] = v
	}
	return out
}
