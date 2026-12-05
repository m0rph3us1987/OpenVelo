package workflow

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
)

// The registries below are every name a workflow may use. The job package
// implements them (a test checks that both sides agree) and schema.json
// exports them for the web-ui's validator and editor (a test checks that
// the file is current; regenerate it with UPDATE_SCHEMA=1 go test
// ./internal/workflow).

// SchemaVersion is bumped when the schema changes incompatibly.
const SchemaVersion = 1

// StepTypes are the step types (exactly one per step).
var StepTypes = []string{"builtin", "coordinator", "agent", "run"}

// Phases are the role phases (LLM endpoint, model and context window).
var Phases = []string{"blueprint", "execution", "review", "documentation"}

// ToolModes are the role tool sets.
var ToolModes = []string{"full", "read_only"}

// ProgressModes are a step's stage-event modes.
var ProgressModes = []string{"", "first", "once", "none"}

// LocalModes are a step's local-run modes.
var LocalModes = []string{"", "skip", "only"}

// Actions are the verbs of a step's before actions ("remove:<artifact>").
var Actions = []string{"remove"}

// KindSpec is a job kind.
type KindSpec struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Outcome is the kind's outcome reporter ("" = none).
	Outcome string `json:"outcome"`
	// RequiredBuiltins must each be a step of a workflow of the kind.
	RequiredBuiltins []string `json:"required_builtins"`
}

// BuiltinSpec is a Go step.
type BuiltinSpec struct {
	Name        string   `json:"name"`
	Kinds       []string `json:"kinds"`
	Roles       []string `json:"roles"` // roles the builtin runs (declared with a prompt_text)
	Description string   `json:"description"`
}

// ConditionSpec is a route/require condition: "[!]name[:artifact[:arg]]".
type ConditionSpec struct {
	Name        string `json:"name"`
	Artifact    bool   `json:"artifact"` // takes an artifact name
	Arg         bool   `json:"arg"`      // takes a second argument (after the artifact)
	Description string `json:"description"`
}

// Syntax is the condition's syntax.
func (c ConditionSpec) Syntax() string {
	s := c.Name
	if c.Artifact {
		s += ":<artifact>"
	}
	if c.Arg {
		s += ":<text>"
	}
	return s
}

// OutcomeSpec is a Go reporter of the finish fields.
type OutcomeSpec struct {
	Name        string   `json:"name"`
	Kinds       []string `json:"kinds"`
	Description string   `json:"description"`
}

// kinds are the job kinds.
var kinds = []KindSpec{
	{Name: "coder", Description: "implements a story in a repository and pushes it as a pull request", RequiredBuiltins: []string{"push"}},
	{Name: "tester", Description: "runs a test plan against the staged application and reports a verdict", Outcome: "tester",
		RequiredBuiltins: []string{"tester.plan", "tester.entries", "tester.verdict"}},
}

// Builtins are the Go steps.
var Builtins = []BuiltinSpec{
	{Name: "workdir", Kinds: []string{"coder", "tester"},
		Description: "local run (no repository): creates an empty git working directory"},
	{Name: "setup", Kinds: []string{"coder", "tester"}, Roles: []string{"setup"},
		Description: "clones the repository, checks out the staging branch and runs the baseline build/test; a setup agent diagnoses a failing baseline"},
	{Name: "build_test", Kinds: []string{"coder"}, Roles: []string{"testprep"},
		Description: "brings the checkout to the staged state with the test-prep agent, then runs the build and test commands; failed with the output tail as the detail"},
	{Name: "commit_docs", Kinds: []string{"coder"},
		Description: "commits docs/ in a separate commit"},
	{Name: "push", Kinds: []string{"coder"},
		Description: "commits the remaining changes and pushes the job branch (pull request)"},
	{Name: "tester.wipe", Kinds: []string{"tester"},
		Description: "removes the previous run's verdict files (verdicts dir, final verdict)"},
	{Name: "tester.plan", Kinds: []string{"tester"}, Roles: []string{"planner"},
		Description: "the test plan agent splits the test plan into entries (stage planning)"},
	{Name: "tester.entries", Kinds: []string{"tester"}, Roles: []string{"tester"},
		Description: "runs one fresh tester agent per entry (3 attempts each; entries passed in a previous run are skipped) (stage testing)"},
	{Name: "tester.verdict", Kinds: []string{"tester"}, Roles: []string{"verdict"},
		Description: "the verdict agent aggregates the entry verdicts into the final verdict"},
}

