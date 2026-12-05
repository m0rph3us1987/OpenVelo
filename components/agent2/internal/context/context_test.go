package ctxengine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"agent-cli/internal/llm"
)

func numbered(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

func TestClampShortUnchanged(t *testing.T) {
	in := numbered(100)
	if got := Clamp(in); got != strings.TrimRight(in, "\n") {
		t.Fatalf("100 lines should be unchanged")
	}
}

func TestClampHeadTail(t *testing.T) {
	out := Clamp(numbered(250))
	lines := strings.Split(out, "\n")
	if lines[0] != "line 1" || lines[29] != "line 30" {
		t.Fatalf("head wrong: %q %q", lines[0], lines[29])
	}
	if !strings.Contains(out, "[Truncated 150 lines of output]") {
		t.Fatalf("missing marker:\n%s", out)
	}
	if lines[len(lines)-1] != "line 250" || !strings.Contains(out, "\nline 181\n") || strings.Contains(out, "\nline 180\n") {
		t.Fatalf("tail should be lines 181-250")
	}
}

func TestClampBytes(t *testing.T) {
	// 50 lines of 1KB: under the line limit, over the 16KB limit.
	line := strings.Repeat("x", 1000)
	var b strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&b, "%02d%s\n", i, line)
	}
	out := Clamp(b.String())
	if len(out) > MaxBytes+200 {
		t.Fatalf("output %d bytes exceeds limit", len(out))
	}
	if !strings.HasPrefix(out, "00") || !strings.Contains(out, "49"+line[:10]) || !strings.Contains(out, "Truncated") {
		t.Fatalf("expected head, tail and marker")
	}
}

func TestClampLongLine(t *testing.T) {
	out := Clamp(strings.Repeat("é", 5000))
	if len(out) > MaxLineBytes+100 || !strings.Contains(out, "line truncated") {
		t.Fatalf("long line not truncated: %d bytes", len(out))
	}
}

func TestCounter(t *testing.T) {
	c := NewCounter()
	if c.enc == nil {
		t.Fatal("tiktoken offline loader failed")
	}
	if n := c.Count("hello world"); n != 2 {
		t.Fatalf("expected 2 tokens, got %d", n)
	}
}

func history(nTurns int) []llm.Message {
	msgs := []llm.Message{{Role: "system", Content: "sys"}}
	msgs = append(msgs, llm.Message{Role: "user", Content: "Refactor the project"})
	for i := 0; i < nTurns; i++ {
		id := fmt.Sprintf("c%d", i)
		msgs = append(msgs,
			llm.Message{Role: "assistant", Content: "step", ToolCalls: []llm.ToolCall{{ID: id, Type: "function", Function: llm.FunctionCall{Name: "bash_execute", Arguments: `{"command":"ls"}`}}}},
			llm.Message{Role: "tool", ToolCallID: id, Content: strings.Repeat("output data ", 200)},
		)
	}
	return msgs
}

func validPairs(t *testing.T, msgs []llm.Message) {
	t.Helper()
	if msgs[0].Role != "system" {
		t.Fatal("system prompt not pinned")
	}
	pending := map[string]bool{}
	for i, m := range msgs {
		switch m.Role {
		case "assistant":
			if len(pending) > 0 {
				t.Fatalf("msg %d: assistant before previous tool calls answered", i)
			}
			for _, tc := range m.ToolCalls {
				pending[tc.ID] = true
			}
		case "tool":
			if !pending[m.ToolCallID] {
				t.Fatalf("msg %d: orphan tool result %s", i, m.ToolCallID)
			}
			delete(pending, m.ToolCallID)
		default:
			if len(pending) > 0 {
				t.Fatalf("msg %d: %s before tool calls answered", i, m.Role)
			}
		}
	}
}

func TestUnits(t *testing.T) {
	u := Units(history(3))
	if len(u) != 4 || len(u[1]) != 2 {
		t.Fatalf("unexpected units: %d", len(u))
	}
}

