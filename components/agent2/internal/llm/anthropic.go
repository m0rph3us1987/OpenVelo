package llm

// Anthropic Messages API (/v1/messages) support: dialect "anthropic"
// (kinds anthropic and anthropic_foundry).

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"agent-cli/internal/sse"
)

// Thinking budgets per reasoning effort.
var anthropicBudgets = map[string]int{
	EffortMinimal: 1024,
	EffortLow:     2048,
	EffortMedium:  8192,
	EffortHigh:    24576,
}

const anthropicMinBudget = 1024

// anthropicThinking returns max_tokens and the thinking budget (0 = off)
// for an effort: the budget is clamped to maxTokens-1024, and maxTokens is
// raised when even the minimum budget (1024) does not leave 1024 tokens for
// the answer.
func anthropicThinking(effort string, maxTokens int) (int, int) {
	budget := anthropicBudgets[effort]
	if budget == 0 {
		return maxTokens, 0
	}
	if budget > maxTokens-1024 {
		budget = maxTokens - 1024
	}
	if budget < anthropicMinBudget {
		budget = anthropicMinBudget
	}
	if maxTokens < budget+1024 {
		maxTokens = budget + 1024
	}
	return maxTokens, budget
}

// anthropicBody converts a Request into a /v1/messages request body.
func (c *Client) anthropicBody(req Request, stream bool) map[string]any {
	var system []string
	type turn struct {
		role   string
		blocks []map[string]any
	}
	var turns []*turn
	add := func(role string, blocks ...map[string]any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(turns); n > 0 && turns[n-1].role == role {
			turns[n-1].blocks = append(turns[n-1].blocks, blocks...)
			return
		}
		turns = append(turns, &turn{role: role, blocks: blocks})
	}
	// Index of the last assistant message: thinking blocks are required
	// on it while its tool loop continues.
	lastAssistant := -1
	for i, m := range req.Messages {
		if m.Role == "assistant" {
			lastAssistant = i
		}
	}
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			if s := strings.TrimSpace(m.Content); s != "" {
				system = append(system, m.Content)
			}
		case "tool":
			content := m.Content
			if content == "" {
				content = "(no output)"
			}
			add("user", map[string]any{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": content})
		case "assistant":
			var blocks []map[string]any
			for _, t := range m.Thinking {
				if t.Type == "redacted_thinking" {
					blocks = append(blocks, map[string]any{"type": "redacted_thinking", "data": t.Data})
				} else {
					blocks = append(blocks, map[string]any{"type": "thinking", "thinking": t.Thinking, "signature": t.Signature})
				}
			}
			if strings.TrimSpace(m.Content) != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				var input any = map[string]any{}
				if a := strings.TrimSpace(tc.Function.Arguments); a != "" {
					var v map[string]any
					if json.Unmarshal([]byte(a), &v) == nil && v != nil {
						input = v
					}
				}
				blocks = append(blocks, map[string]any{"type": "tool_use", "id": tc.ID, "name": tc.Function.Name, "input": input})
			}
			add("assistant", blocks...)
		default: // user
			var blocks []map[string]any
			for _, img := range m.Images {
				if b := anthropicImage(img); b != nil {
					blocks = append(blocks, b)
				}
			}
			if strings.TrimSpace(m.Content) != "" || len(blocks) == 0 {
				text := m.Content
				if strings.TrimSpace(text) == "" {
					text = "(empty)"
				}
				blocks = append(blocks, map[string]any{"type": "text", "text": text})
			}
			add("user", blocks...)
		}
	}
	// Prompt caching (with system and tools, 4 breakpoints at most): mark
	// the end of the conversation, and the end of the turn before the last
	// assistant turn, where the previous request of this loop wrote its
	// cache. The cache lookup only walks back about 20 blocks from a
	// breakpoint, so without the second one a step with many parallel tool
	// calls would miss the previous entry.
	mark := func(t *turn) {
		if last := t.blocks[len(t.blocks)-1]; last["type"] != "thinking" && last["type"] != "redacted_thinking" {
			last["cache_control"] = map[string]any{"type": "ephemeral"}
		}
	}
	if n := len(turns); n > 0 {
		mark(turns[n-1])
		for k := n - 1; k > 0; k-- {
			if turns[k].role == "assistant" {
				mark(turns[k-1])
				break
			}
		}
	}
	msgs := make([]map[string]any, 0, len(turns))
	for _, t := range turns {
		msgs = append(msgs, map[string]any{"role": t.role, "content": t.blocks})
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = c.MaxOutputTokens
	}
	if maxTokens <= 0 {
		maxTokens = DefaultAnthropicMaxTokens
	}
	budget := 0
	if e := c.effort(); e != "" {
		// Anthropic requires the signed thinking blocks of the assistant turn
		// whose tool calls are being answered; history from another dialect
		// (or a restored session) has none, so thinking is skipped then.
		if lastAssistant < 0 || len(req.Messages[lastAssistant].ToolCalls) == 0 || len(req.Messages[lastAssistant].Thinking) > 0 {
			maxTokens, budget = anthropicThinking(e, maxTokens)
		}
	}
	body := map[string]any{
		"model":      c.Model,
		"messages":   msgs,
		"max_tokens": maxTokens,
		"stream":     stream,
	}
	if len(system) > 0 {
		body["system"] = []map[string]any{{"type": "text", "text": strings.Join(system, "\n\n"), "cache_control": map[string]any{"type": "ephemeral"}}}
	}
	if budget > 0 {
		body["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.Function.Parameters
			if len(schema) == 0 || string(schema) == "null" {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			def := map[string]any{"name": t.Function.Name, "input_schema": schema}
			if t.Function.Description != "" {
				def["description"] = t.Function.Description
			}
			tools = append(tools, def)
		}
		tools[len(tools)-1]["cache_control"] = map[string]any{"type": "ephemeral"}
		body["tools"] = tools
		switch req.ToolChoice {
		case "none":
			body["tool_choice"] = map[string]any{"type": "none"}
		case "auto":
			body["tool_choice"] = map[string]any{"type": "auto"}
		}
	}
	return body
}

