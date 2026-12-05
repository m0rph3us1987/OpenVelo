// Package llm is a dependency-free client for OpenAI-compatible
// /chat/completions endpoints with streaming and tool calling.
package llm

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Message is one chat message in OpenAI wire format.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	Images     []string   `json:"-"` // data URLs; sent as image_url content parts
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
	// Thinking holds the provider's signed reasoning blocks of an assistant
	// message (Anthropic extended thinking). They are replayed to the same
	// dialect only and never sent in OpenAI wire format.
	Thinking []ThinkingBlock `json:"-"`
}

// ThinkingBlock is one Anthropic thinking or redacted_thinking block.
type ThinkingBlock struct {
	Type      string // "thinking" or "redacted_thinking"
	Thinking  string
	Signature string
	Data      string // redacted_thinking payload
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

// messageJSON mirrors Message with a polymorphic content field.
type messageJSON struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

// MarshalJSON sends content as a plain string, or as OpenAI content parts
// when the message carries images.
func (m Message) MarshalJSON() ([]byte, error) {
	var content []byte
	var err error
	if len(m.Images) == 0 {
		content, err = json.Marshal(m.Content)
	} else {
		parts := make([]contentPart, 0, len(m.Images)+1)
		if m.Content != "" {
			parts = append(parts, contentPart{Type: "text", Text: m.Content})
		}
		for _, img := range m.Images {
			parts = append(parts, contentPart{Type: "image_url", ImageURL: &imageURL{URL: img}})
		}
		content, err = json.Marshal(parts)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(messageJSON{Role: m.Role, Content: content, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID, Name: m.Name})
}

// UnmarshalJSON accepts string, null or content-part content.
func (m *Message) UnmarshalJSON(b []byte) error {
	var w messageJSON
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*m = Message{Role: w.Role, ToolCalls: w.ToolCalls, ToolCallID: w.ToolCallID, Name: w.Name}
	c := strings.TrimSpace(string(w.Content))
	switch {
	case c == "" || c == "null":
	case c[0] == '"':
		return json.Unmarshal(w.Content, &m.Content)
	case c[0] == '[':
		var parts []contentPart
		if err := json.Unmarshal(w.Content, &parts); err != nil {
			return err
		}
		var texts []string
		for _, p := range parts {
			switch {
			case p.Type == "text":
				texts = append(texts, p.Text)
			case p.ImageURL != nil:
				m.Images = append(m.Images, p.ImageURL.URL)
			}
		}
		m.Content = strings.Join(texts, "\n")
	}
	return nil
}

// ToolCall is an assistant request to invoke a function.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall carries the function name and raw JSON arguments.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolDef is a function definition advertised to the model.
type ToolDef struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

// FunctionDef describes a callable function and its JSON-schema parameters.
type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// Usage is the token accounting returned by the server (if any).
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	CachedTokens     int `json:"cached_tokens,omitempty"`      // prompt tokens read from the provider's cache
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"` // prompt tokens written to the cache
	ReasoningTokens  int `json:"reasoning_tokens,omitempty"`   // completion tokens spent on reasoning
}

// Request is a chat completion request.
type Request struct {
	Messages   []Message
	Tools      []ToolDef
	ToolChoice string // "", "auto", "none"
	MaxTokens  int
	// CacheKey groups requests that share a prefix (one agent's
	// conversation) for the provider's prompt cache: OpenAI-style
	// prompt_cache_key (Chat and Responses; dropped when the server rejects
	// it). "" = not sent.
	CacheKey string
}

// Response is a fully assembled chat completion.
type Response struct {
	Message      Message
	Reasoning    string
	FinishReason string
	Usage        *Usage
}

// Sinks receive the parts of a completion as they arrive. A nil function is
// ignored. Text is the assistant's answer, Reasoning the model's reasoning
// (thinking) text.
type Sinks struct {
	Text      func(string)
	Reasoning func(string)
}

// text sends s to the text sink (if any).
func (s Sinks) text(v string) {
	if s.Text != nil && v != "" {
		s.Text(v)
	}
}

// reasoning sends s to the reasoning sink (if any).
func (s Sinks) reasoning(v string) {
	if s.Reasoning != nil && v != "" {
		s.Reasoning(v)
	}
}

var thinkRe = regexp.MustCompile(`(?s)<think>.*?</think>`)

// StripThink removes <think>…</think> reasoning blocks (emitted inline by
// MiniMax, DeepSeek, Qwen and others). An unterminated block is dropped too.
func StripThink(s string) string {
	s = thinkRe.ReplaceAllString(s, "")
	if i := strings.Index(s, "<think>"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// ThinkFilter hides <think>…</think> blocks from a stream of text deltas,
// coping with tags split across chunk boundaries.
type ThinkFilter struct {
	Out     func(string)
	Thought func(string) // optional sink for reasoning text
	inThink bool
	started bool
	buf     string
}

const (
	openTag  = "<think>"
	closeTag = "</think>"
)

// Write feeds a delta into the filter.
func (f *ThinkFilter) Write(s string) {
	f.buf += s
	for {
		if !f.inThink {
			if i := strings.Index(f.buf, openTag); i >= 0 {
				f.emit(f.buf[:i])
				f.buf = f.buf[i+len(openTag):]
				f.inThink = true
				continue
			}
			keep := partialSuffix(f.buf, openTag)
			f.emit(f.buf[:len(f.buf)-keep])
			f.buf = f.buf[len(f.buf)-keep:]
			return
		}
		if i := strings.Index(f.buf, closeTag); i >= 0 {
			f.think(f.buf[:i])
			f.buf = f.buf[i+len(closeTag):]
			f.inThink = false
			continue
		}
		keep := partialSuffix(f.buf, closeTag)
		f.think(f.buf[:len(f.buf)-keep])
		f.buf = f.buf[len(f.buf)-keep:]
		return
	}
}

// Flush emits any buffered text that turned out not to be a tag.
func (f *ThinkFilter) Flush() {
	if !f.inThink {
		f.emit(f.buf)
	}
	f.buf = ""
}

func (f *ThinkFilter) emit(s string) {
	if !f.started {
		// drop the blank lines models emit after a reasoning block
		s = strings.TrimLeft(s, " \t\r\n")
		f.started = s != ""
	}
	if s != "" && f.Out != nil {
		f.Out(s)
	}
}

func (f *ThinkFilter) think(s string) {
	if s != "" && f.Thought != nil {
		f.Thought(s)
	}
}

// partialSuffix returns the length of the longest suffix of s that is a
// proper prefix of tag.
func partialSuffix(s, tag string) int {
	max := len(tag) - 1
	if len(s) < max {
		max = len(s)
	}
	for n := max; n > 0; n-- {
		if strings.HasSuffix(s, tag[:n]) {
			return n
		}
	}
	return 0
}
