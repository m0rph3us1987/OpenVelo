package job

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/events"
	"agent-cli/internal/llm"
)

// seeded creates a bare origin whose main and staging hold files.
func seeded(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	git(t, root, "init", "--bare", bare)
	work := filepath.Join(root, "seed")
	git(t, root, "clone", bare, work)
	files["README.md"] = "hi\n"
	for name, content := range files {
		p := filepath.Join(work, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-m", "init")
	git(t, work, "push", "origin", "HEAD:main")
	git(t, work, "push", "origin", "HEAD:staging")
	return bare
}

// setupFake answers the setup agent with fn(step, prompt) and runs the
// default scripted pipeline for everything else. It records the setup
// prompts.
func setupFake(fn func(step int, prompt string) llm.Message) (*scripted, *[]string) {
	var prompts []string
	fake := &scripted{}
	fake.fn = func(req llm.Request) llm.Message {
		if role(req) == "task" {
			if steps(req) == 0 {
				prompts = append(prompts, lastUser(req))
			}
			return fn(steps(req), lastUser(req))
		}
		return (&pipe{}).fn(req)
	}
	return fake, &prompts
}

func verdictCall(v string) func(int, string) llm.Message {
	return func(step int, _ string) llm.Message {
		if step == 0 {
			return call("setup_verdict", map[string]string{"verdict": v})
		}
		return answer("reported " + v)
	}
}

// runSetup clones bare and runs only the setup phase.
func runSetup(t *testing.T, h *harness, cfg Config) (*Job, bool, error) {
	t.Helper()
	j := New(cfg, h.opts)
	if err := j.prepareRepository(context.Background()); err != nil {
		t.Fatalf("prepare: %v\n%s", err, h.log)
	}
	empty, err := j.setupEnvironment(context.Background())
	return j, empty, err
}

func TestSetupAgentVerdicts(t *testing.T) {
	isRetries := func(err error) bool { var re *retriesError; return errors.As(err, &re) }
	for _, c := range []struct {
		name      string
		answer    func(int, string) llm.Message
		wantErr   string // "" = success
		wantEmpty bool
		inScope   bool
	}{
		{name: "SETUP_OK", answer: verdictCall(VerdictSetupOK)},
		{name: "IN_SCOPE_FAILURE", answer: verdictCall(VerdictInScopeFailure), inScope: true},
		{name: "EMPTY_PROJECT", answer: verdictCall(VerdictEmptyProject), wantEmpty: true},
		{name: "BUILD_ERROR", answer: verdictCall(VerdictBuildError), wantErr: "BUILD_ERROR"},
		{name: "SETUP_ADJUSTED forever", answer: verdictCall(VerdictSetupAdjusted), wantErr: "Setup (build/test) failed after max retries."},
		{name: "missing", answer: func(int, string) llm.Message { return answer("SETUP_OK") /* text is ignored */ }, wantErr: "no valid verdict"},
		{name: "invalid tool verdict", answer: func(step int, _ string) llm.Message {
			if step == 0 {
				return call("setup_verdict", map[string]string{"verdict": "PROBABLY_FINE"})
			}
			return answer("done")
		}, wantErr: "no valid verdict"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fake, prompts := setupFake(c.answer)
			h := newHarness(t, fake)
			j, empty, err := runSetup(t, h, Config{RepoURL: origin(t, false), StagingBranch: "staging", BuildCmd: "echo BUILD-BROKEN; false", TestCmd: "true"})
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) || !isRetries(err) {
					t.Fatalf("err %v, want maxRetries %q\n%s", err, c.wantErr, h.log)
				}
				return
			}
			if err != nil {
				t.Fatalf("err %v\n%s", err, h.log)
			}
			if empty != c.wantEmpty || j.baselineInScope != c.inScope {
				t.Fatalf("empty %v inScope %v", empty, j.baselineInScope)
			}
			brief := j.coordinatorBrief(empty)
			if got := strings.Contains(brief, "IN_SCOPE_FAILURE"); got != c.inScope {
				t.Fatalf("brief in-scope note %v:\n%s", got, brief)
			}
			if len(*prompts) != 1 {
				t.Fatalf("%d setup agent runs", len(*prompts))
			}
			p := (*prompts)[0]
			for _, want := range []string{"Environment Setup Agent", "BUILD-BROKEN", "setup_verdict", "IN_SCOPE_FAILURE", h.opts.VerdictPath, filepath.Join(h.opts.RepoPath, "setup.sh")} {
				if !strings.Contains(p, want) {
					t.Errorf("setup prompt lacks %q", want)
				}
			}
			if strings.Contains(p, "{{") {
				t.Error("unrendered placeholder in the setup prompt")
			}
		})
	}
}