// anthropicImage converts a data: or http(s) image URL to an image block.
func anthropicImage(u string) map[string]any {
	if rest, ok := strings.CutPrefix(u, "data:"); ok {
		meta, data, ok := strings.Cut(rest, ",")
		if !ok || !strings.HasSuffix(meta, ";base64") {
			return nil
		}
		return map[string]any{"type": "image", "source": map[string]any{
			"type": "base64", "media_type": strings.TrimSuffix(meta, ";base64"), "data": data,
		}}
	}
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": u}}
	}
	return nil
}

type antBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	Data      string          `json:"data"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
}

type antUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// merge takes the non-zero counters of u (message_delta repeats them).
func (a *antUsage) merge(u *antUsage) {
	if u == nil {
		return
	}
	if u.InputTokens > 0 {
		a.InputTokens = u.InputTokens
	}
	if u.OutputTokens > 0 {
		a.OutputTokens = u.OutputTokens
	}
	if u.CacheCreationInputTokens > 0 {
		a.CacheCreationInputTokens = u.CacheCreationInputTokens
	}
	if u.CacheReadInputTokens > 0 {
		a.CacheReadInputTokens = u.CacheReadInputTokens
	}
}

// usage reports the whole prompt (uncached + cache read + cache write) as
// PromptTokens, like OpenAI-style servers do.
func (a *antUsage) usage() *Usage {
	in := a.InputTokens + a.CacheReadInputTokens + a.CacheCreationInputTokens
	return &Usage{
		PromptTokens: in, CompletionTokens: a.OutputTokens, TotalTokens: in + a.OutputTokens,
		CachedTokens: a.CacheReadInputTokens, CacheWriteTokens: a.CacheCreationInputTokens,
	}
}

type antError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func (e *antError) err() error {
	code := 500
	switch e.Type {
	case "invalid_request_error":
		code = 400
	case "authentication_error":
		code = 401
	case "permission_error":
		code = 403
	case "not_found_error":
		code = 404
	case "request_too_large":
		code = 413
	case "rate_limit_error":
		code = 429
	case "overloaded_error":
		code = 529
	}
	return classifyStatus(code, strings.TrimSpace(e.Type+" "+e.Message))
}

func antFinish(stop string, out *Response) {
	switch stop {
	case "tool_use":
		out.FinishReason = "tool_calls"
	case "max_tokens", "model_context_window_exceeded":
		out.FinishReason = "length"
	case "refusal":
		out.FinishReason = "content_filter"
	case "":
		if len(out.Message.ToolCalls) > 0 {
			out.FinishReason = "tool_calls"
		} else {
			out.FinishReason = "stop"
		}
	default: // end_turn, stop_sequence, pause_turn
		out.FinishReason = "stop"
	}
}

// assemble builds the response from the content blocks in order.
func antAssemble(blocks []*antBlock, out *Response) {
	var content, reasoning strings.Builder
	for _, b := range blocks {
		switch b.Type {
		case "text":
			content.WriteString(b.Text)
		case "thinking":
			reasoning.WriteString(b.Thinking)
			out.Message.Thinking = append(out.Message.Thinking, ThinkingBlock{Type: "thinking", Thinking: b.Thinking, Signature: b.Signature})
		case "redacted_thinking":
			out.Message.Thinking = append(out.Message.Thinking, ThinkingBlock{Type: "redacted_thinking", Data: b.Data})
		case "tool_use":
			args := strings.TrimSpace(string(b.Input))
			if args == "" || args == "null" {
				args = "{}"
			}
			out.Message.ToolCalls = append(out.Message.ToolCalls, ToolCall{ID: b.ID, Type: "function", Function: FunctionCall{Name: b.Name, Arguments: args}})
		}
	}
	out.Message.Content = content.String()
	out.Reasoning = reasoning.String()
}

func parseAnthropicBlocking(r io.Reader) (*Response, error) {
	var w struct {
		Type       string      `json:"type"`
		Content    []*antBlock `json:"content"`
		StopReason string      `json:"stop_reason"`
		Usage      *antUsage   `json:"usage"`
		Error      *antError   `json:"error"`
	}
	if err := json.NewDecoder(r).Decode(&w); err != nil {
		return nil, fmt.Errorf("decode LLM response: %w", err)
	}
	if w.Error != nil && (w.Error.Type != "" || w.Error.Message != "") {
		return nil, w.Error.err()
	}
	if w.Content == nil && w.StopReason == "" {
		return nil, errors.New("LLM response contained no content")
	}
	out := &Response{Message: Message{Role: "assistant"}}
	antAssemble(w.Content, out)
	if w.Usage != nil {
		out.Usage = w.Usage.usage()
	}
	antFinish(w.StopReason, out)
	return out, nil
}

type antEvent struct {
	Type         string    `json:"type"`
	Index        int       `json:"index"`
	ContentBlock *antBlock `json:"content_block"`
	Delta        *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Message *struct {
		Usage *antUsage `json:"usage"`
	} `json:"message"`
	Usage *antUsage `json:"usage"`
	Error *antError `json:"error"`
}

// ParseAnthropicStream assembles a streamed /v1/messages reply from an SSE
// body. Text deltas go to the text sink; thinking ends up in Response.Reasoning
// and, with its signature, in Message.Thinking.
func ParseAnthropicStream(r io.Reader, s Sinks) (*Response, error) {
	out := &Response{Message: Message{Role: "assistant"}}
	var blocks []*antBlock
	byIndex := map[int]*antBlock{}
	inputs := map[int]*strings.Builder{}
	var usage antUsage
	gotUsage, done := false, false
	stop := ""
	var streamErr error

	err := sse.Read(r, func(ev sse.Event) bool {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return true
		}
		var e antEvent
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			slog.Debug("skipping unparseable stream chunk", "data", truncate(data, 200))
			return true
		}
		switch e.Type {
		case "message_start":
			if e.Message != nil && e.Message.Usage != nil {
				usage.merge(e.Message.Usage)
				gotUsage = true
			}
		case "content_block_start":
			if e.ContentBlock == nil {
				return true
			}
			b := e.ContentBlock
			if b.Type == "tool_use" {
				inputs[e.Index] = &strings.Builder{}
				if raw := strings.TrimSpace(string(b.Input)); raw != "" && raw != "{}" && raw != "null" {
					inputs[e.Index].WriteString(raw)
				}
				b.Input = nil
			}
			if b.Type == "text" && b.Text != "" {
				s.text(b.Text)
			}
			byIndex[e.Index] = b
			blocks = append(blocks, b)
		case "content_block_delta":
			b := byIndex[e.Index]
			if b == nil || e.Delta == nil {
				return true
			}
			switch e.Delta.Type {
			case "text_delta":
				b.Text += e.Delta.Text
				s.text(e.Delta.Text)
			case "thinking_delta":
				b.Thinking += e.Delta.Thinking
				s.reasoning(e.Delta.Thinking)
			case "signature_delta":
				b.Signature += e.Delta.Signature
			case "input_json_delta":
				if in := inputs[e.Index]; in != nil {
					in.WriteString(e.Delta.PartialJSON)
				}
			}
		case "content_block_stop":
			if b := byIndex[e.Index]; b != nil && b.Type == "tool_use" {
				if in := inputs[e.Index]; in != nil {
					b.Input = json.RawMessage(in.String())
				}
			}
		case "message_delta":
			if e.Delta != nil && e.Delta.StopReason != "" {
				stop = e.Delta.StopReason
			}
			if e.Usage != nil {
				usage.merge(e.Usage)
				gotUsage = true
			}
		case "message_stop":
			done = true
			return false
		case "error":
			if e.Error != nil {
				streamErr = e.Error.err()
			} else {
				streamErr = &StatusError{Code: 500, Body: "stream error: " + truncate(data, 1000)}
			}
			return false
		}
		return true
	})
	if streamErr != nil {
		return nil, streamErr
	}
	if err != nil && !done {
		return nil, fmt.Errorf("reading LLM stream: %w", err)
	}
	// Tool inputs of blocks that never saw content_block_stop.
	for i, b := range byIndex {
		if b.Type == "tool_use" && b.Input == nil {
			if in := inputs[i]; in != nil {
				b.Input = json.RawMessage(in.String())
			}
		}
	}
	antAssemble(blocks, out)
	if gotUsage {
		out.Usage = usage.usage()
	}
	antFinish(stop, out)
	return out, nil
}
