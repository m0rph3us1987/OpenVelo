package workers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"agent-cli/internal/tools"
)

// CoordinatorOptions customize CoordinatorTools.
type CoordinatorOptions struct {
	// AllowRole, if set, is asked at call time whether subagent_spawn may
	// start a subagent of role now; an error rejects the spawn (the text goes
	// to the model). It lets the caller restrict roles per pipeline stage
	// while the tool schemas stay byte-identical (prompt caching).
	AllowRole func(role string) error
}

// CoordinatorTools are the coordinator's tools to run and steer subagents.
// roles, if not empty, is the set of roles subagent_spawn accepts.
func CoordinatorTools(m *Manager, roles []string, opt CoordinatorOptions) []tools.Tool {
	roleSchema := ""
	if len(roles) > 0 {
		b, _ := json.Marshal(roles)
		roleSchema = `"role":{"type":"string","enum":` + string(b) + `,"description":"role instructions to give the subagent"},`
	}
	required := `["title","brief"]`
	if roleSchema != "" {
		required = `["role","title","brief"]`
	}
	return []tools.Tool{
		&tools.Func{Name: "subagent_spawn",
			Description: "Start a subagent on a job. A subagent is a full agent (shell, files, can install software) working in the same checkout, but it cannot see this conversation: the brief must be self-contained (goal, relevant facts and file paths, the files it owns, expected result). Subagents run one at a time: when one is still running the new job is queued and starts when the previous one finished. Returns the job id; call subagent_wait to receive its progress, questions and final report.",
			Schema:      `{"type":"object","properties":{` + roleSchema + `"title":{"type":"string","description":"short job title"},"brief":{"type":"string","description":"complete, self-contained instructions, including the files this subagent owns"}},"required":` + required + `}`,
			Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
				var a struct{ Role, Title, Brief string }
				if err := json.Unmarshal(raw, &a); err != nil {
					return "", err
				}
				if len(roles) > 0 && !contains(roles, a.Role) {
					return "", fmt.Errorf("unknown role %q (use one of %s)", a.Role, strings.Join(roles, ", "))
				}
				if opt.AllowRole != nil {
					if err := opt.AllowRole(a.Role); err != nil {
						return "", err
					}
				}
				j, err := m.SpawnRole(a.Role, a.Title, a.Brief)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Started subagent %s %q (%d running, %d queued, max %s). Call subagent_wait for its updates.", j.ID, j.Title, m.Running(), m.Queued(), maxText(m.Max)), nil
			}},
		&tools.Func{Name: "subagent_wait", NoClamp: true,
			Description: "Wait until subagents report progress, ask a question or finish, then return those updates. Returns immediately if updates are already pending or no subagent is running.",
			Schema:      `{"type":"object","properties":{"timeout_seconds":{"type":"integer","description":"maximum wait (default 600, max 1800)"}}}`,
			Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
				var a struct {
					Timeout int `json:"timeout_seconds"`
				}
				_ = json.Unmarshal(raw, &a)
				if a.Timeout <= 0 {
					a.Timeout = 600
				}
				if a.Timeout > 1800 {
					a.Timeout = 1800
				}
				return Wait(ctx, m, time.Duration(a.Timeout)*time.Second), nil
			}},
		&tools.Func{Name: "subagent_list", NoClamp: true,
			Description: "List your subagent jobs (queued and running first, then the most recent finished ones) with role, state, age and latest activity.",
			Schema:      `{"type":"object","properties":{}}`,
			Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
				jobs := m.List()
				if len(jobs) == 0 {
					return "No subagent jobs yet.", nil
				}
				var live, rest []Job
				for _, j := range jobs {
					if j.State == Running || j.State == Queued {
						live = append(live, j)
					} else {
						rest = append(rest, j)
					}
				}
				if len(rest) > 10 {
					rest = rest[len(rest)-10:]
				}
				var sb strings.Builder
				fmt.Fprintf(&sb, "%d active (%d running, %d queued, max %s)\n", len(live), m.Running(), m.Queued(), maxText(m.Max))
				for _, j := range append(live, rest...) {
					fmt.Fprintf(&sb, "- %s %s%q: %s, %d steps, %s", j.ID, roleText(j.Role), j.Title, j.State, j.Steps, age(j))
					if j.State == Running && j.Last != "" {
						fmt.Fprintf(&sb, " — now: %s", clip(j.Last, 160))
					}
					sb.WriteString("\n")
				}
				return strings.TrimRight(sb.String(), "\n"), nil
			}},
		&tools.Func{Name: "subagent_status", NoClamp: true,
			Description: "Show a subagent job in detail: state, steps, latest activity, its progress reports and (when finished) its final report.",
			Schema:      `{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`,
			Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
				var a struct{ ID string }
				if err := json.Unmarshal(raw, &a); err != nil {
					return "", err
				}
				j, ok := m.Get(strings.TrimSpace(a.ID))
				if !ok {
					return "", fmt.Errorf("no job %s", a.ID)
				}
				var sb strings.Builder
				fmt.Fprintf(&sb, "%s %s%q: %s, %d steps, %s\nbrief: %s\n", j.ID, roleText(j.Role), j.Title, j.State, j.Steps, age(j), clip(j.Brief, 1500))
				if j.Last != "" {
					fmt.Fprintf(&sb, "latest activity: %s\n", j.Last)
				}
				if len(j.inbox) > 0 {
					fmt.Fprintf(&sb, "messages not yet read by the subagent: %d\n", len(j.inbox))
				}
				if len(j.Reports) > 0 {
					sb.WriteString("reports:\n")
					for _, r := range j.Reports {
						fmt.Fprintf(&sb, "  %s\n", clip(r, 600))
					}
				}
				if j.Result != "" {
					fmt.Fprintf(&sb, "final report:\n%s\n", clip(j.Result, 12000))
				}
				if j.Error != "" {
					fmt.Fprintf(&sb, "error: %s\n", j.Error)
				}
				return strings.TrimRight(sb.String(), "\n"), nil
			}},
		&tools.Func{Name: "subagent_send",
			Description: "Send a running subagent new information, an answer to its question, or a change of scope. It reads the message before its next step.",
			Schema:      `{"type":"object","properties":{"id":{"type":"string"},"message":{"type":"string"}},"required":["id","message"]}`,
			Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
				var a struct{ ID, Message string }
				if err := json.Unmarshal(raw, &a); err != nil {
					return "", err
				}
				if err := m.Send(strings.TrimSpace(a.ID), a.Message); err != nil {
					return "", err
				}
				return "Queued for " + a.ID + ".", nil
			}},
		&tools.Func{Name: "subagent_cancel",
			Description: "Stop a running subagent (e.g. its work is no longer needed). Files it already changed stay as they are.",
			Schema:      `{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`,
			Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
				var a struct{ ID string }
				if err := json.Unmarshal(raw, &a); err != nil {
					return "", err
				}
				if err := m.Cancel(strings.TrimSpace(a.ID)); err != nil {
					return "", err
				}
				return "Cancelling " + a.ID + ".", nil
			}},
	}
}

