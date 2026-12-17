package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// compat talks to any server implementing the OpenAI-style chat completions
// API, such as Ollama, llama.cpp, vLLM or LocalAI, so the assistant can run on
// a local model with no external service.
type compat struct {
	base, key, model string
	maxTokens        int
	maxSteps         int
	hc               *http.Client
}

func newCompat(s Settings) *compat {
	base := strings.TrimRight(s.BaseURL, "/")
	if base == "" {
		base = "http://127.0.0.1:11434/v1"
	}
	return &compat{base: base, key: s.APIKey, model: s.Model, maxTokens: s.MaxTokens, maxSteps: s.MaxSteps, hc: &http.Client{Timeout: 10 * time.Minute}}
}

func (p *compat) Name() string  { return "openai-compatible" }
func (p *compat) Model() string { return p.model }

type cMsg struct {
	Role       string      `json:"role"`
	Content    string      `json:"content"`
	ToolCalls  []cToolCall `json:"tool_calls,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
}

type cToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func (p *compat) Turn(ctx context.Context, _ string, state json.RawMessage, system, user string, tools []*Tool, call ToolFunc, emit func(Event)) (json.RawMessage, Turn, error) {
	var hist []cMsg
	if len(state) > 0 {
		_ = json.Unmarshal(state, &hist)
	}
	hist = append(hist, cMsg{Role: "user", Content: user})
	turn := Turn{Role: "assistant", Model: p.model}
	var defs []map[string]any
	for _, t := range tools {
		defs = append(defs, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": t.Schema()}})
	}
	steps := p.maxSteps
	if steps <= 0 {
		steps = 40
	}
	save := func() json.RawMessage { b, _ := json.Marshal(hist); return b }
	for round := 0; ; round++ {
		msgs := append([]cMsg{{Role: "system", Content: system}}, hist...)
		body := map[string]any{"model": p.model, "messages": msgs, "stream": true}
		if len(defs) > 0 && round < steps {
			body["tools"] = defs
		}
		if p.maxTokens > 0 {
			body["max_tokens"] = p.maxTokens
		}
		msg, finish, usage, err := p.stream(ctx, body, &turn, emit)
		turn.Usage.Input += usage[0]
		turn.Usage.Output += usage[1]
		if err != nil {
			return save(), turn, err
		}
		hist = append(hist, msg)
		if len(msg.ToolCalls) == 0 {
			if finish == "length" {
				turn.Notice = "The answer reached the output limit and was cut short."
				emit(Event{Type: "notice", Text: turn.Notice})
			}
			return save(), turn, nil
		}
		if finish == "length" {
			// tool arguments may be cut off: answer them as errors
			for _, tc := range msg.ToolCalls {
				hist = append(hist, cMsg{Role: "tool", ToolCallID: tc.ID, Content: errJSON("INVALID_JSON", "the call was cut off by the output limit")})
			}
			continue
		}
		for _, tc := range msg.ToolCalls {
			raw := tc.Function.Arguments
			if strings.TrimSpace(raw) == "" {
				raw = "{}"
			}
			emit(Event{Type: "tool_start", ID: tc.ID, Tool: tc.Function.Name, Input: json.RawMessage(validJSON(raw))})
			var content string
			var isErr bool
			if !json.Valid([]byte(raw)) {
				content, isErr = errJSON("INVALID_JSON", "the arguments were not valid JSON; send them again"), true
			} else {
				content, isErr = call(ctx, tc.Function.Name, []byte(raw))
			}
			step := Step{ID: tc.ID, Tool: tc.Function.Name, Input: json.RawMessage(validJSON(raw)), IsError: isErr, Summary: summary(content, isErr), Bytes: len(content)}
			turn.Steps = append(turn.Steps, step)
			emit(Event{Type: "tool_end", ID: tc.ID, Tool: tc.Function.Name, Result: step.Summary, IsError: isErr})
			hist = append(hist, cMsg{Role: "tool", ToolCallID: tc.ID, Content: content})
		}
		turn.Text += "\n\n"
		emit(Event{Type: "text", Text: "\n\n"})
		if ctx.Err() != nil {
			return save(), turn, ctx.Err()
		}
	}
}

// stream sends one request and reads the server-sent events.
func (p *compat) stream(ctx context.Context, body map[string]any, turn *Turn, emit func(Event)) (cMsg, string, [2]int64, error) {
	var usage [2]int64
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", p.base+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return cMsg{}, "", usage, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.key != "" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	resp, err := p.hc.Do(req)
	if err != nil {
		return cMsg{}, "", usage, fmt.Errorf("cannot reach %s: %v", p.base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return cMsg{}, "", usage, fmt.Errorf("%s answered %d: %s", p.base, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	out := cMsg{Role: "assistant"}
	calls := map[int]*cToolCall{}
	finish := ""
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					Reasoning string `json:"reasoning_content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				Prompt     int64 `json:"prompt_tokens"`
				Completion int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if chunk.Usage != nil {
			usage = [2]int64{chunk.Usage.Prompt, chunk.Usage.Completion}
		}
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != "" {
				out.Content += ch.Delta.Content
				turn.Text += ch.Delta.Content
				emit(Event{Type: "text", Text: ch.Delta.Content})
			}
			if ch.Delta.Reasoning != "" {
				turn.Thinking += ch.Delta.Reasoning
				emit(Event{Type: "thinking", Text: ch.Delta.Reasoning})
			}
			for _, tc := range ch.Delta.ToolCalls {
				c := calls[tc.Index]
				if c == nil {
					c = &cToolCall{Type: "function"}
					calls[tc.Index] = c
				}
				if tc.ID != "" {
					c.ID = tc.ID
				}
				if tc.Function.Name != "" {
					c.Function.Name += tc.Function.Name
					emit(Event{Type: "tool_pending", ID: c.ID, Tool: c.Function.Name})
				}
				c.Function.Arguments += tc.Function.Arguments
			}
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
		}
	}
	if err := sc.Err(); err != nil {
		return out, finish, usage, err
	}
	idx := make([]int, 0, len(calls))
	for i := range calls {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		c := calls[i]
		if c.ID == "" {
			c.ID = fmt.Sprintf("call_%d_%d", time.Now().UnixNano(), i)
		}
		out.ToolCalls = append(out.ToolCalls, *c)
	}
	return out, finish, usage, nil
}