// Conditions are the route/require conditions; a "!" prefix negates.
var Conditions = []ConditionSpec{
	{Name: "blocked", Description: "the coordinator completed the stage with outcome blocked"},
	{Name: "failed", Description: "the step failed (build_test, run, agent require)"},
	{Name: "fresh", Artifact: true, Description: "the artifact was (re)written during the step and is not empty"},
	{Name: "exists", Artifact: true, Description: "the artifact exists"},
	{Name: "json", Artifact: true, Description: "the artifact is valid JSON (a missing file is not)"},
	{Name: "contains", Artifact: true, Arg: true, Description: "the artifact contains the text"},
	{Name: "review_failed", Artifact: true, Description: `the artifact is a review verdict with "verdict": "fail" (detail: the failure for the next round)`},
}

// Outcomes are the finish-field reporters.
var Outcomes = []OutcomeSpec{
	{Name: "tester", Kinds: []string{"tester"},
		Description: "reports verdict, summary and passed_tests (also when the run fails)"},
}

// Placeholders are rendered in prompts, role paths, goals, run commands and
// messages.
var Placeholders = []string{
	"STORY_TITLE", "STORY_CONTENT", "REPO_PATH", "SKILLS_PATH", "DATA_PATH",
	"PLAN_PATH", "NOTES_PATH", "REVIEW_PATH", "DOCS_PATH",
	"BUILD_CMD", "TEST_CMD", "STAGING_BRANCH", "CHECKPOINT_BRANCH",
	"TEST_PLAN", "VERDICTS_DIR", "VERDICT_PATH", "PASSED_TESTS",
}

// RolePlaceholders are rendered only in the prompts of some builtins (by
// builtin name); in the setup prompt VERDICT_PATH is the setup verdict file.
var RolePlaceholders = map[string][]string{
	"setup":          {"REPO_IS_EMPTY", "SETUP_SH_PATH", "BUILD_OUTPUT", "TEST_OUTPUT"},
	"tester.entries": {"ENTRY_INDEX", "ENTRY_TOTAL", "ENTRY_CONTENT"},
	"tester.verdict": {"PLAN_STATE", "ENTRIES_EXECUTED", "ENTRIES_TOTAL"},
}

// RoutePlaceholders are rendered in route failure/log messages.
var RoutePlaceholders = []string{"SUMMARY", "DETAIL", "FAILURE", "ATTEMPT", "MAX"}

// RequirePlaceholders are rendered in require errors.
var RequirePlaceholders = []string{"ARTIFACT", "DETAIL"}

// Kinds lists the job kinds.
func Kinds() []string {
	out := make([]string, len(kinds))
	for i, k := range kinds {
		out[i] = k.Name
	}
	return out
}

func kindSpec(name string) (KindSpec, bool) {
	for _, k := range kinds {
		if k.Name == name {
			return k, true
		}
	}
	return KindSpec{}, false
}

func builtinSpec(name string) (BuiltinSpec, bool) {
	for _, b := range Builtins {
		if b.Name == name {
			return b, true
		}
	}
	return BuiltinSpec{}, false
}

func conditionSpec(name string) (ConditionSpec, bool) {
	for _, c := range Conditions {
		if c.Name == name {
			return c, true
		}
	}
	return ConditionSpec{}, false
}

func outcomeSpec(name string) (OutcomeSpec, bool) {
	for _, o := range Outcomes {
		if o.Name == name {
			return o, true
		}
	}
	return OutcomeSpec{}, false
}

func builtinNames() []string {
	out := make([]string, len(Builtins))
	for i, b := range Builtins {
		out[i] = b.Name
	}
	return out
}

// BuiltinNames lists the builtin step names.
func BuiltinNames() []string { return builtinNames() }

