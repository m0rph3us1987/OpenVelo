// Package job runs one OpenVelo coding job: deterministic git setup, an
// environment check, a deterministic plan → implement → test → review loop
// whose coordinator stages are directed by a coordinator LLM with parallel
// subagents (pipeline.go), documentation, and finally commit, push and pull
// request. It replaces the OpenVelo TypeScript agent's workflow engine.
package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/events"
	"agent-cli/internal/orchestrator"
	"agent-cli/internal/repohost"
	"agent-cli/internal/session"
	"agent-cli/internal/tokenlog"
	"agent-cli/internal/tools"
	"agent-cli/internal/workers"
)

// Config is the handshake configuration sent by the OpenVelo orchestrator
// (HandshakeConfig in the TS agent). Tester jobs use the same fields plus
// RepoBranch, TestPlan and PassedTests (wire-compatible with the legacy
// tester handshake).
type Config struct {
	RepoURL            string `json:"repo_url"`
	RepoHost           string `json:"repo_host,omitempty"`
	RepoBranch         string `json:"repo_branch,omitempty"` // tester-only: branch to test (defaults to StagingBranch)
	RepoPAT            string `json:"repo_pat,omitempty"`
	Backend            string `json:"backend,omitempty"` // ignored (was the opencode binary)
	ExecutionModel     string `json:"execution_model,omitempty"`
	BlueprintModel     string `json:"blueprint_model,omitempty"`
	ReviewModel        string `json:"review_model,omitempty"`
	DocumentationModel string `json:"documentation_model,omitempty"`
	BuildCmd           string `json:"build_cmd"`
	TestCmd            string `json:"test_cmd"`
	StagingBranch      string `json:"staging_branch"`
	TestPlan           string `json:"test_plan,omitempty"` // tester-only: free-form plan
	JobTitle           string `json:"job_title,omitempty"`
	Story              string `json:"story,omitempty"`
	AgentMaxTimeout    int    `json:"agent_max_timeout,omitempty"` // seconds without LLM output before a request is abandoned (0 = none)
	PassedTests        string `json:"passed_tests,omitempty"`      // tester-only: JSON string of the previously-passed entries
	// Workflow is the job's workflow definition (YAML, internal/workflow).
	// Empty: the embedded system workflow of the pipeline (coder, or tester
	// for JOB_KIND tester/tester2). An invalid workflow fails the job.
	Workflow string `json:"workflow,omitempty"`
}

