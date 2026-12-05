package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/llm"
	"agent-cli/internal/tools"
)

// Chatter is the subset of the LLM client the agent needs.
type Chatter interface {
	Chat(ctx context.Context, req llm.Request, s llm.Sinks) (*llm.Response, error)
}

// Recorder persists a session's messages (implemented by session.Session).
type Recorder interface {
	Append(m llm.Message)
	Snapshot(msgs []llm.Message, note string)
}

type nopRecorder struct{}

func (nopRecorder) Append(llm.Message)             {}
func (nopRecorder) Snapshot([]llm.Message, string) {}

// Agent is the ReAct state machine.
type Agent struct {
	LLM       Chatter
	Registry  *tools.Registry
	Compactor *ctxengine.Compactor
	UI        *UI
	MaxSteps  int
	Vision    bool // attach tool images (screenshots) for the model
	MaxImages int  // newest images kept in context (default 2)

	// Inbox, if set, is polled before every step; each message is added to
	// the conversation as a user turn prefixed with InboxLabel (follow-up
	// instructions for a subagent, or user messages for a coordinator).
	Inbox      func() []string
	InboxLabel string // default "[Message from your coordinator]"
	// OnStep, if set, is called with every assistant message.
	OnStep func(step int, msg llm.Message)
	// OnUsage, if set, is called with the token usage of every completion
	// that reports one (telemetry), including compaction summaries.
	OnUsage func(*llm.Usage)
	// OnRequest, if set, is called after every LLM request (also failed
	// ones and compaction summaries) with its size and usage (token log).
	OnRequest func(RequestStat)
	// CacheKey is sent with every request as the provider's prompt cache
	// routing key (llm.Request.CacheKey); "" = none.
	CacheKey string
	// Halt, if set, is checked after every round of tool calls; when it
	// returns true, Run ends at once and returns the last assistant text
	// (e.g. the job harness ends a coordinator turn on complete_stage).
	Halt func() bool
	// SerialTools runs the tool calls of one response one after another
	// instead of concurrently (e.g. the tester drives a single shared X
	// display, where parallel clicks and keystrokes interfere).
	SerialTools bool

	rec      Recorder
	system   string
	history  []llm.Message
	toolDefs []llm.ToolDef
	toolToks int
	callSeq  int
	mu       sync.Mutex
}

// NewAgent seeds the history with the static system prompt. rec may be nil.
func NewAgent(chat Chatter, reg *tools.Registry, comp *ctxengine.Compactor, ui *UI, rec Recorder, system string, maxSteps int) *Agent {
	a := &Agent{LLM: chat, Registry: reg, Compactor: comp, UI: ui, MaxSteps: maxSteps, system: system, MaxImages: 2}
	a.RefreshTools()
	a.SwitchTo(nil, rec)
	if comp.Summarize == nil {
		comp.Summarize = a.summarize
	}
	return a
}

// RefreshTools re-reads the tool schemas from the registry (sorted, so the
// request prefix stays stable).
func (a *Agent) RefreshTools() {
	a.toolDefs = a.Registry.Defs()
	a.toolToks = a.Compactor.Counter.CountTools(a.toolDefs)
}

// History returns a copy of the current conversation.
func (a *Agent) History() []llm.Message {
	return append([]llm.Message(nil), a.history...)
}

// SwitchTo makes msgs (a stored session history, possibly empty) the active
// conversation, recorded to rec. The system prompt is always the current one.
func (a *Agent) SwitchTo(msgs []llm.Message, rec Recorder) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if rec == nil {
		rec = nopRecorder{}
	}
	a.rec = rec
	if len(msgs) > 0 && msgs[0].Role == "system" {
		msgs = msgs[1:]
	}
	a.history = ctxengine.PruneImages(ctxengine.Sanitize(append([]llm.Message{{Role: "system", Content: a.system}}, msgs...)), a.MaxImages)
	if len(msgs) == 0 {
		rec.Snapshot(a.history, "session start")
	}
}

// Reset replaces the conversation after the system prompt with msgs (e.g. a
// recap of earlier work instead of its full transcript). The recorder and
// the system prompt stay.
func (a *Agent) Reset(msgs []llm.Message, note string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.history = ctxengine.Sanitize(append([]llm.Message{{Role: "system", Content: a.system}}, msgs...))
	a.rec.Snapshot(a.history, note)
}

// Usage returns (current tokens, compaction budget, hard limit).
func (a *Agent) Usage() (int, int, int) {
	return a.Compactor.Usage(a.history, a.toolToks), a.Compactor.Budget(), a.Compactor.MaxTokens
}

