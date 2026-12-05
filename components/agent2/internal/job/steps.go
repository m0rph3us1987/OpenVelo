package job

import (
	"context"
	"fmt"
	"strings"

	"agent-cli/internal/events"
	"agent-cli/internal/workflow"
)

// The generic step types of a workflow (besides builtins and coordinator
// stages): one task agent and a harness command.

// runAgentStep runs one fresh task agent of the step's role on its
// prompt: the role's intro and prompt, then the step's task, both
// rendered with values. When a require rule holds afterwards (or the agent
// failed), the step is retried with a fresh agent that is told why, up to
// Retries times; then it is "failed" with the reason as the detail. The
// agent's last answer is the step's report.
func (j *Job) runAgentStep(ctx context.Context, st *Step, values map[string]string) (stepResult, error) {
	a := st.Agent
	j.pipe.beginWith(st.ID, j.snapArtifacts())
	defer j.pipe.end()
	prompt := j.taskPrompt(a.Role, values)
	if t := strings.TrimSpace(a.Task); t != "" {
		prompt += "\n\n" + renderText(t, values)
	}
	var res stepResult
	input := prompt
	for attempt := 0; attempt <= a.Retries; attempt++ {
		answer, err := j.newTaskAgent(a.Role).Run(ctx, input)
		j.tel.removeTodos(a.Role)
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if strings.TrimSpace(answer) != "" {
			res.report = answer
			j.opts.Bus.Publish(events.Result, map[string]any{"agent": a.Role, "stage": st.ID, "text": answer})
		}
		why := ""
		if err != nil {
			why = fmt.Sprintf("the %s agent failed: %s", a.Role, redact(err.Error()))
		} else {
			why = j.requireError(a.Require)
		}
		if why == "" {
			return res, nil
		}
		res.failed, res.detail = true, why
		if attempt < a.Retries {
			j.logf("Step %s: %s; retrying (%d/%d).", st.ID, why, attempt+1, a.Retries)
			input = prompt + "\n\n[Harness] The previous attempt did not finish this step: " + why + "\nDo the step again and fix this."
		}
	}
	j.logf("Step %s failed: %s", st.ID, res.detail)
	return res, nil
}

// requireError returns the error of the first rule whose condition holds
// ("" = none holds).
func (j *Job) requireError(rules []workflow.Rule) string {
	for _, r := range rules {
		ok, detail := j.eval(r.If, stepResult{})
		if !ok {
			continue
		}
		v := j.promptValues()
		v["ARTIFACT"] = j.artifact(workflow.ParseCond(r.If).Art)
		v["DETAIL"] = detail
		return renderText(r.Error, v)
	}
	return ""
}

// runCommandStep runs the step's harness command (bash, in the
// repository, bounded by AGENT_CMD_TIMEOUT). A non-zero exit is "failed"
// with the output tail as the detail.
func (j *Job) runCommandStep(ctx context.Context, st *Step, values map[string]string) stepResult {
	line := strings.TrimSpace(renderText(st.Run, values))
	r := j.runBounded(ctx, j.opts.RepoPath, line)
	if r.ok() {
		return stepResult{}
	}
	j.logf("Step %s: the command failed (exit %d).", st.ID, r.Code)
	return stepResult{failed: true, detail: tail(r.Output, 8000)}
}
