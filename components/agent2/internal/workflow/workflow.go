// Package workflow holds the declarative part of an agent job: the schema
// of a workflow definition (YAML), its structural validation, the registry
// of the names a workflow may use (builtins, conditions, outcomes, phases,
// …, exported as schema.json for the web-ui's editor and validator) and the
// embedded system workflows (workflows/coder.yaml, workflows/tester.yaml,
// byte-identical copies of components/web-ui/workflows/*.yaml).
//
// A workflow is a list of steps:
//   - builtin:     a Go step of the job package (setup, build_test, push, …)
//   - coordinator: one stage of the persistent coordinator, which spawns
//     subagents of the step's roles and ends the stage with complete_stage
//   - agent:       one fresh task agent of a role, run on the role's prompt
//     plus the step's task
//   - run:         a harness command (bash in the repository)
//
// After a step its routes are checked in order; the first whose condition
// holds sets the failure carried into the next stages (failure), logs a
// line (log) and picks the next step. Without a match the job goes to the
// step's next, else to the following step; "end" ends the workflow. The LLM
// never picks the next step: conditions are Go gates.
//
// Strings are rendered with the prompt placeholders ({{PLAN_PATH}}, …) plus,
// in routes, {{SUMMARY}} (the coordinator's complete_stage summary),
// {{DETAIL}} (the detail of the condition that matched), {{FAILURE}},
// {{ATTEMPT}} and {{MAX}} and, in require errors, {{ARTIFACT}} (the
// condition's path) and {{DETAIL}}.
package workflow

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed workflows/*.yaml
var workflowFS embed.FS

// Workflow is one parsed workflow definition.
type Workflow struct {
	// Name is the workflow's slug (NameRe).
	Name string `yaml:"name"`
	// Kind is the job kind: coder (a repository change pushed as a pull
	// request) or tester (a test run reported as a verdict). It decides the
	// builtins the workflow may use, its finish fields and the container
	// the orchestrator sets up.
	Kind        string `yaml:"kind"`
	Description string `yaml:"description"`
	// Outcome names the Go reporter of the finish fields ("" = the kind's
	// default: tester for kind tester, none for coder).
	Outcome   string              `yaml:"outcome"`
	Roles     map[string]Role     `yaml:"roles"`
	Artifacts map[string]Artifact `yaml:"artifacts"`
	// Exhausted is the error when an attempt step runs more than
	// MaxRetries times (finish.maxRetriesReached).
	Exhausted string `yaml:"exhausted"`
	Steps     []Step `yaml:"steps"`
}

// Role is an agent role of a workflow: its LLM phase, instructions and tool
// permissions. Paths are rendered with the prompt placeholders.
type Role struct {
	// Phase picks the role's LLM endpoint, handshake model and context
	// window: blueprint, execution (default), review or documentation.
	Phase string `yaml:"phase"`
	// PromptText is the role's instructions (rendered with the
	// placeholders): a subagent's intro, or the task of a harness agent
	// (setup, testprep, agent steps, the tester builtins).
	PromptText string `yaml:"prompt_text"`
	// Note is appended to a subagent's rendered prompt.
	Note string `yaml:"note"`
	// Intro is put, unrendered, in front of a task agent's rendered prompt.
	Intro string `yaml:"intro"`
	// Tools is "full" (default: shell and every native tool) or
	// "read_only" (read tools plus the write tools behind Write).
	Tools string `yaml:"tools"`
	// Write confines the file write tools (bash is not confined). Empty: a
	// full role writes the repository, /tmp and the data volume, a
	// read-only role writes nothing.
	Write []WriteRule `yaml:"write"`
	// MCPDeny are regular expressions of MCP tool names the role does not
	// get (on top of AGENT_MCP_DENY).
	MCPDeny []string `yaml:"mcp_deny"`
	// SerialTools runs the role's tool calls one at a time (e.g. a single
	// shared X display).
	SerialTools bool `yaml:"serial_tools"`
	// MaxSteps bounds the role's agent loop (0 = the job's default; the
	// AGENT_TESTER_*_MAX_STEPS operator overrides win in tester workflows).
	MaxSteps int `yaml:"max_steps"`

	// MCPDenyRE are the compiled MCPDeny expressions.
	MCPDenyRE []*regexp.Regexp `yaml:"-"`
}

// WriteRule allows writing one file or a directory tree, optionally only
// during some coordinator stages.
type WriteRule struct {
	File   string   `yaml:"file"`
	Under  string   `yaml:"under"`
	Stages []string `yaml:"stages"`
}

// PhaseName is the role's phase ("execution" when unset).
func (r Role) PhaseName() string {
	if r.Phase == "" {
		return "execution"
	}
	return r.Phase
}

// ReadOnly reports whether the role gets the read-only tool set.
func (r Role) ReadOnly() bool { return r.Tools == "read_only" }

// HasPrompt reports whether the role has instructions.
func (r Role) HasPrompt() bool { return strings.TrimSpace(r.PromptText) != "" }

// Artifact is a named file the steps and conditions refer to.
type Artifact struct {
	Path  string `yaml:"path"`
	Label string `yaml:"label"` // shown in the coordinator's stage turn
}

// Step is one step of a workflow; exactly one of Builtin, Coordinator,
// Agent and Run is set.
type Step struct {
	ID          string           `yaml:"id"`
	Builtin     string           `yaml:"builtin"`
	Coordinator *CoordinatorStep `yaml:"coordinator"`
	Agent       *AgentStep       `yaml:"agent"`
	// Run is a harness command (bash, in the repository, bounded by
	// AGENT_CMD_TIMEOUT), rendered with the placeholders; a non-zero exit
	// is "failed" with the output tail as the detail.
	Run string `yaml:"run"`
	// Attempt starts a new round of the loop each time the step runs.
	Attempt bool `yaml:"attempt"`
	// Progress is the stage event: "" = the loop's attempt/MaxRetries,
	// "first" = 1/MaxRetries, "once" = 1/1, "none" = no event (the builtin
	// reports its own stages).
	Progress string `yaml:"progress"`
	// Local is "" (run), "skip" (not without a repository) or "only" (only
	// without one).
	Local  string   `yaml:"local"`
	Before []string `yaml:"before"` // actions before the step: "remove:<artifact>"
	Routes []Route  `yaml:"routes"`
	Next   string   `yaml:"next"`
}

// Type is the step's type: builtin, coordinator, agent or run ("" = none).
func (s Step) Type() string {
	switch {
	case s.Builtin != "":
		return "builtin"
	case s.Coordinator != nil:
		return "coordinator"
	case s.Agent != nil:
		return "agent"
	case s.Run != "":
		return "run"
	}
	return ""
}

// CoordinatorStep configures a coordinator stage.
type CoordinatorStep struct {
	Roles     []string `yaml:"roles"`     // subagent roles allowed in the stage
	Goal      string   `yaml:"goal"`      // the stage turn's goal
	Artifacts []string `yaml:"artifacts"` // listed in the stage turn
	// PassFailure puts the previous round's failure into the stage turn.
	PassFailure bool `yaml:"pass_failure"`
	// Require is checked when the coordinator completes the stage with
	// outcome done: the first rule whose condition holds rejects the call.
	Require []Rule `yaml:"require"`
}

// AgentStep runs one fresh task agent of a role: the role's intro and
// prompt, then the step's task (rendered). The agent's last answer is the
// step's report; Retries reruns it while its require rules fail.
type AgentStep struct {
	Role    string `yaml:"role"`
	Task    string `yaml:"task"`
	Require []Rule `yaml:"require"`
	Retries int    `yaml:"retries"`
}

// Rule is a condition with an error (require).
type Rule struct {
	If    string `yaml:"if"`
	Error string `yaml:"error"`
}

// Route is a conditional transition after a step.
type Route struct {
	If      string `yaml:"if"`
	Failure string `yaml:"failure"`
	Log     string `yaml:"log"`
	Next    string `yaml:"next"`
}

// End is the next step that ends the workflow.
const End = "end"

// NameRe is a workflow name.
var NameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// IDRe is a step id, a role name or an artifact name.
var IDRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// Error is a workflow that failed validation: every problem found.
type Error struct{ Problems []string }

func (e *Error) Error() string {
	if len(e.Problems) == 1 {
		return "invalid workflow: " + e.Problems[0]
	}
	return "invalid workflow:\n- " + strings.Join(e.Problems, "\n- ")
}

// Problems returns the validation problems of err (one entry for any other
// error).
func Problems(err error) []string {
	if err == nil {
		return nil
	}
	var we *Error
	if errors.As(err, &we) {
		return we.Problems
	}
	return []string{err.Error()}
}

// unknownExt matches yaml.v3's error for an unknown "x-…" key: editor data
// (x-layout, …) that the agent ignores.
var unknownExt = regexp.MustCompile(`^line \d+: field x-[^ ]* not found in type `)

// Parse parses a workflow definition and validates it. Keys starting with
// "x-" are ignored at any level; other unknown keys are errors. A
// validation failure is an *Error with every problem found.
func Parse(b []byte) (*Workflow, error) {
	var wf Workflow
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&wf); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, &Error{Problems: []string{"the workflow is empty"}}
		}
		var te *yaml.TypeError
		if !errors.As(err, &te) {
			return nil, &Error{Problems: []string{strings.TrimPrefix(err.Error(), "yaml: ")}}
		}
		var problems []string
		for _, e := range te.Errors {
			if !unknownExt.MatchString(e) {
				problems = append(problems, e)
			}
		}
		if len(problems) > 0 {
			return nil, &Error{Problems: problems}
		}
	}
	if problems := wf.validate(); len(problems) > 0 {
		return nil, &Error{Problems: problems}
	}
	return &wf, nil
}

// Validate parses and validates a workflow definition and returns its
// problems (nil = valid).
func Validate(b []byte) []string {
	_, err := Parse(b)
	return Problems(err)
}

// Default returns the embedded system workflow of a job kind (the
// workflow named like the kind).
func Default(kind string) *Workflow {
	b, err := workflowFS.ReadFile("workflows/" + kind + ".yaml")
	if err != nil {
		return nil
	}
	wf, err := Parse(b)
	if err != nil {
		panic(fmt.Sprintf("workflows/%s.yaml: %v", kind, err)) // embedded at build time
	}
	return wf
}

// Source returns the YAML of an embedded system workflow (nil = none).
func Source(name string) []byte {
	b, err := workflowFS.ReadFile("workflows/" + name + ".yaml")
	if err != nil {
		return nil
	}
	return b
}

// EffectiveOutcome is the workflow's outcome reporter: Outcome, else the
// kind's default.
func (wf *Workflow) EffectiveOutcome() string {
	if wf.Outcome != "" {
		return wf.Outcome
	}
	if k, ok := kindSpec(wf.Kind); ok {
		return k.Outcome
	}
	return ""
}

// Role returns a role of the workflow; an undeclared role (or a nil
// workflow) gets the defaults: execution phase, full tools, no prompt.
func (wf *Workflow) Role(name string) Role {
	if wf == nil {
		return Role{}
	}
	return wf.Roles[name]
}

// Step returns the step with id (nil = none).
func (wf *Workflow) Step(id string) *Step {
	if wf == nil {
		return nil
	}
	for i := range wf.Steps {
		if wf.Steps[i].ID == id {
			return &wf.Steps[i]
		}
	}
	return nil
}

// Index returns the position of the step with id (len(Steps) = unknown).
func (wf *Workflow) Index(id string) int {
	for i := range wf.Steps {
		if wf.Steps[i].ID == id {
			return i
		}
	}
	return len(wf.Steps)
}

// CoordinatorStages lists the coordinator stages in workflow order
// (complete_stage's enum).
func (wf *Workflow) CoordinatorStages() []string {
	var out []string
	for _, s := range wf.Steps {
		if s.Coordinator != nil {
			out = append(out, s.ID)
		}
	}
	return out
}

// SpawnRoles lists the roles of the coordinator stages in workflow order
// (subagent_spawn's enum).
func (wf *Workflow) SpawnRoles() []string {
	var out []string
	for _, s := range wf.Steps {
		if s.Coordinator == nil {
			continue
		}
		for _, r := range s.Coordinator.Roles {
			if !contains(out, r) {
				out = append(out, r)
			}
		}
	}
	return out
}

// Cond is a parsed route or require condition: "[!]name[:artifact[:arg]]".
type Cond struct {
	Neg            bool
	Name, Art, Arg string
}

// ParseCond parses a condition.
func ParseCond(s string) Cond {
	var c Cond
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "!") {
		c.Neg, s = true, strings.TrimSpace(s[1:])
	}
	parts := strings.SplitN(s, ":", 3)
	c.Name = parts[0]
	if len(parts) > 1 {
		c.Art = parts[1]
	}
	if len(parts) > 2 {
		c.Arg = parts[2]
	}
	return c
}

// validate checks the structure and the names of the workflow and returns
// every problem found.
func (wf *Workflow) validate() []string {
	var p problems
	switch {
	case wf.Name == "":
		p.add("name: required")
	case !NameRe.MatchString(wf.Name):
		p.add("name: %q is not a valid name (%s)", wf.Name, NameRe)
	}
	kind, kindOK := kindSpec(wf.Kind)
	switch {
	case wf.Kind == "":
		p.add("kind: required (one of %s)", strings.Join(Kinds(), ", "))
	case !kindOK:
		p.add("kind: unknown kind %q (one of %s)", wf.Kind, strings.Join(Kinds(), ", "))
	}
	if wf.Outcome != "" {
		o, ok := outcomeSpec(wf.Outcome)
		switch {
		case !ok:
			p.add("outcome: unknown outcome %q (one of %s)", wf.Outcome, strings.Join(outcomeNames(), ", "))
		case kindOK && !contains(o.Kinds, wf.Kind):
			p.add("outcome: %q is not available in a %s workflow (kinds: %s)", wf.Outcome, wf.Kind, strings.Join(o.Kinds, ", "))
		}
	}
	if kindOK && kind.Outcome != "" && wf.EffectiveOutcome() != kind.Outcome {
		p.add("outcome: a %s workflow reports the %s outcome", wf.Kind, kind.Outcome)
	}

	for _, name := range sortedKeys(wf.Artifacts) {
		a := wf.Artifacts[name]
		if !IDRe.MatchString(name) {
			p.add("artifacts.%s: invalid artifact name (%s)", name, IDRe)
		}
		if strings.TrimSpace(a.Path) == "" {
			p.add("artifacts.%s: path is required", name)
		}
	}
	for _, name := range sortedKeys(wf.Roles) {
		r := wf.Roles[name]
		wf.validateRole(&p, name, &r)
		wf.Roles[name] = r
	}

	if len(wf.Steps) == 0 {
		p.add("steps: the workflow has no steps")
	}
	ids := map[string]bool{End: true}
	for i, s := range wf.Steps {
		at := stepAt(i, s)
		switch {
		case s.ID == "":
			p.add("%s: id is required", at)
		case s.ID == End:
			p.add("%s: the id %q is reserved (it ends the workflow)", at, End)
		case ids[s.ID]:
			p.add("%s: duplicate step id %q", at, s.ID)
		case !IDRe.MatchString(s.ID):
			p.add("%s: invalid step id (%s)", at, IDRe)
		}
		ids[s.ID] = true
	}
	for i, s := range wf.Steps {
		wf.validateStep(&p, stepAt(i, s), s, ids)
	}
	if kindOK {
		for _, b := range kind.RequiredBuiltins {
			found := false
			for _, s := range wf.Steps {
				found = found || s.Builtin == b
			}
			if !found {
				p.add("steps: a %s workflow needs a builtin %s step", wf.Kind, b)
			}
		}
	}
	return p
}

func stepAt(i int, s Step) string {
	if s.ID == "" {
		return fmt.Sprintf("steps[%d]", i)
	}
	return fmt.Sprintf("steps[%d] (%s)", i, s.ID)
}

func (wf *Workflow) validateStep(p *problems, at string, s Step, ids map[string]bool) {
	n := 0
	for _, set := range []bool{s.Builtin != "", s.Coordinator != nil, s.Agent != nil, strings.TrimSpace(s.Run) != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		p.add("%s: needs exactly one step type (%s)", at, strings.Join(StepTypes, ", "))
	}
	if !contains(ProgressModes, s.Progress) {
		p.add("%s: unknown progress %q (one of %s)", at, s.Progress, quoteList(ProgressModes))
	}
	if !contains(LocalModes, s.Local) {
		p.add("%s: unknown local %q (one of %s)", at, s.Local, quoteList(LocalModes))
	}
	if s.Attempt && strings.TrimSpace(wf.Exhausted) == "" {
		p.add("%s: an attempt step needs the workflow's exhausted message", at)
	}
	for _, a := range s.Before {
		verb, name, _ := strings.Cut(a, ":")
		if !contains(Actions, verb) {
			p.add("%s: before: unknown action %q (remove:<artifact>)", at, a)
		} else if _, ok := wf.Artifacts[name]; !ok {
			p.add("%s: before: %q: unknown artifact %q", at, a, name)
		}
	}
	if s.Next != "" && !ids[s.Next] {
		p.add("%s: next: unknown step %q", at, s.Next)
	}
	for i, r := range s.Routes {
		rat := fmt.Sprintf("%s: routes[%d]", at, i)
		if strings.TrimSpace(r.If) == "" {
			p.add("%s: if is required", rat)
		} else {
			wf.validateCond(p, rat, r.If)
		}
		switch {
		case r.Next == "":
			p.add("%s: next is required (a step id or %q)", rat, End)
		case !ids[r.Next]:
			p.add("%s: next: unknown step %q", rat, r.Next)
		}
	}

	if s.Builtin != "" {
		b, ok := builtinSpec(s.Builtin)
		switch {
		case !ok:
			p.add("%s: unknown builtin %q (one of %s)", at, s.Builtin, strings.Join(builtinNames(), ", "))
		default:
			if wf.Kind != "" && !contains(b.Kinds, wf.Kind) {
				p.add("%s: builtin %s is not available in a %s workflow (kinds: %s)", at, s.Builtin, wf.Kind, strings.Join(b.Kinds, ", "))
			}
			for _, r := range b.Roles {
				wf.needRole(p, fmt.Sprintf("%s: builtin %s", at, s.Builtin), r, true)
			}
		}
	}
	if c := s.Coordinator; c != nil {
		if len(c.Roles) == 0 {
			p.add("%s: coordinator.roles: a coordinator stage needs at least one subagent role", at)
		}
		wf.needRole(p, at+": coordinator", "coordinator", false)
		for _, r := range c.Roles {
			if r == "coordinator" {
				p.add("%s: coordinator.roles: the coordinator is not a subagent role", at)
				continue
			}
			wf.needRole(p, at+": coordinator.roles", r, false)
		}
		for _, a := range c.Artifacts {
			if _, ok := wf.Artifacts[a]; !ok {
				p.add("%s: coordinator.artifacts: unknown artifact %q", at, a)
			}
		}
		wf.validateRules(p, at+": coordinator.require", c.Require)
	}
	if a := s.Agent; a != nil {
		if a.Role == "" {
			p.add("%s: agent.role is required", at)
		} else {
			wf.needRole(p, at+": agent.role", a.Role, true)
		}
		if a.Retries < 0 {
			p.add("%s: agent.retries must not be negative", at)
		}
		wf.validateRules(p, at+": agent.require", a.Require)
	}
}

func (wf *Workflow) validateRules(p *problems, at string, rules []Rule) {
	for i, r := range rules {
		rat := fmt.Sprintf("%s[%d]", at, i)
		if strings.TrimSpace(r.If) == "" {
			p.add("%s: if is required", rat)
		} else {
			wf.validateCond(p, rat, r.If)
		}
		if strings.TrimSpace(r.Error) == "" {
			p.add("%s: error is required", rat)
		}
	}
}

func (wf *Workflow) validateCond(p *problems, at, s string) {
	c := ParseCond(s)
	spec, ok := conditionSpec(c.Name)
	switch {
	case !ok:
		p.add("%s: unknown condition %q (one of %s)", at, c.Name, strings.Join(conditionNames(), ", "))
		return
	case spec.Artifact && c.Art == "":
		p.add("%s: condition %s needs an artifact (%s)", at, c.Name, spec.Syntax())
	case !spec.Artifact && c.Art != "":
		p.add("%s: condition %s takes no argument (%s)", at, c.Name, spec.Syntax())
	case spec.Arg && c.Arg == "":
		p.add("%s: condition %s needs a second argument (%s)", at, c.Name, spec.Syntax())
	case !spec.Arg && c.Arg != "":
		p.add("%s: condition %s takes no second argument (%s)", at, c.Name, spec.Syntax())
	}
	if spec.Artifact && c.Art != "" {
		if _, ok := wf.Artifacts[c.Art]; !ok {
			p.add("%s: condition %s: unknown artifact %q", at, c.Name, c.Art)
		}
	}
}

// validateRole checks a role and compiles its MCP deny list.
func (wf *Workflow) validateRole(p *problems, name string, r *Role) {
	at := "roles." + name
	if !IDRe.MatchString(name) {
		p.add("%s: invalid role name (%s)", at, IDRe)
	}
	if !contains(Phases, r.PhaseName()) {
		p.add("%s: unknown phase %q (one of %s)", at, r.Phase, strings.Join(Phases, ", "))
	}
	if r.Tools != "" && !contains(ToolModes, r.Tools) {
		p.add("%s: unknown tools %q (one of %s)", at, r.Tools, strings.Join(ToolModes, ", "))
	}
	if r.MaxSteps < 0 {
		p.add("%s: max_steps must not be negative", at)
	}
	for i, w := range r.Write {
		wat := fmt.Sprintf("%s.write[%d]", at, i)
		if (w.File == "") == (w.Under == "") {
			p.add("%s: needs exactly one of file and under", wat)
		}
		for _, st := range w.Stages {
			if s := wf.Step(st); s == nil || s.Coordinator == nil {
				p.add("%s: stages: %q is not a coordinator step", wat, st)
			}
		}
	}
	r.MCPDenyRE = nil
	for _, d := range r.MCPDeny {
		re, err := regexp.Compile(d)
		if err != nil {
			p.add("%s: mcp_deny %q: %v", at, d, err)
			continue
		}
		r.MCPDenyRE = append(r.MCPDenyRE, re)
	}
}

// needRole checks that the workflow declares role (with a prompt if prompt
// is set).
func (wf *Workflow) needRole(p *problems, at, role string, prompt bool) {
	r, ok := wf.Roles[role]
	switch {
	case !ok:
		p.add("%s: undeclared role %q", at, role)
	case prompt && !r.HasPrompt():
		p.add("%s: role %q needs a prompt_text", at, role)
	}
}

type problems []string

func (p *problems) add(format string, args ...any) {
	*p = append(*p, fmt.Sprintf(format, args...))
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func quoteList(list []string) string {
	q := make([]string, len(list))
	for i, s := range list {
		q[i] = fmt.Sprintf("%q", s)
	}
	return strings.Join(q, ", ")
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