func (a *Agent) append(m llm.Message) {
	a.history = append(a.history, m)
	a.rec.Append(m)
}

// Compact runs compaction (forced or when over threshold).
func (a *Agent) Compact(ctx context.Context, force bool) error {
	if !force && !a.Compactor.Needed(a.history, a.toolToks) {
		return nil
	}
	a.UI.Info("⟳ compacting context (%d tokens)…", a.Compactor.Usage(a.history, a.toolToks))
	out, res, err := a.Compactor.Compact(ctx, a.history, a.toolToks, force)
	if err != nil {
		return err
	}
	if res.Summarized == 0 && res.After == res.Before {
		a.UI.Info("  nothing to compact")
		return nil
	}
	a.history = ctxengine.Sanitize(out)
	a.rec.Snapshot(a.history, fmt.Sprintf("compaction %d -> %d tokens", res.Before, res.After))
	how := "summarized"
	if res.Fallback {
		how = "dropped (summary failed)"
	}
	a.UI.Info("  %d messages %s; %d → %d tokens", res.Summarized, how, res.Before, res.After)
	slog.Debug("compaction", "before", res.Before, "after", res.After, "summarized", res.Summarized, "fallback", res.Fallback)
	return nil
}

// clearStale stubs stale large tool outputs (ctxengine.Clearer).
func (a *Agent) clearStale() {
	out, n, saved := a.Compactor.Clear.Clear(a.Compactor.Counter, a.history)
	if n == 0 {
		return
	}
	a.history = out
	a.rec.Snapshot(a.history, fmt.Sprintf("cleared %d stale tool outputs (%d tokens)", n, saved))
	a.UI.Info("⟳ cleared %d stale tool output(s), ~%d tokens", n, saved)
}

// summarize is the out-of-band summarizer used by compaction.
func (a *Agent) summarize(ctx context.Context, system, transcript string) (string, error) {
	msgs := []llm.Message{
		{Role: "system", Content: system},
		{Role: "user", Content: "Conversation transcript to summarize:\n\n" + transcript + "\n\nWrite the technical summary now."},
	}
	start := time.Now()
	resp, err := a.LLM.Chat(ctx, llm.Request{Messages: msgs}, llm.Sinks{})
	var usage *llm.Usage
	if err == nil {
		usage = resp.Usage
	}
	if a.OnRequest != nil {
		a.OnRequest(RequestStat{Kind: KindSummary, Messages: len(msgs), EstPrompt: a.Compactor.Counter.CountMessages(msgs),
			Usage: usage, Latency: time.Since(start), Err: err})
	}
	if err != nil {
		return "", err
	}
	if usage != nil && a.OnUsage != nil {
		a.OnUsage(usage)
	}
	return resp.Message.Content, nil
}

// Run processes one user prompt to completion and returns the final answer.
func (a *Agent) Run(ctx context.Context, input string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	base := len(a.history) // for rolling back a turn the provider rejects
	ans, err := a.runLocked(ctx, input)
	var pe *llm.PolicyError
	if errors.As(err, &pe) {
		// The provider refused this input on content-policy grounds. Drop the
		// whole turn from the conversation so its flagged content can't poison
		// (and permanently wedge) every later request in this session.
		if base <= len(a.history) {
			a.history = a.history[:base]
			a.rec.Snapshot(a.history, "dropped a turn rejected by the model content policy")
		}
	}
	return ans, err
}

func (a *Agent) runLocked(ctx context.Context, input string) (string, error) {
	a.append(llm.Message{Role: "user", Content: input})

	for step := 0; step < a.MaxSteps; step++ {
		a.drainInbox()
		a.clearStale()
		if err := a.Compact(ctx, false); err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			a.UI.Warn("compaction failed: %v", err)
		}

		msg, err := a.complete(ctx, step, llm.Request{Messages: a.history, Tools: a.toolDefs, CacheKey: a.CacheKey})
		if err != nil {
			return "", err
		}
		a.append(msg)
		if a.OnStep != nil {
			a.OnStep(step, msg)
		}
		if len(msg.ToolCalls) == 0 {
			return msg.Content, nil
		}

		results, images := a.runTools(ctx, msg.ToolCalls)
		for _, r := range results {
			a.append(r)
		}
		if len(images) > 0 {
			// Images can't reliably ride in tool messages; attach them as a user turn.
			a.append(llm.Message{Role: "user", Content: "[Attached: image(s) returned by the tool calls above]", Images: images})
			a.history = ctxengine.PruneImages(a.history, a.MaxImages)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if a.Halt != nil && a.Halt() {
			return msg.Content, nil
		}
	}

	a.UI.Warn("⚠ reached the step limit (%d); asking for a status summary", a.MaxSteps)
	a.append(llm.Message{Role: "user", Content: fmt.Sprintf(
		"[System notice] The maximum of %d autonomous steps for this request has been reached. Do not call any more tools. "+
			"Summarize what has been done, what remains, and the recommended next steps.", a.MaxSteps)})
	msg, err := a.complete(ctx, a.MaxSteps, llm.Request{Messages: a.history, Tools: a.toolDefs, ToolChoice: "none", CacheKey: a.CacheKey})
	if err != nil {
		return "", err
	}
	msg.ToolCalls = nil // some servers ignore tool_choice=none
	a.append(msg)
	return msg.Content, nil
}

