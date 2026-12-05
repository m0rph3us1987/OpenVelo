// Package job — tester pipeline.
//
// The agent2 binary is reused for the OpenVelo tester: the same WebSocket
// handshake and the same `agent-cli` binary. The pipeline is selected by
// Options.Pipeline = "tester" (set from JOB_KIND / AGENT_PIPELINE in
// cmd/agent/serve.go). It runs no coordinator: the steps of
// workflows/tester.yaml are Go builtins that drive the agents themselves,
// mirroring the legacy tester (components/tester).
//
// The tester pipeline is:
//
//	setup     (deterministic; same as the agent pipeline)
//	planning  (planner agent writes /tmp/IMPLEMENTATION_PLAN.md as a JSON
//	           list of test entries; skipped when the handshake's
//	           passed_tests carries the previous run's plan)
//	testing   (harness loop: one fresh agent per entry, one entry at a
//	           time, each writes /tmp/verdicts/<id>.json; the first
//	           failing entry ends the loop)
//	verdict   (verdict agent reads every per-entry verdict, writes
//	           /tmp/verdict.json; the harness reads it and packs
//	           {verdict, summary, passed_tests} into the terminal "finish")
package job

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"agent-cli/internal/orchestrator"
	"agent-cli/internal/tools"
)

// testPlan is the JSON shape the test planner subagent writes to
// /tmp/IMPLEMENTATION_PLAN.md. Zero-padded id, free-form task text.
type testPlan struct {
	Tasks []testPlanEntry `json:"tasks"`
}

type testPlanEntry struct {
	ID      string `json:"id"`
	Task    string `json:"task"`
	Verdict string `json:"verdict,omitempty"` // "pass" | "fail" | "pending" (the planner writes "pending"; entries that ran update it)
	Summary string `json:"summary,omitempty"`
}

// testerVerdictFile is the per-entry verdict JSON the tester entry writes
// to /tmp/verdicts/<id>.json.
type testerVerdictFile struct {
	ID      string `json:"id"`
	Verdict string `json:"verdict"` // "pass" | "fail"
	Summary string `json:"summary"`
}

// testerState is what the tester workflow's steps share: the plan (with
// the entries' verdicts) and the final verdict.
type testerState struct {
	plan  testPlan
	final testerVerdictFile
}

// The tester workflow (workflows/tester.yaml) follows the legacy tester
// (components/tester/src/workflow.ts): a valid handshake passed_tests plan
// skips planning and resumes at the first entry that has not passed,
// entries run one at a time, and the first failing entry aborts the rest.
// The "stage" events carry the wire names the web-UI already renders
// (setup, planning, testing, verdict), so TESTER_PIPELINE_STAGES in
// JobDetailModal lights up unchanged.

// testerPlan is the planning step: reuse the plan of the previous run when
// the handshake carries one, else run the planner role. It does NOT use
// the coordinator because the planner IS a single, self-contained role
// with no subagents of its own.
func (j *Job) testerPlan(ctx context.Context) (stepResult, error) {
	if p, ok := resumePlan(j.cfg.PassedTests); ok {
		j.logf("Valid plan passed in passed_tests. Skipping planning stage.")
		j.tester.plan = p
	} else {
		j.stage("planning", 1, 1)
		planPath, err := j.runTesterPlanning(ctx)
		if err != nil {
			return stepResult{}, err
		}
		if j.tester.plan, err = j.loadTestPlan(planPath); err != nil {
			j.logf("Planner produced no valid plan (%v); running the whole test plan as a single entry.", err)
			j.tester.plan = testPlan{Tasks: []testPlanEntry{{ID: "001", Task: j.cfg.TestPlan, Verdict: "pending"}}}
		}
	}
	plan := j.tester.plan
	j.logf("Test plan: %d entr%s.", len(plan.Tasks), pluraly(len(plan.Tasks)))
	return stepResult{}, j.restorePassedVerdicts(plan)
}

// testerEntries is the testing step: each entry runs serially (one fresh
// agent per entry, like the legacy tester's one session per task). Each
// entry writes /tmp/verdicts/<id>.json; the harness validates it before
// continuing and stops at the first failing entry.
func (j *Job) testerEntries(ctx context.Context) (stepResult, error) {
	plan := &j.tester.plan
	j.stage("testing", 1, len(plan.Tasks))
	for i := range plan.Tasks {
		entry := &plan.Tasks[i]
		if entry.Verdict == "pass" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return stepResult{}, err
		}
		j.publishPlan(*plan, entry.ID)
		ok, v := j.runTesterEntry(ctx, entry, *plan)
		if !ok {
			return stepResult{}, fmt.Errorf("entry %s produced an invalid verdict file (need id=%s, verdict=pass|fail, non-empty summary in %s)", entry.ID, entry.ID, filepath.Join(j.opts.VerdictsDir, entry.ID+".json"))
		}
		entry.Verdict, entry.Summary = v.Verdict, v.Summary
		j.logf("Entry %s: %s", entry.ID, strings.ToUpper(v.Verdict))
		if v.Verdict == "fail" {
			j.logf("Entry %s failed. Aborting subsequent test tasks.", entry.ID)
			break
		}
	}
	j.publishPlan(*plan, "")
	return stepResult{}, nil
}

