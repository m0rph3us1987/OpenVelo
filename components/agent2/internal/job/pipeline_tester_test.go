package job

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"agent-cli/internal/events"
	"agent-cli/internal/llm"
	"agent-cli/internal/orchestrator"
)

// testerJobOpt scripts a tester run. The fake LLM does each agent's work
// the moment the agent runs: the planner writes the plan, an entry agent
// writes its verdict file, the verdict agent writes the final verdict.
type testerJobOpt struct {
	tasks        []testPlanEntry              // written by the planner (nil = nothing)
	entryOutputs map[string]testerVerdictFile // written by each entry agent
	finalVerdict testerVerdictFile            // written by the verdict agent (empty = nothing)
	passedTests  string                       // handshake passed_tests
}

// testerRun records which tester agents ran, in order ("planner",
// "entry 001", ..., "verdict").
type testerRun struct {
	mu   sync.Mutex
	runs []string
}

func (r *testerRun) add(s string) { r.mu.Lock(); r.runs = append(r.runs, s); r.mu.Unlock() }

func (r *testerRun) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.runs...)
}

var entryIndexRe = regexp.MustCompile("index `([0-9]+)` of")

func newTesterHarness(t *testing.T, o testerJobOpt) (*Job, *testerRun) {
	t.Helper()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	verdictsDir := filepath.Join(tmp, "verdicts")
	finalVerdict := filepath.Join(tmp, "verdict.json")
	planPath := filepath.Join(tmp, "plan.json")
	writeJSON := func(path string, v any) {
		b, _ := json.Marshal(v)
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Error(err)
		}
	}

	run := &testerRun{}
	scriptedLLM := &scripted{fn: func(req llm.Request) llm.Message {
		first := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				first = m.Content
				break
			}
		}
		switch {
		case strings.Contains(first, "Test Plan Agent"):
			run.add("planner")
			if o.tasks != nil {
				writeJSON(planPath, testPlan{Tasks: o.tasks})
			}
		case strings.Contains(first, "Test Entry Agent"):
			m := entryIndexRe.FindStringSubmatch(first)
			if m == nil {
				t.Errorf("entry prompt without an entry index")
				break
			}
			run.add("entry " + m[1])
			if v, ok := o.entryOutputs[m[1]]; ok {
				writeJSON(filepath.Join(verdictsDir, m[1]+".json"), v)
			}
		case strings.Contains(first, "Verdict Agent"):
			run.add("verdict")
			if o.finalVerdict.Verdict != "" {
				writeJSON(finalVerdict, o.finalVerdict)
			}
		default:
			t.Errorf("unexpected LLM call: %.80q", first)
		}
		return answer("done")
	}}
	j := New(Config{
		RepoURL:       "", // local mode: skip prepareRepository
		RepoBranch:    "staging",
		StagingBranch: "staging",
		JobTitle:      "Tester",
		Story:         "test plan",
		TestPlan:      "the whole test plan",
		PassedTests:   o.passedTests,
	}, Options{
		JobID:    "t1",
		RepoPath: repo,
		// No repo URL -> local() returns true and the harness skips
		// prepareRepository / setupEnvironment.
		StoryPath:        filepath.Join(tmp, "story.md"),
		PlanPath:         planPath,
		VerdictPath:      filepath.Join(tmp, "VERDICT"),
		VerdictsDir:      verdictsDir,
		FinalVerdictPath: finalVerdict,
		SkillsDir:        "",
		DataPath:         filepath.Join(tmp, "data"),
		Pipeline:         "tester",
		MaxRetries:       1,
		LLM:              func(string, string) orchestrator.Chatter { return scriptedLLM },
		Store:            nil,
		Bus:              events.NewBus(0),
	})
	return j, run
}

func wantRuns(t *testing.T, run *testerRun, want ...string) {
	t.Helper()
	if got := run.list(); !reflect.DeepEqual(got, want) {
		t.Errorf("agent runs = %q, want %q", got, want)
	}
}

// TestTesterPipelineHappyPath: 3 entries, all pass, final verdict "pass".
func TestTesterPipelineHappyPath(t *testing.T) {
	tasks := []testPlanEntry{
		{ID: "001", Task: "open the app"},
		{ID: "002", Task: "register an account"},
		{ID: "003", Task: "create a project"},
	}
	entries := map[string]testerVerdictFile{
		"001": {ID: "001", Verdict: "pass", Summary: "App opened."},
		"002": {ID: "002", Verdict: "pass", Summary: "Account created."},
		"003": {ID: "003", Verdict: "pass", Summary: "Project created."},
	}
	j, run := newTesterHarness(t, testerJobOpt{
		tasks: tasks, entryOutputs: entries,
		finalVerdict: testerVerdictFile{ID: "test", Verdict: "pass", Summary: "All entries passed."},
	})
	_, o, err := j.runWorkflow(context.Background())
	if err != nil {
		t.Fatalf("runWorkflow: %v", err)
	}
	if o.Verdict != "pass" {
		t.Errorf("verdict: %s", o.Verdict)
	}
	if o.Summary != "All entries passed." {
		t.Errorf("summary: %s", o.Summary)
	}
	// The passed_tests payload should round-trip the plan.
	plan := decodePassedTests(t, o.PassedTests)
	if len(plan.Tasks) != 3 {
		t.Fatalf("passed_tests has %d tasks, want 3", len(plan.Tasks))
	}
	for i, want := range tasks {
		if plan.Tasks[i].ID != want.ID || plan.Tasks[i].Verdict != "pass" {
			t.Errorf("task %d: %+v", i, plan.Tasks[i])
		}
	}
	wantRuns(t, run, "planner", "entry 001", "entry 002", "entry 003", "verdict")
}

