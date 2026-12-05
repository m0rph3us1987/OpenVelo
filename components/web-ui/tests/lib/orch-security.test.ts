import assert from 'node:assert/strict';
import { test } from 'node:test';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { setTimeout as delay } from 'node:timers/promises';
import { WebSocket, WebSocketServer } from 'ws';
import { OrchestratorRegistry } from '../../src/lib/orch-registry';
import { validateOrchestratorMessage } from '../../src/lib/orch-messages';

test('launch credentials, duplicate sockets, stale callbacks and revocation are generation scoped', () => {
    const registry = new OrchestratorRegistry();
    let cleaned = 0;
    const first = registry.reserve(1, () => cleaned++)!;
    const other = registry.reserve(2)!;
    assert.match(first.token, /^[a-f0-9]{64}$/);
    assert.notEqual(first.token, other.token);
    assert.equal(registry.reserve(1), undefined);
    const params = new URLSearchParams('projectId=1');
    for (const auth of [undefined, '', 'Bearer short', `Bearer ${other.token}`]) {
        assert.equal(registry.authenticate(params, auth), undefined);
    }
    for (const query of ['projectId=01', 'projectId=1x', 'projectId=1&projectId=1', 'projectId=-1', 'projectId=9007199254740992']) {
        assert.equal(registry.authenticate(new URLSearchParams(query), `Bearer ${first.token}`), undefined);
    }
    assert.equal(registry.authenticate(params, `Bearer ${first.token}`), first);
    const socket = { close() {} } as WebSocket;
    const replacement = { close() {} } as WebSocket;
    assert.equal(registry.attach(first, socket), true);
    assert.equal(registry.authenticate(params, `Bearer ${first.token}`), undefined);
    assert.equal(registry.attach(first, replacement), false);
    first.initialized = true;
    assert.equal(registry.markReady(first, socket), true);
    assert.equal(registry.detach(first, socket), true);
    assert.equal(registry.authenticate(params, `Bearer ${first.token}`), first);
    assert.equal(registry.attach(first, replacement), true);
    assert.equal(first.initialized, true);
    assert.equal(registry.detach(first, socket), false);
    assert.equal(registry.markReady(first, socket), false);
    assert.equal(registry.current(first, socket), false);
    registry.revoke(first);
    const second = registry.reserve(1)!;
    assert.notEqual(second.generation, first.generation);
    assert.equal(registry.revoke(first), false);
    assert.equal(registry.authenticate(params, `Bearer ${first.token}`), undefined);
    assert.equal(registry.get(1), second);
    assert.equal(cleaned, 1);
    registry.revoke(second);
    registry.revoke(other);
});

test('startup and reconnect grace expiry revoke credentials exactly once', async () => {
    const registry = new OrchestratorRegistry(15, 15);
    let cleaned = 0;
    const launch = registry.reserve(1, () => cleaned++)!;
    await delay(40);
    assert.equal(registry.get(1), undefined);
    assert.equal(registry.revoke(launch), false);
    const reconnect = registry.reserve(1, () => cleaned++)!;
    const socket = { close() {} } as WebSocket;
    registry.attach(reconnect, socket);
    registry.markReady(reconnect, socket);
    registry.detach(reconnect, socket);
    const deadline = reconnect.deadline;
    await delay(5);
    const replacement = { close() {} } as WebSocket;
    registry.attach(reconnect, replacement);
    registry.detach(reconnect, replacement);
    assert.equal(reconnect.deadline, deadline, 'unready reconnect must not extend grace');
    await delay(40);
    assert.equal(registry.get(1), undefined);
    assert.equal(cleaned, 2);
});

