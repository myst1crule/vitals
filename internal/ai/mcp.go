package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// MCP serves the assistant's tools to external AI clients (Claude Desktop,
// Claude Code, IDEs and other agents) over the Model Context Protocol,
// Streamable HTTP transport, without sessions or server-initiated messages.

// MCPVersions are the protocol revisions understood, newest first.
var MCPVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// MCPInstructions tell the client's model how to use the server.
const MCPInstructions = `Vitals monitors infrastructure: nodes, metrics (charts grouped by context), alerts, ML anomaly rates and live functions. ` +
	`Start with list_nodes and get_alerts, find metrics with search_metrics, read them with query_metric, and use find_anomalies and correlate_metrics around incidents. ` +
	`Times are unix seconds or negative seconds relative to now. All tools are read-only.`

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

// MCPServer answers MCP requests.
type MCPServer struct {
	Tools   *Toolbox
	Version string // server version reported to clients
	// Audit, when set, records tool calls.
	Audit func(c Caller, tool string, input []byte, isErr bool)
}

func knownVersion(v string) bool {
	for _, k := range MCPVersions {
		if k == v {
			return true
		}
	}
	return false
}

// ServeHTTP handles one HTTP request on behalf of c (already authenticated).
func (m *MCPServer) ServeHTTP(w http.ResponseWriter, r *http.Request, c Caller) {
	switch r.Method {
	case http.MethodPost:
	case http.MethodGet:
		// no server-initiated stream
		w.Header().Set("Allow", "POST")
		http.Error(w, "this server does not offer an event stream; POST JSON-RPC requests", http.StatusMethodNotAllowed)
		return
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent) // sessions are not used
		return
	default:
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if v := r.Header.Get("Mcp-Protocol-Version"); v != "" && !knownVersion(v) {
		http.Error(w, "unsupported MCP protocol version "+v, http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	body = []byte(strings.TrimSpace(string(body)))
	var out []rpcResp
	batch := len(body) > 0 && body[0] == '['
	if batch {
		var reqs []json.RawMessage
		if err := json.Unmarshal(body, &reqs); err != nil || len(reqs) == 0 {
			writeRPC(w, rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcErr{-32700, "parse error"}})
			return
		}
		for _, raw := range reqs {
			if resp, ok := m.handle(r.Context(), c, raw); ok {
				out = append(out, resp)
			}
		}
	} else if resp, ok := m.handle(r.Context(), c, body); ok {
		out = append(out, resp)
	}
	if len(out) == 0 {
		// only notifications or responses
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if batch {
		writeRPC(w, out)
		return
	}
	writeRPC(w, out[0])
}

func writeRPC(w http.ResponseWriter, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

// handle answers one message; ok is false for notifications and responses.
func (m *MCPServer) handle(ctx context.Context, c Caller, raw json.RawMessage) (rpcResp, bool) {
	var req rpcReq
	if err := json.Unmarshal(raw, &req); err != nil {
		return rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcErr{-32700, "parse error"}}, true
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return rpcResp{}, false // a notification (initialized, cancelled, ...) or a response
	}
	resp := rpcResp{JSONRPC: "2.0", ID: req.ID}
	if req.JSONRPC != "2.0" || req.Method == "" {
		resp.Error = &rpcErr{-32600, "invalid request"}
		return resp, true
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		v := MCPVersions[0]
		if knownVersion(p.ProtocolVersion) {
			v = p.ProtocolVersion
		}
		resp.Result = map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "vitals", "title": "Vitals", "version": m.Version},
			"instructions":    MCPInstructions,
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		var list []map[string]any
		for _, t := range m.Tools.Tools(c) {
			list = append(list, map[string]any{
				"name":        t.Name,
				"title":       toolTitle(t.Name),
				"description": t.Description,
				"inputSchema": t.Schema(),
				"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
			})
		}
		resp.Result = map[string]any{"tools": list}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			resp.Error = &rpcErr{-32602, "invalid params: name is required"}
			return resp, true
		}
		found := false
		for _, t := range m.Tools.Tools(c) {
			found = found || t.Name == p.Name
		}
		if !found {
			resp.Error = &rpcErr{-32602, "unknown tool: " + p.Name}
			return resp, true
		}
		in := p.Arguments
		if len(in) == 0 || string(in) == "null" {
			in = json.RawMessage("{}")
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		text, isErr := m.Tools.Call(cctx, c, p.Name, in)
		cancel()
		if m.Audit != nil {
			m.Audit(c, p.Name, in, isErr)
		}
		resp.Result = map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isErr}
	default:
		resp.Error = &rpcErr{-32601, "method not found: " + req.Method}
	}
	return resp, true
}

func toolTitle(name string) string {
	s := strings.ReplaceAll(name, "_", " ")
	return strings.ToUpper(s[:1]) + s[1:]
}