// TestTesterPipelineFailure: the second of three entries fails. Like the
// legacy tester, the run stops there (entry 003 never runs, stays
// pending), the overall verdict is fail and the failure summary comes
// from the failing entry.
func TestTesterPipelineFailure(t *testing.T) {
	tasks := []testPlanEntry{
		{ID: "001", Task: "open the app"},
		{ID: "002", Task: "register an account"},
		{ID: "003", Task: "create a project"},
	}
	entries := map[string]testerVerdictFile{
		"001": {ID: "001", Verdict: "pass", Summary: "App opened."},
		"002": {ID: "002", Verdict: "fail", Summary: "Registration button is disabled."},
		"003": {ID: "003", Verdict: "pass", Summary: "Project created."},
	}
	j, run := newTesterHarness(t, testerJobOpt{
		tasks: tasks, entryOutputs: entries,
		finalVerdict: testerVerdictFile{ID: "test", Verdict: "fail", Summary: "Registration button is disabled."},
	})
	_, o, err := j.runWorkflow(context.Background())
	if err != nil {
		t.Fatalf("runWorkflow: %v", err)
	}
	if o.Verdict != "fail" {
		t.Errorf("verdict: %s", o.Verdict)
	}
	if o.Summary != "Registration button is disabled." {
		t.Errorf("summary: %s", o.Summary)
	}
	plan := decodePassedTests(t, o.PassedTests)
	for i, want := range []string{"pass", "fail", "pending"} {
		if plan.Tasks[i].Verdict != want {
			t.Errorf("task %d verdict: %s, want %s", i, plan.Tasks[i].Verdict, want)
		}
	}
	wantRuns(t, run, "planner", "entry 001", "entry 002", "verdict")
}

// TestTesterPipelineResume: a valid passed_tests plan from the previous
// run skips planning; passed entries are not run again (their verdict
// files are restored for the verdict agent) and the failed one reruns.
func TestTesterPipelineResume(t *testing.T) {
	passed := `{"tasks":[{"id":"001","task":"open the app","verdict":"pass","summary":"App opened."},` +
		`{"id":"002","task":"register an account","verdict":"fail","summary":"Button disabled."},` +
		`{"id":"003","task":"create a project","verdict":"pending"}]}`
	j, run := newTesterHarness(t, testerJobOpt{
		passedTests: passed,
		entryOutputs: map[string]testerVerdictFile{
			"002": {ID: "002", Verdict: "pass", Summary: "Account created."},
			"003": {ID: "003", Verdict: "pass", Summary: "Project created."},
		},
		finalVerdict: testerVerdictFile{Verdict: "pass", Summary: "All entries passed."},
	})
	_, o, err := j.runWorkflow(context.Background())
	if err != nil {
		t.Fatalf("runWorkflow: %v", err)
	}
	if o.Verdict != "pass" {
		t.Errorf("verdict: %s", o.Verdict)
	}
	wantRuns(t, run, "entry 002", "entry 003", "verdict")
	if ok, v := j.validateEntryVerdict("001"); !ok || v.Summary != "App opened." {
		t.Errorf("restored 001 verdict: ok=%v %+v", ok, v)
	}
}

// TestTesterPipelineVerdictFallback: the verdict agent writes nothing;
// the harness aggregates the entry verdicts itself.
func TestTesterPipelineVerdictFallback(t *testing.T) {
	j, _ := newTesterHarness(t, testerJobOpt{
		tasks: []testPlanEntry{{ID: "001", Task: "a"}, {ID: "002", Task: "b"}},
		entryOutputs: map[string]testerVerdictFile{
			"001": {ID: "001", Verdict: "pass", Summary: "ok"},
			"002": {ID: "002", Verdict: "fail", Summary: "Crash on save."},
		},
	})
	_, o, err := j.runWorkflow(context.Background())
	if err != nil {
		t.Fatalf("runWorkflow: %v", err)
	}
	if o.Verdict != "fail" || o.Summary != "Crash on save." {
		t.Errorf("outcome: verdict=%q summary=%q", o.Verdict, o.Summary)
	}
}

