package ctxengine

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"agent-cli/internal/llm"
)

// SummaryPrompt instructs the out-of-band summarizer.
const SummaryPrompt = `You are summarizing technical actions for an autonomous agent to conserve context.
Produce a concise, factual technical summary covering:
1. Original goal and user intent.
2. Files examined, created, modified, or deleted.
3. Commands executed, test results, and error logs encountered.
4. Current roadblocks, pending tasks, and next steps.`

// Splice markers inserted in place of compacted turns.
const (
	SummaryHeader = "[CONVERSATION SUMMARY - PREVIOUS TURNS COMPACTED]:\n"
	SummaryAck    = "Understood. I will continue the task using this context."
	DroppedHeader = "[EARLIER CONVERSATION DROPPED TO SAVE CONTEXT - summary unavailable]\n"
)

// Defaults of the context window and compaction threshold, used when
// neither the phase (AGENT_LLM_<PHASE>_CONTEXT_TOKENS) nor
// AGENT_MAX_CONTEXT_TOKENS / AGENT_COMPACT_THRESHOLD set them.
const (
	DefaultMaxTokens = 128000
	DefaultThreshold = 0.75
	// MinMaxTokens is the smallest usable context window.
	MinMaxTokens = 2048
)

// Summarizer produces a summary of a rendered transcript.
type Summarizer func(ctx context.Context, system, transcript string) (string, error)

// Compactor keeps a history inside its token budget.
type Compactor struct {
	Counter   *Counter
	Summarize Summarizer
	MaxTokens int
	Threshold float64
	KeepUnits int // most recent units kept verbatim (default 4)
	// Clear, if set, stubs stale large tool outputs before each step
	// (clear.go); nil = off.
	Clear *Clearer
}

// Budget returns the token count at which compaction triggers.
func (c *Compactor) Budget() int { return int(float64(c.MaxTokens) * c.Threshold) }

// Usage returns the current token usage of history plus tool schemas.
func (c *Compactor) Usage(msgs []llm.Message, toolTokens int) int {
	return c.Counter.CountMessages(msgs) + toolTokens
}

// Needed reports whether the history has crossed the compaction threshold.
func (c *Compactor) Needed(msgs []llm.Message, toolTokens int) bool {
	return c.Usage(msgs, toolTokens) >= c.Budget()
}

// Result describes what a compaction did.
type Result struct {
	Before, After int
	Summarized    int // messages folded into the summary
	Fallback      bool
}

// Compact shrinks msgs (msgs[0] is the pinned system prompt) below the
// budget. force compacts even when below the threshold.
func (c *Compactor) Compact(ctx context.Context, msgs []llm.Message, toolTokens int, force bool) ([]llm.Message, Result, error) {
	res := Result{Before: c.Usage(msgs, toolTokens)}
	if !force && res.Before < c.Budget() {
		res.After = res.Before
		return msgs, res, nil
	}
	keep := c.KeepUnits
	if keep <= 0 {
		keep = 4
	}

	out := msgs
	for _, k := range []int{keep, 2} {
		units := Units(out)
		if len(units) <= k {
			continue
		}
		next, n, fallback, err := c.summarizeOnce(ctx, out, units, k)
		if err != nil {
			return msgs, res, err
		}
		out = next
		res.Summarized += n
		res.Fallback = res.Fallback || fallback
		if c.Usage(out, toolTokens) < c.Budget() {
			break
		}
	}

	// Last resort: shrink the oldest kept tool outputs.
	if c.Usage(out, toolTokens) >= c.Budget() {
		out = append([]llm.Message(nil), out...)
		for i := range out {
			if out[i].Role != "tool" {
				continue
			}
			out[i].Content = ClampTo(out[i].Content, 20, 2048, 6, 14) + "\n[output trimmed to save context]"
			if c.Usage(out, toolTokens) < c.Budget() {
				break
			}
		}
	}
	res.After = c.Usage(out, toolTokens)
	return out, res, nil
}

func (c *Compactor) summarizeOnce(ctx context.Context, msgs []llm.Message, units [][]llm.Message, keep int) ([]llm.Message, int, bool, error) {
	old := units[:len(units)-keep]
	kept := units[len(units)-keep:]
	var oldMsgs []llm.Message
	for _, u := range old {
		oldMsgs = append(oldMsgs, u...)
	}

	transcript := c.render(oldMsgs)
	summary, err := c.Summarize(ctx, SummaryPrompt, transcript)
	if err == nil {
		summary = llm.StripThink(summary)
	}
	fallback := false
	var spliced llm.Message
	switch {
	case err == nil && summary != "":
		spliced = llm.Message{Role: "user", Content: SummaryHeader + summary}
	case ctx.Err() != nil:
		return nil, 0, false, ctx.Err()
	default:
		slog.Warn("compaction summary failed; dropping oldest turns", "err", err)
		fallback = true
		spliced = llm.Message{Role: "user", Content: DroppedHeader + "The original request was:\n" + ClampTo(firstUserText(oldMsgs), 40, 4096, 20, 20)}
	}

	out := []llm.Message{msgs[0], spliced, {Role: "assistant", Content: SummaryAck}}
	for _, u := range kept {
		out = append(out, u...)
	}
	return out, len(oldMsgs), fallback, nil
}

