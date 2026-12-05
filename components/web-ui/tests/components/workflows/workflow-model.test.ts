import { describe, it } from 'node:test';
import assert from 'node:assert';
import fs from 'fs';
import path from 'path';
import { parse, parseDocument } from 'yaml';
import {
  yamlToForm, formToYaml, rebaseForm, emptyStep, emptyRole, emptyArtifact, renameRefs, joinCondition, splitCondition,
  moveItem, type WorkflowForm,
} from '@/components/workflows/workflow-model';
import { validateWorkflowYaml } from '@/lib/workflow-validate';

const ROOT = path.join(__dirname, '..', '..', '..');
const read = (name: string) => fs.readFileSync(path.join(ROOT, 'workflows', `${name}.yaml`), 'utf8');

function load(text: string): WorkflowForm {
  const { form, error } = yamlToForm(text);
  assert.ok(form, error);
  return form;
}

describe('workflow-model', () => {
  for (const name of ['coder', 'tester']) {
    it(`round-trips the system ${name} workflow without semantic changes`, () => {
      const text = read(name);
      const out = formToYaml(load(text), text);
      assert.deepStrictEqual(parse(out), parse(text));
      assert.deepStrictEqual(validateWorkflowYaml(out).errors, []);
      // Unchanged nodes keep their comments.
      for (const line of text.split('\n').filter((l) => l.trim().startsWith('#'))) assert.ok(out.includes(line.trim()), line);
    });
  }

  it('applies form edits and preserves x-* keys and comments', () => {
    const text = [
      '# top comment',
      'name: mini',
      'kind: coder',
      'x-layout: {a: 1}',
      'roles:',
      '  # coordinator comment',
      '  coordinator: {x-color: red}',
      '  planner: {phase: blueprint, prompt_text: plan}',
      'steps:',
      '  - id: plan',
      '    x-pos: {x: 1}',
      '    coordinator: {roles: [planner], goal: plan it}',
      '  - id: push',
      '    builtin: push',
      '',
    ].join('\n');
    const form = load(text);
    form.description = 'A mini workflow';
    form.roles[1] = { ...form.roles[1], key: 'architect', prompt_text: 'line one\nline two\n' };
    form.artifacts.push({ ...emptyArtifact('plan'), path: '{{PLAN_PATH}}' });
    form.steps[0] = {
      ...form.steps[0],
      id: 'blueprint',
      coordinator: { ...form.steps[0].coordinator, roles: ['architect'], artifacts: ['plan'] },
      routes: [{ if: '!fresh:plan', failure: 'no plan', log: '', next: 'blueprint' }],
    };
    form.steps = moveItem(form.steps, 1, 0);
    form.steps.push({ ...emptyStep('check', 'run'), run: 'make check' });

    const out = formToYaml(form, text);
    const js = parse(out);
    assert.strictEqual(js.description, 'A mini workflow');
    assert.deepStrictEqual(js['x-layout'], { a: 1 });
    assert.deepStrictEqual(js.roles.coordinator, { 'x-color': 'red' });
    assert.deepStrictEqual(js.roles.architect, { phase: 'blueprint', prompt_text: 'line one\nline two\n' });
    assert.deepStrictEqual(js.artifacts, { plan: { path: '{{PLAN_PATH}}' } });
    assert.deepStrictEqual(js.steps.map((s: { id: string }) => s.id), ['push', 'blueprint', 'check']);
    assert.deepStrictEqual(js.steps[1], {
      id: 'blueprint',
      'x-pos': { x: 1 },
      coordinator: { roles: ['architect'], goal: 'plan it', artifacts: ['plan'] },
      routes: [{ if: '!fresh:plan', failure: 'no plan', next: 'blueprint' }],
    });
    assert.deepStrictEqual(js.steps[2], { id: 'check', run: 'make check' });
    assert.match(out, /^# top comment$/m);
    assert.match(out, /# coordinator comment/);
    assert.match(out, /prompt_text: \|/);
    // description is inserted after kind, not appended at the end.
    assert.ok(out.indexOf('description:') < out.indexOf('x-layout:'));
    assert.deepStrictEqual(validateWorkflowYaml(out).errors, []);

    // A second edit on the rebased form keeps the renamed nodes (and their x-* keys).
    const next = rebaseForm(form);
    next.steps[1] = { ...next.steps[1], id: 'blueprinting' };
    const out2 = parse(formToYaml(next, out));
    assert.deepStrictEqual(out2.steps[1]['x-pos'], { x: 1 });
    assert.strictEqual(out2.steps[1].id, 'blueprinting');
  });

  it('switching the step type removes the old type', () => {
    const text = 'name: a\nkind: coder\nsteps:\n  - id: s\n    run: echo hi\n';
    const form = load(text);
    form.steps[0] = { ...form.steps[0], type: 'builtin', builtin: 'push' };
    assert.deepStrictEqual(parse(formToYaml(form, text)).steps, [{ id: 's', builtin: 'push' }]);
  });

  it('builds a workflow from an empty base', () => {
    const form: WorkflowForm = {
      name: 'fresh', kind: 'coder', description: '', outcome: '', exhausted: '',
      roles: [{ ...emptyRole('setup'), prompt_text: 'set up', write: [{ mode: 'under', path: '/tmp', stages: [] }] }],
      artifacts: [], steps: [{ ...emptyStep('setup', 'builtin'), builtin: 'setup' }, { ...emptyStep('push', 'builtin'), builtin: 'push' }],
    };
    const out = formToYaml(form);
    assert.deepStrictEqual(Object.keys(parseDocument(out).toJS()), ['name', 'kind', 'roles', 'steps']);
    assert.deepStrictEqual(parse(out).roles.setup, { prompt_text: 'set up', write: [{ under: '/tmp' }] });
    assert.deepStrictEqual(validateWorkflowYaml(out).errors, []);
  });

  it('renames references and composes conditions', () => {
    const form = load(read('coder'));
    const idx = form.artifacts.findIndex((a) => a.key === 'plan');
    form.artifacts[idx] = { ...form.artifacts[idx], key: 'blueprint' };
    const renamed = renameRefs(form, 'artifact', 'plan', 'blueprint');
    const out = formToYaml(renamed, read('coder'));
    assert.deepStrictEqual(validateWorkflowYaml(out).errors, []);
    assert.doesNotMatch(out, /fresh:plan\b/);
    // A collision with another name renames nothing.
    assert.strictEqual(renameRefs(renamed, 'artifact', 'blueprint', 'notes'), renamed);

    assert.strictEqual(joinCondition({ neg: true, name: 'fresh', artifact: 'plan', arg: 'x' }), '!fresh:plan');
    assert.strictEqual(joinCondition({ neg: false, name: 'failed', artifact: 'plan', arg: '' }), 'failed');
    assert.strictEqual(joinCondition({ ...splitCondition('contains:plan:DONE') }), 'contains:plan:DONE');
  });

  it('reports YAML that is not a mapping', () => {
    assert.ok(yamlToForm('- a').error);
    assert.ok(yamlToForm('a: [').error);
  });
});
