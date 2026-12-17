package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// claude runs the assistant on Claude through the Messages API. Vitals hosts
// the agent loop itself: the tools read local monitoring data, every step is
// streamed to the dashboard, and the history stays on this server.
type claude struct {
	client    anthropic.Client
	model     string
	effort    anthropic.BetaOutputConfigEffort
	maxTokens int64
	maxSteps  int

	mu   sync.Mutex
	live map[string][]anthropic.BetaMessageParam // exact history of conversations served since start
}

func newClaude(s Settings) *claude {
	var opts []option.RequestOption
	if s.APIKey != "" {
		opts = append(opts, option.WithAPIKey(s.APIKey))
	}
	if s.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(s.BaseURL))
	}
	model := s.Model
	if model == "" {
		model = DefaultClaudeModel
	}
	effort := anthropic.BetaOutputConfigEffort(s.Effort)
	if effort == "" {
		effort = anthropic.BetaOutputConfigEffortHigh
	}
	return &claude{client: anthropic.NewClient(opts...), model: model, effort: effort, maxTokens: int64(s.MaxTokens), maxSteps: s.MaxSteps,
		live: map[string][]anthropic.BetaMessageParam{}}
}

// DefaultClaudeModel is the model used when none is configured.
const DefaultClaudeModel = "claude-opus-5-5"

func (p *claude) Name() string  { return "anthropic" }
func (p *claude) Model() string { return p.model }

