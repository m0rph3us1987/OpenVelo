import assert from 'node:assert/strict';
import { after, beforeEach, mock, test } from 'node:test';
import childProcess from 'node:child_process';
import express from 'express';
import supertest from 'supertest';
import Database from 'better-sqlite3';
import { closeDb, getDb, initDb, resetTestDb } from '@/lib/db';
import { projectsRouter } from '@/api/routes/projects';

const app = express();
app.use(express.json(), projectsRouter);
beforeEach(() => {
  resetTestDb(new Database(':memory:'));
  initDb();
  getDb().prepare("INSERT INTO projects (id, name, port) VALUES (1, 'first', 9001), (2, 'second', 9002)").run();
  getDb().prepare("INSERT INTO jobs (id, project_id, title, description, container_id) VALUES (1, 1, 'job', '', 'safe-container')").run();
});
after(() => { mock.restoreAll(); closeDb(); });

test('inspection uses arguments without a shell and preserves timeout/failure behavior', async () => {
  const inspect = mock.method(childProcess, 'execFileSync', (file, args, options) => {
    assert.equal(file, 'docker');
    assert.deepEqual(args, ['inspect', '--format={{.State.StartedAt}}', 'safe-container']);
    assert.equal(options?.timeout, 5000);
    assert.equal(options?.encoding, 'utf-8');
    assert.ok(!options?.shell);
    return '2026-09-11T00:00:00Z\n';
  });
  try {
    const response = await supertest(app).get('/1/jobs/1/started-at');
    assert.equal(response.status, 200);
    assert.deepEqual(response.body, { startedAt: '2026-09-11T00:00:00Z' });
    inspect.mock.mockImplementation(() => { throw new Error('synthetic timeout'); });
    assert.deepEqual((await supertest(app).get('/1/jobs/1/started-at')).body, { startedAt: null });
  } finally { inspect.mock.restore(); }
});

test('malformed container IDs and cross-project requests never execute Docker', async () => {
  const inspect = mock.method(childProcess, 'execFileSync', () => { throw new Error('must not execute'); });
  try {
    for (const value of ['id; command', '$(command)', '--help', '../container', 'id\ncommand', null]) {
      getDb().prepare('UPDATE jobs SET container_id = ? WHERE id = 1').run(value);
      assert.deepEqual((await supertest(app).get('/1/jobs/1/started-at')).body, { startedAt: null });
    }
    getDb().prepare("UPDATE jobs SET container_id = 'safe-container' WHERE id = 1").run();
    assert.equal((await supertest(app).get('/2/jobs/1/started-at')).status, 404);
    assert.equal(inspect.mock.callCount(), 0);
  } finally { inspect.mock.restore(); }
});
