import { afterEach, beforeEach, describe, it, mock } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'fs';
import os from 'os';
import path from 'path';
import express from 'express';
import supertest from 'supertest';
import Database from 'better-sqlite3';
import { closeDb, resetTestDb, initDb } from '@/lib/db';
import { signJwt } from '@/lib/auth';
import { getSessionSecret } from '@/lib/session';
import { apiRouter } from '@/api/router';
import { chatStorage } from '@/lib/chat-storage';

describe('upload and requirement security boundaries', () => {
  let root: string;
  let db: Database.Database;
  let request: ReturnType<typeof supertest>;
  let cookie: string;
  let otherCookie: string;
  let adminCookie: string;
  let previousRoot: string | undefined;
  let previousDb: string | undefined;

  beforeEach(async () => {
    root = fs.mkdtempSync(path.join(os.tmpdir(), 'upload-security-'));
    previousRoot = process.env.OPENVELO_TEMP_DATA_PATH;
    previousDb = process.env.OPENVELO_DB_PATH;
    process.env.OPENVELO_TEMP_DATA_PATH = path.join(root, 'storage');
    process.env.OPENVELO_DB_PATH = path.join(root, 'test.sqlite');
    db = new Database(':memory:');
    resetTestDb(db);
    initDb();
    db.exec(`
      INSERT OR REPLACE INTO ui_settings (key, value) VALUES ('security_enabled', 'true');
      INSERT INTO users (id, username, password_hash, role, enabled) VALUES
        (101, 'alice-security', 'synthetic', 'user', 1), (102, 'bob-security', 'synthetic', 'user', 1),
        (103, 'admin-security', 'synthetic', 'admin', 1);
      INSERT INTO projects (id, name, port) VALUES (101, 'alice-security', 9101), (102, 'bob-security', 9102);
      INSERT INTO groups (id, name) VALUES (101, 'alice-security'), (102, 'bob-security');
      INSERT INTO group_members (group_id, user_id) VALUES (101, 101), (102, 102);
      INSERT INTO group_projects (group_id, project_id) VALUES (101, 101), (102, 102);
      INSERT INTO chat_sessions (id, project_id, name, mode, stage, sub_stage) VALUES
        (101, 101, 'alice', 'requirement', 'verify', 'upload'),
        (102, 102, 'bob', 'requirement', 'verify', 'upload');
    `);
    const secret = getSessionSecret();
    cookie = `openvelo-token=${await signJwt({ userId: 101, username: 'alice-security', role: 'user' }, secret)}`;
    otherCookie = `openvelo-token=${await signJwt({ userId: 102, username: 'bob-security', role: 'user' }, secret)}`;
    adminCookie = `openvelo-token=${await signJwt({ userId: 103, username: 'admin-security', role: 'admin' }, secret)}`;
    // Fixture projects have no repo_url. Scheduled workflows stop in preparation
    // before any Git, mount, Docker, or agent work can execute.
    const app = express();
    app.use(express.json());
    app.set('upload', { single() { throw new Error('Injected storage must not be used'); } });
    app.use('/api', apiRouter);
    request = supertest(app);
  });

  afterEach(async () => {
    await new Promise(resolve => setImmediate(resolve));
    mock.restoreAll();
    closeDb();
    if (previousRoot === undefined) delete process.env.OPENVELO_TEMP_DATA_PATH;
    else process.env.OPENVELO_TEMP_DATA_PATH = previousRoot;
    if (previousDb === undefined) delete process.env.OPENVELO_DB_PATH;
    else process.env.OPENVELO_DB_PATH = previousDb;
    fs.rmSync(root, { recursive: true, force: true });
  });

  it('authenticates before multipart parsing and authorizes after fields following the file', async () => {
    const unauth = await request.post('/api/uploads/chatUpload').attach('wrong', Buffer.from('x'), 'a.md');
    assert.equal(unauth.status, 401);
    const denied = await request.post('/api/uploads/chatUpload').set('Cookie', cookie)
      .attach('file', Buffer.from('x'), 'a.md').field('chatId', '102');
    assert.equal(denied.status, 403);
    assert.equal(fs.existsSync(process.env.OPENVELO_TEMP_DATA_PATH!), false);
    const accepted = await request.post('/api/uploads/chatUpload').set('Cookie', otherCookie)
      .attach('file', Buffer.from('owned'), 'a.md').field('chatId', '102');
    assert.equal(accepted.status, 200);
    assert.equal(chatStorage(102, 102).read('a.md', 'uploads'), 'owned');
    assert.equal((await request.get('/api/uploads/chatFiles?chatId=102').set('Cookie', cookie)).status, 403);
    assert.equal((await request.delete('/api/uploads/chatFile').set('Cookie', cookie)
      .send({ chatId: 102, filename: 'a.md' })).status, 403);
    assert.equal(chatStorage(102, 102).read('a.md', 'uploads'), 'owned');
  });

  it('rejects malformed/duplicate selectors and mismatching project context, including admins', async () => {
    for (const value of ['101x', '1e2', '-1', '0', '9007199254740992', '101&chatId=101']) {
      assert.equal((await request.get(`/api/uploads/chatFiles?chatId=${value}`).set('Cookie', adminCookie)).status, 400);
    }
    const duplicate = await request.post('/api/uploads/chatUpload').set('Cookie', cookie)
      .attach('file', Buffer.from('x'), 'a.md').field('chatId', '101').field('chatId', '101');
    assert.equal(duplicate.status, 400);
    const mismatch = await request.post('/api/uploads/chatUpload').set('Cookie', adminCookie)
      .attach('file', Buffer.from('x'), 'a.md').field('chatId', '102').field('project_id', '101');
    assert.equal(mismatch.status, 404);
    assert.equal(fs.existsSync(process.env.OPENVELO_TEMP_DATA_PATH!), false);
  });

  it('bounds multipart files and fields before any storage creation', async () => {
    const large = await request.post('/api/uploads/chatUpload').set('Cookie', cookie)
      .field('chatId', '101').attach('file', Buffer.alloc(5 * 1024 * 1024 + 1), 'large.md');
    assert.equal(large.status, 413);
    const field = await request.post('/api/uploads/chatUpload').set('Cookie', cookie)
      .field('chatId', '101').field('oversized', 'x'.repeat(1025)).attach('file', Buffer.from('x'), 'a.md');
    assert.equal(field.status, 400);
    assert.equal(fs.existsSync(process.env.OPENVELO_TEMP_DATA_PATH!), false);
  });

  it('rejects both separators in raw multipart filenames without basename normalization', async () => {
    for (const filename of ['../escape.md', '..\\escape.md', '/absolute.md', 'C:\\escape.md']) {
      const boundary = 'test-security-boundary';
      const body = `--${boundary}\r\nContent-Disposition: form-data; name="file"; filename="${filename}"\r\nContent-Type: text/plain\r\n\r\nx\r\n--${boundary}\r\nContent-Disposition: form-data; name="chatId"\r\n\r\n101\r\n--${boundary}--\r\n`;
      const result = await request.post('/api/uploads/chatUpload').set('Cookie', cookie)
        .set('Content-Type', `multipart/form-data; boundary=${boundary}`).send(body);
      assert.equal(result.status, 400, filename);
    }
    assert.equal(fs.existsSync(process.env.OPENVELO_TEMP_DATA_PATH!), false);
  });

  it('lists only safe files and refuses linked uploads, linked ancestry, and traversal deletion', async () => {
    const storage = chatStorage(101, 101);
    storage.write('safe.md', 'safe', 'uploads', true);
    const sentinel = path.join(root, 'sentinel');
    fs.writeFileSync(sentinel, 'secret');
    fs.symlinkSync(sentinel, path.join(storage.directory('uploads')!, 'link.md'));
    const list = await request.get('/api/uploads/chatFiles?chatId=101').set('Cookie', cookie);
    assert.deepEqual(list.body.files, ['safe.md']);
    for (const filename of ['../REQUIREMENT.md', '..\\REQUIREMENT.md', 'link.md']) {
      assert.equal((await request.delete('/api/uploads/chatFile').set('Cookie', cookie)
        .send({ chatId: 101, filename })).status, 400);
    }
    assert.equal((await request.post('/api/uploads/chatUpload').set('Cookie', cookie)
      .field('chatId', '101').attach('file', Buffer.from('bad'), 'link.md')).status, 400);
    fs.rmSync(storage.directory('uploads')!, { recursive: true });
    fs.symlinkSync(root, path.join(storage.directory()!, 'uploads'), 'dir');
    assert.equal((await request.get('/api/uploads/chatFiles?chatId=101').set('Cookie', cookie)).status, 400);
    assert.equal((await request.post('/api/uploads/chatUpload').set('Cookie', cookie)
      .field('chatId', '101').attach('file', Buffer.from('bad'), 'a.md')).status, 400);
    assert.equal(fs.readFileSync(sentinel, 'utf8'), 'secret');
  });

  it('protects requirement read/save/current upload/old upload from file symlinks', async () => {
    const storage = chatStorage(101, 101);
    const dir = storage.directory('', true)!;
    const sentinel = path.join(root, 'sentinel');
    fs.writeFileSync(sentinel, 'secret');
    fs.symlinkSync(sentinel, path.join(dir, 'REQUIREMENT.md'));
    fs.symlinkSync(path.join(root, 'absent'), path.join(dir, 'OLD_REQUIREMENT.md'));
    assert.equal((await request.get('/api/chats/requirementFile?chatId=101').set('Cookie', cookie)).status, 400);
    assert.equal((await request.post('/api/chats/saveRequirement').set('Cookie', cookie)
      .send({ chatId: 101, content: 'bad' })).status, 400);
    assert.equal((await request.post('/api/chats/101/upload-requirement').set('Cookie', cookie)
      .attach('requirement', Buffer.from('bad'), 'a.md')).status, 400);
    assert.equal((await request.post('/api/uploads/uploadOldRequirement').set('Cookie', cookie)
      .attach('file', Buffer.from('bad'), 'a.md').field('chatId', '101')).status, 400);
    assert.equal(fs.readFileSync(sentinel, 'utf8'), 'secret');
    assert.equal(fs.existsSync(path.join(root, 'absent')), false);
    assert.equal((db.prepare('SELECT stage FROM chat_sessions WHERE id = 101').get() as { stage: string }).stage, 'verify');
  });

  it('preserves legitimate requirement flows and predictable temporary-file sentinels', async () => {
    const storage = chatStorage(101, 101);
    const dir = storage.directory('', true)!;
    const sentinel = path.join(root, 'sentinel');
    fs.writeFileSync(sentinel, 'unchanged');
    fs.symlinkSync(sentinel, path.join(dir, 'REQUIREMENT.md.tmp'));
    assert.equal((await request.post('/api/chats/saveRequirement').set('Cookie', cookie)
      .send({ chatId: 101, content: '# saved' })).status, 200);
    assert.equal((await request.get('/api/chats/requirementFile?chatId=101').set('Cookie', cookie)).text, '# saved');
    assert.equal((await request.post('/api/chats/101/upload-requirement').set('Cookie', cookie)
      .attach('requirement', Buffer.from('# uploaded'), 'a.txt')).status, 200);
    assert.equal(storage.read('REQUIREMENT.md'), '# uploaded');
    assert.equal(fs.readFileSync(sentinel, 'utf8'), 'unchanged');
    db.prepare("UPDATE chat_sessions SET stage = 'verify', sub_stage = 'upload' WHERE id = 101").run();
    assert.equal((await request.post('/api/uploads/uploadOldRequirement').set('Cookie', cookie)
      .attach('file', Buffer.from('# old'), 'old.md').field('chatId', '101')).status, 201);
    assert.equal(storage.read('OLD_REQUIREMENT.md'), '# old');
    assert.equal((db.prepare('SELECT sub_stage FROM chat_sessions WHERE id = 101').get() as { sub_stage: string }).sub_stage, 'analysis');
  });

  it('rejects cross-chat directory links for all requirement flows', async () => {
    const other = chatStorage(102, 102);
    other.write('REQUIREMENT.md', 'secret', '', true);
    fs.symlinkSync(other.directory()!, path.join(process.env.OPENVELO_TEMP_DATA_PATH!, 'chats', '101-101'), 'dir');
    assert.equal((await request.get('/api/chats/requirementFile?chatId=101').set('Cookie', cookie)).status, 400);
    assert.equal((await request.post('/api/chats/saveRequirement').set('Cookie', cookie)
      .send({ chatId: 101, content: 'bad' })).status, 400);
    assert.equal((await request.post('/api/chats/101/upload-requirement').set('Cookie', cookie)
      .attach('requirement', Buffer.from('bad'), 'a.md')).status, 400);
    assert.equal((await request.post('/api/uploads/uploadOldRequirement').set('Cookie', cookie)
      .attach('file', Buffer.from('bad'), 'a.md').field('chatId', '101')).status, 400);
    assert.equal(other.read('REQUIREMENT.md'), 'secret');
    assert.equal(other.read('OLD_REQUIREMENT.md'), undefined);
  });

  it('rejects post-file parent mismatch on path uploads before writing or transitioning', async () => {
    const result = await request.post('/api/chats/101/upload-requirement').set('Cookie', adminCookie)
      .attach('requirement', Buffer.from('bad'), 'a.md').field('project_id', '102');
    assert.equal(result.status, 404);
    assert.equal(fs.existsSync(process.env.OPENVELO_TEMP_DATA_PATH!), false);
    assert.equal((db.prepare('SELECT stage FROM chat_sessions WHERE id = 101').get() as { stage: string }).stage, 'verify');
  });

  it('preserves existing requirement and stage on atomic replacement failure', async () => {
    const storage = chatStorage(101, 101);
    storage.write('REQUIREMENT.md', 'original', '', true);
    mock.method(fs, 'renameSync', () => { throw new Error('simulated disk failure'); });
    const result = await request.post('/api/chats/101/upload-requirement').set('Cookie', cookie)
      .attach('requirement', Buffer.from('replacement'), 'a.md');
    assert.equal(result.status, 500);
    assert.equal(storage.read('REQUIREMENT.md'), 'original');
    assert.deepEqual(fs.readdirSync(storage.directory()!), ['REQUIREMENT.md']);
    assert.equal((db.prepare('SELECT stage FROM chat_sessions WHERE id = 101').get() as { stage: string }).stage, 'verify');
  });

  it('does not delete a successfully saved requirement if the DB transition fails', async () => {
    const storage = chatStorage(101, 101);
    storage.write('REQUIREMENT.md', 'original', '', true);
    db.exec("CREATE TRIGGER fail_transition BEFORE UPDATE ON chat_sessions BEGIN SELECT RAISE(FAIL, 'test failure'); END");
    const result = await request.post('/api/chats/101/upload-requirement').set('Cookie', cookie)
      .attach('requirement', Buffer.from('replacement'), 'a.md');
    assert.equal(result.status, 500);
    assert.equal(storage.read('REQUIREMENT.md'), 'replacement');
    assert.deepEqual(fs.readdirSync(storage.directory()!), ['REQUIREMENT.md']);
  });

  it('denies old requirement upload to another user and preserves security-disabled bootstrap', async () => {
    assert.equal((await request.post('/api/uploads/uploadOldRequirement').set('Cookie', cookie)
      .attach('file', Buffer.from('bad'), 'a.md').field('chatId', '102')).status, 403);
    assert.equal(fs.existsSync(process.env.OPENVELO_TEMP_DATA_PATH!), false);
    db.prepare("UPDATE ui_settings SET value = 'false' WHERE key = 'security_enabled'").run();
    assert.equal((await request.post('/api/uploads/chatUpload').field('chatId', '101')
      .attach('file', Buffer.from('bootstrap'), 'a.md')).status, 200);
    assert.equal((await request.delete('/api/uploads/chatFile').send({ chatId: 101, filename: 'a.md' })).status, 200);
  });
});
