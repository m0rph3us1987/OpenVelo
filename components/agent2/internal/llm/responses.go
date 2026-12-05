package llm

// OpenAI Responses API (/responses) support. Selected by APIType
// "responses" (or a legacy base URL ending in "/responses") — needed e.g. by Azure models that reject tool
// calls with reasoning on /chat/completions.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"agent-cli/internal/sse"
)

// responsesBody converts a Request into a /responses request body.
func (c *Client) responsesBody(req Request, stream bool) map[string]any {
	input := make([]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch m.Role {
		case "tool":
			input = append(input, map[string]any{"type": "function_call_output", "call_id": m.ToolCallID, "output": m.Content})
		case "assistant":
			if m.Content != "" {
				input = append(input, map[string]any{"role": "assistant", "content": m.Content})
			}
			for _, tc := range m.ToolCalls {
				args := tc.Function.Arguments
				if args == "" {
					args = "{}"
				}
				input = append(input, map[string]any{"type": "function_call", "call_id": tc.ID, "name": tc.Function.Name, "arguments": args})
			}
		default: // system, user
			if len(m.Images) == 0 {
				input = append(input, map[string]any{"role": m.Role, "content": m.Content})
				continue
			}
			parts := make([]map[string]any, 0, len(m.Images)+1)
			if m.Content != "" {
				parts = append(parts, map[string]any{"type": "input_text", "text": m.Content})
			}
			for _, img := range m.Images {
				parts = append(parts, map[string]any{"type": "input_image", "image_url": img})
			}
			input = append(input, map[string]any{"role": m.Role, "content": parts})
		}
	}
	body := map[string]any{
		"model":  c.Model,
		"input":  input,
		"stream": stream,
		"store":  false,
	}
	c.cacheKey(body, req)
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			def := map[string]any{"type": "function", "name": t.Function.Name}
			if t.Function.Description != "" {
				def["description"] = t.Function.Description
			}
			if len(t.Function.Parameters) > 0 {
				def["parameters"] = t.Function.Parameters
			}
			tools = append(tools, def)
		}
		body["tools"] = tools
		if req.ToolChoice != "" {
			body["tool_choice"] = req.ToolChoice
		}
	}
	if req.MaxTokens > 0 {
		body["max_output_tokens"] = req.MaxTokens
	} else if c.MaxOutputTokens > 0 {
		body["max_output_tokens"] = c.MaxOutputTokens
	}
	if e := c.effort(); e != "" {
		body["reasoning"] = map[string]any{"effort": e}
	}
	return body
}

type respContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type respItem struct {
	Type      string        `json:"type"` // message, function_call, reasoning
	CallID    string        `json:"call_id"`
	Name      string        `json:"name"`
	Arguments string        `json:"arguments"`
	Content   []respContent `json:"content"`
	Summary   []respContent `json:"summary"`
}

type respError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *respError) err() error {
	code := 400
	switch {
	case strings.Contains(e.Code, "rate_limit"):
		code = 429
	case strings.Contains(e.Code, "server_error"):
		code = 500
	}
	return classifyStatus(code, strings.TrimSpace(e.Code+" "+e.Message))
}

