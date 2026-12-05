package job

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"agent-cli/internal/events"
	"agent-cli/internal/llm"
	"agent-cli/internal/orchestrator"
	"agent-cli/internal/tools"
)

// The coordinator stages of a workflow (engine.go runs the steps; the
// coder's are in internal/workflow/workflows/coder.yaml): the harness owns the stages, their
// order, the retries and the gates; the coordinator ("mastermind") directs
// how each coordinator stage is done, in one conversation that gets one
// "[Harness] Stage: …" turn per stage (from the second stage on, the
// earlier turns are replaced by a recap: stagerecap.go).
//
//	setup
//	attempt 1..MaxRetries:
//	  blueprinting  gate: fresh, non-empty plan file ([ALREADY_IMPLEMENTED] → testing)
//	  implementing  outcome blocked → blueprinting
//	  testing       harness only: git add -A, test-prep agent, bounded build/test;
//	                failure → blueprinting with the output
//	  reviewing     gate: verdict written by a fresh reviewer during the stage
//	                (missing/invalid = pass); fail → blueprinting with the repair hint
//	documenting     docs/ committed separately
//	pushing         finish()
const (
	stageBlueprinting = "blueprinting"
	stageImplementing = "implementing"
	stageTesting      = "testing"
	stageReviewing    = "reviewing"
	stageDocumenting  = "documenting"
	stagePushing      = "pushing"

	outcomeDone    = "done"
	outcomeBlocked = "blocked"

	// maxNudges is how often the coordinator is reminded to call
	// complete_stage before the harness gates decide on their own.
	maxNudges = 2

	notesFile     = "implementer-notes.md"
	docsCommitMsg = "docs: update documentation to OKF v0.1 format"
)

// stageOutcome is what the coordinator reported with complete_stage.
type stageOutcome struct {
	Outcome string
	Summary string
}

// pipeState is the coordinator stage in progress, shared with the tools
// (complete_stage, subagent_spawn's role check, the plan write guard).
type pipeState struct {
	mu       sync.Mutex
	stage    string // "" = no coordinator stage running
	outcome  *stageOutcome
	steps    int                 // coordinator steps in this stage
	snaps    map[string]fileSnap // artifacts by path at the start of the stage (fresh)
	planPath string              // the path of begin's plan snapshot
}

func (p *pipeState) current() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stage
}

func (p *pipeState) begin(stage string, plan fileSnap) {
	p.beginWith(stage, map[string]fileSnap{p.planPath: plan})
}

// beginWith starts a stage with the snapshots of its artifacts by path.
func (p *pipeState) beginWith(stage string, snaps map[string]fileSnap) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stage, p.outcome, p.steps, p.snaps = stage, nil, 0, snaps
}

func (p *pipeState) end() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stage = ""
}

// done reports whether complete_stage was accepted in this stage (it ends
// the coordinator's turn: orchestrator.Agent.Halt).
func (p *pipeState) done() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.outcome != nil
}

func (p *pipeState) result() *stageOutcome {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.outcome == nil {
		return nil
	}
	o := *p.outcome
	return &o
}

func (p *pipeState) record(o stageOutcome) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.outcome = &o
}

func (p *pipeState) step() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.steps++
}

func (p *pipeState) stepsUsed() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.steps
}

// snap is the snapshot of the file at path taken when the stage began.
func (p *pipeState) snap(path string) fileSnap {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snaps[path]
}

// fileSnap identifies a file's content at a point in time.
type fileSnap struct {
	exists bool
	mod    time.Time
	sum    [32]byte
}

func snapshot(path string) fileSnap {
	st, err := os.Stat(path)
	if err != nil {
		return fileSnap{}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return fileSnap{}
	}
	return fileSnap{exists: true, mod: st.ModTime(), sum: sha256.Sum256(b)}
}

// planFresh reports whether the plan file was written during the current
// stage and is not empty, and returns its content.
func (j *Job) planFresh() (bool, string) { return j.fresh(j.opts.PlanPath) }

