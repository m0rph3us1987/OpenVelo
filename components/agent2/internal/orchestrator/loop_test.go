package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/llm"
	"agent-cli/internal/session"
	"agent-cli/internal/tools"
)

// fakeLLM scripts responses and validates every request's history.
type fakeLLM struct {
	t         *testing.T
	mu        sync.Mutex
	steps     int
	maxCalls  int // tool-calling steps before answering
	summaries int
	requests  []llm.Request
}

func (f *fakeLLM) Chat(ctx context.Context, req llm.Request, s llm.Sinks) (*llm.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasPrefix(req.Messages[0].Content, "You are summarizing") {
		f.summaries++
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Goal: big task. Did many steps."}}, nil
	}
	checkPairs(f.t, req.Messages)
	f.requests = append(f.requests, req)
	if req.ToolChoice == "none" || f.steps >= f.maxCalls {
		s.Text("<think>done?</think>All done.")
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "<think>done?</think>All done."}, FinishReason: "stop"}, nil
	}
	f.steps++
	return &llm.Response{Message: llm.Message{Role: "assistant", Content: "working", ToolCalls: []llm.ToolCall{
		{ID: fmt.Sprintf("a%d", f.steps), Function: llm.FunctionCall{Name: "fake", Arguments: `{"n":1}`}},
		{ID: "", Function: llm.FunctionCall{Name: "fake", Arguments: `{"n":2}`}},
	}}, FinishReason: "tool_calls"}, nil
}

func checkPairs(t *testing.T, msgs []llm.Message) {
	t.Helper()
	pending := map[string]bool{}
	for i, m := range msgs {
		if m.Role == "tool" {
			if !pending[m.ToolCallID] {
				t.Fatalf("msg %d: orphan tool result", i)
			}
			delete(pending, m.ToolCallID)
			continue
		}
		if len(pending) > 0 {
			t.Fatalf("msg %d (%s): unanswered tool calls", i, m.Role)
		}
		for _, tc := range m.ToolCalls {
			if tc.ID == "" {
				t.Fatalf("msg %d: empty tool call id", i)
			}
			pending[tc.ID] = true
		}
	}
}

func newTestAgent(t *testing.T, f *fakeLLM, maxTokens, maxSteps int) (*Agent, *bytes.Buffer) {
	reg := tools.NewRegistry()
	reg.Register(&tools.Func{
		Name: "fake", Description: "fake", Schema: `{"type":"object","properties":{"n":{"type":"integer"}}}`,
		Fn: func(ctx context.Context, args json.RawMessage) (string, error) {
			return strings.Repeat("some fairly long tool output line\n", 60), nil
		},
	})
	comp := &ctxengine.Compactor{Counter: ctxengine.NewCounter(), MaxTokens: maxTokens, Threshold: 0.75, KeepUnits: 4}
	out := &bytes.Buffer{}
	ui := &UI{Out: out}
	return NewAgent(f, reg, comp, ui, &memRecorder{}, "SYSTEM", maxSteps), out
}

type memRecorder struct {
	mu   sync.Mutex
	msgs []llm.Message
}

func (r *memRecorder) Append(m llm.Message) { r.mu.Lock(); r.msgs = append(r.msgs, m); r.mu.Unlock() }
func (r *memRecorder) Snapshot(msgs []llm.Message, _ string) {
	r.mu.Lock()
	r.msgs = append([]llm.Message(nil), msgs...)
	r.mu.Unlock()
}

// reasoningLLM answers like a model that thinks: it streams a reasoning text
// (or only returns it) and an answer.
type reasoningLLM struct{ stream bool }

func (r reasoningLLM) Chat(ctx context.Context, req llm.Request, s llm.Sinks) (*llm.Response, error) {
	if r.stream {
		s.Reasoning("I should look first.\n")
	}
	s.Text("Looking.")
	return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Looking."}, Reasoning: "I should look first.\n"}, nil
}