// Options are the container-side settings of a job.
type Options struct {
	JobID       string
	RepoPath    string // default /repo
	StoryPath   string // default /tmp/story.md
	PlanPath    string // default /tmp/IMPLEMENTATION_PLAN.md
	ReviewPath  string // default /root/REVIEW.json
	VerdictPath string // setup verdict file fallback (default /tmp/VERDICT)
	SkillsDir   string // skill library; "" = resolveSkillsDir() (none found: the prompts say skills are unavailable)
	DataPath    string // persistent project volume named in the prompts (default /data)

	// Pipeline is "agent" (the default plan → implement → test → review
	// → document → push loop) or "tester" (planning → testing → verdict).
	// Set by serve.go from JOB_KIND / AGENT_PIPELINE.
	Pipeline string

	// Tester-pipeline path defaults (set by serve.go from env overrides,
	// or kept at the legacy tester image's defaults).
	VerdictsDir      string // /tmp/verdicts: one JSON file per plan entry
	FinalVerdictPath string // /tmp/verdict.json: aggregated final verdict

	MaxRetries          int // plan → implement → test → review rounds (agent); setup retries (tester). Default 3
	MaxSubagents        int // subagents that may run at the same time (0 = unlimited; the agent's default is 1: one at a time)
	CoordinatorMaxSteps int // per coordinator stage (default 200)
	SubagentMaxSteps    int // default 150

	// TesterStepLimit returns the MaxSteps override for a tester-pipeline
	// role (planner / tester entry / verdict); nil = no per-role override
	// (fall back to SubagentMaxSteps / CoordinatorMaxSteps).
	TesterStepLimit func(role string) int

	DefaultModel string // AGENT_MODEL: used when the handshake names none
	Provider     string // AGENT_PROVIDER: "<provider>/" is stripped from handshake models

	// LLM returns the chat client of an agent role ("coordinator", "setup"
	// or a subagent role) for the model modelFor picked.
	LLM func(role, model string) orchestrator.Chatter
	// RoleModel, if set, returns a model that overrides the handshake model
	// names for a role (the per-phase AGENT_LLM_<PHASE>_MODEL); "" = no override.
	RoleModel func(role string) string
	// NewCompactor returns a fresh compactor sized to a role's context
	// window (the per-phase AGENT_LLM_<PHASE>_CONTEXT_TOKENS); nil = the
	// ctxengine defaults.
	NewCompactor func(role string) *ctxengine.Compactor
	Persona      string
	ExtraTools   []tools.Tool // MCP tools, given to every agent (minus MCPDeny)
	// MCPDeny filters ExtraTools by namespaced tool name (mcp__server__tool);
	// nil = DefaultMCPDeny (AGENT_MCP_DENY).
	MCPDeny []*regexp.Regexp
	// Vision attaches tool images (MCP screenshots) for the model
	// (AGENT_VISION; on by default for the tester pipeline).
	Vision bool
	Store  *session.Store // optional: transcripts of all agents
	Bus    *events.Bus    // structured events (may be nil)
	// KeepCoordinatorHistory keeps the coordinator's whole conversation
	// across stages. By default (false) each stage after the first starts
	// from the job brief plus a recap of the finished stages
	// (AGENT_COORDINATOR_STAGE_RESET=false sets it).
	KeepCoordinatorHistory bool
	// TokenLog records every LLM request of the job (AGENT_TOKEN_LOG); the
	// job logs its report at the end. nil = an in-memory log (report only).
	TokenLog *tokenlog.Log
	Out      io.Writer // job log (stdout events + container log)
	Color    bool
	Verbose  bool
	// ShowReasoning prints the models reasoning (thinking) text in the job
	// log, next to its answers and the tool calls.
	ShowReasoning bool

	// PR creates and merges the pull request (default repohost.CreateAndMerge).
	PR func(context.Context, repohost.Options) (int, error)

	// CmdTimeout bounds setup.sh, the build and the tests (default 300s,
	// AGENT_CMD_TIMEOUT). HeartbeatInterval overrides the heartbeat period
	// (default min(60s, agent_max_timeout/3)).
	CmdTimeout        time.Duration
	HeartbeatInterval time.Duration

	// RepoMode is "gbfs", "clone" or "" (gbfs when SharedRepoPath exists).
	// SharedRepoPath is the orchestrator's shared clone (default /shared_repo).
	// Mounter mounts the staging view (default: the gbfs binary).
	RepoMode       string
	SharedRepoPath string
	Mounter        Mounter
	MountTimeout   time.Duration // wait for <repo>/.git after mounting (default 10s)
	RepoAPIBase    string        // override the repository host's API root (GitHub Enterprise, tests)
	SkipAptUpdate  bool          // don't run apt-get update during setup (tests)
}

// Outcome is the job result reported to the orchestrator as "finish".
type Outcome struct {
	Status            string // "success" or "error"
	Branch            string
	Error             string
	MaxRetriesReached bool
	Result            string // the coordinator's last stage summary
	// Tester-pipeline fields (populated by runTesterPipeline). They are
	// ignored on the agent pipeline; the orchestrator reads them from the
	// terminal "finish" frame to render the test verdict in the web-UI.
	Verdict     string `json:"verdict,omitempty"`
	Summary     string `json:"summary,omitempty"`
	PassedTests string `json:"passed_tests,omitempty"`
}