// coordinatorStage runs one coordinator stage: the stage turn, up to
// maxNudges reminders when the coordinator ends its turn without
// complete_stage, and one retry after an LLM/transport error (without
// consuming an attempt). CoordinatorMaxSteps bounds the whole stage.
// Subagents still running at the end are stopped. It returns the recorded
// outcome (nil = complete_stage was never accepted) and the last answer.
func (j *Job) coordinatorStage(ctx context.Context, coord *orchestrator.Agent, stage string, attempt int, failure string) (*stageOutcome, string, error) {
	j.pipe.beginWith(stage, j.snapArtifacts())
	defer func() {
		j.stopSubagents()
		j.pipe.end()
	}()
	input := j.stageTurn(stage, attempt, failure)
	if j.pendingBrief != "" {
		input = j.pendingBrief + "\n---\n\n" + input
		j.pendingBrief = ""
	}
	nudges, retried := 0, false
	var answer string
	for {
		remaining := j.opts.CoordinatorMaxSteps - j.pipe.stepsUsed()
		if remaining <= 0 {
			j.logf("The coordinator used all %d steps of the %s stage; the harness gates decide.", j.opts.CoordinatorMaxSteps, stage)
			break
		}
		coord.MaxSteps = remaining
		ans, err := coord.Run(ctx, input)
		if err != nil {
			if ctx.Err() != nil {
				return nil, answer, ctx.Err()
			}
			var pe *llm.PolicyError
			if errors.As(err, &pe) || retried {
				return nil, answer, fmt.Errorf("coordinator (%s stage): %w", stage, err)
			}
			retried = true
			j.logf("The coordinator turn failed in the %s stage (%v); retrying the stage once.", stage, redact(err.Error()))
			input = fmt.Sprintf("[Harness] The previous turn failed (%s). Continue the %s stage where you left off; do not revert work that is already done.",
				clip(redact(err.Error()), 300), stage)
			continue
		}
		answer = ans
		if strings.TrimSpace(ans) != "" {
			j.opts.Bus.Publish(events.Result, map[string]any{"agent": "coordinator", "stage": stage, "text": ans})
		}
		if j.pipe.done() {
			break
		}
		if nudges >= maxNudges {
			j.logf("The coordinator did not call complete_stage in the %s stage after %d reminders; the harness gates decide.", stage, maxNudges)
			break
		}
		nudges++
		input = fmt.Sprintf("[Harness] call complete_stage: you ended your turn without completing the %s stage (reminder %d of %d). "+
			"Finish the stage's work (wait for running subagents or cancel them), then call complete_stage "+
			`{"stage":"%s","outcome":"done" or "blocked","summary":"…"}.`, stage, nudges, maxNudges, stage)
	}
	return j.pipe.result(), answer, nil
}

