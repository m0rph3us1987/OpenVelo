package ctxengine

import (
	"fmt"
	"strings"

	"agent-cli/internal/llm"
)

// ClearedPrefix starts the stub that replaces a cleared tool output.
const ClearedPrefix = "[output of "

// Defaults of the stale tool-output clearing (AGENT_CLEAR_TOOL_*).
const (
	DefaultClearKeep    = 8
	DefaultClearMin     = 1000
	DefaultClearTrigger = 15000
)

// DefaultClearExempt are tools whose results are never cleared: subagent
// final reports and stage outcomes are the coordinator's only record.
var DefaultClearExempt = []string{"subagent_wait", "complete_stage"}

// Clearer replaces large tool outputs that are no longer recent with a short
// stub, long before compaction would trigger. Each step resends the whole
// history, so a 10k-token file read 30 steps ago has cost 300k input
// tokens by now. Clearing edits older messages and therefore breaks the
// provider's prompt cache from that point on; it runs in batches (only when
// at least Trigger tokens can be cleared at once) so that happens rarely.
type Clearer struct {
	KeepUnits int             // newest units never touched (an assistant turn with its tool results, or a user turn)
	MinTokens int             // only results at least this large are cleared
	Trigger   int             // clear only when the clearable outputs add up to this many tokens
	Exempt    map[string]bool // tool names never cleared
}

// NewClearer returns a clearer with the given settings (<= 0 = default)
// and DefaultClearExempt.
func NewClearer(keep, minTokens, trigger int) *Clearer {
	c := &Clearer{KeepUnits: keep, MinTokens: minTokens, Trigger: trigger, Exempt: map[string]bool{}}
	if c.KeepUnits <= 0 {
		c.KeepUnits = DefaultClearKeep
	}
	if c.MinTokens <= 0 {
		c.MinTokens = DefaultClearMin
	}
	if c.Trigger <= 0 {
		c.Trigger = DefaultClearTrigger
	}
	for _, n := range DefaultClearExempt {
		c.Exempt[n] = true
	}
	return c
}

// Clear returns msgs with the stale large tool outputs stubbed (a copy;
// msgs is not modified), the number of outputs cleared and the tokens
// saved. Below the trigger it returns msgs unchanged.
func (c *Clearer) Clear(counter *Counter, msgs []llm.Message) ([]llm.Message, int, int) {
	if c == nil || len(msgs) < 2 {
		return msgs, 0, 0
	}
	units := Units(msgs)
	if len(units) <= c.KeepUnits {
		return msgs, 0, 0
	}
	// msgs[1:] maps 1:1 onto the concatenated units.
	stale := 0
	for _, u := range units[:len(units)-c.KeepUnits] {
		stale += len(u)
	}
	names := map[string]string{} // tool call id -> tool name
	type hit struct{ i, tokens int }
	var hits []hit
	total := 0
	for i := 1; i <= stale; i++ {
		m := msgs[i]
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				names[tc.ID] = tc.Function.Name
			}
			continue
		}
		if m.Role != "tool" || strings.HasPrefix(m.Content, ClearedPrefix) || c.Exempt[c.name(m, names)] {
			continue
		}
		if n := counter.Count(m.Content); n >= c.MinTokens {
			hits = append(hits, hit{i, n})
			total += n
		}
	}
	if total < c.Trigger {
		return msgs, 0, 0
	}
	out := append([]llm.Message(nil), msgs...)
	saved := 0
	for _, h := range hits {
		m := out[h.i]
		m.Content = fmt.Sprintf("%s%s cleared to save context (%d tokens); re-run the tool if you need it again]",
			ClearedPrefix, c.name(m, names), h.tokens)
		saved += h.tokens - counter.Count(m.Content)
		out[h.i] = m
	}
	return out, len(hits), saved
}

func (c *Clearer) name(m llm.Message, names map[string]string) string {
	if n := names[m.ToolCallID]; n != "" {
		return n
	}
	if m.Name != "" {
		return m.Name
	}
	return "tool"
}