// retriesError marks failures that must not be retried by the orchestrator
// (finish.maxRetriesReached).
type retriesError struct{ msg string }

func (e *retriesError) Error() string { return e.msg }

func maxRetries(format string, args ...any) error {
	return &retriesError{msg: "Max retries reached: " + fmt.Sprintf(format, args...)}
}

// Job is one coding job.
type Job struct {
	cfg  Config
	opts Options
	out  io.Writer

	outMu            sync.Mutex // whole lines from parallel agents
	gitMu            sync.Mutex // checkpoint vs. finish
	repoReady        bool
	baselineInScope  bool   // setup verdict IN_SCOPE_FAILURE: the baseline build/test failures are part of the job
	branch           string // work branch
	checkpointBranch string

	inboxMu  sync.Mutex
	inbox    []string // messages for the coordinator (WebSocket "message")
	userMsgs []string // inbox messages the coordinator has read (under inboxMu)

	wf           *Workflow    // the steps of the job (workflow.go); nil = invalid (wfErr)
	wfErr        error        // the handshake workflow failed validation
	pipe         *pipeState   // coordinator stage in progress (pipeline.go)
	pendingBrief string       // job brief, sent with the first stage turn
	brief        string       // the job brief (repeated after a stage reset)
	recaps       []stageRecap // finished coordinator stages (stagerecap.go)
	recapSeen    int          // subagents already listed in a recap
	attempt      int          // current round of the loop (stage events)
	emptyProject bool         // setup found no project files (coordinator brief)
	tester       testerState  // the tester workflow's plan and verdict

	subagents  *workers.Manager
	tel        *telemetry                                      // plan / usage / context events
	installRun func(ctx context.Context, argv []string) result // install_tool runner (tests); nil = runArgvBounded
}

// New prepares a job; Run executes it.
func New(cfg Config, opts Options) *Job {
	if opts.Pipeline == "" {
		opts.Pipeline = "agent"
	}
	// The tester workflow's files; any workflow kind may use them.
	if opts.VerdictsDir == "" {
		opts.VerdictsDir = "/tmp/verdicts"
	}
	if opts.FinalVerdictPath == "" {
		opts.FinalVerdictPath = "/tmp/verdict.json"
	}
	if opts.RepoPath == "" {
		opts.RepoPath = "/repo"
	}
	if opts.StoryPath == "" {
		opts.StoryPath = "/tmp/story.md"
	}
	if opts.PlanPath == "" {
		opts.PlanPath = "/tmp/IMPLEMENTATION_PLAN.md"
	}
	if opts.ReviewPath == "" {
		opts.ReviewPath = "/root/REVIEW.json"
	}
	if opts.VerdictPath == "" {
		opts.VerdictPath = "/tmp/VERDICT"
	}
	if opts.DataPath == "" {
		opts.DataPath = "/data"
	}
	if opts.MaxRetries <= 0 {
		opts.MaxRetries = 3
	}
	if opts.CoordinatorMaxSteps <= 0 {
		opts.CoordinatorMaxSteps = 200
	}
	if opts.SubagentMaxSteps <= 0 {
		opts.SubagentMaxSteps = 150
	}
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.CmdTimeout <= 0 {
		opts.CmdTimeout = defaultCmdTimeout
	}
	if opts.SharedRepoPath == "" {
		opts.SharedRepoPath = "/shared_repo"
	}
	if opts.PR == nil {
		opts.PR = repohost.CreateAndMerge
	}
	if opts.JobID == "" {
		opts.JobID = "0"
	}
	if opts.TokenLog == nil {
		opts.TokenLog, _ = tokenlog.Open("")
	}
	if cfg.StagingBranch == "" {
		// The tester handshake (legacy protocol) names the branch to
		// test repo_branch and sends no staging_branch.
		cfg.StagingBranch = cfg.RepoBranch
	}
	if cfg.StagingBranch == "" {
		cfg.StagingBranch = "staging"
	}
	if cfg.RepoHost == "" {
		cfg.RepoHost = "github"
	}
	var secrets []string
	if len(cfg.RepoPAT) >= 6 {
		secrets = append(secrets, cfg.RepoPAT)
	}
	wf, wfErr := loadWorkflow(cfg, opts.Pipeline)
	return &Job{cfg: cfg, opts: opts, out: redactWriter{w: opts.Out, secrets: secrets}, checkpointBranch: "feature-" + opts.JobID, tel: newTelemetry(opts.Bus),
		pipe: &pipeState{planPath: opts.PlanPath}, wf: wf, wfErr: wfErr}
}