// testerVerdict is the verdict step: a single verdict agent aggregates
// every per-entry verdict into /tmp/verdict.json. When it doesn't produce
// a usable file, the harness aggregates the entry files itself, so the
// run always ends with a verdict.
func (j *Job) testerVerdict(ctx context.Context) (stepResult, error) {
	final, err := j.runTesterVerdict(ctx, j.tester.plan)
	if err != nil {
		if ctx.Err() != nil {
			return stepResult{}, ctx.Err()
		}
		j.logf("Verdict agent failed (%v); aggregating the entry verdicts.", err)
		final = aggregateVerdicts(j.tester.plan)
	}
	j.tester.final = final
	j.logf("Final verdict: %s — %s", final.Verdict, oneLine(final.Summary))
	return stepResult{report: final.Summary}, nil
}

// testerOutcome packs {verdict, summary, passed_tests} into "finish".
// Every outcome, including errors, carries verdict and passed_tests so the
// web-UI can create the fix job and resume the plan on the next run.
func (j *Job) testerOutcome(err error) Outcome {
	passed := j.serializePassedTests(j.tester.plan)
	if err != nil {
		return Outcome{Verdict: "fail", PassedTests: passed}
	}
	return Outcome{Verdict: j.tester.final.Verdict, Summary: j.tester.final.Summary, PassedTests: passed}
}

// wipeTesterArtifacts removes the verdict files of an earlier run in the
// same container (legacy wipeStageArtifacts) so stale files can't pass
// validation.
func (j *Job) wipeTesterArtifacts() error {
	if err := os.RemoveAll(j.opts.VerdictsDir); err != nil {
		return err
	}
	if err := os.Remove(j.opts.FinalVerdictPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.MkdirAll(j.opts.VerdictsDir, 0o755)
}

// resumePlan parses the handshake's passed_tests (the previous run's
// plan). Entries that have not passed are reset to pending so they run
// again.
func resumePlan(raw string) (testPlan, bool) {
	if strings.TrimSpace(raw) == "" {
		return testPlan{}, false
	}
	var p testPlan
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return testPlan{}, false
	}
	p, err := normalizePlan(p, "passed_tests")
	if err != nil {
		return testPlan{}, false
	}
	for i := range p.Tasks {
		if p.Tasks[i].Verdict != "pass" {
			p.Tasks[i].Verdict, p.Tasks[i].Summary = "pending", ""
		}
	}
	return p, true
}

