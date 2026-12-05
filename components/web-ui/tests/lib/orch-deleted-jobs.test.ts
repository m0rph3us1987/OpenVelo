import { test } from 'node:test';
import assert from 'node:assert/strict';
import { EventEmitter } from 'node:events';
import fs from 'node:fs';
import vm from 'node:vm';
import ts from 'typescript';
import { WebSocket } from 'ws';
import { OrchestratorRegistry } from '@/lib/orch-registry';
import { validateOrchestratorMessage, isStaleOrchestratorMessage } from '@/lib/orch-messages';

const updates = [
  { type: 'job_update', status: 'RUNNING', containerId: 'abc123' },
  { type: 'job_retry' }, { type: 'log', message: 'stale' },
  { type: 'job_log_chunk', chunk: 'stale\n' },
  { type: 'job_state', state: null }, { type: 'job_agent_status', state: null },
  { type: 'job_plan_update', entries: [] }, { type: 'job_usage_update', totalTokens: 10 },
];

test('stale classification never accepts malformed or foreign-project messages', () => {
  const lookup = (id: number) => id === 2 ? { project_id: 2 } : undefined;
  for (const update of updates) {
    assert.equal(isStaleOrchestratorMessage({ ...update, jobId: 1 }, 1, lookup), true);
    assert.equal(validateOrchestratorMessage({ ...update, jobId: 1 }, 1, lookup), false);
    assert.equal(isStaleOrchestratorMessage({ ...update, jobId: 2 }, 1, lookup), false);
    assert.equal(isStaleOrchestratorMessage({ ...update, jobId: 1, projectId: 2 }, 1, lookup), false);
    for (const jobId of [0, -1, 1.5, '1', undefined]) {
      assert.equal(isStaleOrchestratorMessage({ ...update, jobId }, 1, lookup), false);
    }
  }
  for (const data of [{ type: 'hello', projectId: 1 }, { type: 'goodbye', jobId: 1 },
    { type: 'unknown', jobId: 1 }, { type: 'job_update', jobId: 1, status: 'INVALID' },
    { type: 'job_state', jobId: 1, state: { jobId: 2 } }]) {
    assert.equal(isStaleOrchestratorMessage(data, 1, lookup), false);
  }
});

test('production handler discards deleted-job updates before effects and keeps other jobs connected', () => {
  // Execute the production connection handler without booting listeners, GBFS,
  // model discovery or a real database. Unprovided side-effect APIs fail the test.
  const source = fs.readFileSync(new URL('../../server.ts', import.meta.url), 'utf8');
  const start = source.indexOf('function handleOrchestratorConnection(');
  const end = source.indexOf('// -- VNC proxy:', start);
  assert.ok(start > 0 && end > start);
  const registry = new OrchestratorRegistry();
  const launch = registry.reserve(1)!;
  const jobs = new Map([[1, { project_id: 1 }], [2, { project_id: 2 }], [3, { project_id: 1 }]]);
  const effects: unknown[] = [];
  const socket = Object.assign(new EventEmitter(), {
    readyState: WebSocket.OPEN,
    sent: [] as string[],
    closes: [] as unknown[],
    send(frame: string) { this.sent.push(frame); },
    close(...args: unknown[]) { this.closes.push(args); },
  });
  const context = vm.createContext({
    WebSocket, orchestratorRegistry: registry, validateOrchestratorMessage, isStaleOrchestratorMessage,
    getProject: () => ({ id: 1 }), getJob: (id: number) => jobs.get(id),
    buildOrchestratorConfig: () => ({}), listLlmEndpointSecrets: () => [], getRunningJobsByProject: () => [],
    credentialsFromUrl: () => [], createCredentialRedactor: () => (s: string) => s,
    redactDiagnosticValue: (data: unknown) => { effects.push('redact'); return data; },
    wsManager: { broadcast: (...args: unknown[]) => effects.push(args) },
    WsKeys: { projectKey: (id: number) => `project:${id}` },
    startHeartbeat: () => undefined, clearInterval() {},
    console: { log() {}, error: (...args: unknown[]) => { throw new Error(`Unexpected handler failure: ${args}`); } },
  });
  const compiled = ts.transpileModule(source.slice(start, end), {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS },
  }).outputText;
  vm.runInContext(compiled, context);
  const send = (data: unknown) => socket.emit('message', Buffer.from(JSON.stringify(data)));
  try {
    context.handleOrchestratorConnection(socket, launch);
    send({ type: 'hello', projectId: 1 });
    send({ type: 'ready' });
    assert.equal(launch.ready, true);
    jobs.delete(1);
    effects.length = 0;
    const sent = socket.sent.length;
    for (const update of updates) send({ ...update, jobId: 1 });
    assert.deepEqual(effects, [], 'no redaction, DB mutation, pending reply, log or broadcast');
    assert.equal(socket.sent.length, sent);
    assert.deepEqual(socket.closes, []);
    assert.equal(registry.current(launch, socket as any), true);
    send({ type: 'log', jobId: 3, message: 'still connected' });
    assert.equal(effects.length, 2, 'live job still reaches redaction and broadcast');
    effects.length = 0;
    for (const update of updates) send({ ...update, jobId: 2 });
    assert.equal(socket.closes.length, updates.length);
    assert.ok(socket.closes.every(args => (args as unknown[])[0] === 1008));
    assert.deepEqual(effects, []);
  } finally { registry.revoke(launch); }
});
