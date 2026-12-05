import { describe, it, beforeEach, after } from 'node:test';
import assert from 'node:assert';
import fs from 'fs';
import path from 'path';
import Database from 'better-sqlite3';
import {
  initDb, resetTestDb, closeDb, getDb, createProject, getProject,
  seedSystemWorkflows, listWorkflows, getWorkflowByName, getWorkflow, createWorkflow, updateWorkflow,
  deleteWorkflow, resolveJobWorkflow, type CreateProjectInput,
} from '@/lib/db';
import { buildJobDispatch } from '@/lib/job-dispatch';
import { validateWorkflowYaml, validateWorkflowStructure, rewriteWorkflowName } from '@/lib/workflow-validate';
import type { Job } from '@/lib/types';

const FIXTURES = path.join(__dirname, '..', 'fixtures', 'workflows');

const STEPS = {
  coder: 'steps:\n  - id: push\n    builtin: push\n',
  tester: 'roles:\n  planner: {prompt_text: p}\n  tester: {prompt_text: t}\n  verdict: {prompt_text: v}\n'
    + 'steps:\n  - {id: plan, builtin: tester.plan}\n  - {id: run, builtin: tester.entries}\n  - {id: verdict, builtin: tester.verdict}\n',
};

function customYaml(name: string, kind: 'coder' | 'tester' = 'coder', extra = ''): string {
  return `name: ${name}\nkind: ${kind}\ndescription: custom ${name}\n${STEPS[kind]}${extra}`;
}

function project(overrides: Partial<CreateProjectInput> = {}) {
  return createProject({
    name: `p${Math.random().toString(36).slice(2, 8)}`, password_hash: null, port: 4000, repo_host: 'github', repo_url: '',
    repo_pat: null, docker_image: '', backend: 'opencode', default_model: '', execution_model: '', blueprint_model: '',
    analyzer_model: '', chat_model: '', requirement_model: '', planning_model: '', review_model: '', documentation_model: '',
    build_cmd: null, test_cmd: null, staging_branch: 'staging', poll_interval: 60000, agent_max_timeout: 300,
    max_parallel_jobs: 1, max_retries: 3, agent_max_retries: 3, remove_deleted_containers: 1, status: 'stopped', pid: null,
    ...overrides,
  });
}