// TestReasoningIsPrinted: the model's reasoning reaches the log (once, on its
// own line) when ShowReasoning is set, and stays hidden otherwise.
func TestReasoningIsPrinted(t *testing.T) {
	run := func(show, stream bool) string {
		var out bytes.Buffer
		reg := tools.NewRegistry()
		comp := &ctxengine.Compactor{Counter: ctxengine.NewCounter(), MaxTokens: 128000, Threshold: 0.75, KeepUnits: 4}
		ui := &UI{Out: &out, ShowReasoning: show}
		a := NewAgent(reasoningLLM{stream: stream}, reg, comp, ui, &memRecorder{}, "SYSTEM", 5)
		if _, err := a.Run(context.Background(), "do it"); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}

	got := run(true, true)
	if !strings.Contains(got, reasonMark+"I should look first.") {
		t.Fatalf("the reasoning is not printed: %q", got)
	}
	if n := strings.Count(got, "I should look first."); n != 1 {
		t.Fatalf("the reasoning is printed %d times: %q", n, got)
	}
	if !strings.Contains(got, "\nLooking.") {
		t.Fatalf("the answer does not start on its own line: %q", got)
	}
	// The provider did not stream the reasoning: it is printed once, at the end.
	got = run(true, false)
	if n := strings.Count(got, "I should look first."); n != 1 {
		t.Fatalf("the reasoning is printed %d times: %q", n, got)
	}
	// Hidden: nothing is printed.
	got = run(false, true)
	if strings.Contains(got, "I should look first.") {
		t.Fatalf("the reasoning is printed although hidden: %q", got)
	}
}

func TestRunToolLoop(t *testing.T) {
	f := &fakeLLM{t: t, maxCalls: 2}
	a, out := newTestAgent(t, f, 128000, 10)
	ans, err := a.Run(context.Background(), "do it")
	if err != nil {
		t.Fatal(err)
	}
	if ans != "All done." {
		t.Fatalf("answer %q", ans)
	}
	h := a.History()
	// system, user, (assistant + 2 tools) x2, assistant
	if len(h) != 2+3*2+1 {
		t.Fatalf("history length %d", len(h))
	}
	if strings.Contains(out.String(), "done?") {
		t.Fatal("think block leaked to display")
	}
	if !strings.Contains(out.String(), "fake(") {
		t.Fatal("tool call not displayed")
	}
	// static prefix: every request starts with the identical system prompt and tools
	first, _ := json.Marshal(f.requests[0].Tools)
	for _, r := range f.requests {
		b, _ := json.Marshal(r.Tools)
		if r.Messages[0].Content != "SYSTEM" || !bytes.Equal(b, first) {
			t.Fatal("request prefix changed between calls")
		}
	}
}

func TestMaxSteps(t *testing.T) {
	f := &fakeLLM{t: t, maxCalls: 1000}
	a, _ := newTestAgent(t, f, 128000, 3)
	ans, err := a.Run(context.Background(), "loop forever")
	if err != nil {
		t.Fatal(err)
	}
	last := f.requests[len(f.requests)-1]
	if ans != "All done." || last.ToolChoice != "none" || f.steps != 3 {
		t.Fatalf("ans=%q choice=%q steps=%d", ans, last.ToolChoice, f.steps)
	}
}

func TestLongRunCompacts(t *testing.T) {
	// 45 tool steps with a tiny window: compaction must fire repeatedly and
	// every request must stay valid and within the hard limit.
	f := &fakeLLM{t: t, maxCalls: 45}
	a, _ := newTestAgent(t, f, 8000, 100)
	if _, err := a.Run(context.Background(), "big refactor"); err != nil {
		t.Fatal(err)
	}
	if f.summaries < 3 {
		t.Fatalf("expected repeated compactions, got %d", f.summaries)
	}
	for i, r := range f.requests {
		if n := a.Compactor.Usage(r.Messages, a.toolToks); n > 8000 {
			t.Fatalf("request %d over hard limit: %d tokens", i, n)
		}
	}
}

