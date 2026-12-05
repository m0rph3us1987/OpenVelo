import { test } from 'node:test';
import assert from 'node:assert/strict';
import Database from 'better-sqlite3';
import express from 'express';
import supertest from 'supertest';
import { apiRouter } from '@/api/router';
import { initDb, resetTestDb, closeDb, setUiSetting, insertLocalJob, getJob } from '@/lib/db';

test('create and patch persist canonical string dependencies for both edit dialogs', async () => {
  const db = new Database(':memory:');
  resetTestDb(db); initDb(); setUiSetting('security_enabled', 'false');
  db.exec("INSERT INTO projects (id, name, port) VALUES (1, 'a', 3001), (2, 'b', 3002)");
  const a = insertLocalJob(1, { title: 'a' });
  const b = insertLocalJob(1, { title: 'b' });
  const foreign = insertLocalJob(2, { title: 'foreign' });
  const app = express(); app.use(express.json()); app.use('/api', apiRouter);
  try {
    const created = await supertest(app).post('/api/projects/1/jobs')
      .send({ title: 'child', dependsOn: [a.id, String(b.id)] }).expect(201);
    const expected = [String(a.id), String(b.id)];
    assert.deepEqual(JSON.parse(created.body.depends_on), expected);
    assert.deepEqual(JSON.parse(getJob(created.body.id)!.depends_on!), expected);
    const edited = await supertest(app).patch(`/api/projects/1/jobs/${created.body.id}`)
      .send({ title: 'edited', dependsOn: JSON.parse(created.body.depends_on) }).expect(200);
    assert.deepEqual(JSON.parse(edited.body.depends_on), expected);
    for (const dependsOn of [[a.id, String(a.id)], [a.id, foreign.id]]) {
      const status = dependsOn[1] === String(a.id) ? 400 : 404;
      await supertest(app).patch(`/api/projects/1/jobs/${created.body.id}`).send({ dependsOn }).expect(status);
      assert.deepEqual(JSON.parse(getJob(created.body.id)!.depends_on!), expected);
    }
  } finally { closeDb(); }
});
