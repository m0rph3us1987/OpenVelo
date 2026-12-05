package job

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"agent-cli/internal/llm"
	"agent-cli/internal/orchestrator"
)

func dispatch(t *testing.T, a *orchestrator.Agent, name string, args any) (string, bool) {
	t.Helper()
	b, _ := json.Marshal(args)
	r := a.Registry.Dispatch(context.Background(), name, string(b))
	return r.Text, r.OK
}

// TestCompleteStageTool: complete_stage rejects the wrong stage, running
// subagents and a missing stage artifact; an accepted call halts the turn.
func TestCompleteStageTool(t *testing.T) {
	release := make(chan struct{})
	fake := &scripted{fn: func(req llm.Request) llm.Message {
		if role(req) == "subagent" {
			<-release
		}
		return answer("ok")
	}}
	j := policyJob(t)
	j.opts.LLM = func(string, string) orchestrator.Chatter { return fake }
	a, err := j.newCoordinator(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	done := func(stage string) map[string]string {
		return map[string]string{"stage": stage, "outcome": "done", "summary": "s"}
	}

	if out, ok := dispatch(t, a, "complete_stage", done(stageImplementing)); ok || !strings.Contains(out, "no stage is active") {
		t.Fatalf("no stage: %s", out)
	}

	j.pipe.begin(stageImplementing, fileSnap{})
	if out, ok := dispatch(t, a, "complete_stage", done(stageReviewing)); ok || !strings.Contains(out, "current stage is implementing") {
		t.Fatalf("wrong stage: %s", out)
	}
	if out, ok := dispatch(t, a, "complete_stage", map[string]string{"stage": stageImplementing, "outcome": "maybe", "summary": "s"}); ok || !strings.Contains(out, "outcome must be") {
		t.Fatalf("bad outcome: %s", out)
	}
	if out, ok := dispatch(t, a, "subagent_spawn", map[string]string{"role": "implementer", "title": "x", "brief": "do x"}); !ok {
		t.Fatalf("spawn: %s", out)
	}
	if out, ok := dispatch(t, a, "complete_stage", done(stageImplementing)); ok || !strings.Contains(out, "1 subagent(s) still running") {
		t.Fatalf("running subagent: %s", out)
	}
	if j.pipe.done() || a.Halt() {
		t.Fatal("a rejected complete_stage must not halt")
	}
	close(release)
	for deadline := time.Now().Add(10 * time.Second); j.subagents.Running() > 0; {
		if time.Now().After(deadline) {
			t.Fatal("subagent did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if out, ok := dispatch(t, a, "complete_stage", done(stageImplementing)); !ok {
		t.Fatalf("accepted call failed: %s", out)
	}
	if o := j.pipe.result(); !a.Halt() || o == nil || o.Outcome != outcomeDone || o.Summary != "s" {
		t.Fatalf("outcome %+v halt %v", o, a.Halt())
	}

	// blueprinting needs a fresh plan.
	_ = os.WriteFile(j.opts.PlanPath, []byte("# old plan\n"), 0o644)
	j.pipe.begin(stageBlueprinting, snapshot(j.opts.PlanPath))
	if out, ok := dispatch(t, a, "complete_stage", done(stageBlueprinting)); ok || !strings.Contains(out, "was not written during this stage") {
		t.Fatalf("stale plan: %s", out)
	}
	if out, ok := dispatch(t, a, "write_file", map[string]string{"path": j.opts.PlanPath, "content": "# new plan\n"}); !ok {
		t.Fatalf("coordinator plan write: %s", out)
	}
	if out, ok := dispatch(t, a, "complete_stage", done(stageBlueprinting)); !ok {
		t.Fatalf("fresh plan rejected: %s", out)
	}

	// reviewing needs a verdict file; "blocked" has no precondition.
	j.pipe.begin(stageReviewing, fileSnap{})
	if out, ok := dispatch(t, a, "complete_stage", done(stageReviewing)); ok || !strings.Contains(out, "no reviewer verdict") {
		t.Fatalf("missing verdict: %s", out)
	}
	_ = os.WriteFile(j.opts.ReviewPath, []byte("not json"), 0o644)
	if out, ok := dispatch(t, a, "complete_stage", done(stageReviewing)); ok || !strings.Contains(out, "not valid JSON") {
		t.Fatalf("invalid verdict: %s", out)
	}
	if out, ok := dispatch(t, a, "complete_stage", map[string]string{"stage": stageReviewing, "outcome": "blocked", "summary": "no reviewer"}); !ok {
		t.Fatalf("blocked: %s", out)
	}
}

// TestAllowRolePerStage: subagent_spawn accepts only the roles of the
// current stage, and the tool list is the same in every stage.
func TestAllowRolePerStage(t *testing.T) {
	j := policyJob(t)
	a, err := j.newCoordinator(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defs, _ := json.Marshal(a.Registry.Defs())
	allowed := map[string][]string{
		stageBlueprinting: {"planner", "general"},
		stageImplementing: {"implementer", "general"},
		stageReviewing:    {"reviewer"},
		stageDocumenting:  {"documenter"},
		"":                {},
	}
	for stage, roles := range allowed {
		j.pipe.begin(stage, fileSnap{})
		for _, r := range append(j.wf.SpawnRoles(), "tester", "verdict", "coordinator") {
			err := j.allowRole(r)
			if want := contains(roles, r); (err == nil) != want {
				t.Errorf("stage %q role %s: %v (allowed %v)", stage, r, err, want)
			}
		}
		if again, _ := json.Marshal(a.Registry.Defs()); string(again) != string(defs) {
			t.Fatalf("stage %q changed the tool definitions", stage)
		}
	}
	j.pipe.begin(stageReviewing, fileSnap{})
	if out, ok := dispatch(t, a, "subagent_spawn", map[string]string{"role": "implementer", "title": "x", "brief": "fix it"}); ok || !strings.Contains(out, `role "implementer" is not allowed in the reviewing stage (allowed: reviewer)`) {
		t.Fatalf("disallowed spawn: %s", out)
	}
	if j.subagents.Running() != 0 || len(j.subagents.List()) != 0 {
		t.Fatal("a rejected spawn started a subagent")
	}
}

// TestSubagentsRunOneAtATime: with one slot the second subagent is queued and
// only starts when the first one finished.
func TestSubagentsRunOneAtATime(t *testing.T) {
	release := make(chan struct{})
	fake := &scripted{fn: func(req llm.Request) llm.Message {
		if role(req) == "subagent" {
			<-release
		}
		return answer("ok")
	}}
	j := policyJob(t)
	j.opts.MaxSubagents = 1
	j.opts.LLM = func(string, string) orchestrator.Chatter { return fake }
	a, err := j.newCoordinator(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	j.pipe.begin(stageImplementing, fileSnap{})
	for i := 0; i < 2; i++ {
		if out, ok := dispatch(t, a, "subagent_spawn", map[string]string{"role": "implementer", "title": "x", "brief": "do x"}); !ok {
			t.Fatalf("spawn %d: %s", i, out)
		}
	}
	if j.subagents.Running() != 1 || j.subagents.Queued() != 1 {
		t.Fatalf("running %d queued %d", j.subagents.Running(), j.subagents.Queued())
	}
	// The stage cannot end while a subagent runs or waits.
	if out, ok := dispatch(t, a, "complete_stage", map[string]string{"stage": stageImplementing, "outcome": "done", "summary": "s"}); ok || !strings.Contains(out, "still running or queued") {
		t.Fatalf("complete_stage with pending subagents: %s", out)
	}
	close(release)
	for deadline := time.Now().Add(10 * time.Second); j.subagents.Active() > 0; {
		if time.Now().After(deadline) {
			t.Fatal("the subagents did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestReviewGate: missing or invalid verdicts pass (legacy); a fail carries
// the repair hint, else the findings.
func TestReviewGate(t *testing.T) {
	j := policyJob(t)
	if ok, _ := j.reviewGate(); !ok {
		t.Fatal("missing verdict must pass")
	}
	for content, want := range map[string]string{
		`garbage`:                              "",
		`{"verdict":"pass","findings":"fine"}`: "",
		`{"verdict":"fail","findings":"F","repair_hint":"H"}`: "Repair hint: H",
		`{"verdict":"fail","findings":"only findings"}`:       "Repair hint: only findings",
		`{"verdict":"needs_work","findings":"x"}`:             "Repair hint: x",
	} {
		_ = os.WriteFile(j.opts.ReviewPath, []byte(content), 0o644)
		ok, why := j.reviewGate()
		if ok != (want == "") || !strings.Contains(why, want) {
			t.Errorf("%s: ok %v why %q", content, ok, why)
		}
	}
}