func TestCancelKeepsHistoryValid(t *testing.T) {
	f := &fakeLLM{t: t, maxCalls: 5}
	a, _ := newTestAgent(t, f, 128000, 10)
	ctx, cancel := context.WithCancel(context.Background())
	a.Registry.Register(&tools.Func{Name: "fake", Schema: `{"type":"object"}`, Fn: func(c context.Context, _ json.RawMessage) (string, error) {
		cancel()
		<-c.Done()
		return "", c.Err()
	}})
	if _, err := a.Run(ctx, "x"); err == nil {
		t.Fatal("expected cancellation error")
	}
	checkPairs(t, a.History())
	// the next turn works
	f.maxCalls = 0
	if _, err := a.Run(context.Background(), "y"); err != nil {
		t.Fatal(err)
	}
}

func TestSessionSwitchAndResume(t *testing.T) {
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeLLM{t: t, maxCalls: 0}
	a, _ := newTestAgent(t, f, 128000, 5)

	s1, _ := store.Create("one")
	a.SwitchTo(nil, s1)
	if _, err := a.Run(context.Background(), "first task"); err != nil {
		t.Fatal(err)
	}
	s2, _ := store.Create("two")
	a.SwitchTo(nil, s2)
	if _, err := a.Run(context.Background(), "second task"); err != nil {
		t.Fatal(err)
	}
	if h := a.History(); len(h) != 3 || h[1].Content != "second task" {
		t.Fatalf("session two should only contain its own turn: %+v", h)
	}
	s1.Close()
	s2.Close()

	// reopen session one: its history is intact and the system prompt is current
	re, msgs, err := store.Open(s1.Meta().ID)
	if err != nil {
		t.Fatal(err)
	}
	defer re.Close()
	a.SwitchTo(msgs, re)
	h := a.History()
	if len(h) != 3 || h[0].Content != "SYSTEM" || h[1].Content != "first task" || h[2].Content != "All done." {
		t.Fatalf("resumed history wrong: %+v", h)
	}
	if m := re.Meta(); m.Requests != 1 || m.LastAnswer != "All done." {
		t.Fatalf("meta not tracked: %+v", m)
	}
}

func TestImagesAttached(t *testing.T) {
	f := &fakeLLM{t: t, maxCalls: 3}
	a, _ := newTestAgent(t, f, 128000, 10)
	a.Vision = true
	a.Registry.Register(&imgTool{})
	if _, err := a.Run(context.Background(), "look"); err != nil {
		t.Fatal(err)
	}
	// 3 steps x 2 calls each returning one image -> only the newest 2 survive
	n := 0
	for _, m := range a.History() {
		if len(m.Images) > 0 && m.Role != "user" {
			t.Fatal("images must only be attached to user messages")
		}
		n += len(m.Images)
	}
	if n != 2 {
		t.Fatalf("expected 2 images kept, got %d", n)
	}
	last := f.requests[len(f.requests)-1]
	b, _ := json.Marshal(last.Messages)
	if !strings.Contains(string(b), `"image_url"`) {
		t.Fatal("images not sent as content parts")
	}
}

func TestImagesWithoutVision(t *testing.T) {
	f := &fakeLLM{t: t, maxCalls: 1}
	a, _ := newTestAgent(t, f, 128000, 10)
	a.Registry.Register(&imgTool{})
	if _, err := a.Run(context.Background(), "look"); err != nil {
		t.Fatal(err)
	}
	for _, m := range a.History() {
		if len(m.Images) > 0 {
			t.Fatal("no images expected with vision disabled")
		}
		if m.Role == "tool" && !strings.Contains(m.Content, "vision is disabled") {
			t.Fatalf("missing omission note: %q", m.Content)
		}
	}
}

// imgTool replaces the "fake" tool with one that returns an image.
type imgTool struct{}

func (imgTool) Def() llm.ToolDef {
	return (&tools.Func{Name: "fake", Schema: `{"type":"object"}`}).Def()
}
func (imgTool) Run(ctx context.Context, _ json.RawMessage) (string, error) { return "shot", nil }
func (imgTool) RunWithImages(ctx context.Context, _ json.RawMessage) (string, []string, error) {
	return "shot", []string{"data:image/png;base64,AAAA"}, nil
}