// restorePassedVerdicts writes the verdict files of entries that passed
// in a previous run, so the verdict agent sees them.
func (j *Job) restorePassedVerdicts(plan testPlan) error {
	for _, e := range plan.Tasks {
		if e.Verdict != "pass" {
			continue
		}
		summary := e.Summary
		if strings.TrimSpace(summary) == "" {
			summary = "Already passed in previous run."
		}
		b, _ := json.MarshalIndent(testerVerdictFile{ID: e.ID, Verdict: "pass", Summary: summary}, "", "  ")
		if err := os.WriteFile(filepath.Join(j.opts.VerdictsDir, e.ID+".json"), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// aggregateVerdicts builds the overall verdict without the LLM (legacy
// aggregateVerdictFromFiles): the first failing entry's summary, else
// "All entries passed.".
func aggregateVerdicts(plan testPlan) testerVerdictFile {
	ran := false
	for _, e := range plan.Tasks {
		switch e.Verdict {
		case "fail":
			return testerVerdictFile{Verdict: "fail", Summary: e.Summary}
		case "pass":
			ran = true
		}
	}
	if !ran {
		return testerVerdictFile{Verdict: "fail", Summary: "No plan entries were executed."}
	}
	return testerVerdictFile{Verdict: "pass", Summary: "All entries passed."}
}

// newTesterAgent builds an agent for a tester-pipeline role (its role
// runs its tool calls one at a time: serial_tools).
func (j *Job) newTesterAgent(role string) *orchestrator.Agent {
	return j.newTaskAgentWith(role, j.subagentMaxSteps(role))
}

// runTesterPlanning runs the planner role against the test plan. Returns
// the path to the written plan JSON (always opts.PlanPath, which the
// planner was told to use through {{PLAN_PATH}}).
func (j *Job) runTesterPlanning(ctx context.Context) (string, error) {
	values := j.testerPromptValues("")
	values["PLAN_PATH"] = j.opts.PlanPath
	values["VERDICTS_DIR"] = j.opts.VerdictsDir
	a := j.newTesterAgent("planner")
	fullPrompt := j.taskPrompt("planner", values)
	if _, err := a.Run(ctx, fullPrompt); err != nil {
		return "", fmt.Errorf("test planner: %w", err)
	}
	return j.opts.PlanPath, nil
}

// testerEntryAttempts is how often an entry runs when its agent errors
// out without writing a valid verdict (legacy: kilo crash, 2 retries).
const testerEntryAttempts = 3

// runTesterEntry runs a fresh tester agent for one plan entry, waits for
// it, and validates the per-entry verdict file. ok=true means the
// verdict file was written and passes the legacy tester validation.
func (j *Job) runTesterEntry(ctx context.Context, entry *testPlanEntry, plan testPlan) (bool, testerVerdictFile) {
	values := j.testerPromptValues(entry.ID)
	values["ENTRY_CONTENT"] = entry.Task
	values["PLAN_STATE"] = j.planStateText(plan, entry.ID)
	values["TEST_PLAN"] = j.testPlanText(plan)
	values["ENTRY_INDEX"] = entry.ID
	values["ENTRY_TOTAL"] = fmt.Sprintf("%d", len(plan.Tasks))
	fullPrompt := j.taskPrompt("tester", values)
	for attempt := 1; ; attempt++ {
		_, err := j.newTesterAgent("tester").Run(ctx, fullPrompt)
		// Whether the agent finished cleanly or failed, the verdict file
		// (if written) is the source of truth.
		ok, v := j.validateEntryVerdict(entry.ID)
		if ok || err == nil || ctx.Err() != nil || attempt == testerEntryAttempts {
			return ok, v
		}
		j.logf("Tester entry %s failed (attempt %d/%d): %v. Retrying.", entry.ID, attempt, testerEntryAttempts, err)
	}
}

// validateEntryVerdict reads /tmp/verdicts/<id>.json and applies the
// legacy tester checks (mirrors components/tester/src/workflow.ts
// validateEntryVerdictFile).
func (j *Job) validateEntryVerdict(id string) (bool, testerVerdictFile) {
	var v testerVerdictFile
	p := filepath.Join(j.opts.VerdictsDir, id+".json")
	raw, err := os.ReadFile(p)
	if err != nil {
		return false, v
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, v
	}
	if v.ID != id {
		return false, v
	}
	if v.Verdict != "pass" && v.Verdict != "fail" {
		return false, v
	}
	if strings.TrimSpace(v.Summary) == "" {
		return false, v
	}
	return true, v
}

// runTesterVerdict runs the verdict subagent and returns the final
// verdict object. The verdict subagent is responsible for writing
// /tmp/verdict.json; the harness reads it back and validates.
func (j *Job) runTesterVerdict(ctx context.Context, plan testPlan) (testerVerdictFile, error) {
	entriesExecuted, entriesTotal := 0, len(plan.Tasks)
	for _, e := range plan.Tasks {
		if e.Verdict == "pass" || e.Verdict == "fail" {
			entriesExecuted++
		}
	}
	values := j.testerPromptValues("")
	values["ENTRIES_EXECUTED"] = fmt.Sprintf("%d", entriesExecuted)
	values["ENTRIES_TOTAL"] = fmt.Sprintf("%d", entriesTotal)
	a := j.newTesterAgent("verdict")
	fullPrompt := j.taskPrompt("verdict", values)
	if _, err := a.Run(ctx, fullPrompt); err != nil && ctx.Err() == nil {
		return testerVerdictFile{}, fmt.Errorf("verdict agent: %w", err)
	}
	raw, err := os.ReadFile(j.opts.FinalVerdictPath)
	if err != nil {
		return testerVerdictFile{}, fmt.Errorf("verdict agent did not write %s: %v", j.opts.FinalVerdictPath, err)
	}
	var v testerVerdictFile
	if err := json.Unmarshal(raw, &v); err != nil {
		return testerVerdictFile{}, fmt.Errorf("verdict file %s is not valid JSON: %v", j.opts.FinalVerdictPath, err)
	}
	if v.Verdict != "pass" && v.Verdict != "fail" {
		return testerVerdictFile{}, fmt.Errorf("verdict file %s has invalid verdict %q (must be \"pass\" or \"fail\")", j.opts.FinalVerdictPath, v.Verdict)
	}
	if strings.TrimSpace(v.Summary) == "" {
		return testerVerdictFile{}, fmt.Errorf("verdict file %s has an empty summary", j.opts.FinalVerdictPath)
	}
	return v, nil
}

// loadTestPlan reads and validates the planner-written JSON plan.
func (j *Job) loadTestPlan(path string) (testPlan, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return testPlan{}, err
	}
	var p testPlan
	if err := json.Unmarshal(raw, &p); err != nil {
		return testPlan{}, fmt.Errorf("plan file %s is not valid JSON: %v", path, err)
	}
	return normalizePlan(p, "plan file "+path)
}

// normalizePlan pads IDs to three digits ("1" -> "001"), fills empty
// IDs from the position, defaults the verdict to "pending" and rejects
// empty plans and duplicate IDs. The harness uses the id as both the
// per-entry file name and the {{ENTRY_INDEX}} placeholder. src names the
// plan in errors.
func normalizePlan(p testPlan, src string) (testPlan, error) {
	if len(p.Tasks) == 0 {
		return testPlan{}, fmt.Errorf("%s has no tasks", src)
	}
	seen := make(map[string]bool, len(p.Tasks))
	for i := range p.Tasks {
		id := strings.TrimSpace(p.Tasks[i].ID)
		if id == "" {
			id = fmt.Sprintf("%03d", i+1)
		}
		if n, err := strconv.Atoi(id); err == nil {
			id = fmt.Sprintf("%03d", n)
		}
		if seen[id] {
			return testPlan{}, fmt.Errorf("%s has a duplicate entry id %q", src, id)
		}
		seen[id] = true
		p.Tasks[i].ID = id
		if p.Tasks[i].Verdict == "" {
			p.Tasks[i].Verdict = "pending"
		}
	}
	return p, nil
}

// testerPromptValues returns the placeholder values shared by the
// tester pipeline (the values that don't change per entry).
func (j *Job) testerPromptValues(currentID string) map[string]string {
	v := j.promptValues()
	v["VERDICTS_DIR"] = orNone(j.opts.VerdictsDir)
	v["VERDICT_PATH"] = orNone(j.opts.FinalVerdictPath)
	v["ENTRY_INDEX"] = currentID
	return v
}

// planStateText renders the "Current Plan State" block the entry
// subagent sees: which entries have already passed/failed before this
// one runs. The "current" entry itself is marked "in_progress".
func (j *Job) planStateText(plan testPlan, currentID string) string {
	if len(plan.Tasks) == 0 {
		return "(no plan entries yet)"
	}
	var b strings.Builder
	for _, e := range plan.Tasks {
		status := "pending"
		switch {
		case e.Verdict == "pass":
			status = "completed (pass)"
		case e.Verdict == "fail":
			status = "completed (fail)"
		case e.ID == currentID:
			status = "in_progress"
		}
		fmt.Fprintf(&b, "- %s [%s]: %s\n", e.ID, status, oneLine(e.Task))
	}
	return strings.TrimRight(b.String(), "\n")
}

// testPlanText renders the full plan as a compact markdown block.
func (j *Job) testPlanText(plan testPlan) string {
	var b strings.Builder
	for _, e := range plan.Tasks {
		fmt.Fprintf(&b, "- %s: %s\n", e.ID, e.Task)
	}
	return strings.TrimRight(b.String(), "\n")
}

// publishPlan turns the test plan into plan events the web-UI already
// understands: one entry per task. Entries that ran are completed, the
// entry with id current is in progress, the rest are pending.
func (j *Job) publishPlan(plan testPlan, current string) {
	todos := make([]tools.Todo, 0, len(plan.Tasks))
	for _, e := range plan.Tasks {
		status := "pending"
		switch {
		case e.Verdict == "pass" || e.Verdict == "fail":
			status = "completed"
		case e.ID == current:
			status = "in_progress"
		}
		todos = append(todos, tools.Todo{Content: e.Task, Status: status, Priority: "medium"})
	}
	j.tel.setTodos("", todos)
}

// serializePassedTests turns the plan into the JSON string the
// orchestrator and web-UI consume on the terminal "finish" frame
// (the legacy `passed_tests` payload).
func (j *Job) serializePassedTests(plan testPlan) string {
	if len(plan.Tasks) == 0 {
		return ""
	}
	out := struct {
		Tasks []testPlanEntry `json:"tasks"`
	}{Tasks: plan.Tasks}
	b, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	return string(b)
}

func pluraly(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}