// TestTesterPipelineNoPlanFallback: the planner writes no plan; like the
// legacy tester, the whole test plan runs as a single entry.
func TestTesterPipelineNoPlanFallback(t *testing.T) {
	j, run := newTesterHarness(t, testerJobOpt{
		entryOutputs: map[string]testerVerdictFile{"001": {ID: "001", Verdict: "pass", Summary: "ok"}},
		finalVerdict: testerVerdictFile{Verdict: "pass", Summary: "All entries passed."},
	})
	_, o, err := j.runWorkflow(context.Background())
	if err != nil {
		t.Fatalf("runWorkflow: %v", err)
	}
	plan := decodePassedTests(t, o.PassedTests)
	if len(plan.Tasks) != 1 || plan.Tasks[0].Task != "the whole test plan" {
		t.Errorf("plan: %+v", plan.Tasks)
	}
	wantRuns(t, run, "planner", "entry 001", "verdict")
}

// TestTesterPipelineStaleVerdictWiped: a verdict file left by an earlier
// run must not count; the entry agent that writes nothing fails the run.
// Errors still carry verdict=fail and the plan, like the legacy tester.
func TestTesterPipelineStaleVerdictWiped(t *testing.T) {
	j, _ := newTesterHarness(t, testerJobOpt{tasks: []testPlanEntry{{ID: "001", Task: "a"}}})
	if err := os.MkdirAll(j.opts.VerdictsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale, _ := json.Marshal(testerVerdictFile{ID: "001", Verdict: "pass", Summary: "stale"})
	if err := os.WriteFile(filepath.Join(j.opts.VerdictsDir, "001.json"), stale, 0o644); err != nil {
		t.Fatal(err)
	}
	_, o, err := j.runWorkflow(context.Background())
	if err == nil || !strings.Contains(err.Error(), "invalid verdict file") {
		t.Fatalf("err = %v, want invalid verdict file", err)
	}
	if o.Verdict != "fail" {
		t.Errorf("error outcome verdict: %q", o.Verdict)
	}
	if plan := decodePassedTests(t, o.PassedTests); len(plan.Tasks) != 1 {
		t.Errorf("error outcome passed_tests: %q", o.PassedTests)
	}
}

// TestTesterPipelineRejectsInvalidVerdict: an entry wrote a verdict file
// the harness can't validate -> runWorkflow returns an error.
func TestTesterPipelineRejectsInvalidVerdict(t *testing.T) {
	tasks := []testPlanEntry{{ID: "001", Task: "open the app"}}
	entries := map[string]testerVerdictFile{
		// id mismatch with filename
		"001": {ID: "999", Verdict: "pass", Summary: "x"},
	}
	j, _ := newTesterHarness(t, testerJobOpt{tasks: tasks, entryOutputs: entries})
	if _, _, err := j.runWorkflow(context.Background()); err == nil {
		t.Fatal("expected error for invalid verdict, got nil")
	} else if !strings.Contains(err.Error(), "invalid verdict file") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestLoadTestPlan: pads ids, rejects duplicates, rejects empty plans.
func TestLoadTestPlan(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		body string
		ok   bool
	}{
		{"plain", `{"tasks":[{"id":"1","task":"a"},{"id":"2","task":"b"}]}`, true},
		{"padded", `{"tasks":[{"id":"001","task":"a"}]}`, true},
		{"duplicate", `{"tasks":[{"id":"1","task":"a"},{"id":"1","task":"b"}]}`, false},
		{"empty", `{"tasks":[]}`, false},
		{"missing-id", `{"tasks":[{"task":"a"}]}`, true}, // padded to 001
		{"bad json", "not json", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := filepath.Join(dir, c.name+".json")
			if err := os.WriteFile(p, []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := j_loadTestPlan(p)
			if c.ok && err != nil {
				t.Errorf("ok=true, err=%v", err)
			}
			if !c.ok && err == nil {
				t.Errorf("ok=false, err=nil")
			}
		})
	}
}

// j_loadTestPlan is a thin wrapper that builds a Job and calls
// loadTestPlan, so the test can call it without an instance.
func j_loadTestPlan(path string) (testPlan, error) {
	return New(Config{}, Options{PlanPath: path}).loadTestPlan(path)
}

func decodePassedTests(t *testing.T, raw string) testPlan {
	t.Helper()
	if raw == "" {
		return testPlan{}
	}
	var p testPlan
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("passed_tests not valid JSON: %v", err)
	}
	return p
}

// TestTesterBranchFromRepoBranch: the tester handshake (legacy protocol)
// names the branch to test repo_branch and sends no staging_branch; the
// job must use it instead of falling back to "staging".
func TestTesterBranchFromRepoBranch(t *testing.T) {
	for _, c := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"repo_branch only", Config{RepoBranch: "staging444"}, "staging444"},
		{"staging_branch wins", Config{RepoBranch: "x", StagingBranch: "staging444"}, "staging444"},
		{"default", Config{}, "staging"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := New(c.cfg, Options{}).cfg.StagingBranch; got != c.want {
				t.Errorf("StagingBranch = %q, want %q", got, c.want)
			}
		})
	}
}