describe('workflows db', () => {
  beforeEach(() => {
    resetTestDb(new Database(':memory:'));
    initDb();
  });
  after(() => closeDb());

  describe('seedSystemWorkflows', () => {
    const tmpDir = path.join(__dirname, '..', 'fixtures', '.seed-tmp');
    beforeEach(() => {
      fs.rmSync(tmpDir, { recursive: true, force: true });
      fs.mkdirSync(tmpDir, { recursive: true });
    });
    after(() => fs.rmSync(tmpDir, { recursive: true, force: true }));

    it('seeds the yaml files as system workflows', () => {
      assert.deepStrictEqual(seedSystemWorkflows(FIXTURES), ['coder', 'tester']);
      const coder = getWorkflowByName('coder')!;
      assert.strictEqual(coder.is_system, 1);
      assert.strictEqual(coder.kind, 'coder');
      assert.strictEqual(coder.description, 'Fixture coder workflow');
      assert.strictEqual(coder.yaml, fs.readFileSync(path.join(FIXTURES, 'coder.yaml'), 'utf8'));
    });

    it('overwrites yaml/kind/description on every run without duplicating rows', () => {
      fs.writeFileSync(path.join(tmpDir, 'coder.yaml'), customYaml('coder'));
      seedSystemWorkflows(tmpDir);
      const id = getWorkflowByName('coder')!.id;
      const changed = 'name: coder\nkind: coder\ndescription: v2\nroles: {}\nsteps:\n  - id: b\n';
      fs.writeFileSync(path.join(tmpDir, 'coder.yaml'), changed);
      seedSystemWorkflows(tmpDir);
      const row = getWorkflowByName('coder')!;
      assert.strictEqual(row.id, id);
      assert.strictEqual(row.yaml, changed);
      assert.strictEqual(row.description, 'v2');
      assert.strictEqual(listWorkflows().length, 1);
    });

    it('renames a custom workflow that occupies a system name', () => {
      const custom = createWorkflow({ name: 'coder', kind: 'coder', description: null, yaml: customYaml('coder') });
      seedSystemWorkflows(FIXTURES);
      const renamed = getWorkflow(custom.id)!;
      assert.strictEqual(renamed.name, 'coder-custom');
      assert.strictEqual(renamed.is_system, 0);
      assert.match(renamed.yaml, /^name: coder-custom$/m);
      assert.strictEqual(getWorkflowByName('coder')!.is_system, 1);
    });

    it('skips invalid files and tolerates a missing directory', () => {
      fs.writeFileSync(path.join(tmpDir, 'bad.yaml'), 'name: Bad Name\nkind: coder\n');
      fs.writeFileSync(path.join(tmpDir, 'broken.yml'), 'name: [unclosed\n');
      assert.deepStrictEqual(seedSystemWorkflows(tmpDir), []);
      assert.deepStrictEqual(seedSystemWorkflows(path.join(tmpDir, 'missing')), []);
    });
  });

  describe('resolveJobWorkflow', () => {
    it('falls back to the system workflow of the job kind', () => {
      seedSystemWorkflows(FIXTURES);
      const p = project();
      assert.strictEqual(resolveJobWorkflow(p, { type: 'implementation' })!.name, 'coder');
      assert.strictEqual(resolveJobWorkflow(p, { type: 'test' })!.name, 'tester');
      assert.strictEqual(resolveJobWorkflow(p, { type: 'test' })!.kind, 'tester');
    });

    it('uses the project selection per slot', () => {
      seedSystemWorkflows(FIXTURES);
      const c = createWorkflow({ name: 'my-coder', kind: 'coder', description: null, yaml: customYaml('my-coder') });
      const t = createWorkflow({ name: 'my-tester', kind: 'tester', description: null, yaml: customYaml('my-tester', 'tester') });
      const p = project({ coder_workflow_id: c.id, tester_workflow_id: t.id });
      assert.deepStrictEqual(resolveJobWorkflow(p, { type: 'implementation' }), { name: 'my-coder', kind: 'coder', yaml: c.yaml });
      assert.strictEqual(resolveJobWorkflow(p, { type: 'test' })!.name, 'my-tester');
    });

    it('falls back when the selection is deleted or has the wrong kind', () => {
      seedSystemWorkflows(FIXTURES);
      const t = createWorkflow({ name: 'my-tester', kind: 'tester', description: null, yaml: customYaml('my-tester', 'tester') });
      assert.strictEqual(resolveJobWorkflow({ coder_workflow_id: t.id, tester_workflow_id: 9999 }, { type: 'implementation' })!.name, 'coder');
      assert.strictEqual(resolveJobWorkflow({ coder_workflow_id: null, tester_workflow_id: 9999 }, { type: 'test' })!.name, 'tester');
    });

    it('returns null without a system workflow', () => {
      assert.strictEqual(resolveJobWorkflow(project(), { type: 'implementation' }), null);
    });
  });

  describe('deleteWorkflow / updateWorkflow', () => {
    it('detaches projects and reports them', () => {
      const c = createWorkflow({ name: 'my-coder', kind: 'coder', description: null, yaml: customYaml('my-coder') });
      const p = project({ name: 'alpha', coder_workflow_id: c.id });
      assert.deepStrictEqual(deleteWorkflow(c.id), [{ id: p.id, name: 'alpha', slot: 'coder' }]);
      assert.strictEqual(getProject(p.id)!.coder_workflow_id, null);
      assert.strictEqual(getWorkflow(c.id), undefined);
    });

    it('a kind change detaches projects using the old slot', () => {
      const c = createWorkflow({ name: 'flip', kind: 'coder', description: null, yaml: customYaml('flip') });
      const p = project({ coder_workflow_id: c.id });
      updateWorkflow(c.id, { name: 'flip', kind: 'tester', description: null, yaml: customYaml('flip', 'tester') });
      assert.strictEqual(getProject(p.id)!.coder_workflow_id, null);
    });
  });

  describe('buildJobDispatch', () => {
    it('sends every job to the project image with its resolved workflow', () => {
      seedSystemWorkflows(FIXTURES);
      const p = project({ docker_image: 'custom-agent:dev' });
      const jobs = [
        { id: 1, title: 'impl', description: 'd', retry_count: 0, type: 'implementation', passed_tests: null },
        { id: 2, title: 'test', description: null, retry_count: 1, type: 'test', passed_tests: '["a"]' },
      ] as unknown as Job[];
      const [impl, test] = buildJobDispatch(p, jobs);
      assert.strictEqual(impl.docker_image, 'custom-agent:dev');
      assert.strictEqual(test.docker_image, 'custom-agent:dev');
      assert.strictEqual(impl.workflow_name, 'coder');
      assert.strictEqual(impl.workflow_kind, 'coder');
      assert.strictEqual(test.workflow_name, 'tester');
      assert.strictEqual(test.workflow_yaml, getWorkflowByName('tester')!.yaml);
      assert.strictEqual(test.passed_tests, '["a"]');
    });

    it('defaults the image to openvelo-agent2:linux', () => {
      const p = project();
      assert.strictEqual(p.docker_image, 'openvelo-agent2:linux');
      getDb().prepare("UPDATE projects SET docker_image = '' WHERE id = ?").run(p.id);
      const [job] = buildJobDispatch(getProject(p.id), [{ id: 1, title: 't', type: 'implementation' } as Job]);
      assert.strictEqual(job.docker_image, 'openvelo-agent2:linux');
      assert.strictEqual(job.workflow_yaml, null);
    });
  });
});