func (j *Job) logf(format string, args ...any) {
	j.outMu.Lock()
	defer j.outMu.Unlock()
	fmt.Fprintf(j.out, format+"\n", args...)
}

// stage reports a pipeline stage (attempt/max are omitted when 0).
func (j *Job) stage(name string, attempt, max int) {
	data := map[string]any{"stage": name}
	if attempt > 0 {
		data["attempt"] = attempt
		data["max_retries"] = max
	}
	j.opts.Bus.Publish(events.Stage, data)
	j.logf("\n=== %s ===", strings.ToUpper(name))
}

// Send queues a message for the coordinator; it is read before its next step.
func (j *Job) Send(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	j.inboxMu.Lock()
	j.inbox = append(j.inbox, msg)
	j.inboxMu.Unlock()
}

func (j *Job) takeInbox() []string {
	j.inboxMu.Lock()
	defer j.inboxMu.Unlock()
	in := j.inbox
	j.inbox = nil
	j.userMsgs = append(j.userMsgs, in...) // kept for the stage recap (stagerecap.go)
	return in
}

// local reports whether the job works on REPO_PATH as is (no repo_url: no
// clone, no push, no pull request), e.g. when used as a plain coding agent.
func (j *Job) local() bool { return strings.TrimSpace(j.cfg.RepoURL) == "" }

// Run executes the job to completion.
func (j *Job) Run(ctx context.Context) Outcome {
	result, outcome, err := j.execute(ctx)
	j.logTokenReport()
	if err != nil {
		j.logf("Fatal error: %v", redact(err.Error()))
		var re *retriesError
		outcome.Status = "error"
		outcome.Error = redact(err.Error())
		outcome.Result = result
		outcome.MaxRetriesReached = errors.As(err, &re)
		return outcome
	}
	j.logf("Workflow completed successfully.")
	branch := j.branch
	outcome.Status = "success"
	outcome.Branch = branch
	outcome.Result = result
	return outcome
}

func (j *Job) execute(ctx context.Context) (string, Outcome, error) {
	if j.wfErr != nil {
		return "", Outcome{}, j.wfErr
	}
	if j.wf.Kind != kindFor(j.opts.Pipeline) {
		j.logf("Warning: the handshake workflow %s is a %s workflow, but this container was started for %s jobs (JOB_KIND / AGENT_PIPELINE).",
			j.wf.Name, j.wf.Kind, kindFor(j.opts.Pipeline))
	}
	j.logf("Workflow: %s (%s)", j.wf.Name, j.wf.Kind)
	if j.modelFor("coordinator") == "" {
		return "", Outcome{}, errors.New("no model configured: set AGENT_MODEL or send execution_model in the handshake")
	}
	if j.opts.LLM == nil {
		return "", Outcome{}, errors.New("no LLM client factory")
	}
	if j.opts.SkillsDir == "" {
		j.opts.SkillsDir = resolveSkillsDir()
	}
	if j.opts.SkillsDir != "" {
		j.logf("Skill library: %s", j.opts.SkillsDir)
	} else {
		j.logf("No skill library found (/SKILLS, ../../data/SKILLS, ./data/SKILLS, ./prompts/SKILLS).")
	}
	_ = os.Remove(j.opts.ReviewPath)
	if j.cfg.Story != "" {
		if err := os.WriteFile(j.opts.StoryPath, []byte(j.cfg.Story), 0o644); err != nil {
			j.logf("Failed to write the story to %s: %v", j.opts.StoryPath, err)
		}
	}

	return j.runWorkflow(ctx)
}