func conditionNames() []string {
	out := make([]string, len(Conditions))
	for i, c := range Conditions {
		out[i] = c.Name
	}
	return out
}

// ConditionNames lists the condition names.
func ConditionNames() []string { return conditionNames() }

func outcomeNames() []string {
	out := make([]string, len(Outcomes))
	for i, o := range Outcomes {
		out[i] = o.Name
	}
	return out
}

// OutcomeNames lists the outcome reporters.
func OutcomeNames() []string { return outcomeNames() }

// Schema is the machine-readable registry (schema.json).
type Schema struct {
	Version     int    `json:"version"`
	Description string `json:"description"`
	NamePattern string `json:"name_pattern"`
	IDPattern   string `json:"id_pattern"`
	End         string `json:"end"`
	// ExtensionPrefix marks keys the agent ignores at any level (x-layout).
	ExtensionPrefix     string              `json:"extension_prefix"`
	Kinds               []KindSpec          `json:"kinds"`
	StepTypes           []string            `json:"step_types"`
	Phases              []string            `json:"phases"`
	DefaultPhase        string              `json:"default_phase"`
	Tools               []string            `json:"tools"`
	DefaultTools        string              `json:"default_tools"`
	Progress            []string            `json:"progress"`
	Local               []string            `json:"local"`
	Actions             []string            `json:"actions"`
	Builtins            []BuiltinSpec       `json:"builtins"`
	Conditions          []ConditionSpec     `json:"conditions"`
	Negation            string              `json:"negation"`
	Outcomes            []OutcomeSpec       `json:"outcomes"`
	Placeholders        []string            `json:"placeholders"`
	RolePlaceholders    map[string][]string `json:"builtin_placeholders"`
	RoutePlaceholders   []string            `json:"route_placeholders"`
	RequirePlaceholders []string            `json:"require_placeholders"`
	Fields              map[string][]string `json:"fields"`
}

// SchemaJSON renders the registries as schema.json.
func SchemaJSON() []byte {
	rp := map[string][]string{}
	for k, v := range RolePlaceholders {
		rp[k] = append([]string{}, v...)
		sort.Strings(rp[k])
	}
	builtins := make([]BuiltinSpec, len(Builtins))
	for i, b := range Builtins {
		if b.Roles == nil {
			b.Roles = []string{}
		}
		builtins[i] = b
	}
	s := Schema{
		Version:             SchemaVersion,
		Description:         "Registry of the agent2 workflow schema (generated from internal/workflow; do not edit by hand).",
		NamePattern:         NameRe.String(),
		IDPattern:           IDRe.String(),
		End:                 End,
		ExtensionPrefix:     "x-",
		Kinds:               kinds,
		StepTypes:           StepTypes,
		Phases:              Phases,
		DefaultPhase:        "execution",
		Tools:               ToolModes,
		DefaultTools:        "full",
		Progress:            ProgressModes,
		Local:               LocalModes,
		Actions:             Actions,
		Builtins:            builtins,
		Conditions:          Conditions,
		Negation:            "!",
		Outcomes:            Outcomes,
		Placeholders:        Placeholders,
		RolePlaceholders:    rp,
		RoutePlaceholders:   RoutePlaceholders,
		RequirePlaceholders: RequirePlaceholders,
		Fields: map[string][]string{
			"workflow":    yamlFields(Workflow{}),
			"role":        yamlFields(Role{}),
			"write_rule":  yamlFields(WriteRule{}),
			"artifact":    yamlFields(Artifact{}),
			"step":        yamlFields(Step{}),
			"coordinator": yamlFields(CoordinatorStep{}),
			"agent":       yamlFields(AgentStep{}),
			"rule":        yamlFields(Rule{}),
			"route":       yamlFields(Route{}),
		},
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		panic(err)
	}
	return append(b, '\n')
}

// yamlFields lists the YAML keys of a schema struct.
func yamlFields(v any) []string {
	t := reflect.TypeOf(v)
	var out []string
	for i := 0; i < t.NumField(); i++ {
		tag, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
		if tag != "" && tag != "-" {
			out = append(out, tag)
		}
	}
	return out
}
