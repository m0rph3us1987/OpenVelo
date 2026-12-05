package workflow

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSystemWorkflowsParse(t *testing.T) {
	for _, kind := range Kinds() {
		wf := Default(kind)
		if wf == nil {
			t.Fatalf("no embedded %s workflow", kind)
		}
		if wf.Name != kind || wf.Kind != kind {
			t.Errorf("%s: name %q kind %q", kind, wf.Name, wf.Kind)
		}
	}
	if got := Default("coder").CoordinatorStages(); strings.Join(got, ",") != "blueprinting,implementing,reviewing,documenting" {
		t.Errorf("coder stages = %v", got)
	}
	if got := Default("coder").SpawnRoles(); strings.Join(got, ",") != "planner,general,implementer,reviewer,documenter" {
		t.Errorf("coder spawn roles = %v", got)
	}
	if got := Default("tester").EffectiveOutcome(); got != "tester" {
		t.Errorf("tester outcome = %q", got)
	}
}

// The embedded workflows are byte-identical copies of the web-ui's system
// workflows (the web-ui seeds its database from them).
func TestEmbeddedMatchWebUI(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "web-ui", "workflows")
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("web-ui workflows not found: %v", err)
	}
	for _, kind := range Kinds() {
		want, err := os.ReadFile(filepath.Join(dir, kind+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(Source(kind), want) {
			t.Errorf("internal/workflow/workflows/%s.yaml differs from components/web-ui/workflows/%s.yaml: copy it", kind, kind)
		}
	}
}

func TestSchemaJSONCurrent(t *testing.T) {
	got := SchemaJSON()
	if os.Getenv("UPDATE_SCHEMA") != "" {
		if err := os.WriteFile("schema.json", got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("schema.json is stale: run UPDATE_SCHEMA=1 go test ./internal/workflow")
	}
}

const validWF = `
name: mini
kind: coder
x-layout: {blueprinting: {x: 1, y: 2}}
roles:
  coordinator: {}
  planner: {phase: blueprint, prompt_text: "plan {{PLAN_PATH}}", x-color: red}
artifacts:
  plan: {path: "{{PLAN_PATH}}"}
steps:
  - id: blueprinting
    coordinator: {roles: [planner], goal: plan it}
    routes:
      - {if: "!fresh:plan", next: blueprinting}
  - id: push
    builtin: push
`

func TestParseValidAndExtensions(t *testing.T) {
	wf, err := Parse([]byte(validWF))
	if err != nil {
		t.Fatal(err)
	}
	if wf.Role("planner").PhaseName() != "blueprint" || wf.Role("nope").PhaseName() != "execution" {
		t.Errorf("roles: %+v", wf.Roles)
	}
	if Validate([]byte(validWF)) != nil {
		t.Error("Validate reported problems for a valid workflow")
	}
}

func TestValidationErrors(t *testing.T) {
	cases := []struct {
		name, yaml string
		want       []string
	}{
		{"empty", "", []string{"the workflow is empty"}},
		{"syntax", "name: [", []string{"did not find expected"}},
		{"unknown field", "name: a\nkind: coder\nbogus: 1\nsteps: [{id: push, builtin: push}]", []string{"field bogus not found"}},
		{"name and kind", "name: Bad Name\nsteps: [{id: a, run: x}]", []string{`name: "Bad Name" is not a valid name`, "kind: required"}},
		{"unknown kind", "name: a\nkind: cad\nsteps: [{id: a, run: x}]", []string{`kind: unknown kind "cad"`}},
		{"no steps", "name: a\nkind: coder", []string{"steps: the workflow has no steps", "needs a builtin push step"}},
		{"duplicate and end", "name: a\nkind: coder\nsteps: [{id: push, builtin: push}, {id: push, run: x}, {id: end, run: y}]",
			[]string{`steps[1] (push): duplicate step id "push"`, `steps[2] (end): the id "end" is reserved`}},
		{"type count", "name: a\nkind: coder\nsteps: [{id: push, builtin: push, run: x}, {id: b}]",
			[]string{"steps[0] (push): needs exactly one step type", "steps[1] (b): needs exactly one step type"}},
		{"unknown builtin", "name: a\nkind: coder\nsteps: [{id: push, builtin: push}, {id: b, builtin: deploy}]",
			[]string{`steps[1] (b): unknown builtin "deploy" (one of workdir, setup,`}},
		{"kind mismatch", "name: a\nkind: coder\nsteps: [{id: push, builtin: push}, {id: w, builtin: tester.wipe}]",
			[]string{"builtin tester.wipe is not available in a coder workflow"}},
		{"tester requirements", "name: a\nkind: tester\noutcome: \"\"\nsteps: [{id: w, builtin: tester.wipe}]",
			[]string{"a tester workflow needs a builtin tester.plan step", "tester.entries", "tester.verdict"}},
		{"outcome kind", "name: a\nkind: coder\noutcome: tester\nsteps: [{id: push, builtin: push}]",
			[]string{`outcome: "tester" is not available in a coder workflow`}},
		{"dangling next", "name: a\nkind: coder\nsteps: [{id: push, builtin: push, next: nowhere, routes: [{if: failed, next: gone}, {if: failed}]}]",
			[]string{`next: unknown step "nowhere"`, `routes[0]: next: unknown step "gone"`, "routes[1]: next is required"}},
		{"conditions", "name: a\nkind: coder\nartifacts: {plan: {path: p}}\nsteps: [{id: push, builtin: push, routes: [{if: shiny, next: end}, {if: fresh, next: end}, {if: '!fresh:nope', next: end}, {if: 'blocked:plan', next: end}, {if: 'contains:plan', next: end}]}]",
			[]string{`routes[0]: unknown condition "shiny"`, "routes[1]: condition fresh needs an artifact", `routes[2]: condition fresh: unknown artifact "nope"`, "routes[3]: condition blocked takes no argument", "routes[4]: condition contains needs a second argument"}},
		{"undeclared roles", "name: a\nkind: coder\nsteps: [{id: s, builtin: setup}, {id: c, coordinator: {roles: [ghost]}}, {id: x, agent: {role: nobody}}, {id: push, builtin: push}]",
			[]string{`steps[0] (s): builtin setup: undeclared role "setup"`, `coordinator: undeclared role "coordinator"`, `coordinator.roles: undeclared role "ghost"`, `agent.role: undeclared role "nobody"`}},
		{"missing prompt", "name: a\nkind: coder\nroles: {setup: {}, helper: {note: hi}}\nsteps: [{id: s, builtin: setup}, {id: x, agent: {role: helper}}, {id: push, builtin: push}]",
			[]string{`builtin setup: role "setup" needs a prompt_text`, `agent.role: role "helper" needs a prompt_text`}},
		{"roles", "name: a\nkind: coder\nroles: {r: {phase: lunch, tools: some, max_steps: -1, mcp_deny: ['('], write: [{file: a, under: b}, {file: c, stages: [push]}]}}\nsteps: [{id: push, builtin: push}]",
			[]string{`roles.r: unknown phase "lunch"`, `roles.r: unknown tools "some"`, "roles.r: max_steps must not be negative", "roles.r: mcp_deny", "roles.r.write[0]: needs exactly one of file and under", `roles.r.write[1]: stages: "push" is not a coordinator step`}},
		{"step options", "name: a\nkind: coder\nsteps: [{id: push, builtin: push, attempt: true, progress: loud, local: maybe, before: ['remove:x', 'zap:y']}]",
			[]string{"an attempt step needs the workflow's exhausted message", `unknown progress "loud"`, `unknown local "maybe"`, `before: "remove:x": unknown artifact "x"`, `before: unknown action "zap:y"`}},
		{"require", "name: a\nkind: coder\nroles: {coordinator: {}, p: {}}\nsteps: [{id: c, coordinator: {roles: [p], require: [{if: blocked}, {error: e}]}}, {id: push, builtin: push}]",
			[]string{"coordinator.require[0]: error is required", "coordinator.require[1]: if is required"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Validate([]byte(c.yaml))
			all := strings.Join(got, "\n")
			for _, w := range c.want {
				if !strings.Contains(all, w) {
					t.Errorf("missing %q in:\n%s", w, all)
				}
			}
		})
	}
}
