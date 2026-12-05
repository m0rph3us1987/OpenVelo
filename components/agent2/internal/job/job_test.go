package job

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"agent-cli/internal/events"
	"agent-cli/internal/llm"
	"agent-cli/internal/orchestrator"
	"agent-cli/internal/repohost"
)

// scripted is a fake LLM: fn decides the reply from the request; err, if
// set, can fail a request instead.
type scripted struct {
	mu    sync.Mutex
	fn    func(req llm.Request) llm.Message
	err   func(req llm.Request) error
	got   []llm.Request
	usage *llm.Usage // reported with every completion (optional)
}

func (s *scripted) Chat(ctx context.Context, req llm.Request, sinks llm.Sinks) (*llm.Response, error) {
	s.mu.Lock()
	s.got = append(s.got, req)
	s.mu.Unlock()
	if s.err != nil {
		if err := s.err(req); err != nil {
			return nil, err
		}
	}
	var u *llm.Usage
	if s.usage != nil {
		c := *s.usage
		u = &c
	}
	msg := s.fn(req)
	sinks.Text(msg.Content)
	return &llm.Response{Message: msg, Usage: u}, nil
}

// role classifies a request by agent: coordinator, subagent, testprep or
// task (the setup agent).
func role(req llm.Request) string {
	sys := req.Messages[0].Content
	switch {
	case strings.Contains(sys, "Your role: subagent"):
		return "subagent"
	case strings.Contains(sys, "coordinator of a coding job"):
		return "coordinator"
	case len(req.Messages) > 1 && strings.Contains(req.Messages[1].Content, "Test Prep Agent"):
		return "testprep"
	}
	return "task"
}

// steps counts the assistant turns since the last user message that is not
// an inbox message, i.e. the step within the current Run.
func steps(req llm.Request) int {
	n := 0
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if m.Role == "user" && !strings.HasPrefix(m.Content, "[Message from") {
			break
		}
		if m.Role == "assistant" {
			n++
		}
	}
	return n
}

func lastUser(req llm.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			return req.Messages[i].Content
		}
	}
	return ""
}

// lastTool returns the latest tool result of the request ("" = none).
func lastTool(req llm.Request) string {
	if m := req.Messages[len(req.Messages)-1]; m.Role == "tool" {
		return m.Content
	}
	return ""
}

// coordStage finds the coordinator's current "[Harness] Stage: …" turn: the
// stage, its attempt, the turn text and the assistant turns since (across
// nudges and retries).
func coordStage(req llm.Request) (stage string, attempt, n int, turn string) {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if m.Role == "assistant" {
			n++
			continue
		}
		if m.Role != "user" {
			continue
		}
		if k := strings.Index(m.Content, "[Harness] Stage: "); k >= 0 {
			turn = m.Content[k:]
			if sm := stageRe.FindStringSubmatch(turn); sm != nil {
				stage = sm[1]
				attempt, _ = strconv.Atoi(sm[2])
			}
			return stage, attempt, n, turn
		}
	}
	return "", 0, n, ""
}

var (
	stageRe   = regexp.MustCompile(`^\[Harness\] Stage: (\w+) \(attempt (\d+)/\d+\)`)
	attemptRe = regexp.MustCompile(`ATTEMPT=(\d+)`)
	reviewRe  = regexp.MustCompile(`REVIEW=(\S+)`)
)

// field returns the value of a "- Label: value" line.
func field(text, label string) string {
	m := regexp.MustCompile(`(?m)^- ` + regexp.QuoteMeta(label) + `: (\S+)`).FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	return m[1]
}

// subRole tells a subagent's role from the role prompt in its brief.
func subRole(req llm.Request) string {
	first := req.Messages[1].Content
	switch {
	case strings.Contains(first, "You are the **Implementer**"):
		return "implementer"
	case strings.Contains(first, "You are the **Reviewer**"):
		return "reviewer"
	case strings.Contains(first, "You are the **Documentation Agent**"):
		return "documenter"
	case strings.Contains(first, "You are the **Lead Architect Agent**"):
		return "planner"
	}
	return "general"
}

func call(name string, args any) llm.Message {
	b, _ := json.Marshal(args)
	return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c" + name, Function: llm.FunctionCall{Name: name, Arguments: string(b)}}}}
}

func answer(s string) llm.Message { return llm.Message{Role: "assistant", Content: s} }

func completeStage(stage, outcome, summary string) llm.Message {
	return call("complete_stage", map[string]string{"stage": stage, "outcome": outcome, "summary": summary})
}

const passVerdict = `{"verdict":"pass","findings":"ok"}`

