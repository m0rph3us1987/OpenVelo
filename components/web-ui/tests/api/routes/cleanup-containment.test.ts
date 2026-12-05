import { describe, it, beforeEach, afterEach, mock } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import os from 'node:os';
import childProcess from 'node:child_process';
import Database from 'better-sqlite3';
import express from 'express';
import supertest from 'supertest';
import { apiRouter } from '@/api/router';
import { initDb, resetTestDb, closeDb, setUiSetting, insertPlanJob } from '@/lib/db';
import { serveRegistry } from '@/lib/agent2-session-registry';
import { wsManager } from '@/lib/websocket-manager';
import { signJwt } from '@/lib/auth';
import { getSessionSecret } from '@/lib/session';

describe('mounted cleanup containment', () => {
  let db: Database.Database;
  let root: string;
  let storage: string;
  let cookie: string;
  let admin: string;
  const previous = process.env.OPENVELO_TEMP_DATA_PATH;
  const app = express();
  app.use(express.json());
  app.use('/api', apiRouter);

  beforeEach(async () => {
    root = fs.mkdtempSync(path.join(os.tmpdir(), 'cleanup-containment-'));
    storage = path.join(root, 'storage');
    process.env.OPENVELO_TEMP_DATA_PATH = storage;
    db = new Database(':memory:');
    resetTestDb(db); initDb(); setUiSetting('security_enabled', 'true');
    db.exec(`
      INSERT INTO users (id, username, password_hash, role) VALUES (1, 'alice', 'hash', 'user'), (2, 'admin', 'hash', 'admin');
      INSERT INTO projects (id, name, port) VALUES (1, 'a', 3001), (2, 'b', 3002);
      INSERT INTO groups (id, name) VALUES (1, 'a');
      INSERT INTO group_members (group_id, user_id) VALUES (1, 1);
      INSERT INTO group_projects (group_id, project_id) VALUES (1, 1);
      INSERT INTO chat_sessions (id, mode, project_id, name) VALUES (10, 'plan', 1, 'a'), (20, 'plan', 2, 'b');
    `);
    insertPlanJob({ chat_id: 10, job_index: 1, title: 'keep', description: '', requirement_line_mapping: '[]' });
    cookie = `openvelo-token=${await signJwt({ userId: 1, username: 'alice', role: 'user' }, getSessionSecret())}`;
    admin = `openvelo-token=${await signJwt({ userId: 2, username: 'admin', role: 'admin' }, getSessionSecret())}`;
    mock.method(serveRegistry, 'shutdown', () => {});
    mock.method(childProcess, 'spawn', () => { throw new Error('Unexpected process operation'); });
    mock.method(wsManager, 'broadcastToProject', () => {});
  });

  afterEach(() => {
    mock.restoreAll(); closeDb();
    if (previous === undefined) delete process.env.OPENVELO_TEMP_DATA_PATH;
    else process.env.OPENVELO_TEMP_DATA_PATH = previous;
    fs.rmSync(root, { recursive: true, force: true });
  });

  for (const level of ['chats', 'chat', 'artifact', 'dangling']) {
    for (const route of ['regenerate', 'delete']) {
      it(`${route} rejects ${level} links before process, DB or broadcast side effects`, async () => {
        const chat = path.join(storage, 'chats', '1-10');
        const other = path.join(root, 'other');
        fs.mkdirSync(path.join(other, '1-10', 'plan'), { recursive: true });
        fs.mkdirSync(path.join(other, 'plan'));
        fs.writeFileSync(path.join(other, 'plan', 'sentinel'), 'keep');
        fs.writeFileSync(path.join(other, '1-10', 'plan', 'sentinel'), 'keep');
        fs.mkdirSync(chat, { recursive: true });
        const linked = level === 'chats' ? path.dirname(chat) : level === 'chat' || level === 'dangling' ? chat :
          path.join(chat, route === 'delete' ? 'repository' : 'plan');
        fs.rmSync(linked, { recursive: true, force: true });
        fs.symlinkSync(level === 'dangling' ? path.join(root, 'absent') : other, linked, 'dir');
        const before = db.prepare('SELECT * FROM chat_sessions').all();
        for (const auth of [cookie, admin, undefined]) {
          setUiSetting('security_enabled', auth ? 'true' : 'false');
          const req = supertest(app).post(route === 'delete' ? '/api/chatDelete' : '/api/plan/10/regenerate');
          if (auth) req.set('Cookie', auth);
          await req.send({ id: 10 }).expect(400);
        }
        assert.deepEqual(db.prepare('SELECT * FROM chat_sessions').all(), before);
        assert.equal(db.prepare('SELECT count(*) n FROM plan_jobs').get().n, 1);
        assert.equal(fs.readFileSync(path.join(other, 'plan', 'sentinel'), 'utf8'), 'keep');
        assert.equal(fs.readFileSync(path.join(other, '1-10', 'plan', 'sentinel'), 'utf8'), 'keep');
        assert.equal((serveRegistry.shutdown as any).mock.callCount(), 0);
        assert.equal((childProcess.spawn as any).mock.callCount(), 0);
        assert.equal((wsManager.broadcastToProject as any).mock.callCount(), 0);
      });
    }
  }

  it('regeneration preflights nested links before deleting any artifact', async () => {
    const plan = path.join(storage, 'chats', '1-10', 'plan');
    fs.mkdirSync(plan, { recursive: true });
    fs.writeFileSync(path.join(plan, 'a.json'), '{}');
    fs.symlinkSync(path.join(root, 'missing'), path.join(plan, 'z.json'));
    await supertest(app).post('/api/plan/10/regenerate').set('Cookie', cookie).send({}).expect(400);
    assert.equal(fs.readFileSync(path.join(plan, 'a.json'), 'utf8'), '{}');
    assert.equal(db.prepare('SELECT count(*) n FROM plan_jobs').get().n, 1);
  });

  it('deletes a normal chat without following nested file links; missing storage remains missing', async () => {
    const chat = path.join(storage, 'chats', '1-10');
    fs.mkdirSync(chat, { recursive: true });
    const sentinel = path.join(root, 'sentinel');
    fs.writeFileSync(sentinel, 'keep');
    fs.symlinkSync(sentinel, path.join(chat, 'file-link'));
    await supertest(app).post('/api/chatDelete').set('Cookie', cookie).send({ id: 10 }).expect(200);
    assert.equal(fs.existsSync(chat), false);
    assert.equal(fs.readFileSync(sentinel, 'utf8'), 'keep');
    await supertest(app).post('/api/chatDelete').set('Cookie', admin).send({ id: 20 }).expect(200);
    assert.equal(fs.existsSync(path.join(storage, 'chats', '2-20')), false);
    assert.equal(db.prepare('SELECT count(*) n FROM chat_sessions').get().n, 0);
  });

  it('regenerates a normal plan and preserves other chat files', async () => {
    const chat = path.join(storage, 'chats', '1-10');
    fs.mkdirSync(path.join(chat, 'plan'), { recursive: true });
    fs.writeFileSync(path.join(chat, 'plan', 'job.json'), '{}');
    fs.writeFileSync(path.join(chat, 'REQUIREMENT.md'), 'keep');
    await supertest(app).post('/api/plan/10/regenerate').set('Cookie', cookie).send({}).expect(200);
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(fs.existsSync(path.join(chat, 'plan')), false);
    assert.equal(fs.readFileSync(path.join(chat, 'REQUIREMENT.md'), 'utf8'), 'keep');
    assert.equal(db.prepare('SELECT count(*) n FROM plan_jobs').get().n, 0);
    assert.equal(db.prepare('SELECT stage FROM chat_sessions WHERE id=10').get().stage, 'plan');
  });
});