test('all job-bearing messages reject foreign ownership and malformed runtime values', () => {
    const getJob = (id: number) => id === 1 ? { project_id: 1 } : { project_id: 2 };
    const messages = [
        { type: 'job_update', status: 'RUNNING', containerId: 'abc-123' },
        { type: 'job_retry' }, { type: 'log', message: 'hello' },
        { type: 'job_log_chunk', chunk: 'hello' },
        { type: 'job_state', state: null }, { type: 'job_agent_status', state: null },
        { type: 'job_plan_update', entries: [] }, { type: 'job_usage_update', totalTokens: 10 },
    ];
    for (const message of messages) {
        assert.equal(validateOrchestratorMessage({ ...message, jobId: 1 }, 1, getJob), true, message.type);
        for (const jobId of [2, 0, -1, 1.5, '1', undefined]) {
            assert.equal(validateOrchestratorMessage({ ...message, jobId }, 1, getJob), false, message.type);
        }
        assert.equal(validateOrchestratorMessage({ ...message, jobId: 1, projectId: 2 }, 1, getJob), false);
    }
    for (const data of [null, [], {}, { type: 'unknown' }, { type: 'get_next_jobs', count: -1 },
        { type: 'get_next_jobs', count: 101 }, { type: 'get_next_jobs', count: '2' },
        { type: 'job_update', jobId: 1, status: 'ADMIN' },
        { type: 'job_update', jobId: 1, status: 'RUNNING', containerId: 'x;touch /tmp/pwn' },
        { type: 'job_update', jobId: 1, status: 'RUNNING', vncHostPort: 65536 },
        { type: 'job_update', jobId: 1, status: 'RUNNING', agentAttempt: -1 },
        { type: 'job_state', jobId: 1, state: { jobId: 2 } },
        { type: 'job_usage_update', jobId: 1, cost: { amount: -1, currency: 'USD' } },
        { type: 'job_plan_update', jobId: 1, entries: [{}] },
    ]) assert.equal(validateOrchestratorMessage(data, 1, getJob), false);
});

test('real WS upgrades fail closed and reconnect only after authenticated socket detach', async () => {
    const registry = new OrchestratorRegistry();
    const launch = registry.reserve(1)!;
    const other = registry.reserve(2)!;
    const server = createServer();
    const wss = new WebSocketServer({ noServer: true });
    let accepted = 0;
    let mutations = 0;
    server.on('upgrade', (req, socket, head) => {
        const auth = registry.authenticate(new URL(req.url!, 'http://localhost').searchParams, req.headers.authorization);
        if (!auth) { socket.end('HTTP/1.1 401 Unauthorized\r\nConnection: close\r\n\r\n'); return; }
        wss.handleUpgrade(req, socket, head, ws => {
            assert.equal(registry.attach(auth, ws), true);
            accepted++;
            ws.on('close', () => registry.detach(auth, ws));
            ws.on('message', raw => {
                if (registry.current(auth, ws) && validateOrchestratorMessage(JSON.parse(raw.toString()), auth.projectId,
                    id => ({ project_id: id }))) mutations++;
                ws.send('processed');
            });
        });
    });
    server.listen(0, '127.0.0.1');
    await once(server, 'listening');
    const address = server.address() as { port: number };
    const url = `ws://127.0.0.1:${address.port}/api/orchestrator/ws?projectId=1`;
    const denied = (token?: string) => new Promise<void>((resolve, reject) => {
        const ws = new WebSocket(url, { headers: token ? { Authorization: `Bearer ${token}` } : {} });
        ws.on('open', () => { ws.terminate(); reject(new Error('Unexpected admission')); });
        ws.on('error', () => resolve());
    });
    try {
        await denied(); await denied('wrong'); await denied(other.token);
        assert.equal(accepted, 0);
        const ws = new WebSocket(url, { headers: { Authorization: `Bearer ${launch.token}` } });
        await once(ws, 'open');
        await denied(launch.token);
        ws.send(JSON.stringify({ type: 'job_retry', jobId: 2 }));
        await once(ws, 'message');
        assert.equal(mutations, 0);
        ws.send(JSON.stringify({ type: 'job_retry', jobId: 1 }));
        await once(ws, 'message');
        assert.equal(mutations, 1);
        ws.close(); await once(ws, 'close'); await delay(10);
        const replacement = new WebSocket(url, { headers: { Authorization: `Bearer ${launch.token}` } });
        await once(replacement, 'open');
        assert.equal(accepted, 2);
        registry.revoke(launch);
        await once(replacement, 'close');
        await denied(launch.token);
    } finally {
        registry.revoke(launch); registry.revoke(other);
        for (const ws of wss.clients) ws.terminate();
        wss.close();
        await new Promise<void>(resolve => server.close(() => resolve()));
    }
});