func (a *Agent) drainInbox() {
	if a.Inbox == nil {
		return
	}
	label := a.InboxLabel
	if label == "" {
		label = "[Message from your coordinator]"
	}
	for _, m := range a.Inbox() {
		a.append(llm.Message{Role: "user", Content: label + " " + m})
	}
}

// complete performs one streamed LLM call and normalizes the reply.
func (a *Agent) complete(ctx context.Context, step int, req llm.Request) (llm.Message, error) {
	filter := &llm.ThinkFilter{Out: a.UI.Stream, Thought: a.UI.Thinking}
	// The model's reasoning (thinking) is streamed to the UI as it arrives;
	// when the provider does not stream it, it is printed once at the end.
	streamedReasoning := false
	sinks := llm.Sinks{Text: filter.Write}
	if a.UI != nil {
		sinks.Reasoning = func(s string) {
			streamedReasoning = true
			a.UI.Thinking(s)
		}
	}
	start := time.Now()
	resp, err := a.LLM.Chat(ctx, req, sinks)
	filter.Flush()
	a.UI.EndStream()
	if a.OnRequest != nil {
		st := a.requestStat(req.Messages)
		st.Kind, st.Step, st.Latency, st.Err = KindStep, step, time.Since(start), err
		if err == nil {
			st.Usage = resp.Usage
		}
		a.OnRequest(st)
	}
	if err != nil {
		return llm.Message{}, err
	}
	if resp.Usage != nil && a.OnUsage != nil {
		a.OnUsage(resp.Usage)
	}
	if resp.Reasoning != "" && !streamedReasoning {
		a.UI.Thinking(resp.Reasoning + "\n")
	}
	msg := resp.Message
	msg.Role = "assistant"
	msg.Content = llm.StripThink(msg.Content)
	for i := range msg.ToolCalls {
		if msg.ToolCalls[i].ID == "" {
			a.callSeq++
			msg.ToolCalls[i].ID = fmt.Sprintf("call_agent_%d", a.callSeq)
		}
		msg.ToolCalls[i].Type = "function"
	}
	if resp.FinishReason == "length" && len(msg.ToolCalls) == 0 {
		a.UI.Warn("(response truncated by the model's output limit)")
	}
	return msg, nil
}

// runTools executes tool calls concurrently (serially with SerialTools) and
// returns the tool messages in call order. Results are always produced, even
// on cancellation, so the history never contains unanswered tool calls.
func (a *Agent) runTools(ctx context.Context, calls []llm.ToolCall) ([]llm.Message, []string) {
	out := make([]llm.Message, len(calls))
	imgs := make([][]string, len(calls))
	var wg sync.WaitGroup
	for i, tc := range calls {
		a.UI.ToolCall(tc.ID, tc.Function.Name, tc.Function.Arguments)
		wg.Add(1)
		run := func(i int, tc llm.ToolCall) {
			defer wg.Done()
			res := a.Registry.Dispatch(ctx, tc.Function.Name, tc.Function.Arguments)
			if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
				res = tools.Result{Text: "[cancelled by user]"}
			}
			if len(res.Images) > 0 {
				if a.Vision {
					imgs[i] = res.Images
				} else {
					res.Text += fmt.Sprintf("\n[%d image(s) omitted: vision is disabled (AGENT_VISION=false)]", len(res.Images))
				}
			}
			out[i] = llm.Message{Role: "tool", ToolCallID: tc.ID, Content: res.Text}
			a.UI.ToolResult(tc.ID, tc.Function.Name, res.Text, res.OK)
		}
		if a.SerialTools {
			run(i, tc)
		} else {
			go run(i, tc)
		}
	}
	wg.Wait()
	var images []string
	for _, im := range imgs {
		images = append(images, im...)
	}
	return out, images
}
