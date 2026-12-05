package job

import (
	"fmt"
	"strings"

	"agent-cli/internal/llm"
	"agent-cli/internal/orchestrator"
)

// The coordinator's stage reset: each coordinator stage after the first
// starts from the job brief plus a deterministic recap of the finished
// stages instead of the full transcript of every earlier stage and round
// (which every later LLM request would resend). No LLM call is involved;
// the artifacts on disk (plan, notes, verdict) carry the real state.

// stageRecap is the outcome of one finished coordinator stage.
type stageRecap struct {
	Stage     string
	Attempt   int
	Outcome   string // complete_stage outcome; "" = never completed
	Summary   string // complete_stage summary, or the last answer
	Artifacts []string
	Subagents []string // "<id> (<role>, <state>): <result head>"
}

const (
	recapSummaryChars  = 1500
	recapSubagentChars = 600
	recapMaxStages     = 12 // older stages are counted, not listed
)

// recordStage remembers a finished coordinator stage for later recaps.
func (j *Job) recordStage(stage string, attempt int, o *stageOutcome, answer string) {
	r := stageRecap{Stage: stage, Attempt: attempt}
	switch {
	case o != nil:
		r.Outcome, r.Summary = o.Outcome, o.Summary
	default:
		r.Summary = answer
	}
	if st := j.wf.Step(stage); st != nil && st.Coordinator != nil {
		for _, name := range st.Coordinator.Artifacts {
			r.Artifacts = append(r.Artifacts, fmt.Sprintf("%s: %s", j.wf.Artifacts[name].Label, j.artifact(name)))
		}
	}
	if m := j.subagents; m != nil {
		jobs := m.List()
		for _, s := range jobs[min(j.recapSeen, len(jobs)):] {
			res := s.Result
			if res == "" {
				res = s.Error
			}
			r.Subagents = append(r.Subagents, fmt.Sprintf("%s (%s, %s): %s", s.ID, s.Role, s.State,
				clip(strings.TrimSpace(res), recapSubagentChars)))
		}
		j.recapSeen = len(jobs)
	}
	j.recaps = append(j.recaps, r)
}

// resetCoordinator replaces the coordinator's conversation with the brief
// and the recap of the finished stages before the next stage turn.
func (j *Job) resetCoordinator(coord *orchestrator.Agent, stage string) {
	if j.opts.KeepCoordinatorHistory || len(j.recaps) == 0 {
		return
	}
	text := j.recapText()
	coord.Reset([]llm.Message{
		{Role: "user", Content: text},
		{Role: "assistant", Content: "Understood. I continue from the recap and read the artifacts on disk for details."},
	}, "stage reset before "+stage)
	j.logf("Coordinator history reset before the %s stage (recap of %d finished stage(s)).", stage, len(j.recaps))
}

func (j *Job) recapText() string {
	var b strings.Builder
	if j.brief != "" {
		b.WriteString(j.brief)
		b.WriteString("\n---\n\n")
	}
	b.WriteString("[Harness] Recap of the finished stages. Your earlier conversation was replaced by this recap to save context; " +
		"the artifacts on disk hold the full state (read them when you need details).\n")
	rs := j.recaps
	if skipped := len(rs) - recapMaxStages; skipped > 0 {
		fmt.Fprintf(&b, "\n(%d earlier stage(s) omitted)\n", skipped)
		rs = rs[skipped:]
	}
	for _, r := range rs {
		outcome := r.Outcome
		if outcome == "" {
			outcome = "not completed (complete_stage was not called)"
		}
		fmt.Fprintf(&b, "\n## %s (attempt %d): %s\n", r.Stage, r.Attempt, outcome)
		if s := strings.TrimSpace(r.Summary); s != "" {
			fmt.Fprintf(&b, "%s\n", clip(s, recapSummaryChars))
		}
		if len(r.Artifacts) > 0 {
			fmt.Fprintf(&b, "Artifacts: %s\n", strings.Join(r.Artifacts, "; "))
		}
		for _, s := range r.Subagents {
			fmt.Fprintf(&b, "- subagent %s\n", s)
		}
	}
	j.inboxMu.Lock()
	msgs := append([]string(nil), j.userMsgs...)
	j.inboxMu.Unlock()
	if len(msgs) > 0 {
		b.WriteString("\n## Messages from the user so far\n")
		for _, m := range msgs {
			fmt.Fprintf(&b, "- %s\n", clip(strings.TrimSpace(m), recapSummaryChars))
		}
	}
	return b.String()
}
