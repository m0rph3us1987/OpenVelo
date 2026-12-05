import { describe, it, beforeEach, after } from 'node:test';
import assert from 'node:assert';
import path from 'path';
import express from 'express';
import Database from 'better-sqlite3';
import supertest from 'supertest';
import bcrypt from 'bcryptjs';
import {
  initDb, resetTestDb, closeDb, createUser, setUiSetting, seedSystemWorkflows, getWorkflowByName, getProject,
} from '@/lib/db';
import { workflowsRouter } from '@/api/routes/workflows';
import { projectsRouter } from '@/api/routes/projects';
import { authRouter } from '@/api/routes/auth';
import { requireAuth } from '@/api/middleware/auth';

const FIXTURES = path.join(__dirname, '..', '..', 'fixtures', 'workflows');

const STEPS: Record<string, string> = {
  coder: 'steps:\n  - id: push\n    builtin: push\n    next: end\n',
  tester: 'roles:\n  planner: {prompt_text: p}\n  tester: {prompt_text: t}\n  verdict: {prompt_text: v}\n'
    + 'steps:\n  - {id: plan, builtin: tester.plan}\n  - {id: run, builtin: tester.entries}\n  - {id: verdict, builtin: tester.verdict}\n',
};

function wf(name: string, kind = 'coder', description = `custom ${name}`): string {
  return `# comment kept\nname: ${name}\nkind: ${kind}\ndescription: ${description}\n${STEPS[kind]}`;
}