// hBlock is the stored form of a message block, rebuilt into API params when
// a conversation continues after a restart.
type hBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Signature string          `json:"signature,omitempty"`
	Data      string          `json:"data,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

type hMsg struct {
	Role   string   `json:"role"`
	Blocks []hBlock `json:"blocks"`
}

func (p *claude) restore(state json.RawMessage) []anthropic.BetaMessageParam {
	var msgs []hMsg
	if len(state) == 0 || json.Unmarshal(state, &msgs) != nil {
		return nil
	}
	var out []anthropic.BetaMessageParam
	for _, m := range msgs {
		var blocks []anthropic.BetaContentBlockParamUnion
		for _, b := range m.Blocks {
			switch b.Type {
			case "text":
				blocks = append(blocks, anthropic.NewBetaTextBlock(b.Text))
			case "thinking":
				blocks = append(blocks, anthropic.NewBetaThinkingBlock(b.Signature, b.Text))
			case "redacted_thinking":
				blocks = append(blocks, anthropic.NewBetaRedactedThinkingBlock(b.Data))
			case "tool_use":
				var in any
				_ = json.Unmarshal(b.Input, &in)
				if in == nil {
					in = map[string]any{}
				}
				blocks = append(blocks, anthropic.NewBetaToolUseBlock(b.ID, in, b.Name))
			case "tool_result":
				blocks = append(blocks, anthropic.NewBetaToolResultBlock(b.ID, b.Text, b.IsError))
			}
		}
		if len(blocks) == 0 {
			continue
		}
		if m.Role == "assistant" {
			out = append(out, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: blocks}})
		} else {
			out = append(out, anthropic.NewBetaUserMessage(blocks...))
		}
	}
	return out
}

func storeAssistant(msg *anthropic.BetaMessage) hMsg {
	m := hMsg{Role: "assistant"}
	for _, c := range msg.Content {
		switch b := c.AsAny().(type) {
		case anthropic.BetaTextBlock:
			m.Blocks = append(m.Blocks, hBlock{Type: "text", Text: b.Text})
		case anthropic.BetaThinkingBlock:
			m.Blocks = append(m.Blocks, hBlock{Type: "thinking", Text: b.Thinking, Signature: b.Signature})
		case anthropic.BetaRedactedThinkingBlock:
			m.Blocks = append(m.Blocks, hBlock{Type: "redacted_thinking", Data: b.Data})
		case anthropic.BetaToolUseBlock:
			m.Blocks = append(m.Blocks, hBlock{Type: "tool_use", ID: b.ID, Name: b.Name, Input: json.RawMessage(b.JSON.Input.Raw())})
		}
	}
	return m
}

func (p *claude) tools(tools []*Tool) []anthropic.BetaToolUnionParam {
	out := make([]anthropic.BetaToolUnionParam, 0, len(tools))
	for _, t := range tools {
		tp := anthropic.BetaToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{Properties: t.Properties, Required: t.Required},
			// stream large inputs as they are generated; inputs are validated before running
			EagerInputStreaming: anthropic.Bool(true),
		}
		out = append(out, anthropic.BetaToolUnionParam{OfTool: &tp})
	}
	return out
}

// Turn sends the user's message and runs the tool loop until Claude answers.
func (p *claude) Turn(ctx context.Context, convID string, state json.RawMessage, system, user string, tools []*Tool, call ToolFunc, emit func(Event)) (json.RawMessage, Turn, error) {
	p.mu.Lock()
	history, ok := p.live[convID]
	p.mu.Unlock()
	var stored []hMsg
	if len(state) > 0 {
		_ = json.Unmarshal(state, &stored)
	}
	if !ok {
		history = p.restore(state)
	}
	// a turn that stopped part-way (cut off, interrupted) can leave tool calls
	// without results; answer them first so the history stays valid
	var first []anthropic.BetaContentBlockParamUnion
	var hfirst []hBlock
	if n := len(stored); n > 0 && stored[n-1].Role == "assistant" {
		for _, b := range stored[n-1].Blocks {
			if b.Type == "tool_use" {
				msg := errJSON("NOT_RUN", "this tool call was not run: the previous answer stopped before it")
				first = append(first, anthropic.NewBetaToolResultBlock(b.ID, msg, true))
				hfirst = append(hfirst, hBlock{Type: "tool_result", ID: b.ID, Text: msg, IsError: true})
			}
		}
	}
	history = append(history, anthropic.NewBetaUserMessage(append(first, anthropic.NewBetaTextBlock(user))...))
	stored = append(stored, hMsg{Role: "user", Blocks: append(hfirst, hBlock{Type: "text", Text: user})})

	turn := Turn{Role: "assistant", Model: p.model}
	toolDefs := p.tools(tools)
	maxTokens := p.maxTokens
	if maxTokens <= 0 {
		maxTokens = 32000
	}
	steps := p.maxSteps
	if steps <= 0 {
		steps = 40
	}
	save := func() json.RawMessage {
		p.mu.Lock()
		p.live[convID] = history
		p.mu.Unlock()
		b, _ := json.Marshal(stored)
		return b
	}
	for round := 0; ; round++ {
		params := anthropic.BetaMessageNewParams{
			Model:     p.model,
			MaxTokens: maxTokens,
			System:    []anthropic.BetaTextBlockParam{{Text: system, CacheControl: anthropic.NewBetaCacheControlEphemeralParam()}},
			Messages:  history,
			Tools:     toolDefs,
			Thinking: anthropic.BetaThinkingConfigParamUnion{OfAdaptive: &anthropic.BetaThinkingConfigAdaptiveParam{
				Display: anthropic.BetaThinkingConfigAdaptiveDisplaySummarized,
			}},
			OutputConfig: anthropic.BetaOutputConfigParam{Effort: p.effort},
			// if Claude declines, the API re-serves the request on a fallback model in the same call
			Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
			Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
		}
		stream := p.client.Beta.Messages.NewStreaming(ctx, params)
		msg := anthropic.BetaMessage{}
		for stream.Next() {
			ev := stream.Current()
			if err := msg.Accumulate(ev); err != nil {
				stream.Close()
				return save(), turn, fmt.Errorf("reading the response: %w", err)
			}
			switch e := ev.AsAny().(type) {
			case anthropic.BetaRawContentBlockStartEvent:
				switch e.ContentBlock.Type {
				case "tool_use":
					emit(Event{Type: "tool_pending", ID: e.ContentBlock.ID, Tool: e.ContentBlock.Name})
				case "fallback":
					emit(Event{Type: "notice", Text: "Continuing on a fallback model."})
				}
			case anthropic.BetaRawContentBlockDeltaEvent:
				switch d := e.Delta.AsAny().(type) {
				case anthropic.BetaTextDelta:
					turn.Text += d.Text
					emit(Event{Type: "text", Text: d.Text})
				case anthropic.BetaThinkingDelta:
					turn.Thinking += d.Thinking
					emit(Event{Type: "thinking", Text: d.Thinking})
				}
			}
		}
		if err := stream.Err(); err != nil {
			stream.Close()
			return save(), turn, apiError(err)
		}
		stream.Close()
		turn.Usage.Input += msg.Usage.InputTokens + msg.Usage.CacheCreationInputTokens + msg.Usage.CacheReadInputTokens
		turn.Usage.CacheRead += msg.Usage.CacheReadInputTokens
		turn.Usage.Output += msg.Usage.OutputTokens
		if string(msg.Model) != "" {
			turn.Model = string(msg.Model)
		}
		history = append(history, msg.ToParam())
		stored = append(stored, storeAssistant(&msg))

		switch msg.StopReason {
		case anthropic.BetaStopReasonRefusal:
			turn.Notice = "The model declined to continue this request."
			if msg.StopDetails.Explanation != "" {
				turn.Notice += " " + msg.StopDetails.Explanation
			}
			emit(Event{Type: "notice", Text: turn.Notice})
			return save(), turn, nil
		case anthropic.BetaStopReasonMaxTokens:
			// a tool call cut off mid-input must not run
			turn.Notice = "The answer reached the output limit and was cut short."
			emit(Event{Type: "notice", Text: turn.Notice})
			return save(), turn, nil
		case anthropic.BetaStopReasonPauseTurn:
			continue
		case anthropic.BetaStopReasonToolUse:
		default:
			return save(), turn, nil
		}
		if round+1 >= steps {
			turn.Notice = fmt.Sprintf("Stopped after %d steps; ask to continue for more.", steps)
			emit(Event{Type: "notice", Text: turn.Notice})
			// answer the pending tool calls so the history stays valid
			var res []anthropic.BetaContentBlockParamUnion
			var hres []hBlock
			for _, c := range msg.Content {
				if b, ok := c.AsAny().(anthropic.BetaToolUseBlock); ok {
					res = append(res, anthropic.NewBetaToolResultBlock(b.ID, errJSON("STEP_LIMIT", "not run: the step limit was reached"), true))
					hres = append(hres, hBlock{Type: "tool_result", ID: b.ID, Text: errJSON("STEP_LIMIT", "not run"), IsError: true})
				}
			}
			if len(res) > 0 {
				history = append(history, anthropic.NewBetaUserMessage(res...))
				stored = append(stored, hMsg{Role: "user", Blocks: hres})
			}
			return save(), turn, nil
		}
		// run every tool call of this response; all results go back in one message
		var results []anthropic.BetaContentBlockParamUnion
		var hres []hBlock
		for _, c := range msg.Content {
			b, ok := c.AsAny().(anthropic.BetaToolUseBlock)
			if !ok {
				continue
			}
			raw := b.JSON.Input.Raw()
			emit(Event{Type: "tool_start", ID: b.ID, Tool: b.Name, Input: json.RawMessage(validJSON(raw))})
			var content string
			var isErr bool
			if !json.Valid([]byte(raw)) {
				content, isErr = errJSON("INVALID_JSON", "the tool input was not valid JSON; send it again"), true
			} else {
				content, isErr = call(ctx, b.Name, []byte(raw))
			}
			step := Step{ID: b.ID, Tool: b.Name, Input: json.RawMessage(validJSON(raw)), IsError: isErr, Summary: summary(content, isErr), Bytes: len(content)}
			turn.Steps = append(turn.Steps, step)
			emit(Event{Type: "tool_end", ID: b.ID, Tool: b.Name, Result: step.Summary, IsError: isErr})
			results = append(results, anthropic.NewBetaToolResultBlock(b.ID, content, isErr))
			hres = append(hres, hBlock{Type: "tool_result", ID: b.ID, Text: content, IsError: isErr})
			if ctx.Err() != nil {
				return save(), turn, ctx.Err()
			}
		}
		history = append(history, anthropic.NewBetaUserMessage(results...))
		stored = append(stored, hMsg{Role: "user", Blocks: hres})
		turn.Text += "\n\n"
		emit(Event{Type: "text", Text: "\n\n"})
	}
}

func validJSON(s string) string {
	if json.Valid([]byte(s)) {
		return s
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// apiError turns SDK errors into short messages for the dashboard.
func apiError(err error) error {
	var ae *anthropic.Error
	if errors.As(err, &ae) {
		switch ae.StatusCode {
		case 401:
			return fmt.Errorf("the API key was rejected (401): check it in Settings → AI")
		case 403:
			return fmt.Errorf("the API key may not use this model (403)")
		case 429:
			return fmt.Errorf("rate limited by the API (429); try again shortly")
		case 529, 503:
			return fmt.Errorf("the API is overloaded (%d); try again shortly", ae.StatusCode)
		}
		msg := ae.Error()
		if i := strings.Index(msg, "\n"); i > 0 {
			msg = msg[:i]
		}
		return fmt.Errorf("API error %d: %s", ae.StatusCode, msg)
	}
	return err
}

// summary is a one-line description of a tool result for the transcript.
func summary(content string, isErr bool) string {
	if isErr {
		var m map[string]string
		if json.Unmarshal([]byte(content), &m) == nil {
			for k, v := range m {
				return k + ": " + v
			}
		}
		return content
	}
	var m map[string]any
	if json.Unmarshal([]byte(content), &m) != nil {
		return fmt.Sprintf("%d bytes", len(content))
	}
	for _, k := range []string{"nodes", "contexts", "series", "alerts", "events", "top", "rows", "definitions"} {
		if l, ok := m[k].([]any); ok {
			s := fmt.Sprintf("%d %s", len(l), k)
			for _, t := range []string{"total", "matches", "rows_total", "metrics_with_anomalies", "metrics_compared"} {
				if v, ok := m[t].(float64); ok && int(v) != len(l) {
					s += fmt.Sprintf(" of %d", int(v))
				}
			}
			return s
		}
	}
	if m["truncated"] == true {
		return "large result (truncated)"
	}
	return fmt.Sprintf("%d bytes", len(content))
}