type respObject struct {
	Status            string     `json:"status"`
	Output            []respItem `json:"output"`
	Error             *respError `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Usage *struct {
		InputTokens        int `json:"input_tokens"`
		OutputTokens       int `json:"output_tokens"`
		TotalTokens        int `json:"total_tokens"`
		InputTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		OutputTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	} `json:"usage"`
}

// finish fills usage and finish reason from the final response object.
func (o *respObject) finish(out *Response) {
	if u := o.Usage; u != nil {
		out.Usage = &Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, TotalTokens: u.TotalTokens}
		if u.InputTokensDetails != nil {
			out.Usage.CachedTokens = u.InputTokensDetails.CachedTokens
		}
		if u.OutputTokensDetails != nil {
			out.Usage.ReasoningTokens = u.OutputTokensDetails.ReasoningTokens
		}
		if out.Usage.TotalTokens == 0 {
			out.Usage.TotalTokens = u.InputTokens + u.OutputTokens
		}
	}
	switch {
	case o.IncompleteDetails != nil && o.IncompleteDetails.Reason == "content_filter":
		out.FinishReason = "content_filter"
	case len(out.Message.ToolCalls) > 0:
		out.FinishReason = "tool_calls"
	case o.IncompleteDetails != nil && o.IncompleteDetails.Reason == "max_output_tokens":
		out.FinishReason = "length"
	case o.IncompleteDetails != nil && o.IncompleteDetails.Reason != "":
		out.FinishReason = o.IncompleteDetails.Reason
	default:
		out.FinishReason = "stop"
	}
}

func parseResponsesBlocking(r io.Reader) (*Response, error) {
	var o respObject
	if err := json.NewDecoder(r).Decode(&o); err != nil {
		return nil, fmt.Errorf("decode LLM response: %w", err)
	}
	if o.Error != nil && o.Error.Message != "" {
		return nil, o.Error.err()
	}
	out := &Response{Message: Message{Role: "assistant"}}
	var content, reasoning strings.Builder
	for _, it := range o.Output {
		switch it.Type {
		case "message":
			for _, p := range it.Content {
				if p.Type == "output_text" {
					content.WriteString(p.Text)
				}
			}
		case "reasoning":
			for _, p := range it.Summary {
				reasoning.WriteString(p.Text)
			}
		case "function_call":
			out.Message.ToolCalls = append(out.Message.ToolCalls, ToolCall{
				ID: it.CallID, Type: "function",
				Function: FunctionCall{Name: it.Name, Arguments: it.Arguments},
			})
		}
	}
	if len(o.Output) == 0 && (o.IncompleteDetails == nil || o.IncompleteDetails.Reason != "content_filter") {
		return nil, errors.New("LLM response contained no output")
	}
	out.Message.Content = content.String()
	out.Reasoning = reasoning.String()
	o.finish(out)
	return out, nil
}

type respEvent struct {
	Type        string      `json:"type"`
	OutputIndex int         `json:"output_index"`
	Delta       string      `json:"delta"`
	Item        *respItem   `json:"item"`
	Response    *respObject `json:"response"`
	Code        string      `json:"code"`
	Message     string      `json:"message"`
	Error       *respError  `json:"error"`
}

// ParseResponsesStream assembles a streamed /responses reply from an SSE body.
// Function calls are tracked by output_index.
func ParseResponsesStream(r io.Reader, s Sinks) (*Response, error) {
	out := &Response{Message: Message{Role: "assistant"}}
	var content, reasoning strings.Builder
	var calls []*ToolCall
	byIndex := map[int]*ToolCall{}
	var final *respObject
	var streamErr error

	err := sse.Read(r, func(ev sse.Event) bool {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return true
		}
		if data == "[DONE]" {
			return false
		}
		var e respEvent
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			slog.Debug("skipping unparseable stream chunk", "data", truncate(data, 200))
			return true
		}
		switch e.Type {
		case "response.output_text.delta":
			content.WriteString(e.Delta)
			s.text(e.Delta)
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			reasoning.WriteString(e.Delta)
			s.reasoning(e.Delta)
		case "response.output_item.added", "response.output_item.done":
			if e.Item == nil || e.Item.Type != "function_call" {
				return true
			}
			cur := byIndex[e.OutputIndex]
			if cur == nil {
				cur = &ToolCall{Type: "function"}
				byIndex[e.OutputIndex] = cur
				calls = append(calls, cur)
			}
			if e.Item.CallID != "" {
				cur.ID = e.Item.CallID
			}
			if e.Item.Name != "" {
				cur.Function.Name = e.Item.Name
			}
			if e.Item.Arguments != "" {
				cur.Function.Arguments = e.Item.Arguments // .done carries the complete arguments
			}
		case "response.function_call_arguments.delta":
			if cur := byIndex[e.OutputIndex]; cur != nil {
				cur.Function.Arguments += e.Delta
			}
		case "response.completed", "response.incomplete":
			final = e.Response
			return false
		case "response.failed":
			if e.Response != nil && e.Response.Error != nil && (e.Response.Error.Code != "" || e.Response.Error.Message != "") {
				streamErr = e.Response.Error.err()
			} else {
				// No structured error: keep the raw event so the cause is visible (retryable).
				streamErr = &StatusError{Code: 500, Body: "response failed: " + truncate(data, 1000)}
			}
			return false
		case "error":
			switch {
			case e.Error != nil && (e.Error.Code != "" || e.Error.Message != ""):
				streamErr = e.Error.err()
			case e.Code != "" || e.Message != "":
				streamErr = (&respError{Code: e.Code, Message: e.Message}).err()
			default:
				streamErr = &StatusError{Code: 500, Body: "stream error: " + truncate(data, 1000)}
			}
			return false
		}
		return true
	})
	if streamErr != nil {
		return nil, streamErr
	}
	if err != nil && final == nil {
		return nil, fmt.Errorf("reading LLM stream: %w", err)
	}

	out.Message.Content = content.String()
	out.Reasoning = reasoning.String()
	for _, c := range calls {
		if c.Function.Name == "" {
			continue
		}
		out.Message.ToolCalls = append(out.Message.ToolCalls, *c)
	}
	if final == nil {
		final = &respObject{}
	}
	final.finish(out)
	return out, nil
}
