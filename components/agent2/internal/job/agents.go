package job

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/events"
	"agent-cli/internal/llm"
	"agent-cli/internal/orchestrator"
	"agent-cli/internal/tokenlog"
	"agent-cli/internal/tools"
	"agent-cli/internal/workers"
)

// cacheKey is the prompt cache routing key of one agent of the job.
func (j *Job) cacheKey(label string) string { return "agent2-" + j.opts.JobID + "-" + label }

// compactor returns a fresh compactor sized to the role's context window.
func (j *Job) compactor(role string) *ctxengine.Compactor {
	if j.opts.NewCompactor != nil {
		return j.opts.NewCompactor(role)
	}
	return &ctxengine.Compactor{Counter: ctxengine.NewCounter(), MaxTokens: ctxengine.DefaultMaxTokens, Threshold: ctxengine.DefaultThreshold, KeepUnits: 4,
		Clear: ctxengine.NewClearer(0, 0, 0)}
}

// ui returns a terminal+event UI for one agent loop. Parallel loops write
// whole lines, prefixed with their label.
func (j *Job) ui(label, prefix string) *orchestrator.UI {
	return &orchestrator.UI{
		Out:           &workers.PrefixWriter{W: j.out, Prefix: prefix, Mu: &j.outMu},
		Color:         j.opts.Color,
		Verbose:       j.opts.Verbose,
		ShowReasoning: j.opts.ShowReasoning,
		Events:        j.opts.Bus,
		Agent:         label,
	}
}

// recorder creates a session transcript for an agent (nil without a store).
func (j *Job) recorder(title string) (orchestrator.Recorder, func()) {
	if j.opts.Store == nil {
		return nil, func() {}
	}
	s, err := j.opts.Store.Create(fmt.Sprintf("job %s %s", j.opts.JobID, title))
	if err != nil {
		j.logf("Warning: cannot record the %s session: %v", title, err)
		return nil, func() {}
	}
	return s, func() { s.Close() }
}

func (j *Job) promptOptions() orchestrator.PromptOptions {
	return orchestrator.PromptOptions{Workdir: j.opts.RepoPath, Docker: os.Getenv("OPENVELO_DOCKER") == "1"}
}

// newTaskAgent builds a fresh standalone agent of a harness role ("setup"
// diagnoses a failing baseline, "testprep" brings the checkout to the
// staged state); extra tools (setup_verdict) are added to its tools.
func (j *Job) newTaskAgent(role string, extra ...tools.Tool) *orchestrator.Agent {
	return j.newTaskAgentWith(role, j.subagentMaxSteps(role), extra...)
}

// newTaskAgentWith is the same as newTaskAgent but lets the caller override
// MaxSteps (the tester pipeline uses it to give a planner / verdict /
// entry subagent the right per-role budget).
func (j *Job) newTaskAgentWith(role string, maxSteps int, extra ...tools.Tool) *orchestrator.Agent {
	model := j.modelFor(role)
	rec, _ := j.recorder(role)
	reg := j.registryFor(role, role)
	for _, t := range extra {
		reg.Register(t)
	}
	a := orchestrator.NewAgent(j.opts.LLM(role, model), reg, j.compactor(role), j.ui(role, "["+role+"] "), rec,
		orchestrator.BuildTaskPrompt(j.opts.Persona, j.promptOptions()), maxSteps)
	a.OnUsage = j.tel.addUsage
	a.OnRequest = j.tokenlogHook(role, role, model)
	a.CacheKey = j.cacheKey(role)
	a.Vision = j.opts.Vision
	a.SerialTools = j.role(role).SerialTools
	return a
}

// subagentMaxSteps returns the MaxSteps for a role: in a tester workflow
// the operator override (AGENT_TESTER_*_MAX_STEPS) wins, then the workflow
// role's max_steps, else SubagentMaxSteps.
func (j *Job) subagentMaxSteps(role string) int {
	if j.opts.TesterStepLimit != nil && j.wf != nil && j.wf.Kind == "tester" {
		if n := j.opts.TesterStepLimit(role); n > 0 {
			return n
		}
	}
	if n := j.role(role).MaxSteps; n > 0 {
		return n
	}
	return j.opts.SubagentMaxSteps
}