describe('workflows routes', () => {
  let app: express.Express;
  let adminCookie: string;
  let userCookie: string;

  async function login(username: string, role: 'admin' | 'user'): Promise<string> {
    const hash = await bcrypt.hash('Passw0rd!', 4);
    createUser({ username, password_hash: hash, role, enabled: true, password_reset_required: false });
    const res = await supertest(app).post('/api/auth/login').send({ username, password: 'Passw0rd!' });
    const header = res.headers['set-cookie'];
    const cookies = Array.isArray(header) ? header : [String(header)];
    return cookies.find((c) => c.startsWith('openvelo-token='))?.split(';')[0] ?? '';
  }

  const asAdmin = () => ({
    get: (url: string) => supertest(app).get(url).set('Cookie', adminCookie),
    post: (url: string) => supertest(app).post(url).set('Cookie', adminCookie),
    put: (url: string) => supertest(app).put(url).set('Cookie', adminCookie),
    delete: (url: string) => supertest(app).delete(url).set('Cookie', adminCookie),
  });

  beforeEach(async () => {
    resetTestDb(new Database(':memory:'));
    initDb();
    seedSystemWorkflows(FIXTURES);
    setUiSetting('security_enabled', 'true');
    app = express();
    app.use(express.json());
    app.use('/api/auth', authRouter);
    app.use('/api/workflows', requireAuth, workflowsRouter);
    app.use('/api/projects', requireAuth, projectsRouter);
    adminCookie = await login('admin', 'admin');
    userCookie = await login('bob', 'user');
  });

  after(() => closeDb());

  it('lists workflows without yaml for any authenticated user', async () => {
    assert.strictEqual((await supertest(app).get('/api/workflows')).status, 401);
    const res = await supertest(app).get('/api/workflows').set('Cookie', userCookie);
    assert.strictEqual(res.status, 200);
    assert.deepStrictEqual(res.body.map((w: { name: string }) => w.name), ['coder', 'tester']);
    assert.strictEqual(res.body[0].yaml, undefined);
    assert.deepStrictEqual(Object.keys(res.body[0]).sort(),
      ['description', 'id', 'is_system', 'kind', 'name', 'updated_at', 'used_by_projects']);
  });

  it('returns a full row and a yaml export', async () => {
    const id = getWorkflowByName('coder')!.id;
    const res = await supertest(app).get(`/api/workflows/${id}`).set('Cookie', userCookie);
    assert.strictEqual(res.status, 200);
    assert.match(res.body.yaml, /Fixture system coder workflow/);
    const exp = await supertest(app).get(`/api/workflows/${id}/export`).set('Cookie', userCookie);
    assert.strictEqual(exp.status, 200);
    assert.match(exp.headers['content-type'], /text\/yaml/);
    assert.match(exp.headers['content-disposition'], /coder\.yaml/);
    assert.strictEqual(exp.text, res.body.yaml);
    assert.strictEqual((await asAdmin().get('/api/workflows/9999')).status, 404);
  });

  it('restricts mutations to admins', async () => {
    const id = getWorkflowByName('coder')!.id;
    const user = (req: supertest.Test) => req.set('Cookie', userCookie);
    assert.strictEqual((await user(supertest(app).post('/api/workflows')).send({ yaml: wf('x') })).status, 403);
    assert.strictEqual((await user(supertest(app).post('/api/workflows/import')).send({ yaml: wf('x') })).status, 403);
    assert.strictEqual((await user(supertest(app).post('/api/workflows/validate')).send({ yaml: wf('x') })).status, 403);
    assert.strictEqual((await user(supertest(app).post(`/api/workflows/${id}/clone`)).send({})).status, 403);
    assert.strictEqual((await user(supertest(app).put(`/api/workflows/${id}`)).send({ yaml: wf('x') })).status, 403);
    assert.strictEqual((await user(supertest(app).delete(`/api/workflows/${id}`))).status, 403);
  });

  it('creates, imports, updates and validates custom workflows', async () => {
    const created = await asAdmin().post('/api/workflows').send({ yaml: wf('mine') });
    assert.strictEqual(created.status, 201);
    assert.strictEqual(created.body.name, 'mine');
    assert.strictEqual(created.body.is_system, 0);
    assert.strictEqual(created.body.created_by, 1);

    const dup = await asAdmin().post('/api/workflows/import').send({ yaml: wf('mine') });
    assert.strictEqual(dup.status, 400);
    assert.deepStrictEqual(dup.body.errors, ['a workflow named "mine" already exists']);
    assert.strictEqual((await asAdmin().post('/api/workflows/import').send({ yaml: wf('other', 'tester') })).status, 201);

    const updated = await asAdmin().put(`/api/workflows/${created.body.id}`).send({ yaml: wf('renamed', 'coder', 'v2') });
    assert.strictEqual(updated.status, 200);
    assert.strictEqual(updated.body.name, 'renamed');
    assert.strictEqual(updated.body.description, 'v2');
    const clash = await asAdmin().put(`/api/workflows/${created.body.id}`).send({ yaml: wf('other', 'tester') });
    assert.strictEqual(clash.status, 400);
    assert.strictEqual((await asAdmin().put(`/api/workflows/${created.body.id}`).send({ yaml: wf('renamed') })).status, 200);

    const bad = await asAdmin().post('/api/workflows/validate').send({ yaml: 'name: X\nkind: coder\nroles: {}\nsteps: [{id: a, run: x, next: b}]\n' });
    assert.strictEqual(bad.status, 200);
    assert.strictEqual(bad.body.ok, false);
    assert.deepStrictEqual(bad.body.errors, [
      'name: "X" is not a valid name (^[a-z][a-z0-9_-]{0,63}$)',
      'steps[0] (a): next: unknown step "b"',
      'steps: a coder workflow needs a builtin push step',
    ]);
    const unknownBuiltin = await asAdmin().post('/api/workflows').send({ yaml: wf('mine2').replace('builtin: push', 'builtin: tester.plan') });
    assert.strictEqual(unknownBuiltin.status, 400);
    assert.ok(unknownBuiltin.body.errors.some((e: string) => e.includes('builtin tester.plan is not available in a coder workflow')));
    const good = await asAdmin().post('/api/workflows/validate').send({ yaml: wf('fresh') });
    assert.deepStrictEqual(good.body, { ok: true, errors: [] });
  });

  it('keeps system workflows immutable', async () => {
    const id = getWorkflowByName('coder')!.id;
    assert.strictEqual((await asAdmin().put(`/api/workflows/${id}`).send({ yaml: wf('coder') })).status, 403);
    assert.strictEqual((await asAdmin().delete(`/api/workflows/${id}`)).status, 403);
    assert.strictEqual((await asAdmin().post('/api/workflows').send({ yaml: wf('coder') })).status, 400);
  });

  it('clones with a default unique name or a requested one', async () => {
    const id = getWorkflowByName('coder')!.id;
    const first = await asAdmin().post(`/api/workflows/${id}/clone`).send({});
    assert.strictEqual(first.status, 201);
    assert.strictEqual(first.body.name, 'coder-copy');
    assert.strictEqual(first.body.is_system, 0);
    assert.strictEqual(first.body.kind, 'coder');
    assert.match(first.body.yaml, /^name: coder-copy$/m);
    assert.match(first.body.yaml, /^# Fixture system coder workflow$/m);
    const second = await asAdmin().post(`/api/workflows/${id}/clone`).send({});
    assert.strictEqual(second.body.name, 'coder-copy-2');
    const named = await asAdmin().post(`/api/workflows/${id}/clone`).send({ name: 'fast-coder' });
    assert.strictEqual(named.body.name, 'fast-coder');
    assert.strictEqual((await asAdmin().post(`/api/workflows/${id}/clone`).send({ name: 'fast-coder' })).status, 409);
    assert.strictEqual((await asAdmin().post(`/api/workflows/${id}/clone`).send({ name: 'Bad Name' })).status, 400);
  });

  it('deleting a workflow falls projects back to the system default', async () => {
    const created = await asAdmin().post('/api/workflows').send({ yaml: wf('mine') });
    const proj = await asAdmin().post('/api/projects').send({ name: 'alpha', port: 4100, coder_workflow_id: created.body.id });
    assert.strictEqual(proj.status, 201);
    assert.strictEqual(proj.body.coder_workflow_id, created.body.id);
    const list = await asAdmin().get('/api/workflows');
    assert.strictEqual(list.body.find((w: { name: string }) => w.name === 'mine').used_by_projects, 1);

    const del = await asAdmin().delete(`/api/workflows/${created.body.id}`);
    assert.strictEqual(del.status, 200);
    assert.deepStrictEqual(del.body.affected_projects, [{ id: proj.body.id, name: 'alpha', slot: 'coder' }]);
    assert.strictEqual(getProject(proj.body.id)!.coder_workflow_id, null);
  });

  describe('projects workflow selection', () => {
    it('validates existence and kind on create and update', async () => {
      const coderId = getWorkflowByName('coder')!.id;
      const testerId = getWorkflowByName('tester')!.id;
      const wrong = await asAdmin().post('/api/projects').send({ name: 'p1', port: 4101, coder_workflow_id: testerId });
      assert.strictEqual(wrong.status, 400);
      const missing = await asAdmin().post('/api/projects').send({ name: 'p1', port: 4101, tester_workflow_id: 9999 });
      assert.strictEqual(missing.status, 400);

      const ok = await asAdmin().post('/api/projects').send({ name: 'p1', port: 4101, coder_workflow_id: coderId, tester_workflow_id: testerId });
      assert.strictEqual(ok.status, 201);
      assert.strictEqual(ok.body.tester_workflow_id, testerId);
      assert.strictEqual(ok.body.docker_image, 'openvelo-agent2:linux');

      const badUpdate = await asAdmin().put(`/api/projects/${ok.body.id}`).send({ tester_workflow_id: coderId });
      assert.strictEqual(badUpdate.status, 400);
      const reset = await asAdmin().put(`/api/projects/${ok.body.id}`).send({ coder_workflow_id: null });
      assert.strictEqual(reset.status, 200);
      assert.strictEqual(reset.body.coder_workflow_id, null);
      assert.strictEqual(reset.body.tester_workflow_id, testerId);
    });
  });
});
