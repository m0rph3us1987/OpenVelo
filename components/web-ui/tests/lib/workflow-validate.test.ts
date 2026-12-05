import { describe, it } from 'node:test';
import assert from 'node:assert';
import fs from 'fs';
import path from 'path';
import { validateWorkflowYaml, validateWorkflowStructure, parseCondition, formatCondition } from '@/lib/workflow-validate';

const ROOT = path.join(__dirname, '..', '..');

describe('workflow schema', () => {
  it('vendored workflow-schema.json matches agent2 schema.json', (t) => {
    const upstream = path.join(ROOT, '..', 'agent2', 'internal', 'workflow', 'schema.json');
    if (!fs.existsSync(upstream)) {
      t.skip('agent2 schema.json not found');
      return;
    }
    const vendored = fs.readFileSync(path.join(ROOT, 'src', 'lib', 'workflow-schema.json'), 'utf8');
    assert.strictEqual(vendored, fs.readFileSync(upstream, 'utf8'),
      'src/lib/workflow-schema.json is stale: copy components/agent2/internal/workflow/schema.json');
  });
});

describe('validateWorkflowYaml', () => {
  for (const name of ['coder', 'tester']) {
    it(`accepts the system ${name} workflow`, () => {
      const r = validateWorkflowYaml(fs.readFileSync(path.join(ROOT, 'workflows', `${name}.yaml`), 'utf8'));
      assert.deepStrictEqual(r.errors, []);
      assert.strictEqual(r.workflow!.name, name);
      assert.strictEqual(r.workflow!.kind, name);
    });
  }

  it('accepts a minimal workflow with x-* extension keys', () => {
    const yaml = `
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
`;
    assert.deepStrictEqual(validateWorkflowYaml(yaml).errors, []);
  });

  // Mirrors TestValidationErrors in components/agent2/internal/workflow/workflow_test.go.
  const cases: { name: string; yaml: string; want: string[] }[] = [
    { name: 'empty', yaml: '# nothing', want: ['the workflow is empty'] },
    { name: 'syntax', yaml: 'name: [', want: ['YAML parse error'] },
    { name: 'unknown field', yaml: 'name: a\nkind: coder\nbogus: 1\nsteps: [{id: push, builtin: push}]', want: ['field bogus not found'] },
    { name: 'wrong type', yaml: 'name: a\nkind: coder\nsteps: [{id: push, builtin: push, attempt: maybe, routes: x}]', want: ['steps[0].attempt: cannot decode', 'steps[0].routes: cannot decode'] },
    { name: 'name and kind', yaml: 'name: Bad Name\nsteps: [{id: a, run: x}]', want: ['name: "Bad Name" is not a valid name', 'kind: required'] },
    { name: 'unknown kind', yaml: 'name: a\nkind: cad\nsteps: [{id: a, run: x}]', want: ['kind: unknown kind "cad"'] },
    { name: 'no steps', yaml: 'name: a\nkind: coder', want: ['steps: the workflow has no steps', 'needs a builtin push step'] },
    {
      name: 'duplicate and end',
      yaml: 'name: a\nkind: coder\nsteps: [{id: push, builtin: push}, {id: push, run: x}, {id: end, run: y}]',
      want: ['steps[1] (push): duplicate step id "push"', 'steps[2] (end): the id "end" is reserved'],
    },
    {
      name: 'type count',
      yaml: 'name: a\nkind: coder\nsteps: [{id: push, builtin: push, run: x}, {id: b}]',
      want: ['steps[0] (push): needs exactly one step type', 'steps[1] (b): needs exactly one step type'],
    },
    {
      name: 'unknown builtin',
      yaml: 'name: a\nkind: coder\nsteps: [{id: push, builtin: push}, {id: b, builtin: deploy}]',
      want: ['steps[1] (b): unknown builtin "deploy" (one of workdir, setup,'],
    },
    {
      name: 'kind mismatch',
      yaml: 'name: a\nkind: coder\nsteps: [{id: push, builtin: push}, {id: w, builtin: tester.wipe}]',
      want: ['builtin tester.wipe is not available in a coder workflow'],
    },
    {
      name: 'tester requirements',
      yaml: 'name: a\nkind: tester\noutcome: ""\nsteps: [{id: w, builtin: tester.wipe}]',
      want: ['a tester workflow needs a builtin tester.plan step', 'tester.entries', 'tester.verdict'],
    },
    {
      name: 'outcome kind',
      yaml: 'name: a\nkind: coder\noutcome: tester\nsteps: [{id: push, builtin: push}]',
      want: ['outcome: "tester" is not available in a coder workflow'],
    },
    {
      name: 'dangling next',
      yaml: 'name: a\nkind: coder\nsteps: [{id: push, builtin: push, next: nowhere, routes: [{if: failed, next: gone}, {if: failed}]}]',
      want: ['next: unknown step "nowhere"', 'routes[0]: next: unknown step "gone"', 'routes[1]: next is required'],
    },
    {
      name: 'conditions',
      yaml: "name: a\nkind: coder\nartifacts: {plan: {path: p}}\nsteps: [{id: push, builtin: push, routes: [{if: shiny, next: end}, {if: fresh, next: end}, {if: '!fresh:nope', next: end}, {if: 'blocked:plan', next: end}, {if: 'contains:plan', next: end}]}]",
      want: ['routes[0]: unknown condition "shiny"', 'routes[1]: condition fresh needs an artifact', 'routes[2]: condition fresh: unknown artifact "nope"', 'routes[3]: condition blocked takes no argument', 'routes[4]: condition contains needs a second argument'],
    },
    {
      name: 'undeclared roles',
      yaml: 'name: a\nkind: coder\nsteps: [{id: s, builtin: setup}, {id: c, coordinator: {roles: [ghost]}}, {id: x, agent: {role: nobody}}, {id: push, builtin: push}]',
      want: ['steps[0] (s): builtin setup: undeclared role "setup"', 'coordinator: undeclared role "coordinator"', 'coordinator.roles: undeclared role "ghost"', 'agent.role: undeclared role "nobody"'],
    },
    {
      name: 'missing prompt',
      yaml: 'name: a\nkind: coder\nroles: {setup: {}, helper: {note: hi}}\nsteps: [{id: s, builtin: setup}, {id: x, agent: {role: helper}}, {id: push, builtin: push}]',
      want: ['builtin setup: role "setup" needs a prompt_text', 'agent.role: role "helper" needs a prompt_text'],
    },
    {
      name: 'roles',
      yaml: "name: a\nkind: coder\nroles: {r: {phase: lunch, tools: some, max_steps: -1, mcp_deny: ['('], write: [{file: a, under: b}, {file: c, stages: [push]}]}}\nsteps: [{id: push, builtin: push}]",
      want: ['roles.r: unknown phase "lunch"', 'roles.r: unknown tools "some"', 'roles.r: max_steps must not be negative', 'roles.r: mcp_deny', 'roles.r.write[0]: needs exactly one of file and under', 'roles.r.write[1]: stages: "push" is not a coordinator step'],
    },
    {
      name: 'step options',
      yaml: "name: a\nkind: coder\nsteps: [{id: push, builtin: push, attempt: true, progress: loud, local: maybe, before: ['remove:x', 'zap:y']}]",
      want: ["an attempt step needs the workflow's exhausted message", 'unknown progress "loud"', 'unknown local "maybe"', 'before: "remove:x": unknown artifact "x"', 'before: unknown action "zap:y"'],
    },
    {
      name: 'require',
      yaml: 'name: a\nkind: coder\nroles: {coordinator: {}, p: {}}\nsteps: [{id: c, coordinator: {roles: [p], require: [{if: blocked}, {error: e}]}}, {id: push, builtin: push}]',
      want: ['coordinator.require[0]: error is required', 'coordinator.require[1]: if is required'],
    },
    {
      name: 'coordinator artifacts and subagent role',
      yaml: 'name: a\nkind: coder\nroles: {coordinator: {}}\nsteps: [{id: c, coordinator: {roles: [coordinator], artifacts: [ghost]}}, {id: push, builtin: push}]',
      want: ['coordinator.roles: the coordinator is not a subagent role', 'coordinator.artifacts: unknown artifact "ghost"'],
    },
  ];
  for (const c of cases) {
    it(`reports ${c.name}`, () => {
      const r = validateWorkflowYaml(c.yaml);
      assert.strictEqual(r.ok, false);
      const all = r.errors.join('\n');
      for (const w of c.want) assert.ok(all.includes(w), `missing ${JSON.stringify(w)} in:\n${all}`);
    });
  }

  it('reports a taken name', () => {
    const yaml = fs.readFileSync(path.join(ROOT, 'workflows', 'coder.yaml'), 'utf8');
    assert.deepStrictEqual(validateWorkflowYaml(yaml, { isNameTaken: (n) => n === 'coder' }).errors, ['a workflow named "coder" already exists']);
  });

  it('validateWorkflowStructure works on a parsed document', () => {
    assert.deepStrictEqual(validateWorkflowStructure({ name: 'a', kind: 'coder', steps: [{ id: 'push', builtin: 'push' }] }), []);
  });
});

describe('conditions', () => {
  it('parses and formats', () => {
    assert.deepStrictEqual(parseCondition(' !contains:plan:a:b '), { neg: true, name: 'contains', artifact: 'plan', arg: 'a:b' });
    for (const s of ['failed', '!fresh:plan', 'contains:plan:ALREADY']) assert.strictEqual(formatCondition(parseCondition(s)), s);
  });
});