func TestBuildSystemPrompt(t *testing.T) {
	dir := t.TempDir()
	if p := BuildSystemPrompt(LoadPersona(filepath.Join(dir, "missing.md")), PromptOptions{Workdir: "/ws"}); !strings.HasPrefix(p, FallbackPersona) || !strings.Contains(p, "/ws") {
		t.Fatal("fallback persona not used")
	}
	pp := filepath.Join(dir, "PERSONALITY.md")
	_ = os.WriteFile(pp, []byte("You are Skynet."), 0o644)
	o := PromptOptions{Workdir: "/ws", DataDir: "/data"}
	p1 := BuildSystemPrompt(LoadPersona(pp), o)
	p2 := BuildSystemPrompt(LoadPersona(pp), o)
	if !strings.HasPrefix(p1, "You are Skynet.") || p1 != p2 {
		t.Fatal("persona not loaded or prompt not deterministic")
	}
	coord := BuildCoordinatorPrompt(LoadPersona(pp), PromptOptions{Workdir: "/repo"}, 4)
	worker := BuildWorkerPrompt(LoadPersona(pp), PromptOptions{Workdir: "/repo"})
	for _, c := range []struct {
		prompt string
		want   []string
	}{
		{p1, []string{"/data/MEMORY.md", "FULL ROOT ACCESS"}},
		{coord, []string{"coordinator of a coding job", "/repo", "At most 4 subagent(s) run at once", "ONE AT A TIME", "subagent_wait", "complete_stage", "install_tool", "[Harness] Stage: "}},
		{worker, []string{"Your role: subagent", "/repo", "report_to_coordinator"}},
	} {
		if strings.Contains(c.prompt, "%!") {
			t.Fatal("format verb error in prompt")
		}
		for _, want := range c.want {
			if !strings.Contains(c.prompt, want) {
				t.Fatalf("prompt missing %q", want)
			}
		}
	}
}

func TestMemoryPreamble(t *testing.T) {
	dir := t.TempDir()
	if MemoryPreamble(filepath.Join(dir, "nope")) != "" {
		t.Fatal("missing data dir must yield no preamble")
	}
	if p := MemoryPreamble(dir); !strings.Contains(p, "does not exist yet") {
		t.Fatalf("hint expected: %q", p)
	}
	_ = os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte("- [admin](memory/admin.md) — likes Go"), 0o644)
	if p := MemoryPreamble(dir); !strings.Contains(p, "likes Go") {
		t.Fatalf("index not included: %q", p)
	}
}

func TestInboxAndOnStep(t *testing.T) {
	f := &fakeLLM{t: t, maxCalls: 2}
	a, _ := newTestAgent(t, f, 128000, 10)
	sent := false
	a.Inbox = func() []string {
		if len(f.requests) == 1 && !sent { // after the first step
			sent = true
			return []string{"also check the README"}
		}
		return nil
	}
	var steps []int
	a.OnStep = func(step int, msg llm.Message) { steps = append(steps, step) }
	if _, err := a.Run(context.Background(), "do it"); err != nil {
		t.Fatal(err)
	}
	if len(steps) != 3 || steps[2] != 2 {
		t.Fatalf("OnStep calls %v", steps)
	}
	second := f.requests[1].Messages
	last := second[len(second)-1]
	if last.Role != "user" || !strings.Contains(last.Content, "[Message from your coordinator] also check the README") {
		t.Fatalf("inbox message not delivered before step 2: %+v", last)
	}
}

// policyLLM always rejects with a content-policy error.
type policyLLM struct{}

func (policyLLM) Chat(ctx context.Context, req llm.Request, s llm.Sinks) (*llm.Response, error) {
	return nil, &llm.PolicyError{Code: 400, Detail: "cyber_policy", Body: "flagged"}
}

