import { after, it } from 'node:test';
import assert from 'node:assert/strict';
import Database from 'better-sqlite3';
import { resetTestDb, initDb, closeDb } from '@/lib/db';
import { setDiagnosticSecrets, redactDiagnostics } from '@/lib/diagnostic-redaction';
import { loggerService } from '@/lib/logger-service';
import { wsManager, WsKeys } from '@/lib/websocket-manager';
import { requestJobState, resolvePendingStateRequest } from '@/lib/job-state';
import { requestJobAgentStatus, resolvePendingAgentStatusRequest } from '@/lib/agent-status';
import type { WebSocket } from 'ws';
import type { JobStatus } from '@/lib/types';

resetTestDb(new Database(':memory:'));
initDb();
after(() => closeDb());

it('registered service secrets are removed from nested status and browser messages', async () => {
  const token = 'synthetic-worker/+secret';
  setDiagnosticSecrets('test-launch', [token]);
  const frames: string[] = [];
  const socket = { readyState: 1, send(text: string) { frames.push(text); }, close() {} };
  wsManager.register(WsKeys.projectKey(1), socket);
  try {
    wsManager.broadcast(WsKeys.projectKey(1), { message: token, plan: [{ content: encodeURIComponent(token) }] });
    assert.ok(!frames.join('').includes(token));
    assert.ok(!frames.join('').includes(encodeURIComponent(token)));
    const state = { stage: token, plan: [{ content: token }] } as JobStatus;
    const worker = { send() {} } as unknown as WebSocket;
    const pending = requestJobState(worker, 1);
    resolvePendingStateRequest(1, state);
    assert.equal((await pending).state?.stage, '[REDACTED]');
    const agent = requestJobAgentStatus(worker, 1);
    resolvePendingAgentStatusRequest(1, state, null, null);
    assert.equal((await agent).state?.stage, '[REDACTED]');
    assert.equal(state.stage, token, 'redaction must not mutate worker data');
  } finally {
    wsManager.unregister(socket);
    setDiagnosticSecrets('test-launch', []);
  }
  assert.equal(redactDiagnostics(token), token);
});

it('chat delta subscribers see no split secrets and receive the final unterminated line', () => {
  const token = 'synthetic-delta-secret';
  setDiagnosticSecrets('test-chat', [token]);
  const lines: string[] = [];
  const unsubscribe = loggerService.subscribe(99, line => lines.push(line));
  try {
    loggerService.appendChunk(99, 'before synthetic-delta-');
    loggerService.appendChunk(99, 'secret after');
    assert.deepEqual(lines, []);
    loggerService.flush(99);
    assert.deepEqual(lines, ['before [REDACTED] after']);
  } finally {
    unsubscribe();
    loggerService.clearChat(99);
    setDiagnosticSecrets('test-chat', []);
  }
});