// render turns messages into a plain-text transcript for the summarizer,
// shrinking tool output until it fits in half of the context window.
func (c *Compactor) render(msgs []llm.Message) string {
	budget := c.MaxTokens / 2
	var s string
	for _, limit := range []int{4096, 1024, 256} {
		s = renderWith(msgs, limit)
		if c.Counter.Count(s) <= budget {
			return s
		}
	}
	// Still too large: keep the beginning (original goal) and the most recent part.
	maxBytes := budget * 3
	if len(s) > maxBytes {
		head := maxBytes / 5
		s = cutRunes(s, head) + "\n... [middle of transcript omitted] ...\n" + s[len(s)-(maxBytes-head):]
	}
	return s
}

func renderWith(msgs []llm.Message, toolLimit int) string {
	var b strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case "user":
			fmt.Fprintf(&b, "USER:\n%s\n", m.Content)
			if len(m.Images) > 0 {
				fmt.Fprintf(&b, "[%d screenshot(s) attached]\n", len(m.Images))
			}
			b.WriteString("\n")
		case "assistant":
			if m.Content != "" {
				fmt.Fprintf(&b, "ASSISTANT:\n%s\n\n", m.Content)
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "ASSISTANT CALLED %s(%s)\n\n", tc.Function.Name, cutRunes(tc.Function.Arguments, toolLimit))
			}
		case "tool":
			fmt.Fprintf(&b, "TOOL RESULT:\n%s\n\n", ClampTo(m.Content, 40, toolLimit, 12, 28))
		default:
			fmt.Fprintf(&b, "%s:\n%s\n\n", strings.ToUpper(m.Role), m.Content)
		}
	}
	return b.String()
}

func firstUserText(msgs []llm.Message) string {
	for _, m := range msgs {
		if m.Role == "user" {
			return strings.TrimPrefix(m.Content, SummaryHeader)
		}
	}
	return "(unknown)"
}

// PruneImages keeps only the newest keep images in the history; older ones
// are replaced by a text note so they stop costing context.
func PruneImages(msgs []llm.Message, keep int) []llm.Message {
	seen := 0
	var out []llm.Message
	for i := len(msgs) - 1; i >= 0; i-- {
		n := len(msgs[i].Images)
		if n == 0 {
			continue
		}
		if seen+n <= keep {
			seen += n
			continue
		}
		if out == nil {
			out = append([]llm.Message(nil), msgs...)
		}
		m := out[i]
		allowed := max(keep-seen, 0)
		seen += allowed
		m.Images = append([]string(nil), m.Images[n-allowed:]...)
		m.Content += fmt.Sprintf("\n[%d older screenshot(s) removed to save context]", n-allowed)
		if len(m.Images) == 0 {
			m.Images = nil
		}
		out[i] = m
	}
	if out == nil {
		return msgs
	}
	return out
}

// Units groups msgs[1:] into atomic units that must never be split: a user
// message, or an assistant message together with all of its tool results.
func Units(msgs []llm.Message) [][]llm.Message {
	var units [][]llm.Message
	for _, m := range msgs[1:] {
		if m.Role == "tool" && len(units) > 0 {
			units[len(units)-1] = append(units[len(units)-1], m)
			continue
		}
		units = append(units, []llm.Message{m})
	}
	return units
}

// Sanitize repairs a history so every assistant tool call has a result and
// no tool result is orphaned. It is used after interruptions and on resume.
func Sanitize(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == "tool" {
			continue // orphan: proper results are consumed below
		}
		out = append(out, m)
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		results := map[string]llm.Message{}
		j := i + 1
		for ; j < len(msgs) && msgs[j].Role == "tool"; j++ {
			results[msgs[j].ToolCallID] = msgs[j]
		}
		for _, tc := range m.ToolCalls {
			if r, ok := results[tc.ID]; ok {
				out = append(out, r)
			} else {
				out = append(out, llm.Message{Role: "tool", ToolCallID: tc.ID, Content: "[tool execution was interrupted; no result]"})
			}
		}
		i = j - 1
	}
	return out
}