// stageTurn is the harness message that starts a coordinator stage: the
// step's goal, roles and artifacts, and the previous round's failure when
// the step passes it on.
func (j *Job) stageTurn(stage string, attempt int, failure string) string {
	var c CoordinatorStep
	if st := j.wf.Step(stage); st != nil && st.Coordinator != nil {
		c = *st.Coordinator
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[Harness] Stage: %s (attempt %d/%d)\n\n", stage, attempt, j.opts.MaxRetries)
	if g := strings.TrimSpace(c.Goal); g != "" {
		fmt.Fprintf(&b, "Goal: %s\n", renderText(g, j.promptValues()))
	}
	fmt.Fprintf(&b, "Allowed subagent roles: %s\n", strings.Join(c.Roles, ", "))
	b.WriteString("Artifacts:\n")
	for _, name := range c.Artifacts {
		fmt.Fprintf(&b, "- %s: %s\n", j.wf.Artifacts[name].Label, j.artifact(name))
	}
	if strings.TrimSpace(failure) != "" && c.PassFailure {
		fmt.Fprintf(&b, "\n## Failure of the previous round (pass it on verbatim)\n\n%s\n", failure)
	}
	fmt.Fprintf(&b, "\nWhen the stage is done and no subagent is running, call complete_stage "+
		`{"stage":"%s","outcome":"done" or "blocked","summary":"…"}.`, stage)
	return b.String()
}

// allowRole is subagent_spawn's per-stage role check (the roles of the
// current coordinator step).
func (j *Job) allowRole(role string) error {
	st := j.pipe.current()
	if st == "" {
		return errors.New("no stage is active: subagents can only be spawned during a coordinator stage")
	}
	var roles []string
	if s := j.wf.Step(st); s != nil && s.Coordinator != nil {
		roles = s.Coordinator.Roles
	}
	if !contains(roles, role) {
		return fmt.Errorf("role %q is not allowed in the %s stage (allowed: %s)", role, st, strings.Join(roles, ", "))
	}
	return nil
}

// completeStageTool is the coordinator's complete_stage.
func (j *Job) completeStageTool() tools.Tool {
	enum, _ := json.Marshal(j.wf.CoordinatorStages())
	return &tools.Func{Name: "complete_stage",
		Description: "End the current pipeline stage (named in the latest \"[Harness] Stage: …\" message) and your turn. Call it exactly once per stage, " +
			"after the stage's work is done and no subagent is running. outcome \"done\": the stage's goal is met (blueprinting requires a fresh plan file, " +
			"reviewing a verdict file); \"blocked\": it cannot be met (implementing: back to blueprinting). The harness then runs the next stage.",
		Schema: `{"type":"object","properties":{"stage":{"type":"string","enum":` + string(enum) + `},` +
			`"outcome":{"type":"string","enum":["done","blocked"]},` +
			`"summary":{"type":"string","description":"what was done in this stage (or why it is blocked)"}},"required":["stage","outcome","summary"]}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct{ Stage, Outcome, Summary string }
			if err := json.Unmarshal(raw, &a); err != nil {
				return "", err
			}
			cur := j.pipe.current()
			switch {
			case cur == "":
				return "", errors.New("no stage is active")
			case a.Stage != cur:
				return "", fmt.Errorf("the current stage is %s, not %q", cur, a.Stage)
			case a.Outcome != outcomeDone && a.Outcome != outcomeBlocked:
				return "", fmt.Errorf("outcome must be %q or %q", outcomeDone, outcomeBlocked)
			}
			if m := j.subagents; m != nil {
				if n := m.Active(); n > 0 {
					return "", fmt.Errorf("%d subagent(s) still running or queued: wait for them (subagent_wait) or cancel them (subagent_cancel) first", n)
				}
			}
			if a.Outcome == outcomeDone {
				if err := j.stagePrecondition(cur); err != nil {
					return "", err
				}
			}
			j.pipe.record(stageOutcome{Outcome: a.Outcome, Summary: strings.TrimSpace(a.Summary)})
			j.logf("[coordinator] %s stage completed (%s): %s", cur, a.Outcome, clip(oneLine(a.Summary), 300))
			return fmt.Sprintf("Stage %s completed (%s). Your turn ends now; the harness continues.", cur, a.Outcome), nil
		}}
}

// runTesting is the harness-only testing stage (legacy runBuildAndTest):
// stage everything, let a fresh test-prep agent bring the checkout to the
// staged state ("State X") and restore dependencies, then run the bounded
// build and tests. It returns false and the output tail on failure. Without
// a repository (local mode) only the build and tests run.
func (j *Job) runTesting(ctx context.Context) (bool, string) {
	if !j.local() {
		j.ensureGitIgnore()
		if r := j.git(ctx, "status", "--porcelain"); strings.TrimSpace(r.Output) != "" {
			j.logf("Staging all changes...")
			j.git(ctx, "add", "-A")
		}
		a := j.newTaskAgent("testprep")
		if _, err := a.Run(ctx, j.taskPrompt("testprep", j.promptValues())); err != nil && ctx.Err() == nil {
			j.logf("Warning: the test-prep agent failed (%v); running the build and tests anyway.", redact(err.Error()))
		}
		j.tel.removeTodos("testprep")
	}
	if cmd := strings.TrimSpace(j.cfg.BuildCmd); cmd != "" {
		if r := j.buildTest(ctx, "build", cmd); !r.ok() {
			return false, tail(r.Output, 8000)
		}
	} else {
		j.logf("Skipping BUILD_CMD (not provided).")
	}
	if cmd := strings.TrimSpace(j.cfg.TestCmd); cmd != "" {
		if r := j.buildTest(ctx, "test", cmd); !r.ok() {
			return false, tail(r.Output, 8000)
		}
	} else {
		j.logf("Skipping TEST_CMD (not provided).")
	}
	j.logf("Build and tests passed.")
	return true, ""
}

// commitDocs commits docs/ on its own (legacy runDocument), before the
// feature commit of finish().
func (j *Job) commitDocs(ctx context.Context) {
	j.gitMu.Lock()
	defer j.gitMu.Unlock()
	if !exists(j.repo("docs")) {
		j.logf("No docs/ directory; nothing to commit for the documentation.")
		return
	}
	j.git(ctx, "add", "--", "docs")
	if r := j.git(ctx, "status", "--porcelain", "--", "docs"); strings.TrimSpace(r.Output) == "" {
		j.logf("No documentation changes.")
		return
	}
	if r := j.git(ctx, "commit", "--no-verify", "-m", docsCommitMsg, "--", "docs"); !r.ok() {
		j.logf("Warning: committing the documentation failed (exit %d); it goes into the feature commit.", r.Code)
	}
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