func TestPolicyRollback(t *testing.T) {
	reg := tools.NewRegistry()
	comp := &ctxengine.Compactor{Counter: ctxengine.NewCounter(), MaxTokens: 128000, Threshold: 0.75, KeepUnits: 4}
	rec := &memRecorder{}
	a := NewAgent(policyLLM{}, reg, comp, &UI{Out: &bytes.Buffer{}}, rec, "SYSTEM", 10)
	// A good turn first (simulate by seeding history as if answered).
	before := len(a.History())
	_, err := a.Run(context.Background(), "do CTF exploit")
	var pe *llm.PolicyError
	if !errors.As(err, &pe) {
		t.Fatalf("expected PolicyError, got %v", err)
	}
	h := a.History()
	if len(h) != before {
		t.Fatalf("rejected turn not rolled back: history %d want %d", len(h), before)
	}
	if len(h) == 0 || h[len(h)-1].Role != "system" {
		t.Fatalf("history should end at the system prompt, got %+v", h)
	}
	// The recorder's latest snapshot must also be clean (no user turn).
	for _, m := range rec.msgs {
		if m.Role == "user" {
			t.Fatalf("flagged user turn persisted to the session: %q", m.Content)
		}
	}
}

// TestHaltEndsRun: Halt is checked after each round of tool calls and ends
// the run without another completion.
func TestHaltEndsRun(t *testing.T) {
	f := &fakeLLM{t: t, maxCalls: 5}
	a, _ := newTestAgent(t, f, 128000, 10)
	rounds := 0
	a.Halt = func() bool { rounds++; return rounds >= 2 }
	ans, err := a.Run(context.Background(), "do it")
	if err != nil {
		t.Fatal(err)
	}
	if ans != "working" || len(f.requests) != 2 {
		t.Fatalf("answer %q after %d requests", ans, len(f.requests))
	}
	if h := a.History(); h[len(h)-1].Role != "tool" {
		t.Fatalf("history should end with the tool results, got %s", h[len(h)-1].Role)
	}
}

// TestSerialTools: with SerialTools the tool calls of one response never
// overlap; without it they run concurrently.
func TestSerialTools(t *testing.T) {
	for _, serial := range []bool{true, false} {
		t.Run(fmt.Sprintf("serial=%v", serial), func(t *testing.T) {
			f := &fakeLLM{t: t, maxCalls: 1}
			a, _ := newTestAgent(t, f, 128000, 10)
			a.SerialTools = serial
			var mu sync.Mutex
			running, maxRunning := 0, 0
			both := make(chan struct{})
			a.Registry.Register(&tools.Func{Name: "fake", Schema: `{"type":"object"}`, Fn: func(c context.Context, _ json.RawMessage) (string, error) {
				mu.Lock()
				running++
				if running > maxRunning {
					maxRunning = running
				}
				if running == 2 {
					close(both)
				}
				mu.Unlock()
				if !serial {
					<-both // both calls must be in flight at once
				}
				mu.Lock()
				running--
				mu.Unlock()
				return "ok", nil
			}})
			if _, err := a.Run(context.Background(), "x"); err != nil {
				t.Fatal(err)
			}
			want := 1
			if !serial {
				want = 2
			}
			if maxRunning != want {
				t.Errorf("max concurrent tool calls = %d, want %d", maxRunning, want)
			}
		})
	}
}

func TestDockerPromptSection(t *testing.T) {
	without := BuildWorkerPrompt("p", PromptOptions{Workdir: "/repo"})
	with := BuildWorkerPrompt("p", PromptOptions{Workdir: "/repo", Docker: true})
	if strings.Contains(without, "# Docker") {
		t.Fatal("docker section present without Docker option")
	}
	for _, want := range []string{"# Docker", "docker build -t <name> /repo", "--network container:$HOSTNAME", `network_mode: "container:${HOSTNAME}"`} {
		if !strings.Contains(with, want) {
			t.Fatalf("docker prompt missing %q", want)
		}
	}
	if strings.Contains(with, "%!") {
		t.Fatal("format verb error in docker prompt")
	}
}
