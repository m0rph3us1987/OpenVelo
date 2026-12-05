import { after, beforeEach, it } from 'node:test';
import assert from 'node:assert/strict';
import express from 'express';
import supertest from 'supertest';
import Database from 'better-sqlite3';
import { initDb, resetTestDb, closeDb, getProject, createUser } from '@/lib/db';
import { requireAuth } from '@/api/middleware/auth';
import { projectsRouter } from '@/api/routes/projects';
import { groupsRouter } from '@/api/routes/groups';

let app: express.Express;
const token = 'synthetic-public-pat';
beforeEach(() => {
  resetTestDb(new Database(':memory:'));
  initDb();
  app = express();
  app.use(express.json(), requireAuth);
  app.use('/projects', projectsRouter);
  app.use('/groups', groupsRouter);
});
after(() => closeDb());

function assertPublic(value: unknown) {
  const json = JSON.stringify(value);
  assert.ok(!json.includes('"repo_pat"'));
  assert.ok(!json.includes('password_hash'));
  assert.ok(!json.includes(token));
  assert.ok(!json.includes('synthetic-user-hash'));
}

async function create() {
  const response = await supertest(app).post('/projects').send({
    name: 'private', port: 9011, repo_url: 'https://example.test/repo.git',
    repo_pat: token, password: 'synthetic-password',
  });
  assert.equal(response.status, 201);
  return response.body;
}

it('all project CRUD responses exclude credentials, preserving blank/null/omitted PUT tokens', async () => {
  const project = await create();
  assertPublic(project);
  assert.equal(project.has_repo_pat, true);
  assert.equal(project.has_password, true);
  for (const patch of [{ name: 'renamed' }, { repo_pat: '' }, { repo_pat: null }]) {
    const response = await supertest(app).put(`/projects/${project.id}`).send(patch);
    assert.equal(response.status, 200);
    assertPublic(response.body);
    assert.equal(getProject(project.id)?.repo_pat, token);
  }
  for (const url of ['/projects', `/projects/${project.id}`]) {
    const response = await supertest(app).get(url);
    assert.equal(response.status, 200);
    assertPublic(response.body);
  }
  const replacement = await supertest(app).put(`/projects/${project.id}`).send({ repo_pat: 'synthetic-replacement' });
  assert.equal(replacement.status, 200);
  assert.equal(getProject(project.id)?.repo_pat, 'synthetic-replacement');
  assert.ok(!JSON.stringify(replacement.body).includes('synthetic-replacement'));
  const deleted = await supertest(app).delete(`/projects/${project.id}`);
  assert.equal(deleted.status, 200);
  assertPublic(deleted.body);
  assert.ok(!JSON.stringify(deleted.body).includes('synthetic-replacement'));
});

it('group create/list/detail/update responses sanitize nested projects and members', async () => {
  const project = await create();
  const user = createUser({ username: 'member', password_hash: 'synthetic-user-hash', role: 'user', enabled: true, password_reset_required: false });
  const created = await supertest(app).post('/groups').send({ name: 'team', projectIds: [project.id], userIds: [user.id] });
  assert.equal(created.status, 201);
  assertPublic(created.body);
  assert.equal(created.body.projects[0].has_repo_pat, true);
  for (const url of ['/groups', `/groups/${created.body.id}`]) {
    const response = await supertest(app).get(url);
    assert.equal(response.status, 200);
    assertPublic(response.body);
  }
  const updated = await supertest(app).put(`/groups/${created.body.id}`).send({ name: 'renamed-team' });
  assert.equal(updated.status, 200);
  assertPublic(updated.body);
});

it('public URLs omit userinfo and an unchanged URL edit preserves internal authentication', async () => {
  const response = await supertest(app).post('/projects').send({
    name: 'url-private', port: 9012, repo_url: 'https://old-user:old-secret@example.test/repo.git',
  });
  assert.equal(response.status, 201);
  assert.equal(response.body.repo_url, 'https://example.test/repo.git');
  const update = await supertest(app).put(`/projects/${response.body.id}`).send({ repo_url: response.body.repo_url, name: 'unrelated' });
  assert.equal(update.status, 200);
  assert.equal(getProject(response.body.id)?.repo_url, 'https://old-user:old-secret@example.test/repo.git');
});