type review struct {
	Verdict            string   `json:"verdict"`
	Findings           string   `json:"findings"`
	RepairHint         string   `json:"repair_hint"`
	FailedRequirements []string `json:"failed_requirements"`
}

func readReview(path string) (review, error) {
	var v review
	b, err := os.ReadFile(path)
	if err != nil {
		return v, err
	}
	err = json.Unmarshal(b, &v)
	return v, err
}

// modelFor picks the model of a role: the RoleModel override, else the
// handshake model of the role's workflow phase (blueprint:
// blueprint_model, review: review_model, documentation:
// documentation_model, execution: execution_model), falling back to the execution model and then
// AGENT_MODEL.
func (j *Job) modelFor(role string) string {
	if j.opts.RoleModel != nil {
		if m := strings.TrimSpace(j.opts.RoleModel(role)); m != "" {
			return m
		}
	}
	m := ""
	switch j.role(role).PhaseName() {
	case "blueprint":
		m = j.cfg.BlueprintModel
	case "review":
		m = j.cfg.ReviewModel
	case "documentation":
		m = j.cfg.DocumentationModel
	}
	if strings.TrimSpace(m) == "" {
		m = j.cfg.ExecutionModel
	}
	m = strings.TrimSpace(m)
	if m == "" {
		return j.opts.DefaultModel
	}
	if p := j.opts.Provider; p != "" {
		m = strings.TrimPrefix(m, p+"/")
	}
	return m
}

// Checkpoint commits and pushes the current work to feature-<job id> so a
// retried job can resume from it (orchestrator "checkpoint" message).
func (j *Job) Checkpoint(ctx context.Context) error {
	j.gitMu.Lock()
	defer j.gitMu.Unlock()
	if !j.repoReady || j.local() {
		j.logf("Checkpoint requested before the repository was ready; nothing to commit.")
		return nil
	}
	j.logf("Checkpoint requested — committing current work...")
	j.git(ctx, "add", "-A")
	if r := j.git(ctx, "commit", "--allow-empty", "--no-verify", "-m", "wip: checkpoint "+time.Now().UTC().Format(time.RFC3339)); !r.ok() {
		return fmt.Errorf("checkpoint commit failed (exit %d)", r.Code)
	}
	if r := j.git(ctx, "push", "--force", "origin", "HEAD:refs/heads/"+j.checkpointBranch); !r.ok() {
		return fmt.Errorf("checkpoint push failed (exit %d)", r.Code)
	}
	j.logf("Checkpoint committed to origin/%s.", j.checkpointBranch)
	return nil
}

// stopSubagents cancels subagents the coordinator left running at the end
// of a stage and waits briefly for them to stop, so the next stage, the
// build and the commit see a quiet tree.
func (j *Job) stopSubagents() {
	m := j.subagents
	if m == nil || m.Active() == 0 {
		return
	}
	j.logf("Stopping %d subagent(s) still running at the end of the stage.", m.Active())
	for _, s := range m.List() {
		if s.State == workers.Running || s.State == workers.Queued {
			_ = m.Cancel(s.ID)
		}
	}
	deadline := time.Now().Add(60 * time.Second)
	for m.Active() > 0 && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	m.Drain()
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// tail keeps the end of long command output (errors are usually last).
func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// repoFiles lists the top-level entries of the repository that count as
// project content.
func repoFiles(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		switch e.Name() {
		case ".git", ".gitkeep", ".openvelo":
			continue
		}
		out = append(out, e.Name())
	}
	return out
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func (j *Job) repo(parts ...string) string {
	return filepath.Join(append([]string{j.opts.RepoPath}, parts...)...)
}
