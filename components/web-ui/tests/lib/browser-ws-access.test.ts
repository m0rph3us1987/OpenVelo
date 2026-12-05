import { describe, it, beforeEach, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { once } from 'node:events';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import Database from 'better-sqlite3';
import { WebSocket, WebSocketServer } from 'ws';
import { initDb, resetTestDb, closeDb, setUiSetting, insertLocalJob, getUserById } from '@/lib/db';
import { authenticateBrowserUpgrade, authorizeBrowserSubscription } from '@/lib/browser-ws-access';
import { parseResourceId, parseResourceIds, ResourceAccessError } from '@/lib/resource-access';
import { signJwt } from '@/lib/auth';
import { getSessionSecret } from '@/lib/session';

describe('browser WebSocket admission', () => {
  let db: Database.Database;
  let tmp: string;
  let cookie: string;
  let adminCookie: string;
  let jobA: number;
  let jobB: number;
  const previousDbPath = process.env.OPENVELO_DB_PATH;

  beforeEach(async () => {
    tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'openvelo-browser-ws-'));
    process.env.OPENVELO_DB_PATH = path.join(tmp, 'test.sqlite');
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
    `);
    jobA = insertLocalJob(1, { title: 'a' }).id;
    jobB = insertLocalJob(2, { title: 'b' }).id;
    cookie = `openvelo-token=${await signJwt({ userId: 1, username: 'alice', role: 'user' }, getSessionSecret())}`;
    adminCookie = `openvelo-token=${await signJwt({ userId: 3, username: 'admin', role: 'admin' }, getSessionSecret())}`;
  });

  afterEach(() => {
    closeDb();
    fs.rmSync(tmp, { recursive: true, force: true });
    if (previousDbPath === undefined) delete process.env.OPENVELO_DB_PATH;
    else process.env.OPENVELO_DB_PATH = previousDbPath;
  });

  it('strict IDs reject coercion, unsafe numbers and duplicate batch members', () => {
    for (const id of [undefined, null, true, false, {}, [], [1], 0, -1, 1.1, NaN, Infinity, '01', '1e0', '1.0', '+1', ' 1', '1 ', '1x', Number.MAX_SAFE_INTEGER + 1]) {
      assert.throws(() => parseResourceId(id), ResourceAccessError);
    }
    assert.equal(parseResourceId('9007199254740991'), Number.MAX_SAFE_INTEGER);
    assert.deepEqual(parseResourceIds([1, '2']), [1, 2]);
    assert.throws(() => parseResourceIds([1, '1']), ResourceAccessError);
  });

  it('resolves all subscription kinds and rejects malformed, duplicate and ambiguous forms for admins too', () => {
    const user = getUserById(1)!;
    const admin = getUserById(3)!;
    const resolve = (route: string, actor = user) => authorizeBrowserSubscription(new URL(route, 'http://localhost'), actor);
    assert.deepEqual(resolve('/ws?projectId=1'), { kind: 'project', id: 1 });
    assert.deepEqual(resolve('/ws?chatId=10'), { kind: 'chat', id: 10 });
    assert.deepEqual(resolve(`/ws?jobId=${jobA}`), { kind: 'job', id: jobA });
    assert.deepEqual(resolve('/ws/stage/plan-generation?chatId=10'), { kind: 'stage', id: 10, stage: 'plan-generation' });
    assert.deepEqual(resolve(`/api/vnc/${jobA}`), { kind: 'vnc', id: jobA });
    for (const route of ['/ws', '/ws?projectId=1&chatId=10', '/ws?jobId=1&jobId=1', '/ws?chatId=10&chatId=20', '/ws?projectId=1junk', '/ws?projectId=9007199254740992', '/ws?chatId=010', '/ws?chatId=10&unknown=1', '/ws/stage/plan?chatId=10&projectId=1', '/ws/stage/plan?chatId=10&chatId=10', '/ws/stage/plan/extra?chatId=10', '/ws/stage/plan?jobId=1', '/api/vnc/1junk', '/api/vnc/1/extra', '/api/vnc/01', '/api/vnc/1?jobId=1']) {
      assert.throws(() => resolve(route, admin), (err: ResourceAccessError) => err.status === 400, route);
    }
    for (const route of ['/ws?projectId=2', '/ws?chatId=20', `/ws?jobId=${jobB}`, '/ws/stage/plan?chatId=20', `/api/vnc/${jobB}`]) {
      assert.throws(() => resolve(route), (err: ResourceAccessError) => err.status === 403);
      assert.ok(resolve(route, admin));
    }
    for (const route of ['/ws?projectId=999', '/ws?chatId=999', '/ws?jobId=999', '/ws/stage/plan?chatId=999', '/api/vnc/999']) {
      assert.throws(() => resolve(route, admin), (err: ResourceAccessError) => err.status === 404);
    }
    assert.throws(() => authorizeBrowserSubscription(new URL('http://localhost/ws?chatId=bad'), null), (err: ResourceAccessError) => err.status === 401);
  });

  it('real handshakes reject before upgrade, registration, state delivery or VNC dispatch', async () => {
    const server = createServer();
    const wss = new WebSocketServer({ noServer: true });
    const admitted: string[] = [];
    let vncDispatches = 0;
    server.on('upgrade', async (req, socket, head) => {
      try {
        const user = await authenticateBrowserUpgrade(req);
        const subscription = authorizeBrowserSubscription(new URL(req.url!, 'http://localhost'), user);
        if (subscription.kind === 'vnc') vncDispatches++;
        wss.handleUpgrade(req, socket, head, ws => {
          admitted.push(subscription.kind);
          ws.send(JSON.stringify({ type: 'connected', subscription }));
        });
      } catch (err) {
        const status = err instanceof ResourceAccessError ? err.status : 500;
        socket.end(`HTTP/1.1 ${status} Rejected\r\nConnection: close\r\n\r\n`);
      }
    });
    server.listen(0, '127.0.0.1');
    await once(server, 'listening');
    const port = (server.address() as { port: number }).port;
    const dial = (route: string, auth?: string) => new Promise<number>((resolve, reject) => {
      const ws = new WebSocket(`ws://127.0.0.1:${port}${route}`, { headers: auth ? { Cookie: auth } : {} });
      ws.on('error', reject);
      ws.on('unexpected-response', (_req, res) => { res.resume(); ws.terminate(); resolve(res.statusCode!); });
      ws.on('message', () => { ws.close(); resolve(101); });
    });
    try {
      for (const route of ['/ws?projectId=2', '/ws?chatId=20', `/ws?jobId=${jobB}`, '/ws/stage/plan?chatId=20', `/api/vnc/${jobB}`]) {
        assert.equal(await dial(route), 401);
        assert.equal(await dial(route, 'openvelo-token=invalid'), 401);
        assert.equal(await dial(route, cookie), 403);
      }
      assert.equal(await dial('/ws?chatId=10&chatId=10', adminCookie), 400);
      assert.equal(await dial('/api/vnc/1/extra', adminCookie), 400);
      assert.equal(await dial('/ws?chatId=999', adminCookie), 404);
      assert.deepEqual(admitted, []);
      assert.equal(vncDispatches, 0);
      for (const route of ['/ws?projectId=1', '/ws?chatId=10', `/ws?jobId=${jobA}`, '/ws/stage/plan?chatId=10', `/api/vnc/${jobA}`]) {
        assert.equal(await dial(route, cookie), 101);
      }
      assert.deepEqual(admitted, ['project', 'chat', 'job', 'stage', 'vnc']);
      assert.equal(vncDispatches, 1);
      db.prepare('UPDATE users SET enabled = 0 WHERE id = 1').run();
      assert.equal(await dial('/ws?chatId=10', cookie), 401);
      assert.equal(await dial('/ws?chatId=10', `${adminCookie}; ${adminCookie}`), 401);
      setUiSetting('security_enabled', 'false');
      assert.equal(await dial('/ws?chatId=20'), 101);
      assert.equal(await dial('/ws?chatId=20junk'), 400);
      assert.equal(await dial('/ws?chatId=999'), 404);
    } finally {
      for (const ws of wss.clients) ws.terminate();
      wss.close();
      await new Promise<void>(resolve => server.close(() => resolve()));
    }
  });
});
