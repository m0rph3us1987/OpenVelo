import { describe, it, beforeEach, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import Database from 'better-sqlite3';
import express from 'express';
import supertest from 'supertest';
import { apiRouter } from '@/api/router';
import { initDb, resetTestDb, closeDb, setUiSetting, insertLocalJob, getJob, insertPlanJob, insertDomain, insertDomainQuestion, insertChatMessage } from '@/lib/db';
import { signJwt } from '@/lib/auth';
import { getSessionSecret } from '@/lib/session';
import { wsManager } from '@/lib/websocket-manager';

describe('mounted API resource authorization', () => {
  let db: Database.Database;
  let tmp: string;
  let cookie: string;
  let adminCookie: string;
  let otherCookie: string;
  let jobA: number;
  let jobB: number;
  let planA: number;
  let planB: number;
  let questionA: number;
  let questionB: number;
  let featureB: number;
  const previousDbPath = process.env.OPENVELO_DB_PATH;
  const previousStoragePath = process.env.OPENVELO_TEMP_DATA_PATH;
  const app = express();
  app.use(express.json());
  app.use('/api', apiRouter);

  beforeEach(async () => {
    tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'openvelo-resource-auth-'));
    process.env.OPENVELO_DB_PATH = path.join(tmp, 'test.sqlite');
    process.env.OPENVELO_TEMP_DATA_PATH = path.join(tmp, 'storage');
    db = new Database(':memory:');
    resetTestDb(db);
    initDb();
    setUiSetting('security_enabled', 'true');
    db.exec(`
      INSERT INTO users (id, username, password_hash, role) VALUES (1, 'alice', 'hash', 'user'), (2, 'bob', 'hash', 'user'), (3, 'admin', 'hash', 'admin');
      INSERT INTO projects (id, name, port) VALUES (1, 'a', 3001), (2, 'b', 3002);
      INSERT INTO groups (id, name) VALUES (1, 'a'), (2, 'b');
      INSERT INTO group_members (group_id, user_id) VALUES (1, 1), (2, 2);
      INSERT INTO group_projects (group_id, project_id) VALUES (1, 1), (2, 2);
      INSERT INTO chat_sessions (id, mode, project_id, name) VALUES (10, 'plan', 1, 'a'), (20, 'plan', 2, 'b');
      INSERT INTO plan_epics (id, chat_id, epic_index, title, description, content) VALUES (1, 20, 1, 'epic', '', '');
      INSERT INTO plan_features (id, chat_id, epic_id, feature_index, title, description, content) VALUES (1, 20, 1, 1, 'feature', '', '');
    `);
    featureB = 1;
    jobA = insertLocalJob(1, { title: 'a' }).id;
    jobB = insertLocalJob(2, { title: 'b' }).id;
    planA = insertPlanJob({ chat_id: 10, job_index: 1, title: 'a', description: '', requirement_line_mapping: '[]' });
    planB = insertPlanJob({ chat_id: 20, job_index: 1, title: 'b', description: '', requirement_line_mapping: '[]' });
    const domainA = insertDomain({ chat_id: 10, name: 'a', description: '' });
    const domainB = insertDomain({ chat_id: 20, name: 'b', description: '' });
    questionA = insertDomainQuestion({ domain_id: domainA, topic: '', question: 'a?', options_json: '["yes"]', recommended_index: 0 });
    questionB = insertDomainQuestion({ domain_id: domainB, topic: '', question: 'b?', options_json: '["yes"]', recommended_index: 0 });
    const secret = getSessionSecret();
    cookie = `openvelo-token=${await signJwt({ userId: 1, username: 'alice', role: 'user' }, secret)}`;
    otherCookie = `openvelo-token=${await signJwt({ userId: 2, username: 'bob', role: 'user' }, secret)}`;
    adminCookie = `openvelo-token=${await signJwt({ userId: 3, username: 'admin', role: 'admin' }, secret)}`;
  });

  afterEach(() => {
    closeDb();
    fs.rmSync(tmp, { recursive: true, force: true });
    if (previousDbPath === undefined) delete process.env.OPENVELO_DB_PATH;
    else process.env.OPENVELO_DB_PATH = previousDbPath;
    if (previousStoragePath === undefined) delete process.env.OPENVELO_TEMP_DATA_PATH;
    else process.env.OPENVELO_TEMP_DATA_PATH = previousStoragePath;
  });

  it('authenticates before parsing and rejects malformed/duplicate/conflicting selectors', async () => {
    await supertest(app).get('/api/chats/chatMessages?chatId=bad').expect(401);
    for (const value of ['0', '-1', '1.0', '1e1', '10junk', '010', '9007199254740992', '', '%20%2010', '10&chatId=10', '10&chatId=20']) {
      await supertest(app).get(`/api/chats/chatMessages?chatId=${value}`).set('Cookie', cookie).expect(400);
    }
    await supertest(app).post('/api/chats/10/resume').set('Cookie', adminCookie).send({ chatId: 20 }).expect(400);
    await supertest(app).post('/api/chatDelete').set('Cookie', adminCookie).send({ id: 10, chat_id: 20 }).expect(400);
    await supertest(app).get('/api/projects/1junk').set('Cookie', adminCookie).expect(400);
    await supertest(app).get('/api/projects/999').set('Cookie', adminCookie).expect(404);
    await supertest(app).post('/api/chatDelete?id=20').set('Cookie', adminCookie).send({ id: 10 }).expect(400);
    await supertest(app).get('/api/chats/chatMessages?chatId=10').set('Cookie', `${cookie}; ${cookie}`).expect(401);
  });

  it('authorizes both creation paths using body project_id, never query precedence', async () => {
    for (const endpoint of ['/api/chatCreate', '/api/chats/chatCreate']) {
      await supertest(app).post(endpoint).set('Cookie', cookie).send({ project_id: 2, mode: 'plan', name: 'denied' }).expect(403);
      await supertest(app).post(`${endpoint}?projectId=1`).set('Cookie', cookie).send({ project_id: 2, mode: 'plan', name: 'denied' }).expect(400);
      const result = await supertest(app).post(endpoint).set('Cookie', cookie).send({ project_id: '1', mode: 'plan', name: 'allowed' }).expect(201);
      assert.equal(result.body.project_id, 1);
    }
    assert.equal(db.prepare("SELECT count(*) n FROM chat_sessions WHERE name = 'denied'").get().n, 0);
  });

  it('authorizes existing project validation without blocking creation validation', async () => {
    await supertest(app).post('/api/projects/validate').set('Cookie', cookie)
      .send({ id: 2, step: 'name', name: 'unused' }).expect(403);
    await supertest(app).post('/api/projects/validate').set('Cookie', cookie)
      .send({ id: '1junk', step: 'name', name: 'unused' }).expect(400);
    await supertest(app).post('/api/projects/validate').set('Cookie', cookie)
      .send({ id: 1, step: 'name', name: 'a' }).expect(200);
    await supertest(app).post('/api/projects/validate').set('Cookie', cookie)
      .send({ step: 'name', name: 'unused' }).expect(200);
  });

  it('covers direct body.id aliases and rejects admin parent mismatches', async () => {
    for (const endpoint of ['/api/chatOpen', '/api/chatDelete']) {
      await supertest(app).post(endpoint).set('Cookie', cookie).send({ id: 20, project_id: 2 }).expect(403);
      await supertest(app).post(endpoint).set('Cookie', adminCookie).send({ id: 20, project_id: 1 }).expect(404);
      await supertest(app).post(endpoint).set('Cookie', cookie).send({ id: 999, project_id: 1 }).expect(404);
    }
    assert.equal(db.prepare('SELECT count(*) n FROM chat_sessions').get().n, 2);
  });

  it('protects every chat workflow and read/write family before side effects', async () => {
    const before = db.prepare('SELECT * FROM chat_sessions WHERE id = 20').get();
    for (const route of ['collectNext', 'startDomainPlanning', 'generateRequirement', 'continueFinalAssessment', 'generatePlan', 'saveRequirement']) {
      await supertest(app).post(`/api/chats/${route}`).set('Cookie', cookie).send({ chatId: 20, content: 'denied' }).expect(403);
    }
    for (const route of ['requirement/regenerate', 'requirement/retry', 'verify/retry', 'domain/retry', 'final_assessment/retry', 'upload-requirement', 'stop', 'resume']) {
      await supertest(app).post(`/api/chats/20/${route}`).set('Cookie', cookie).send({}).expect(403);
    }
    for (const route of ['/api/chats/chatMessages?chatId=20', '/api/chats/requirementFile?chatId=20', '/api/chats/20/requirement/outlines', '/api/domains?chatId=20']) {
      await supertest(app).get(route).set('Cookie', cookie).expect(403);
      await supertest(app).get(`${route}${route.includes('?') ? '&' : '?'}projectId=1`).set('Cookie', adminCookie).expect(404);
    }
    await supertest(app).post('/api/domains/startFinalAssessment').set('Cookie', cookie).send({ chatId: 20 }).expect(403);
    assert.deepEqual(db.prepare('SELECT * FROM chat_sessions WHERE id = 20').get(), before);
    assert.equal(fs.existsSync(path.join(tmp, 'storage')), false);
    await supertest(app).get('/api/chats/chatMessages?chatId=10').set('Cookie', cookie).expect(200);
    await supertest(app).get('/api/chats/chatMessages?chatId=20').set('Cookie', otherCookie).expect(200);
  });

  it('derives messages from chat ownership, including inconsistent historical metadata', async () => {
    const msg = insertChatMessage({ chat_id: 20, project_id: 1, stage: 'domain', role: 'user', message: 'foreign' });
    await supertest(app).delete('/api/chats/chatMessage').set('Cookie', cookie).send({ id: msg.id }).expect(403);
    await supertest(app).delete('/api/chats/chatMessage').set('Cookie', adminCookie).send({ id: msg.id, chatId: 10 }).expect(404);
    assert.ok(db.prepare('SELECT id FROM chat_messages WHERE id = ?').get(msg.id));
    await supertest(app).delete('/api/chats/chatMessage').set('Cookie', otherCookie).send({ id: msg.id }).expect(200);
    await supertest(app).delete('/api/chats/chatMessage').set('Cookie', cookie).send({ id: msg.id }).expect(404);
    await supertest(app).post('/api/chats/chatMessage').set('Cookie', adminCookie).send({ chat_id: 20, project_id: 1, stage: 'domain', role: 'user', message: 'bad' }).expect(404);
    const result = await supertest(app).post('/api/chats/chatMessage').set('Cookie', cookie).send({ chat_id: '10', project_id: '1', stage: 'domain', role: 'user', message: 'allowed' }).expect(201);
    assert.equal(result.body.project_id, 1);
    assert.equal(result.body.chat_id, 10);
  });

  it('checks domain question -> domain -> chat before answer mutation', async () => {
    await supertest(app).post('/api/domains/saveAnswer').set('Cookie', cookie).send({ chatId: 20, questionId: questionB, selectedOption: 0 }).expect(403);
    for (const auth of [cookie, adminCookie]) {
      await supertest(app).post('/api/domains/saveAnswer').set('Cookie', auth).send({ chatId: 10, questionId: questionB, selectedOption: 0 }).expect(404);
      await supertest(app).post('/api/domains/saveAnswer').set('Cookie', auth).send({ chatId: 10, questionId: '1junk' }).expect(400);
    }
    assert.equal(db.prepare('SELECT count(*) n FROM domain_answers').get().n, 0);
    await supertest(app).post('/api/domains/saveAnswer').set('Cookie', adminCookie).send({ chatId: 10, questionId: questionA, domain_id: 999 }).expect(404);
    await supertest(app).post('/api/domains/saveAnswer').set('Cookie', cookie).send({ chatId: 10, questionId: questionA, selectedOption: 0 }).expect(200);
  });

  it('checks every nested execution-job endpoint before early responses or external work', async () => {
    const before = getJob(jobB);
    const calls: unknown[] = [];
    const original = wsManager.broadcast;
    wsManager.broadcast = (...args) => { calls.push(args); };
    try {
      for (const auth of [cookie, adminCookie]) {
        for (const route of ['reset', 'reset-plan', 'stop']) {
          await supertest(app).post(`/api/projects/1/jobs/${jobB}/${route}`).set('Cookie', auth).send({}).expect(404);
        }
        for (const route of ['started-at', 'container-logs', 'state', 'agent-status']) {
          await supertest(app).get(`/api/projects/1/jobs/${jobB}/${route}`).set('Cookie', auth).expect(404);
          await supertest(app).get(`/api/projects/1/jobs/999/${route}`).set('Cookie', auth).expect(404);
        }
        await supertest(app).patch(`/api/projects/1/jobs/${jobB}`).set('Cookie', auth).send({ title: 'bad' }).expect(404);
      }
      await supertest(app).get(`/api/projects/2/jobs/${jobB}/state`).set('Cookie', cookie).expect(403);
      await supertest(app).get(`/api/projects/1/jobs/${jobA}junk/state`).set('Cookie', adminCookie).expect(400);
      assert.deepEqual(getJob(jobB), before);
      assert.equal(calls.length, 0);
      for (const route of ['started-at', 'container-logs', 'state', 'agent-status']) {
        await supertest(app).get(`/api/projects/1/jobs/${jobA}/${route}`).set('Cookie', cookie).expect(200);
      }
    } finally { wsManager.broadcast = original; }
  });

  it('validates an entire batch, rejecting duplicates and bad statuses without partial changes', async () => {
    const before = getJob(jobA);
    for (const auth of [cookie, adminCookie]) {
      for (const ids of [[jobA, jobB], [jobA, 999]]) {
        await supertest(app).post('/api/projects/1/jobs/set-status').set('Cookie', auth).send({ jobIds: ids, status: 'COMPLETED' }).expect(404);
        await supertest(app).delete('/api/projects/1/jobs').set('Cookie', auth).send({ jobIds: ids }).expect(404);
      }
      for (const ids of [[jobA, jobA], [jobA, '1junk'], null, '1', [0]]) {
        await supertest(app).post('/api/projects/1/jobs/set-status').set('Cookie', auth).send({ jobIds: ids, status: 'COMPLETED' }).expect(400);
      }
    }
    await supertest(app).post('/api/projects/1/jobs/set-status').set('Cookie', cookie).send({ jobIds: [jobA], status: 'INVALID' }).expect(400);
    assert.deepEqual(getJob(jobA), before);
    await supertest(app).post('/api/projects/1/jobs/set-status').set('Cookie', cookie).send({ jobIds: [String(jobA)], status: 'COMPLETED' }).expect(200);
    assert.equal(getJob(jobA)?.status, 'COMPLETED');
  });

  it('validates dependencies, both feature aliases, implementation references and source chats', async () => {
    const count = db.prepare('SELECT count(*) n FROM jobs').get().n;
    for (const body of [{ dependsOn: [jobB] }, { featureId: featureB }, { feature_id: featureB }, { implements_job_id: jobB }]) {
      for (const auth of [cookie, adminCookie]) {
        await supertest(app).post('/api/projects/1/jobs').set('Cookie', auth).send({ title: 'bad', ...body }).expect(404);
        await supertest(app).patch(`/api/projects/1/jobs/${jobA}`).set('Cookie', auth).send({ title: 'bad', ...body }).expect(404);
      }
    }
    await supertest(app).post('/api/projects/1/jobs').set('Cookie', cookie).send({ title: 'bad', featureId: 1, feature_id: 2 }).expect(400);
    await supertest(app).post('/api/projects/1/jobs').set('Cookie', cookie).send({ title: 'bad', dependsOn: [jobA, String(jobA)] }).expect(400);
    await supertest(app).post('/api/projects/1/create-jobs-from-stories').set('Cookie', adminCookie).send({ chatId: 20 }).expect(404);
    await supertest(app).post('/api/projects/2/create-jobs-from-stories').set('Cookie', cookie).send({ chatId: 20 }).expect(403);
    assert.equal(db.prepare('SELECT count(*) n FROM jobs').get().n, count);
    await supertest(app).post('/api/projects/1/jobs').set('Cookie', cookie).send({ title: 'allowed', dependsOn: [String(jobA)], implements_job_id: jobA }).expect(201);
    await supertest(app).post('/api/projects/1/jobs').set('Cookie', cookie).send({ title: 'UI empty dependencies', dependsOn: null }).expect(201);
  });

  it('keeps plan jobs distinct and enforces same-chat dependencies and parents', async () => {
    for (const route of ['/api/plan/jobs?chatId=20', '/api/plan/blocks?chatId=20', '/api/plan/20/test-jobs']) {
      await supertest(app).get(route).set('Cookie', cookie).expect(403);
    }
    for (const route of ['retry', 'regenerate', 'generate-tests']) {
      await supertest(app).post(`/api/plan/20/${route}`).set('Cookie', cookie).send({}).expect(403);
    }
    await supertest(app).patch(`/api/plan/10/jobs/${planB}`).set('Cookie', adminCookie).send({ title: 'bad' }).expect(404);
    await supertest(app).delete(`/api/plan/10/jobs/${planB}`).set('Cookie', adminCookie).expect(404);
    await supertest(app).patch(`/api/plan/10/jobs/${planA}`).set('Cookie', cookie).send({ depends_on: [planB] }).expect(400);
    await supertest(app).patch(`/api/plan/10/jobs/${planA}junk`).set('Cookie', adminCookie).send({ title: 'bad' }).expect(400);
    await supertest(app).patch(`/api/plan/10/jobs/${planA}`).set('Cookie', cookie).send({ title: 'allowed' }).expect(200);
  });

  it('security-disabled mode bypasses membership, not resource integrity', async () => {
    setUiSetting('security_enabled', 'false');
    await supertest(app).get('/api/chats/chatMessages?chatId=20').expect(200);
    await supertest(app).post('/api/chatDelete').send({ id: 20, project_id: 1 }).expect(404);
    await supertest(app).post(`/api/projects/1/jobs/${jobB}/reset`).expect(404);
    await supertest(app).get('/api/chats/chatMessages?chatId=20junk').expect(400);
  });

  it('rechecks multipart aliases after parsing and before requirement writes', async () => {
    await supertest(app).post('/api/chats/10/upload-requirement').set('Cookie', adminCookie)
      .attach('requirement', Buffer.from('# synthetic'), 'requirement.md')
      .field('project_id', '2').expect(404);
    await supertest(app).post('/api/chats/10/upload-requirement').set('Cookie', adminCookie)
      .attach('requirement', Buffer.from('# synthetic'), 'requirement.md')
      .field('chatId', '20').expect(400);
    assert.equal(fs.existsSync(path.join(tmp, 'storage')), false);
  });
});
