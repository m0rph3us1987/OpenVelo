// Package ctxengine manages the conversation context: token budgeting,
// head/tail output clamping and LLM-driven compaction.
package ctxengine

import (
	"encoding/json"
	"log/slog"
	"sync"

	"github.com/pkoukk/tiktoken-go"
	tiktoken_loader "github.com/pkoukk/tiktoken-go-loader"

	"agent-cli/internal/llm"
)

// perMessageOverhead approximates the role/formatting tokens each chat
// message costs on top of its content.
const perMessageOverhead = 4

// ImageTokens is the flat budget charged per attached image.
const ImageTokens = 1500

// Counter estimates token counts with the cl100k_base BPE. The exact
// tokenizer of the target model differs, so the result is an estimate that
// is consistently close enough for budgeting.
type Counter struct {
	enc   *tiktoken.Tiktoken
	mu    sync.Mutex
	cache map[string]int
}

var loaderOnce sync.Once

// NewCounter returns a Counter. If the BPE cannot be loaded it falls back to
// a 4-chars-per-token heuristic.
func NewCounter() *Counter {
	loaderOnce.Do(func() { tiktoken.SetBpeLoader(tiktoken_loader.NewOfflineLoader()) })
	enc, err := tiktoken.GetEncoding("cl100k_base")
	if err != nil {
		slog.Warn("tiktoken unavailable, using heuristic token counts", "err", err)
	}
	return &Counter{enc: enc, cache: map[string]int{}}
}

// Count returns the token count of s.
func (c *Counter) Count(s string) int {
	if s == "" {
		return 0
	}
	if c.enc == nil {
		return (len(s) + 3) / 4
	}
	// Long strings (tool outputs, file contents) get re-counted every step;
	// cache them by content.
	cacheable := len(s) > 256
	if cacheable {
		c.mu.Lock()
		n, ok := c.cache[s]
		c.mu.Unlock()
		if ok {
			return n
		}
	}
	n := len(c.enc.EncodeOrdinary(s))
	if cacheable {
		c.mu.Lock()
		if len(c.cache) > 4096 {
			c.cache = map[string]int{}
		}
		c.cache[s] = n
		c.mu.Unlock()
	}
	return n
}

// CountMessage returns the approximate token cost of one message.
func (c *Counter) CountMessage(m llm.Message) int {
	n := perMessageOverhead + c.Count(m.Content) + c.Count(m.Name) + len(m.Images)*ImageTokens
	for _, tc := range m.ToolCalls {
		n += perMessageOverhead + c.Count(tc.Function.Name) + c.Count(tc.Function.Arguments)
	}
	return n
}

// CountMessages returns the token cost of a whole history.
func (c *Counter) CountMessages(msgs []llm.Message) int {
	n := 3 // reply priming
	for _, m := range msgs {
		n += c.CountMessage(m)
	}
	return n
}

// CountTools returns the token cost of the tool schemas sent with each request.
func (c *Counter) CountTools(defs []llm.ToolDef) int {
	if len(defs) == 0 {
		return 0
	}
	b, _ := json.Marshal(defs)
	return c.Count(string(b))
}