// TestSetupVerdictFile: without the tool call, the verdict file counts; a
// stale file from before the run does not.
func TestSetupVerdictFile(t *testing.T) {
	var h *harness
	fake, _ := setupFake(func(step int, _ string) llm.Message {
		if step == 0 {
			return call("write_file", map[string]string{"path": h.opts.VerdictPath, "content": "IN_SCOPE_FAILURE\n"})
		}
		return answer("done")
	})
	h = newHarness(t, fake)
	j, _, err := runSetup(t, h, Config{RepoURL: origin(t, false), StagingBranch: "staging", BuildCmd: "false"})
	if err != nil || !j.baselineInScope {
		t.Fatalf("err %v inScope %v\n%s", err, j.baselineInScope, h.log)
	}

	fake, _ = setupFake(func(int, string) llm.Message { return answer("nothing") })
	h = newHarness(t, fake)
	_ = os.WriteFile(h.opts.VerdictPath, []byte("SETUP_OK\n"), 0o644)
	if _, _, err := runSetup(t, h, Config{RepoURL: origin(t, false), StagingBranch: "staging", BuildCmd: "false"}); err == nil {
		t.Fatal("a stale verdict file must be deleted before the setup agent runs")
	}
}

// TestSetupAdjusted: the build needs a tool that the setup agent adds to
// the repo-root setup.sh; the script is committed and the next iteration
// passes.
func TestSetupAdjusted(t *testing.T) {
	var h *harness
	fake, prompts := setupFake(func(step int, _ string) llm.Message {
		switch step {
		case 0:
			return call("write_file", map[string]string{"path": filepath.Join(h.opts.RepoPath, "setup.sh"),
				"content": "#!/bin/bash\ntouch " + filepath.Join(h.opts.RepoPath, "tool") + "\n"})
		case 1:
			return call("setup_verdict", map[string]string{"verdict": VerdictSetupAdjusted})
		}
		return answer("adjusted")
	})
	h = newHarness(t, fake)
	bare := origin(t, false)
	o := New(Config{RepoURL: bare, StagingBranch: "staging", BuildCmd: "test -f tool", TestCmd: "true"}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	if len(*prompts) != 1 {
		t.Fatalf("%d setup agent runs", len(*prompts))
	}
	if msg := git(t, bare, "log", "--format=%s", o.Branch); !strings.Contains(msg, "chore: adjust setup.sh for missing dependencies/tools") {
		t.Fatalf("setup.sh commit missing: %q", msg)
	}
	git(t, bare, "show", o.Branch+":setup.sh")
	if st := h.eventsOf("stage")[0]; st["stage"] != "setup" || st["attempt"] != 1 || st["max_retries"] != 2 {
		t.Fatalf("setup stage event %v", st)
	}
}

// TestBaselineTestFailureInScope: a failing baseline test (build passes)
// goes to the setup agent with the test output; IN_SCOPE_FAILURE reaches
// the coordinator brief and the job must make the tests pass.
func TestBaselineTestFailureInScope(t *testing.T) {
	var first string
	p := &pipe{
		coord: func(stage string, attempt, n int, turn string, req llm.Request) (llm.Message, bool) {
			if stage == stageBlueprinting && attempt == 1 && n == 0 {
				first = lastUser(req)
			}
			return llm.Message{}, false
		},
		work: func(int) llm.Message {
			return call("write_file", map[string]string{"path": "fixed.txt", "content": "ok"})
		},
		task: func(req llm.Request) llm.Message {
			if steps(req) == 0 {
				p := lastUser(req)
				if !strings.Contains(p, "Test Command: test -f fixed.txt") || !strings.Contains(p, "TEST-FAILED") {
					t.Errorf("setup prompt lacks the test command/output:\n%s", p)
				}
				return call("setup_verdict", map[string]string{"verdict": VerdictInScopeFailure})
			}
			return answer("in scope")
		}}
	h := newHarness(t, &scripted{fn: p.fn})
	o := New(Config{RepoURL: origin(t, false), StagingBranch: "staging", JobTitle: "fix tests", BuildCmd: "true", TestCmd: "test -f fixed.txt || { echo TEST-FAILED; false; }"}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	// The job brief (with the in-scope note) comes with the first stage turn.
	if !strings.Contains(first, "IN_SCOPE_FAILURE") || !strings.Contains(first, "# Coding job 42") || !strings.Contains(first, "[Harness] Stage: blueprinting (attempt 1/2)") {
		t.Fatalf("coordinator's first turn lacks the brief or the in-scope baseline note:\n%s", first)
	}
}

// TestSetupScriptLocation: the repo-root setup.sh wins over
// .openvelo/setup.sh; the latter is used when it is the only one.
func TestSetupScriptLocation(t *testing.T) {
	for _, c := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"root", map[string]string{"setup.sh": "touch ran-root\n", ".openvelo/setup.sh": "touch ran-legacy\n"}, "ran-root"},
		{"legacy fallback", map[string]string{".openvelo/setup.sh": "touch ran-legacy\n"}, "ran-legacy"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fake, prompts := setupFake(verdictCall(VerdictBuildError))
			h := newHarness(t, fake)
			_, _, err := runSetup(t, h, Config{RepoURL: seeded(t, c.files), StagingBranch: "staging", BuildCmd: "test -f " + c.want})
			if err != nil || len(*prompts) != 0 {
				t.Fatalf("err %v, %d setup agent runs\n%s", err, len(*prompts), h.log)
			}
			other := map[string]string{"ran-root": "ran-legacy", "ran-legacy": "ran-root"}[c.want]
			if exists(filepath.Join(h.opts.RepoPath, other)) {
				t.Fatalf("%s also ran", other)
			}
		})
	}

	// SETUP_ADJUSTED with only .openvelo/setup.sh commits that file.
	var h *harness
	fake, _ := setupFake(func(step int, _ string) llm.Message {
		switch step {
		case 0:
			return call("write_file", map[string]string{"path": filepath.Join(h.opts.RepoPath, ".openvelo/setup.sh"), "content": "touch tool\n"})
		case 1:
			return call("setup_verdict", map[string]string{"verdict": VerdictSetupAdjusted})
		}
		return answer("ok")
	})
	h = newHarness(t, fake)
	_, _, err := runSetup(t, h, Config{RepoURL: seeded(t, map[string]string{".openvelo/setup.sh": "true\n"}), StagingBranch: "staging", BuildCmd: "test -f tool"})
	if err != nil {
		t.Fatalf("err %v\n%s", err, h.log)
	}
	if got := git(t, h.opts.RepoPath, "show", "HEAD:.openvelo/setup.sh"); got != "touch tool" {
		t.Fatalf("committed .openvelo/setup.sh = %q", got)
	}
}