// pipe is a scripted pipeline: in every stage the coordinator does the
// obvious thing and completes the stage. Blueprinting: it writes the plan
// itself. Implementing: one implementer whose first step is work(attempt).
// Reviewing: a fresh reviewer writes verdict(attempt). Documenting: a
// documenter (writes docs/index.md when docs is set). Hooks override a
// coordinator step (coord), a subagent step (sub) or the setup agent (task).
type pipe struct {
	plan    func(attempt int) string // default "# Plan"
	work    func(attempt int) llm.Message
	verdict func(attempt int) string // default pass
	docs    bool
	final   string // documenting summary (the job result)
	coord   func(stage string, attempt, n int, turn string, req llm.Request) (llm.Message, bool)
	sub     func(role string, n int, req llm.Request) (llm.Message, bool)
	task    func(req llm.Request) llm.Message
}

func (p *pipe) fn(req llm.Request) llm.Message {
	switch role(req) {
	case "coordinator":
		return p.coordinator(req)
	case "subagent":
		return p.subagent(req)
	case "testprep":
		return answer("State X ready")
	}
	if p.task != nil {
		return p.task(req)
	}
	return answer("done")
}

func (p *pipe) coordinator(req llm.Request) llm.Message {
	stage, attempt, n, turn := coordStage(req)
	if p.coord != nil {
		if m, ok := p.coord(stage, attempt, n, turn, req); ok {
			return m
		}
	}
	brief := fmt.Sprintf("do the %s work ATTEMPT=%d REVIEW=%s", stage, attempt, field(turn, "Review verdict file"))
	spawn := func(role, final string) llm.Message {
		switch n {
		case 0:
			return call("subagent_spawn", map[string]string{"role": role, "title": stage, "brief": brief})
		case 1:
			return call("subagent_wait", map[string]int{"timeout_seconds": 30})
		case 2:
			return completeStage(stage, "done", final)
		}
		return answer(stage + " handled")
	}
	switch stage {
	case stageBlueprinting:
		plan := "# Plan\n- do the work\n"
		if p.plan != nil {
			plan = p.plan(attempt)
		}
		switch n {
		case 0:
			return call("write_file", map[string]string{"path": field(turn, "Plan file"), "content": plan})
		case 1:
			return completeStage(stage, "done", "planned")
		}
	case stageImplementing:
		return spawn("implementer", "implemented")
	case stageReviewing:
		return spawn("reviewer", "reviewed")
	case stageDocumenting:
		final := p.final
		if final == "" {
			final = "done"
		}
		if !p.docs {
			if n == 0 {
				return completeStage(stage, "done", final)
			}
			break
		}
		return spawn("documenter", final)
	}
	return answer(stage + " handled")
}

func (p *pipe) subagent(req llm.Request) llm.Message {
	r, n := subRole(req), steps(req)
	if p.sub != nil {
		if m, ok := p.sub(r, n, req); ok {
			return m
		}
	}
	first := req.Messages[1].Content
	attempt := 1
	if m := attemptRe.FindStringSubmatch(first); m != nil {
		attempt, _ = strconv.Atoi(m[1])
	}
	if n == 0 {
		switch r {
		case "implementer":
			if p.work != nil {
				if m := p.work(attempt); len(m.ToolCalls) > 0 || m.Content != "" {
					return m
				}
			}
		case "reviewer":
			v := passVerdict
			if p.verdict != nil {
				v = p.verdict(attempt)
			}
			if m := reviewRe.FindStringSubmatch(first); m != nil {
				return call("write_file", map[string]string{"path": m[1], "content": v})
			}
		case "documenter":
			if p.docs {
				return call("write_file", map[string]string{"path": "docs/index.md", "content": "---\nokf_version: \"0.1\"\n---\n# Guides\n"})
			}
		}
	}
	return answer(r + " finished")
}

// delegating is a pipeline whose implementer's first step is work; the
// job's result is final.
func delegating(work llm.Message, final string) func(llm.Request) llm.Message {
	return (&pipe{work: func(int) llm.Message { return work }, final: final}).fn
}

