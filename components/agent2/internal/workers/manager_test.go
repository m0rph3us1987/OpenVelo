package workers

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
	"time"

	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/llm"
	"agent-cli/internal/orchestrator"
	"agent-cli/internal/tools"
)

// gateLLM answers one request per value received on gate: toolSteps tool
// calls, then a final report.
type gateLLM struct {
	gate      chan struct{}
	toolSteps int
	mu        sync.Mutex
	reqs      []llm.Request
}

func (g *gateLLM) Chat(ctx context.Context, req llm.Request, s llm.Sinks) (*llm.Response, error) {
	select {
	case <-g.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reqs = append(g.reqs, req)
	if len(g.reqs) <= g.toolSteps {
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "step", ToolCalls: []llm.ToolCall{
			{ID: fmt.Sprintf("c%d", len(g.reqs)), Function: llm.FunctionCall{Name: "noop", Arguments: `{}`}}}}}, nil
	}
	return &llm.Response{Message: llm.Message{Role: "assistant", Content: "report: all good"}}, nil
}

func (g *gateLLM) requests() []llm.Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]llm.Request(nil), g.reqs...)
}

func testFactory(g *gateLLM) Factory {
	return func(j *Job, m *Manager) (*Runtime, error) {
		reg := tools.NewRegistry()
		reg.Register(&tools.Func{Name: "noop", Schema: `{"type":"object","properties":{}}`,
			Fn: func(ctx context.Context, _ json.RawMessage) (string, error) { return "ok", nil }})
		comp := &ctxengine.Compactor{Counter: ctxengine.NewCounter(), MaxTokens: 128000, Threshold: 0.75, KeepUnits: 4}
		ag := orchestrator.NewAgent(g, reg, comp, &orchestrator.UI{Out: &bytes.Buffer{}}, nil, "SYSTEM", 20)
		return &Runtime{Agent: ag, Dir: "/jobs/" + j.ID}, nil
	}
}

func waitEvent(t *testing.T, m *Manager) []Event {
	t.Helper()
	select {
	case <-m.Wait():
		return m.Drain()
	case <-time.After(5 * time.Second):
		t.Fatal("no worker event")
	}
	return nil
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}

func TestSpawnFinishAndPersist(t *testing.T) {
	g := &gateLLM{gate: make(chan struct{}, 10), toolSteps: 1}
	path := filepath.Join(t.TempDir(), "jobs.json")
	m := NewManager(context.Background(), 2, path, testFactory(g))
	j, err := m.Spawn("mirror", "do the thing")
	if err != nil {
		t.Fatal(err)
	}
	if j.ID != "w1" || m.Running() != 1 {
		t.Fatalf("job %s, running %d", j.ID, m.Running())
	}
	g.gate <- struct{}{}
	g.gate <- struct{}{}
	evs := waitEvent(t, m)
	if len(evs) != 1 || evs[0].Kind != EventDone || evs[0].Text != "report: all good" || evs[0].Steps != 2 {
		t.Fatalf("events %+v", evs)
	}
	if got, _ := m.Get("w1"); got.State != Done || got.Result != "report: all good" {
		t.Fatalf("job %+v", got)
	}
	if first := g.requests()[0].Messages[1].Content; !strings.HasPrefix(first, "[Job w1: mirror]") {
		t.Fatalf("brief %q", first)
	}
	if s := FormatEvents(evs); !strings.Contains(s, `w1 "mirror" FINISHED`) {
		t.Fatalf("format %q", s)
	}
	b, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(b), `"state": "done"`) {
		t.Fatalf("jobs.json %s %v", b, err)
	}
}

// TestOneAtATimeAndCancel: with one slot the second job is queued (not
// rejected) and starts only after the first one finished; a queued job can be
// cancelled before it starts.
func TestOneAtATimeAndCancel(t *testing.T) {
	g := &gateLLM{gate: make(chan struct{})}
	m := NewManager(context.Background(), 1, "", testFactory(g))
	if _, err := m.Spawn("a", "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Spawn("b", "second"); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	if m.Running() != 1 || m.Queued() != 1 || m.Active() != 2 {
		t.Fatalf("running %d queued %d active %d", m.Running(), m.Queued(), m.Active())
	}
	if j, _ := m.Get("w2"); j.State != Queued {
		t.Fatalf("second job state %s", j.State)
	}
	time.Sleep(50 * time.Millisecond)
	if j, _ := m.Get("w2"); j.State != Queued {
		t.Fatalf("the queued job started while another one runs: %s", j.State)
	}
	// Cancelling the running job lets the queued one start.
	if err := m.Cancel("w1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := m.Get("w1"); return j.State == Cancelled })
	waitFor(t, func() bool { j, _ := m.Get("w2"); return j.State == Running })
	if m.Running() != 1 {
		t.Fatal("the queued job did not start")
	}
	// A queued job can be cancelled before it starts.
	if _, err := m.Spawn("c", "third"); err != nil {
		t.Fatal(err)
	}
	if err := m.Cancel("w3"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j, _ := m.Get("w3"); return j.State == Cancelled })
	if err := m.Send("w1", "hi"); err == nil {
		t.Fatal("send to a finished job must fail")
	}
	m.Cancel("w2")
}