// Wait blocks until subagent events are pending (or timeout / ctx ends) and
// returns them formatted for the coordinator. It waits for the queued jobs
// too: they start as soon as the running one finished.
func Wait(ctx context.Context, m *Manager, timeout time.Duration) string {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		if evs := m.Drain(); len(evs) > 0 {
			return FormatEvents(evs)
		}
		if m.Active() == 0 {
			return "No subagent is running and there are no pending updates."
		}
		select {
		case <-m.Wait():
		case <-timer.C:
			return fmt.Sprintf("No updates within %s; %d subagent(s) still running or queued. Check them with subagent_list / subagent_status or wait again.", timeout, m.Active())
		case <-ctx.Done():
			return "Wait interrupted."
		}
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func roleText(role string) string {
	if role == "" {
		return ""
	}
	return "[" + role + "] "
}

// ReportTool lets subagent id send progress or a question to its coordinator.
func ReportTool(m *Manager, id string) tools.Tool {
	return &tools.Func{Name: "report_to_coordinator",
		Description: "Send your coordinator a short message: kind=progress for milestones on long jobs (not every step), kind=question when you need a decision or information only the requester has. This does not wait for an answer; keep working on what you can — the answer arrives as a \"[Message from your coordinator]\" message. Your final report is your last answer, not this tool.",
		Schema:      `{"type":"object","properties":{"kind":{"type":"string","enum":["progress","question"]},"text":{"type":"string"}},"required":["kind","text"]}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct{ Kind, Text string }
			if err := json.Unmarshal(raw, &a); err != nil {
				return "", err
			}
			if err := m.Report(id, a.Kind, a.Text); err != nil {
				return "", err
			}
			return "Sent to your coordinator.", nil
		}}
}

func maxText(n int) string {
	if n <= 0 {
		return "unlimited"
	}
	return fmt.Sprint(n)
}

func age(j Job) string {
	end := j.Ended
	if j.State == Running || end.IsZero() {
		end = time.Now()
	}
	d := end.Sub(j.Started).Round(time.Second)
	if j.State == Running {
		return "running for " + d.String()
	}
	return "took " + d.String() + ", ended " + time.Since(end).Round(time.Minute).String() + " ago"
}