func TestCompactSplice(t *testing.T) {
	c := &Compactor{Counter: NewCounter(), MaxTokens: 4000, Threshold: 0.75, KeepUnits: 4}
	var gotTranscript string
	c.Summarize = func(ctx context.Context, sys, tr string) (string, error) {
		gotTranscript = tr
		return "<think>hmm</think>Goal: refactor. Ran ls many times.", nil
	}
	msgs := history(20)
	if !c.Needed(msgs, 0) {
		t.Fatal("expected compaction to be needed")
	}
	out, res, err := c.Compact(context.Background(), msgs, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	validPairs(t, out)
	if out[1].Role != "user" || !strings.HasPrefix(out[1].Content, SummaryHeader) || strings.Contains(out[1].Content, "think") {
		t.Fatalf("bad summary message: %+v", out[1])
	}
	if out[2].Role != "assistant" || out[2].Content != SummaryAck {
		t.Fatalf("bad ack: %+v", out[2])
	}
	if len(out) != 3+8 {
		t.Fatalf("expected 4 kept units (8 msgs), got %d msgs", len(out)-3)
	}
	if !strings.Contains(gotTranscript, "Refactor the project") {
		t.Fatal("transcript missing original goal")
	}
	if res.After >= res.Before || res.After >= c.Budget() {
		t.Fatalf("compaction did not shrink enough: %+v", res)
	}
}

func TestCompactFallback(t *testing.T) {
	c := &Compactor{Counter: NewCounter(), MaxTokens: 4000, Threshold: 0.75}
	c.Summarize = func(ctx context.Context, sys, tr string) (string, error) { return "", errors.New("boom") }
	out, res, err := c.Compact(context.Background(), history(20), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	validPairs(t, out)
	if !res.Fallback || !strings.Contains(out[1].Content, "Refactor the project") {
		t.Fatalf("fallback should keep the original goal: %+v", out[1])
	}
}

func TestCompactRecursive(t *testing.T) {
	c := &Compactor{Counter: NewCounter(), MaxTokens: 4000, Threshold: 0.75}
	calls := 0
	c.Summarize = func(ctx context.Context, sys, tr string) (string, error) {
		calls++
		return fmt.Sprintf("summary #%d", calls), nil
	}
	msgs := history(20)
	for round := 0; round < 5; round++ {
		var err error
		msgs, _, err = c.Compact(context.Background(), msgs, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		validPairs(t, msgs)
		msgs = append(msgs, history(10)[2:]...)
	}
	if calls < 5 {
		t.Fatalf("expected repeated compactions, got %d", calls)
	}
}

func TestSanitize(t *testing.T) {
	msgs := []llm.Message{
		{Role: "system"},
		{Role: "tool", ToolCallID: "orphan"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "a"}, {ID: "b"}}},
		{Role: "tool", ToolCallID: "b", Content: "B"},
		{Role: "user", Content: "next"},
	}
	out := Sanitize(msgs)
	validPairs(t, out)
	if len(out) != 5 || out[2].ToolCallID != "a" || out[3].Content != "B" {
		t.Fatalf("unexpected sanitize result: %+v", out)
	}
}

func TestPruneImages(t *testing.T) {
	img := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("data:image/png;base64,%d", i)
		}
		return out
	}
	msgs := []llm.Message{
		{Role: "system"},
		{Role: "user", Content: "a", Images: img(2)},
		{Role: "user", Content: "b", Images: img(2)},
		{Role: "user", Content: "c", Images: img(1)},
	}
	out := PruneImages(msgs, 2)
	if len(out[3].Images) != 1 || len(out[2].Images) != 1 || out[1].Images != nil {
		t.Fatalf("unexpected pruning: %d %d %d", len(out[1].Images), len(out[2].Images), len(out[3].Images))
	}
	if !strings.Contains(out[1].Content, "2 older screenshot(s) removed") || len(msgs[1].Images) != 2 {
		t.Fatal("note missing or input mutated")
	}
	c := NewCounter()
	if c.CountMessage(msgs[1])-c.CountMessage(llm.Message{Role: "user", Content: "a"}) != 2*ImageTokens {
		t.Fatal("images not counted")
	}
}

// toolTurn is an assistant call of tool plus its result of n tokens-ish.
func toolTurn(id, tool, content string) []llm.Message {
	return []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Function: llm.FunctionCall{Name: tool, Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: id, Content: content},
	}
}

func TestClearerStubsStaleLargeOutputs(t *testing.T) {
	counter := NewCounter()
	big := strings.Repeat("word ", 3000) // well above MinTokens
	msgs := []llm.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "go"}}
	msgs = append(msgs, toolTurn("a", "read_file", big)...)
	msgs = append(msgs, toolTurn("b", "subagent_wait", big)...) // exempt
	msgs = append(msgs, toolTurn("c", "bash", "small")...)      // below MinTokens
	msgs = append(msgs, toolTurn("d", "bash", big)...)
	for i := 0; i < 3; i++ { // recent units, kept
		msgs = append(msgs, toolTurn(fmt.Sprintf("r%d", i), "read_file", big)...)
	}
	orig := append([]llm.Message(nil), msgs...)

	c := NewClearer(3, 500, 1000)
	out, n, saved := c.Clear(counter, msgs)
	if n != 2 || saved <= 0 {
		t.Fatalf("cleared %d (saved %d), want 2", n, saved)
	}
	for i, m := range msgs {
		if m.Content != orig[i].Content {
			t.Fatalf("input modified at %d", i)
		}
	}
	got := func(id string) string {
		for _, m := range out {
			if m.Role == "tool" && m.ToolCallID == id {
				return m.Content
			}
		}
		return ""
	}
	if !strings.HasPrefix(got("a"), ClearedPrefix+"read_file cleared") || !strings.HasPrefix(got("d"), ClearedPrefix+"bash cleared") {
		t.Fatalf("stale outputs not stubbed: %q / %q", got("a"), got("d"))
	}
	if got("b") != big || got("c") != "small" || got("r0") != big || got("r2") != big {
		t.Fatal("exempt, small or recent outputs must stay")
	}
	if len(Sanitize(out)) != len(out) {
		t.Fatal("clearing must keep the tool call structure")
	}

	// Already cleared outputs are not counted again: nothing left to clear.
	if _, n, _ := c.Clear(counter, out); n != 0 {
		t.Fatalf("second pass cleared %d", n)
	}
}

func TestClearerBatchesBelowTrigger(t *testing.T) {
	counter := NewCounter()
	msgs := []llm.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "go"}}
	msgs = append(msgs, toolTurn("a", "read_file", strings.Repeat("word ", 3000))...)
	msgs = append(msgs, toolTurn("b", "bash", "ok")...)
	c := NewClearer(1, 500, 1_000_000)
	if out, n, _ := c.Clear(counter, msgs); n != 0 || &out[0] != &msgs[0] {
		t.Fatalf("below the trigger nothing may change (cleared %d)", n)
	}
	var nilClearer *Clearer
	if _, n, _ := nilClearer.Clear(counter, msgs); n != 0 {
		t.Fatal("nil clearer must be a no-op")
	}
}