func TestSendReachesNextStep(t *testing.T) {
	g := &gateLLM{gate: make(chan struct{}), toolSteps: 2}
	m := NewManager(context.Background(), 0, "", testFactory(g))
	if _, err := m.Spawn("job", "brief"); err != nil {
		t.Fatal(err)
	}
	g.gate <- struct{}{} // step 1: tool call
	waitFor(t, func() bool { j, _ := m.Get("w1"); return j.Steps == 1 })
	if err := m.Send("w1", "use port 8080"); err != nil {
		t.Fatal(err)
	}
	g.gate <- struct{}{} // step 2 or 3 sees the message, depending on timing
	g.gate <- struct{}{}
	waitEvent(t, m)
	reqs := g.requests()
	n := 0
	for _, msg := range reqs[len(reqs)-1].Messages {
		if msg.Role == "user" && msg.Content == "[Message from your coordinator] use port 8080" {
			n++
		}
	}
	if n != 1 { // delivered exactly once, before step 2 or 3
		t.Fatalf("message delivered %d times", n)
	}
}

func TestReportAndRestart(t *testing.T) {
	g := &gateLLM{gate: make(chan struct{})}
	path := filepath.Join(t.TempDir(), "jobs.json")
	ctx, stop := context.WithCancel(context.Background())
	m := NewManager(ctx, 0, path, testFactory(g))
	if _, err := m.Spawn("long", "brief"); err != nil {
		t.Fatal(err)
	}
	if err := m.Report("w1", "question", "which port?"); err != nil {
		t.Fatal(err)
	}
	if evs := waitEvent(t, m); len(evs) != 1 || evs[0].Kind != EventQuestion {
		t.Fatalf("events %+v", evs)
	}
	stop() // process shutdown while running
	time.Sleep(50 * time.Millisecond)

	m2 := NewManager(context.Background(), 0, path, testFactory(g))
	evs := m2.Drain()
	if len(evs) != 1 || evs[0].Kind != EventFailed || !strings.Contains(evs[0].Text, "interrupted") {
		t.Fatalf("restart events %+v", evs)
	}
	if j, _ := m2.Get("w1"); j.State != Interrupted {
		t.Fatalf("state %s", j.State)
	}
	j, err := m2.Spawn("next", "brief")
	if err != nil || j.ID != "w2" {
		t.Fatalf("id not continued: %v %v", j, err)
	}
	m2.Cancel("w2")
	waitFor(t, func() bool { j, _ := m2.Get("w2"); return j.State == Cancelled })
	time.Sleep(50 * time.Millisecond) // let the final save finish before TempDir cleanup
}

func TestPrefixWriter(t *testing.T) {
	var out bytes.Buffer
	var mu sync.Mutex
	p := &PrefixWriter{W: &out, Prefix: "[w1] ", Mu: &mu}
	fmt.Fprint(p, "hel")
	fmt.Fprint(p, "lo\nwor")
	fmt.Fprint(p, "ld\n")
	if out.String() != "[w1] hello\n[w1] world\n" {
		t.Fatalf("%q", out.String())
	}
}

func TestWaitToolAndRoles(t *testing.T) {
	g := &gateLLM{gate: make(chan struct{}, 10)}
	var mu sync.Mutex
	var updates []Job
	m := NewManager(context.Background(), 0, "", testFactory(g))
	m.OnUpdate = func(j Job) { mu.Lock(); updates = append(updates, j); mu.Unlock() }
	tl := map[string]tools.Tool{}
	for _, tool := range CoordinatorTools(m, []string{"implementer", "reviewer"}, CoordinatorOptions{AllowRole: func(r string) error {
		if r == "implementer" {
			return errors.New("implementer not allowed now")
		}
		return nil
	}}) {
		tl[tool.Def().Function.Name] = tool
	}
	ctx := context.Background()

	if out, _ := tl["subagent_wait"].Run(ctx, json.RawMessage(`{}`)); !strings.Contains(out, "No subagent is running") {
		t.Fatalf("idle wait: %q", out)
	}
	if _, err := tl["subagent_spawn"].Run(ctx, json.RawMessage(`{"role":"poet","title":"x","brief":"y"}`)); err == nil {
		t.Fatal("unknown role accepted")
	}
	if _, err := tl["subagent_spawn"].Run(ctx, json.RawMessage(`{"role":"implementer","title":"x","brief":"y"}`)); err == nil || !strings.Contains(err.Error(), "not allowed now") {
		t.Fatalf("AllowRole not applied: %v", err)
	}
	if _, err := tl["subagent_spawn"].Run(ctx, json.RawMessage(`{"role":"reviewer","title":"review","brief":"check it"}`)); err != nil {
		t.Fatal(err)
	}
	if j, _ := m.Get("w1"); j.Role != "reviewer" {
		t.Fatalf("role not stored: %+v", j)
	}
	g.gate <- struct{}{}
	out, _ := tl["subagent_wait"].Run(ctx, json.RawMessage(`{"timeout_seconds":5}`))
	if !strings.Contains(out, "w1") || !strings.Contains(out, "FINISHED") || !strings.Contains(out, "report: all good") {
		t.Fatalf("wait result: %q", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(updates) != 2 || updates[0].State != Running || updates[1].State != Done {
		t.Fatalf("updates %+v", updates)
	}
}

func TestIntroPrependedToBrief(t *testing.T) {
	g := &gateLLM{gate: make(chan struct{}, 1)}
	base := testFactory(g)
	m := NewManager(context.Background(), 0, "", func(j *Job, m *Manager) (*Runtime, error) {
		rt, err := base(j, m)
		rt.Intro = "ROLE INSTRUCTIONS"
		return rt, err
	})
	if _, err := m.SpawnRole("implementer", "t", "THE BRIEF"); err != nil {
		t.Fatal(err)
	}
	g.gate <- struct{}{}
	waitEvent(t, m)
	first := g.requests()[0].Messages[1].Content
	if !strings.HasPrefix(first, "[Job w1: t]") || strings.Index(first, "ROLE INSTRUCTIONS") > strings.Index(first, "THE BRIEF") {
		t.Fatalf("brief layout: %q", first)
	}
}