// stageSeq renders the stage events as "name/attempt".
func (h *harness) stageSeq() string {
	var s []string
	for _, d := range h.eventsOf(events.Stage) {
		s = append(s, fmt.Sprintf("%s/%v", d["stage"], d["attempt"]))
	}
	return strings.Join(s, ",")
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// origin creates a bare repository with main and staging (unless empty).
func origin(t *testing.T, empty bool) string {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	git(t, root, "init", "--bare", bare)
	if empty {
		return bare
	}
	work := filepath.Join(root, "seed")
	git(t, root, "clone", bare, work)
	_ = os.WriteFile(filepath.Join(work, "README.md"), []byte("hi\n"), 0o644)
	git(t, work, "add", ".")
	git(t, work, "commit", "-m", "init")
	git(t, work, "push", "origin", "HEAD:main")
	git(t, work, "push", "origin", "HEAD:staging")
	return bare
}

type harness struct {
	opts Options
	bus  *events.Bus
	log  *bytes.Buffer
	prs  []repohost.Options
}

func newHarness(t *testing.T, fake *scripted) *harness {
	t.Helper()
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	tmp := t.TempDir()
	h := &harness{bus: events.NewBus(0), log: &bytes.Buffer{}}
	h.opts = Options{
		JobID:         "42",
		RepoPath:      filepath.Join(tmp, "repo"),
		StoryPath:     filepath.Join(tmp, "story.md"),
		PlanPath:      filepath.Join(tmp, "plan.md"),
		ReviewPath:    filepath.Join(tmp, "REVIEW.json"),
		VerdictPath:   filepath.Join(tmp, "VERDICT"),
		RepoMode:      RepoModeClone,
		MaxRetries:    2,
		MaxSubagents:  2,
		DefaultModel:  "m",
		LLM:           func(role, model string) orchestrator.Chatter { return fake },
		Persona:       "You are a test agent.",
		Bus:           h.bus,
		Out:           &syncWriter{w: h.log},
		SkipAptUpdate: true,
		PR: func(ctx context.Context, o repohost.Options) (int, error) {
			h.prs = append(h.prs, o)
			return 7, nil
		},
	}
	return h
}

type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func (h *harness) eventsOf(typ string) []map[string]any {
	past, _, cancel := h.bus.Subscribe(0)
	cancel()
	var out []map[string]any
	for _, ev := range past {
		if ev.Type == typ {
			out = append(out, ev.Data)
		}
	}
	return out
}

func (h *harness) stages() []string {
	var s []string
	for _, d := range h.eventsOf(events.Stage) {
		s = append(s, d["stage"].(string))
	}
	return s
}

// TestRemoteJobWithSubagent runs the whole pipeline against a local bare
// repository: clone, setup, the coordinator stages with an implementer and a
// reviewer subagent, the harness testing stage, commit, push and PR.
func TestRemoteJobWithSubagent(t *testing.T) {
	p := &pipe{final: "Job done: hello.txt created.",
		work: func(int) llm.Message {
			return call("write_file", map[string]string{"path": "hello.txt", "content": "hello\n"})
		},
		sub: func(r string, n int, req llm.Request) (llm.Message, bool) {
			if r == "implementer" && n == 0 && !strings.Contains(lastUser(req), "Say hello") {
				t.Errorf("implementer brief lacks the story: %q", clip(lastUser(req), 300))
			}
			return llm.Message{}, false
		}}
	fake := &scripted{fn: p.fn}
	h := newHarness(t, fake)
	bare := origin(t, false)
	cfg := Config{RepoURL: bare, StagingBranch: "staging", JobTitle: "Say hello", Story: "Say hello in hello.txt", BuildCmd: "true", TestCmd: "true"}
	o := New(cfg, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\nlog:\n%s", o, h.log)
	}
	if !strings.HasPrefix(o.Branch, "feature-42-") || o.Result != "Job done: hello.txt created." {
		t.Fatalf("outcome %+v", o)
	}
	if got := git(t, bare, "show", o.Branch+":hello.txt"); got != "hello" {
		t.Fatalf("pushed branch content %q", got)
	}
	if msg := git(t, bare, "log", "-1", "--format=%s", o.Branch); msg != "feat: Say hello" {
		t.Fatalf("commit message %q", msg)
	}
	if len(h.prs) != 1 || h.prs[0].Source != o.Branch || h.prs[0].Target != "staging" || !strings.Contains(h.prs[0].Title, "feature(42): Say hello") {
		t.Fatalf("PR %+v", h.prs)
	}
	want := "setup/1,blueprinting/1,implementing/1,testing/1,reviewing/1,documenting/1,pushing/1"
	if got := h.stageSeq(); got != want {
		t.Fatalf("stages %s, want %s", got, want)
	}
	for _, st := range h.eventsOf(events.Stage) {
		if st["max_retries"] != 2 {
			t.Fatalf("stage event %v", st)
		}
	}
	subs := h.eventsOf(events.Subagent)
	if len(subs) != 4 || subs[0]["state"] != "running" || subs[1]["state"] != "done" || subs[1]["role"] != "implementer" || subs[3]["role"] != "reviewer" {
		t.Fatalf("subagent events %v", subs)
	}
	if len(h.eventsOf(events.ToolCall)) == 0 {
		t.Fatal("no tool_call events")
	}
	if b, _ := os.ReadFile(h.opts.StoryPath); string(b) != cfg.Story {
		t.Fatalf("story file %q", b)
	}
}

// coordTurns records the coordinator's stage turns (first request of each
// stage), keyed "stage/attempt".
type coordTurns struct {
	mu    sync.Mutex
	turns map[string]string
}

func (c *coordTurns) hook(stage string, attempt, n int, turn string, req llm.Request) (llm.Message, bool) {
	if n == 0 {
		c.mu.Lock()
		if c.turns == nil {
			c.turns = map[string]string{}
		}
		c.turns[fmt.Sprintf("%s/%d", stage, attempt)] = turn
		c.mu.Unlock()
	}
	return llm.Message{}, false
}

func (c *coordTurns) get(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.turns[key]
}

// TestTestFailureRetries: the harness's build/test failure sends the job
// back to blueprinting (attempt 2) with the output in the coordinator's
// next stage turn; the test-prep agent runs before every build/test.
func TestTestFailureRetries(t *testing.T) {
	turns := &coordTurns{}
	p := &pipe{coord: turns.hook, work: func(attempt int) llm.Message {
		if attempt == 1 {
			return call("bash_execute", map[string]string{"command": "echo x > broken.txt && echo ok > feature.txt"})
		}
		return call("bash_execute", map[string]string{"command": "rm broken.txt"})
	}}
	fake := &scripted{fn: p.fn}
	h := newHarness(t, fake)
	var mu sync.Mutex
	roles := map[string]int{}
	h.opts.LLM = func(role, model string) orchestrator.Chatter {
		mu.Lock()
		roles[role]++
		mu.Unlock()
		return fake
	}
	bare := origin(t, false)
	o := New(Config{RepoURL: bare, StagingBranch: "staging", JobTitle: "x", TestCmd: "! test -f broken.txt || { echo BROKEN-LOG-42; false; }"}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	want := "setup/1,blueprinting/1,implementing/1,testing/1,blueprinting/2,implementing/2,testing/2,reviewing/2,documenting/2,pushing/2"
	if got := h.stageSeq(); got != want {
		t.Fatalf("stages %s, want %s", got, want)
	}
	retry := turns.get("blueprinting/2")
	if !strings.Contains(retry, "Build/test failed with:") || !strings.Contains(retry, "BROKEN-LOG-42") || !strings.Contains(retry, "Do not revert any previously applied fix.") {
		t.Fatalf("blueprinting attempt 2 turn lacks the build log:\n%s", retry)
	}
	if !strings.Contains(turns.get("implementing/2"), "BROKEN-LOG-42") {
		t.Fatal("implementing attempt 2 turn lacks the failure")
	}
	if roles["testprep"] != 2 {
		t.Fatalf("test-prep agents %d, want 2 (LLM roles %v)", roles["testprep"], roles)
	}
	git(t, bare, "show", o.Branch+":feature.txt")
	if _, err := exec.Command("git", "-C", bare, "cat-file", "-e", o.Branch+":broken.txt").CombinedOutput(); err == nil {
		t.Fatal("broken.txt was pushed")
	}
}

// TestReviewFailRetries: a failing review sends the job back to blueprinting
// with the repair hint; a fresh reviewer passes attempt 2.
func TestReviewFailRetries(t *testing.T) {
	turns := &coordTurns{}
	p := &pipe{coord: turns.hook, verdict: func(attempt int) string {
		if attempt == 1 {
			return `{"verdict":"fail","findings":"missing x","repair_hint":"add x.txt","failed_requirements":["x.txt"]}`
		}
		return passVerdict
	}}
	h := newHarness(t, &scripted{fn: p.fn})
	o := New(Config{RepoURL: origin(t, false), StagingBranch: "staging", JobTitle: "x"}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	want := "setup/1,blueprinting/1,implementing/1,testing/1,reviewing/1,blueprinting/2,implementing/2,testing/2,reviewing/2,documenting/2,pushing/2"
	if got := h.stageSeq(); got != want {
		t.Fatalf("stages %s, want %s", got, want)
	}
	if retry := turns.get("blueprinting/2"); !strings.Contains(retry, "Repair hint: add x.txt") || !strings.Contains(retry, "Failed requirements: x.txt") {
		t.Fatalf("blueprinting attempt 2 turn lacks the repair hint:\n%s", retry)
	}
	if !strings.Contains(turns.get("reviewing/2"), "- Review verdict file: "+h.opts.ReviewPath) {
		t.Fatal("reviewing turn lacks the verdict path")
	}
}

// TestCoordinatorStageReset: each coordinator stage after the first starts
// from the brief plus a recap of the finished stages, not from the whole
// transcript; AGENT_COORDINATOR_STAGE_RESET=false keeps the transcript.
func TestCoordinatorStageReset(t *testing.T) {
	for _, keep := range []bool{false, true} {
		var mu sync.Mutex
		first := map[string]llm.Request{} // the first request of each stage
		p := &pipe{verdict: func(attempt int) string {
			if attempt == 1 {
				return `{"verdict":"fail","findings":"missing x","repair_hint":"add x.txt"}`
			}
			return passVerdict
		}}
		p.coord = func(stage string, attempt, n int, turn string, req llm.Request) (llm.Message, bool) {
			if n == 0 {
				mu.Lock()
				first[fmt.Sprintf("%s/%d", stage, attempt)] = req
				mu.Unlock()
			}
			return llm.Message{}, false
		}
		h := newHarness(t, &scripted{fn: p.fn})
		h.opts.KeepCoordinatorHistory = keep
		o := New(Config{RepoURL: origin(t, false), StagingBranch: "staging", JobTitle: "x"}, h.opts).Run(context.Background())
		if o.Status != "success" {
			t.Fatalf("keep=%v: outcome %+v\n%s", keep, o, h.log)
		}
		want := "setup/1,blueprinting/1,implementing/1,testing/1,reviewing/1,blueprinting/2,implementing/2,testing/2,reviewing/2,documenting/2,pushing/2"
		if got := h.stageSeq(); got != want {
			t.Fatalf("keep=%v: stages %s, want %s", keep, got, want)
		}
		req := first["reviewing/2"]
		var all strings.Builder
		for _, m := range req.Messages {
			all.WriteString(m.Content + "\n")
		}
		text := all.String()
		if keep {
			if strings.Contains(text, "Recap of the finished stages") || !strings.Contains(text, "[Harness] Stage: blueprinting (attempt 1") {
				t.Fatalf("keep=true lost the transcript:\n%s", text)
			}
			continue
		}
		// system, recap, ack, stage turn
		if len(req.Messages) != 4 {
			t.Fatalf("reviewing/2 starts with %d messages, want 4:\n%s", len(req.Messages), text)
		}
		for _, s := range []string{"Recap of the finished stages", "## blueprinting (attempt 1): done", "planned",
			"## reviewing (attempt 1): done", "(reviewer, done)", "## implementing (attempt 2): done", "Stage: reviewing (attempt 2"} {
			if !strings.Contains(text, s) {
				t.Fatalf("reviewing/2 request lacks %q:\n%s", s, text)
			}
		}
		if strings.Contains(text, "[Harness] Stage: blueprinting") {
			t.Fatalf("reviewing/2 still carries earlier stage turns:\n%s", text)
		}
		if len(first["blueprinting/1"].Messages) != 2 || !strings.Contains(first["blueprinting/1"].Messages[1].Content, "Stage: blueprinting") {
			t.Fatalf("the first stage must not be reset: %+v", first["blueprinting/1"].Messages)
		}
		if !strings.Contains(h.log.String(), "Coordinator history reset before the reviewing stage") {
			t.Fatalf("no reset log line:\n%s", h.log)
		}
	}
}

// TestMissingPlanConsumesAttempt: a blueprinting stage without a fresh plan
// fails its gate after two complete_stage reminders and costs an attempt.
func TestMissingPlanConsumesAttempt(t *testing.T) {
	turns := &coordTurns{}
	var nudges []string
	p := &pipe{coord: func(stage string, attempt, n int, turn string, req llm.Request) (llm.Message, bool) {
		turns.hook(stage, attempt, n, turn, req)
		if stage == stageBlueprinting && attempt == 1 {
			if u := lastUser(req); strings.HasPrefix(u, "[Harness] call complete_stage") {
				nudges = append(nudges, u)
			}
			if n == 0 {
				// complete_stage is rejected: no plan was written.
				return completeStage(stage, "done", "planned (not really)"), true
			}
			if n == 1 && !strings.Contains(lastTool(req), "was not written during this stage") {
				t.Errorf("complete_stage without a plan: %q", lastTool(req))
			}
			return answer("I think it is fine."), true
		}
		return llm.Message{}, false
	}}
	h := newHarness(t, &scripted{fn: p.fn})
	o := New(Config{RepoURL: origin(t, false), StagingBranch: "staging", JobTitle: "x"}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	if got := h.stageSeq(); !strings.HasPrefix(got, "setup/1,blueprinting/1,blueprinting/2,implementing/2,") {
		t.Fatalf("stages %s", got)
	}
	if len(nudges) != 2 || !strings.Contains(nudges[1], "reminder 2 of 2") {
		t.Fatalf("nudges %q", nudges)
	}
	if !strings.Contains(turns.get("blueprinting/2"), "No fresh implementation plan was written to "+h.opts.PlanPath) {
		t.Fatalf("attempt 2 turn: %s", turns.get("blueprinting/2"))
	}
}

// TestNudgesThenGate: the coordinator writes the plan but never calls
// complete_stage; after two reminders the plan gate lets the job continue.
func TestNudgesThenGate(t *testing.T) {
	var nudges int
	p := &pipe{coord: func(stage string, attempt, n int, turn string, req llm.Request) (llm.Message, bool) {
		if stage == stageBlueprinting && n >= 1 {
			if strings.HasPrefix(lastUser(req), "[Harness] call complete_stage") {
				nudges++
			}
			return answer("plan written"), true
		}
		return llm.Message{}, false
	}}
	h := newHarness(t, &scripted{fn: p.fn})
	_ = os.MkdirAll(h.opts.RepoPath, 0o755)
	o := New(Config{Story: "x"}, h.opts).Run(context.Background())
	if o.Status != "success" || nudges != 2 {
		t.Fatalf("outcome %+v nudges %d\n%s", o, nudges, h.log)
	}
	if got := h.stageSeq(); got != "blueprinting/1,implementing/1,testing/1,reviewing/1,documenting/1" {
		t.Fatalf("stages %s", got)
	}
}

func TestMaxRetriesReached(t *testing.T) {
	fake := &scripted{fn: func(req llm.Request) llm.Message { return answer("I did nothing") }}
	h := newHarness(t, fake)
	o := New(Config{RepoURL: origin(t, false), StagingBranch: "staging", BuildCmd: "test -f never.txt"}, h.opts).Run(context.Background())
	// The setup phase builds the unchanged repo first: a failing build there
	// goes to the setup agent, whose missing verdict is fatal.
	if o.Status != "error" || !o.MaxRetriesReached {
		t.Fatalf("outcome %+v", o)
	}

	// No plan, ever: both attempts fail at the blueprinting gate.
	h = newHarness(t, fake)
	o = New(Config{RepoURL: origin(t, false), StagingBranch: "staging"}, h.opts).Run(context.Background())
	if o.Status != "error" || !o.MaxRetriesReached || !strings.Contains(o.Error, "did not pass in 2 attempts") || !strings.Contains(o.Error, "No fresh implementation plan") {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	if got := h.stageSeq(); got != "setup/1,blueprinting/1,blueprinting/2" {
		t.Fatalf("stages %s", got)
	}

	h = newHarness(t, &scripted{fn: delegating(call("bash_execute", map[string]string{"command": "touch built.txt"}), "done")})
	// built.txt exists after the implementation, but the test never passes.
	o = New(Config{RepoURL: origin(t, false), StagingBranch: "staging", TestCmd: "test -f built.txt && test -f never.txt || ! test -f built.txt"}, h.opts).Run(context.Background())
	if o.Status != "error" || !o.MaxRetriesReached || !strings.Contains(o.Error, "Build/test failed with:") {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	if len(h.prs) != 0 {
		t.Fatal("no PR expected")
	}
}

// TestAlreadyImplemented: an [ALREADY_IMPLEMENTED] plan skips implementing;
// without changes nothing is pushed.
func TestAlreadyImplemented(t *testing.T) {
	p := &pipe{final: "Already implemented.",
		plan: func(int) string { return "# Plan\n**[ALREADY_IMPLEMENTED]** in README.md\n" },
		sub: func(r string, n int, req llm.Request) (llm.Message, bool) {
			if r == "implementer" {
				t.Error("an implementer was spawned")
			}
			return llm.Message{}, false
		}}
	h := newHarness(t, &scripted{fn: p.fn})
	bare := origin(t, false)
	o := New(Config{RepoURL: bare, StagingBranch: "staging"}, h.opts).Run(context.Background())
	if o.Status != "success" || len(h.prs) != 0 || o.Result != "Already implemented." {
		t.Fatalf("outcome %+v prs %v\n%s", o, h.prs, h.log)
	}
	if got := h.stageSeq(); got != "setup/1,blueprinting/1,testing/1,reviewing/1,documenting/1,pushing/1" {
		t.Fatalf("stages %s", got)
	}
	if out := git(t, bare, "branch", "--list", "feature-*"); out != "" {
		t.Fatalf("no branch should be pushed: %q", out)
	}
}

// TestDocsCommitAndNotes: the documentation is committed on its own before
// the feature commit; implementer-notes.md never reaches the branch.
func TestDocsCommitAndNotes(t *testing.T) {
	p := &pipe{docs: true, work: func(int) llm.Message {
		return call("bash_execute", map[string]string{"command": "echo hi > hello.txt && echo '## Deviation: none' > implementer-notes.md && echo '{}' > kilo.json"})
	}}
	h := newHarness(t, &scripted{fn: p.fn})
	bare := origin(t, false)
	o := New(Config{RepoURL: bare, StagingBranch: "staging", JobTitle: "Hello"}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	if log := git(t, bare, "log", "--format=%s", "staging.."+o.Branch); log != "feat: Hello\n"+docsCommitMsg {
		t.Fatalf("branch commits:\n%s", log)
	}
	if files := git(t, bare, "show", "--name-only", "--format=", o.Branch+"~1"); files != "docs/index.md" {
		t.Fatalf("docs commit files %q", files)
	}
	git(t, bare, "show", o.Branch+":hello.txt")
	for _, f := range []string{notesFile, "kilo.json"} {
		if _, err := exec.Command("git", "-C", bare, "cat-file", "-e", o.Branch+":"+f).CombinedOutput(); err == nil {
			t.Fatalf("%s was pushed", f)
		}
	}
	if gi := git(t, bare, "show", o.Branch+":.gitignore"); !strings.Contains(gi, notesFile) {
		t.Fatalf(".gitignore lacks %s:\n%s", notesFile, gi)
	}
}

// TestStageRetryAfterLLMError: a failing coordinator completion re-runs the
// stage once with a harness note, without consuming an attempt.
func TestStageRetryAfterLLMError(t *testing.T) {
	var failed bool
	var mu sync.Mutex
	var note string
	p := &pipe{coord: func(stage string, attempt, n int, turn string, req llm.Request) (llm.Message, bool) {
		if u := lastUser(req); strings.HasPrefix(u, "[Harness] The previous turn failed") {
			mu.Lock()
			note = u
			mu.Unlock()
		}
		return llm.Message{}, false
	}}
	fake := &scripted{fn: p.fn, err: func(req llm.Request) error {
		mu.Lock()
		defer mu.Unlock()
		if st, _, n, _ := coordStage(req); role(req) == "coordinator" && st == stageImplementing && n == 1 && !failed {
			failed = true
			return errors.New("upstream connection reset")
		}
		return nil
	}}
	h := newHarness(t, fake)
	_ = os.MkdirAll(h.opts.RepoPath, 0o755)
	o := New(Config{Story: "x"}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	if !strings.Contains(note, "upstream connection reset") || !strings.Contains(note, "do not revert") {
		t.Fatalf("retry note %q", note)
	}
	if got := h.stageSeq(); got != "blueprinting/1,implementing/1,testing/1,reviewing/1,documenting/1" {
		t.Fatalf("stages %s", got)
	}
}

// TestEmptyRepository: an empty remote is bootstrapped and the brief flags
// the empty project.
func TestEmptyRepository(t *testing.T) {
	p := &pipe{work: func(int) llm.Message {
		return call("write_file", map[string]string{"path": "main.go", "content": "package main\n"})
	}}
	p.coord = func(stage string, attempt, n int, turn string, req llm.Request) (llm.Message, bool) {
		if stage == stageBlueprinting && attempt == 1 && n == 0 && !strings.Contains(lastUser(req), "empty of project files") {
			t.Errorf("brief should flag the empty project")
		}
		return llm.Message{}, false
	}
	h := newHarness(t, &scripted{fn: p.fn})
	bare := origin(t, true)
	o := New(Config{RepoURL: bare, StagingBranch: "staging"}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	for _, b := range []string{"main", "staging", o.Branch} {
		git(t, bare, "rev-parse", "--verify", b)
	}
	git(t, bare, "show", o.Branch+":main.go")
}

// TestDanglingRemoteHead: the remote's HEAD names a branch that doesn't
// exist, so the clone has no checkout. The repository is not empty and must
// not be re-initialized.
func TestDanglingRemoteHead(t *testing.T) {
	for _, staging := range []string{"staging", "develop"} {
		h := newHarness(t, &scripted{fn: delegating(call("write_file", map[string]string{"path": "new.txt", "content": "x"}), "done")})
		bare := origin(t, false)
		git(t, bare, "symbolic-ref", "HEAD", "refs/heads/master")
		o := New(Config{RepoURL: bare, StagingBranch: staging}, h.opts).Run(context.Background())
		if o.Status != "success" {
			t.Fatalf("%s: outcome %+v\n%s", staging, o, h.log)
		}
		if strings.Contains(h.log.String(), "Repository is empty") {
			t.Fatalf("%s: treated a non-empty repository as empty", staging)
		}
		git(t, bare, "show", o.Branch+":README.md")
		git(t, bare, "show", o.Branch+":new.txt")
		git(t, bare, "rev-parse", "--verify", staging)
	}
}

func TestCheckpointAndResume(t *testing.T) {
	h := newHarness(t, &scripted{fn: func(req llm.Request) llm.Message { return answer("x") }})
	bare := origin(t, false)
	cfg := Config{RepoURL: bare, StagingBranch: "staging"}
	j := New(cfg, h.opts)
	ctx := context.Background()
	if err := j.Checkpoint(ctx); err != nil { // before the clone: a no-op
		t.Fatal(err)
	}
	if err := j.prepareRepository(ctx); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(h.opts.RepoPath, "wip.txt"), []byte("half done\n"), 0o644)
	if err := j.Checkpoint(ctx); err != nil {
		t.Fatalf("checkpoint: %v\n%s", err, h.log)
	}
	if got := git(t, bare, "show", "feature-42:wip.txt"); got != "half done" {
		t.Fatalf("checkpoint content %q", got)
	}

	// A retried job resumes from the checkpoint and deletes it.
	h2 := newHarness(t, &scripted{fn: func(req llm.Request) llm.Message { return answer("x") }})
	j2 := New(cfg, h2.opts)
	if err := j2.prepareRepository(ctx); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(h2.opts.RepoPath, "wip.txt")); err != nil || string(b) != "half done\n" {
		t.Fatalf("resumed work missing: %q %v", b, err)
	}
	if out := git(t, bare, "branch", "--list", "feature-42"); out != "" {
		t.Fatalf("checkpoint branch not deleted: %q", out)
	}
}

func TestLocalJob(t *testing.T) {
	h := newHarness(t, &scripted{fn: delegating(call("write_file", map[string]string{"path": "out.txt", "content": "ok"}), "wrote out.txt")})
	_ = os.MkdirAll(h.opts.RepoPath, 0o755)
	o := New(Config{Story: "write out.txt", BuildCmd: "test -f out.txt"}, h.opts).Run(context.Background())
	if o.Status != "success" || o.Branch != "" || o.Result != "wrote out.txt" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	if got := h.stageSeq(); got != "blueprinting/1,implementing/1,testing/1,reviewing/1,documenting/1" {
		t.Fatalf("stages %s", got)
	}
}

func TestModelSelection(t *testing.T) {
	j := New(Config{ExecutionModel: "openai/gpt-x", ReviewModel: "openai/rev", BlueprintModel: "other/plan"}, Options{DefaultModel: "def", Provider: "openai"})
	for role, want := range map[string]string{"coordinator": "other/plan", "implementer": "gpt-x", "testprep": "gpt-x", "setup": "gpt-x", "reviewer": "rev", "planner": "other/plan", "documenter": "gpt-x"} {
		if got := j.modelFor(role); got != want {
			t.Errorf("%s: %q want %q", role, got, want)
		}
	}
	if got := New(Config{}, Options{DefaultModel: "def"}).modelFor("reviewer"); got != "def" {
		t.Errorf("fallback %q", got)
	}
}

// TestRoleAwareLLM checks that every agent gets its client by role, and
// that RoleModel (the per-phase model) overrides the handshake model.
func TestRoleAwareLLM(t *testing.T) {
	fake := &scripted{fn: delegating(answer("nothing to do"), "done")}
	h := newHarness(t, fake)
	var mu sync.Mutex
	got := map[string]string{}
	h.opts.LLM = func(role, model string) orchestrator.Chatter {
		mu.Lock()
		got[role] = model
		mu.Unlock()
		return fake
	}
	h.opts.RoleModel = func(role string) string {
		if role == "coordinator" {
			return "phase-blueprint"
		}
		return ""
	}
	_ = os.MkdirAll(h.opts.RepoPath, 0o755)
	o := New(Config{Story: "x", ExecutionModel: "exec", ReviewModel: "rev"}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	if got["coordinator"] != "phase-blueprint" || got["reviewer"] != "rev" || got["implementer"] != "exec" {
		t.Fatalf("LLM(role, model) calls %v", got)
	}
}

func TestRedaction(t *testing.T) {
	if got := redactCmd("git", []string{"clone", "https://user:secret@host/x.git", "/repo"}); strings.Contains(got, "secret") {
		t.Fatal(got)
	}
	if got := redactCmd("dotnet", []string{"nuget", "add", "--password", "pat123"}); strings.Contains(got, "pat123") {
		t.Fatal(got)
	}
	var b bytes.Buffer
	w := redactWriter{w: &b, secrets: []string{"supersecret"}}
	fmt.Fprint(w, "To https://tok@github.com/a/b supersecret")
	if strings.Contains(b.String(), "tok@") || strings.Contains(b.String(), "supersecret") {
		t.Fatal(b.String())
	}
	if !isWatchMode("npm test -- --watch") || isWatchMode("go test ./...") {
		t.Fatal("watch detection")
	}
}

func TestRoleIntro(t *testing.T) {
	j := New(Config{Story: "STORY-X", StagingBranch: "dev"}, Options{RepoPath: "/r", ReviewPath: "/rev.json"})
	rev := j.roleIntro("reviewer")
	for _, want := range []string{"STORY-X", "/rev.json", "diff origin/dev", "fresh, independent reviewer", "/r/implementer-notes.md"} {
		if !strings.Contains(rev, want) {
			t.Errorf("reviewer intro lacks %q", want)
		}
	}
	if strings.Contains(rev, "{{") {
		t.Error("unrendered placeholder")
	}
	if j.roleIntro("general") != "" {
		t.Error("general has no intro")
	}
}