// newCoordinator builds the coordinator and its subagent manager.
func (j *Job) newCoordinator(ctx context.Context) (*orchestrator.Agent, error) {
	workerSystem := orchestrator.BuildWorkerPrompt(j.opts.Persona, j.promptOptions())
	factory := func(w *workers.Job, m *workers.Manager) (*workers.Runtime, error) {
		reg := j.registryFor(w.Role, w.ID)
		reg.Register(workers.ReportTool(m, w.ID))
		rec, closeRec := j.recorder(w.ID + " " + w.Role + ": " + w.Title)
		model := j.modelFor(w.Role)
		ag := orchestrator.NewAgent(j.opts.LLM(w.Role, model), reg, j.compactor(w.Role), j.ui(w.ID, "["+w.ID+"] "), rec, workerSystem, j.subagentMaxSteps(w.Role))
		ag.OnUsage = j.tel.addUsage
		ag.OnRequest = j.tokenlogHook(w.ID, w.Role, model)
		ag.CacheKey = j.cacheKey(w.ID)
		ag.Vision = j.opts.Vision
		ag.SerialTools = j.role(w.Role).SerialTools
		j.logf("Subagent %s (%s, model %s): %s", w.ID, orNone(w.Role), model, w.Title)
		return &workers.Runtime{Agent: ag, Dir: j.opts.RepoPath, Intro: j.roleIntro(w.Role), Close: closeRec}, nil
	}
	m := workers.NewManager(ctx, j.opts.MaxSubagents, "", factory)
	m.OnUpdate = func(w workers.Job) {
		data := map[string]any{"id": w.ID, "role": w.Role, "title": w.Title, "state": w.State, "steps": w.Steps}
		if w.Result != "" {
			data["result"] = clip(w.Result, 4000)
		}
		if w.Error != "" {
			data["error"] = w.Error
		}
		j.opts.Bus.Publish(events.Subagent, data)
		if w.State != workers.Running {
			j.tel.removeTodos(w.ID)
		}
	}
	j.subagents = m

	// Read-only tools + plan file writes in blueprinting + todo_write
	// (registryFor), the subagent tools (roles checked per stage at call
	// time, so the tool list stays byte-identical), complete_stage and
	// install_tool.
	reg := j.registryFor("coordinator", "")
	for _, t := range workers.CoordinatorTools(m, j.wf.SpawnRoles(), workers.CoordinatorOptions{AllowRole: j.allowRole}) {
		if f, ok := t.(*tools.Func); ok && f.Name == "subagent_wait" {
			t = j.withHeartbeat(f)
		}
		reg.Register(t)
	}
	reg.Register(j.completeStageTool())
	reg.Register(j.installTool())
	rec, _ := j.recorder("coordinator")
	system := orchestrator.BuildCoordinatorPrompt(j.opts.Persona, j.promptOptions(), j.opts.MaxSubagents)
	a := orchestrator.NewAgent(j.opts.LLM("coordinator", j.modelFor("coordinator")), reg, j.compactor("coordinator"), j.ui("coordinator", ""), rec, system, j.opts.CoordinatorMaxSteps)
	a.Inbox = j.takeInbox
	a.InboxLabel = "[Message from the user]"
	a.OnUsage = j.tel.addUsage
	a.OnRequest = j.tokenlogHook("coordinator", "coordinator", j.modelFor("coordinator"))
	a.CacheKey = j.cacheKey("coordinator")
	a.OnStep = func(int, llm.Message) {
		j.pipe.step()
		used, _, size := a.Usage()
		j.tel.setContext(used, size)
	}
	a.Halt = j.pipe.done
	j.logf("Coordinator model: %s", j.modelFor("coordinator"))
	return a, nil
}

// tokenlogHook returns an Agent.OnRequest that records the agent's
// requests in the job's token log and publishes them as llm_request events.
func (j *Job) tokenlogHook(agent, role, model string) func(orchestrator.RequestStat) {
	return func(st orchestrator.RequestStat) {
		r := tokenlog.Record{Time: time.Now(), Job: j.opts.JobID, Agent: agent, Role: role, Model: model,
			Kind: st.Kind, Step: st.Step, Messages: st.Messages, EstPrompt: st.EstPrompt, EstTools: st.EstTools,
			ToolTokens: st.ToolTokens, LatencyMS: st.Latency.Milliseconds()}
		if agent == "coordinator" {
			r.Stage = j.pipe.current()
		}
		if st.Err != nil {
			r.Error = redact(st.Err.Error())
		}
		r.SetUsage(st.Usage)
		j.opts.TokenLog.Add(r)
		if j.opts.Bus != nil {
			j.opts.Bus.Publish(events.LLMRequest, map[string]any{"request": r})
		}
	}
}

// logTokenReport writes the job's token report to the job log.
func (j *Job) logTokenReport() {
	rep := strings.TrimRight(j.opts.TokenLog.Report(), "\n")
	if rep == "" {
		return
	}
	for _, line := range strings.Split(rep, "\n") {
		j.logf("%s", line)
	}
	if p := j.opts.TokenLog.Path(); p != "" {
		j.logf("  per-request log: %s (agent -analyze-tokens %s)", p, p)
	}
}

// withHeartbeat wraps a blocking tool so a heartbeat line is logged while
// it runs (subagent_wait can block for up to 30 minutes).
func (j *Job) withHeartbeat(f *tools.Func) *tools.Func {
	inner := f.Fn
	w := *f
	w.Fn = func(ctx context.Context, raw json.RawMessage) (string, error) {
		stop := j.heartbeat("coordinator " + f.Name)
		defer stop()
		return inner(ctx, raw)
	}
	return &w
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
