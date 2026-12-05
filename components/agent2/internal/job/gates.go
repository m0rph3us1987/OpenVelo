package job

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"agent-cli/internal/workflow"
)

// The conditions of the workflows (workflow.Conditions):
// "[!]name[:artifact[:arg]]".
//
//	blocked                  the coordinator completed the stage with outcome blocked
//	failed                   the step failed (detail: its output / reason)
//	fresh:<artifact>         written during the current stage and not empty
//	exists:<artifact>        the file exists
//	json:<artifact>          the file holds a JSON object (detail: the parse error)
//	contains:<artifact>:<s>  the file contains s
//	review_failed:<artifact> the reviewer verdict is not a pass (detail: the
//	                         repair message; reviewGate)
var conditions = map[string]func(j *Job, c workflow.Cond, res stepResult) (bool, string){
	"blocked": func(_ *Job, _ workflow.Cond, res stepResult) (bool, string) {
		o := res.outcome
		return o != nil && o.Outcome == outcomeBlocked, ""
	},
	"failed": func(_ *Job, _ workflow.Cond, res stepResult) (bool, string) {
		return res.failed, res.detail
	},
	"fresh": func(j *Job, c workflow.Cond, _ stepResult) (bool, string) {
		fresh, _ := j.fresh(j.artifact(c.Art))
		return fresh, ""
	},
	"exists": func(j *Job, c workflow.Cond, _ stepResult) (bool, string) {
		return exists(j.artifact(c.Art)), ""
	},
	"json": func(j *Job, c workflow.Cond, _ stepResult) (bool, string) {
		b, err := os.ReadFile(j.artifact(c.Art))
		if err != nil {
			return false, err.Error()
		}
		var v map[string]any
		if err := json.Unmarshal(b, &v); err != nil {
			return false, err.Error()
		}
		return true, ""
	},
	"contains": func(j *Job, c workflow.Cond, _ stepResult) (bool, string) {
		b, err := os.ReadFile(j.artifact(c.Art))
		return err == nil && strings.Contains(string(b), c.Arg), ""
	},
	"review_failed": func(j *Job, c workflow.Cond, _ stepResult) (bool, string) {
		pass, why := j.reviewGateAt(j.artifact(c.Art))
		return !pass, why
	},
}

// stepResult is what a step left for its routes.
type stepResult struct {
	outcome *stageOutcome // coordinator stages: complete_stage (nil = never accepted)
	failed  bool          // builtins: the step failed
	detail  string        // builtins: the failure output
	report  string        // the job's report so far, if the step has one
}

// eval checks a condition and returns its detail.
func (j *Job) eval(s string, res stepResult) (bool, string) {
	c := workflow.ParseCond(s)
	f := conditions[c.Name]
	if f == nil {
		return false, "" // rejected by validation
	}
	ok, detail := f(j, c, res)
	return ok != c.Neg, detail
}

// artifact resolves a workflow artifact to its path ("" = none).
func (j *Job) artifact(name string) string {
	if j.wf == nil {
		return ""
	}
	a, ok := j.wf.Artifacts[name]
	if !ok {
		return ""
	}
	return renderText(a.Path, j.promptValues())
}

// fresh reports whether the file at p was written during the current
// stage and is not empty, and returns its content.
func (j *Job) fresh(p string) (bool, string) {
	b, err := os.ReadFile(p)
	if err != nil || strings.TrimSpace(string(b)) == "" {
		return false, ""
	}
	prev, now := j.pipe.snap(p), snapshot(p)
	if !prev.exists || !now.mod.Equal(prev.mod) || now.sum != prev.sum {
		return true, string(b)
	}
	return false, string(b)
}

// snapArtifacts snapshots every artifact at the start of a stage (fresh).
func (j *Job) snapArtifacts() map[string]fileSnap {
	out := map[string]fileSnap{j.opts.PlanPath: snapshot(j.opts.PlanPath)}
	if j.wf == nil {
		return out
	}
	for name := range j.wf.Artifacts {
		p := j.artifact(name)
		out[p] = snapshot(p)
	}
	return out
}

// reviewGate reads the verdict written in the reviewing stage. A missing or
// invalid verdict counts as a pass (legacy runReview); any verdict other
// than "pass" fails with the repair hint (else the findings).
func (j *Job) reviewGate() (bool, string) { return j.reviewGateAt(j.opts.ReviewPath) }

func (j *Job) reviewGateAt(p string) (bool, string) {
	v, err := readReview(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		j.logf("No reviewer verdict at %s; treating the review as passed.", p)
		return true, ""
	case err != nil:
		j.logf("The reviewer verdict %s is not valid JSON (%v); treating the review as passed.", p, err)
		return true, ""
	}
	verdict := strings.ToLower(strings.TrimSpace(v.Verdict))
	if verdict == "" || verdict == "pass" {
		j.logf("Review verdict: pass. %s", v.Findings)
		return true, ""
	}
	j.logf("Review verdict: %s. %s", v.Verdict, v.Findings)
	hint := strings.TrimSpace(v.RepairHint)
	if hint == "" {
		hint = strings.TrimSpace(v.Findings)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The review failed (verdict %q).\nRepair hint: %s\n", v.Verdict, orNone(hint))
	if len(v.FailedRequirements) > 0 {
		fmt.Fprintf(&b, "Failed requirements: %s\n", strings.Join(v.FailedRequirements, "; "))
	}
	b.WriteString("\nFix these problems. Do not revert any previously applied fix.")
	return false, b.String()
}