// TestSetupScriptTimeout: a hanging setup.sh is killed at the command
// timeout and the build still runs.
func TestSetupScriptTimeout(t *testing.T) {
	fake, _ := setupFake(verdictCall(VerdictBuildError))
	h := newHarness(t, fake)
	h.opts.CmdTimeout = 500 * time.Millisecond
	_, _, err := runSetup(t, h, Config{RepoURL: seeded(t, map[string]string{"setup.sh": "sleep 60\n"}), StagingBranch: "staging", BuildCmd: "true"})
	if err != nil || !strings.Contains(h.log.String(), timedOutNote) {
		t.Fatalf("err %v\n%s", err, h.log)
	}
}

// TestRoleCompactors: every agent gets a compactor sized to its role's
// context window (Options.NewCompactor(role)), and the context event
// reports the coordinator's window.
func TestRoleCompactors(t *testing.T) {
	var h *harness
	fake, _ := setupFake(func(step int, _ string) llm.Message {
		switch step {
		case 0:
			return call("write_file", map[string]string{"path": filepath.Join(h.opts.RepoPath, "setup.sh"),
				"content": "#!/bin/bash\ntouch " + filepath.Join(h.opts.RepoPath, "tool") + "\n"})
		case 1:
			return call("setup_verdict", map[string]string{"verdict": VerdictSetupAdjusted})
		}
		return answer("adjusted")
	})
	h = newHarness(t, fake)
	window := func(role string) int {
		switch role {
		case "coordinator", "planner":
			return 1000000
		case "reviewer":
			return 300000
		}
		return 200000
	}
	var mu sync.Mutex
	got := map[string]int{}
	h.opts.NewCompactor = func(role string) *ctxengine.Compactor {
		mu.Lock()
		got[role] = window(role)
		mu.Unlock()
		return &ctxengine.Compactor{Counter: ctxengine.NewCounter(), MaxTokens: window(role), Threshold: 0.75, KeepUnits: 4}
	}
	bare := origin(t, false)
	o := New(Config{RepoURL: bare, StagingBranch: "staging", BuildCmd: "test -f tool", TestCmd: "true"}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, role := range []string{"coordinator", "setup", "testprep", "reviewer"} {
		if got[role] != window(role) {
			t.Errorf("no compactor for %s: %v", role, got)
		}
	}
	ctx := busEvents(h.bus, events.Context)
	if len(ctx) == 0 {
		t.Fatal("no context event")
	}
	for _, ev := range ctx {
		if ev.Data["size"] != 1000000 {
			t.Fatalf("context event %v, want the coordinator's size 1000000", ev.Data)
		}
	}
}
