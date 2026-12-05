package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"agent-cli/internal/orchestrator"
)

// runWorkflow runs the job's workflow from its first step and returns the
// job's report and the finish fields of its outcome reporter.
func (j *Job) runWorkflow(ctx context.Context) (string, Outcome, error) {
	report, err := j.runSteps(ctx)
	var out Outcome
	if r := outcomeReporters[j.wf.EffectiveOutcome()]; r != nil {
		out = r(j, err)
	}
	return report, out, err
}

func (j *Job) runSteps(ctx context.Context) (string, error) {
	wf, max := j.wf, j.opts.MaxRetries
	var coord *orchestrator.Agent
	var failure, report string
	values := func(extra map[string]string) map[string]string {
		v := j.promptValues()
		v["FAILURE"] = failure
		v["ATTEMPT"] = fmt.Sprint(j.attempt)
		v["MAX"] = fmt.Sprint(max)
		for k, x := range extra {
			v[k] = x
		}
		return v
	}

	for i := 0; i < len(wf.Steps); {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		st := &wf.Steps[i]
		if (st.Local == "skip" && j.local()) || (st.Local == "only" && !j.local()) {
			i++
			continue
		}
		if st.Attempt {
			j.attempt++
			if j.attempt > max {
				return report, maxRetries("%s", renderText(wf.Exhausted, values(map[string]string{"FAILURE": clip(failure, 4000)})))
			}
		}
		switch st.Progress {
		case "":
			j.stage(st.ID, j.attempt, max)
		case "first":
			j.stage(st.ID, 1, max)
		case "once":
			j.stage(st.ID, 1, 1)
		}
		for _, a := range st.Before {
			if _, name, _ := strings.Cut(a, ":"); name != "" {
				_ = os.Remove(j.artifact(name))
			}
		}

		var res stepResult
		if st.Coordinator != nil {
			if coord == nil {
				var err error
				if coord, err = j.newCoordinator(ctx); err != nil {
					return report, err
				}
				j.brief = j.coordinatorBrief(j.emptyProject)
				j.pendingBrief = j.brief
			} else {
				j.resetCoordinator(coord, st.ID)
			}
			o, answer, err := j.coordinatorStage(ctx, coord, st.ID, j.attempt, failure)
			if err != nil {
				return report, err
			}
			j.recordStage(st.ID, j.attempt, o, answer)
			res.outcome = o
			switch {
			case o != nil && strings.TrimSpace(o.Summary) != "":
				report = o.Summary
			case strings.TrimSpace(answer) != "":
				report = answer
			}
		} else {
			var err error
			switch {
			case st.Agent != nil:
				res, err = j.runAgentStep(ctx, st, values(nil))
			case strings.TrimSpace(st.Run) != "":
				res = j.runCommandStep(ctx, st, values(nil))
			default:
				b := builtins[st.Builtin]
				if b == nil {
					return report, fmt.Errorf("step %s: builtin %q is not implemented", st.ID, st.Builtin)
				}
				res, err = b(j, ctx)
			}
			if err != nil {
				return report, err
			}
			if res.report != "" {
				report = res.report
			}
		}

		next := st.Next
		for _, r := range st.Routes {
			ok, detail := j.eval(r.If, res)
			if !ok {
				continue
			}
			summary := ""
			if res.outcome != nil {
				summary = res.outcome.Summary
			}
			extra := map[string]string{"SUMMARY": orNone(summary), "DETAIL": detail}
			if r.Failure != "" {
				failure = renderText(r.Failure, values(extra))
			}
			if r.Log != "" {
				j.logf("%s", renderText(r.Log, values(extra)))
			}
			next = r.Next
			break
		}
		switch next {
		case "":
			i++
		case stepEnd:
			return report, nil
		default:
			i = wf.Index(next)
		}
	}
	return report, nil
}

// stagePrecondition is checked when the coordinator completes a stage with
// outcome done: the stage's require rules.
func (j *Job) stagePrecondition(stage string) error {
	st := j.wf.Step(stage)
	if st == nil || st.Coordinator == nil {
		return nil
	}
	if why := j.requireError(st.Coordinator.Require); why != "" {
		return errors.New(why)
	}
	return nil
}