describe('workflow-validate', () => {
  it('accepts a valid workflow', () => {
    const r = validateWorkflowYaml(fs.readFileSync(path.join(FIXTURES, 'coder.yaml'), 'utf8'));
    assert.deepStrictEqual(r.errors, []);
    assert.strictEqual(r.workflow!.name, 'coder');
  });

  it('reports name, kind and uniqueness errors', () => {
    const r = validateWorkflowYaml('name: Bad\nkind: other\nroles: {}\nsteps: [{id: a}]\n');
    assert.strictEqual(r.ok, false);
    assert.ok(r.errors.some((e) => e.startsWith('name')));
    assert.ok(r.errors.some((e) => e.startsWith('kind')));
    const taken = validateWorkflowYaml(customYaml('dup'), { isNameTaken: (n) => n === 'dup' });
    assert.deepStrictEqual(taken.errors, ['a workflow named "dup" already exists']);
    assert.strictEqual(validateWorkflowYaml('a: [').ok, false);
    assert.strictEqual(validateWorkflowYaml('- a\n- b\n').ok, false);
  });

  it('checks the workflow structure against the agent2 schema', () => {
    assert.deepStrictEqual(validateWorkflowStructure({ name: 'a', kind: 'coder', roles: [], steps: [] }), [
      'roles: cannot decode a list into a mapping',
    ]);
    const errors = validateWorkflowStructure({
      name: 'a',
      kind: 'coder',
      steps: [
        { id: 'a', run: 'x', next: 'missing', routes: [{ if: 'failed', next: 'b' }, { if: 'failed', next: 'nowhere' }] },
        { id: 'a', run: 'y' },
        { id: 'b', builtin: 'push', next: 'end' },
      ],
    });
    assert.deepStrictEqual(errors, [
      'steps[1] (a): duplicate step id "a"',
      'steps[0] (a): next: unknown step "missing"',
      'steps[0] (a): routes[1]: next: unknown step "nowhere"',
    ]);
  });

  it('rewrites the name preserving comments', () => {
    const out = rewriteWorkflowName('# keep\nname: a\nkind: coder # inline\n', 'b');
    assert.match(out, /^# keep$/m);
    assert.match(out, /^name: b$/m);
    assert.match(out, /# inline/);
  });
});
