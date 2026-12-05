import { it, mock } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import childProcess from 'node:child_process';
import { EventEmitter } from 'node:events';
import { PassThrough } from 'node:stream';
import Database from 'better-sqlite3';
import { resetTestDb, initDb, closeDb } from '@/lib/db';
import { startOrAttachCloneJob, getCloneJobStatus, getProjectRepoLogPath, buildFinalRepoURL } from '@/lib/repo-clone';
import { wsManager, WsKeys } from '@/lib/websocket-manager';

it('Git receives credentials but split stdout/stderr never reach logs, status, or WS unredacted', async () => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'clone-redaction-'));
  const previousRoot = process.env.OPENVELO_TEMP_DATA_PATH;
  process.env.OPENVELO_TEMP_DATA_PATH = root;
  resetTestDb(new Database(':memory:'));
  initDb();
  const token = 'synthetic-clone-token/+@';
  const encoded = encodeURIComponent(token);
  const messages: string[] = [];
  const consoleLines: string[] = [];
  const socket = { readyState: 1, send(value: string) { messages.push(value); }, close() {} };
  wsManager.register(WsKeys.projectKey(901), socket);
  const log = mock.method(console, 'log', (...args: unknown[]) => { consoleLines.push(args.join(' ')); });
  const error = mock.method(console, 'error', (...args: unknown[]) => { consoleLines.push(args.join(' ')); });
  let receivedArgs: string[] = [];
  const spawn = mock.method(childProcess, 'spawn', (_command: string, args: string[]) => {
    receivedArgs = args;
    const proc = Object.assign(new EventEmitter(), { stdout: new PassThrough(), stderr: new PassThrough() });
    setImmediate(() => {
      const stdout = `remote output ${token}\n`;
      const stderr = `fatal https://old-user:old-password@example.test/repo ${encoded}`;
      for (const char of stdout) proc.stdout.write(char);
      for (const char of stderr) proc.stderr.write(char);
      proc.stdout.end();
      proc.stderr.end();
      proc.emit('close', 128);
    });
    return proc as unknown as ReturnType<typeof childProcess.spawn>;
  });
  try {
    startOrAttachCloneJob(901, { repoUrl: 'https://example.test/repo', repoPat: token, repoHost: 'github', stagingBranch: 'main' });
    for (let i = 0; i < 100 && getCloneJobStatus(901)?.running; i++) await new Promise(resolve => setTimeout(resolve, 5));
    assert.ok(receivedArgs.includes(buildFinalRepoURL('https://example.test/repo', token, 'github')));
    const status = getCloneJobStatus(901);
    assert.equal(status?.running, false);
    assert.match(status?.error || '', /exited with code 128/);
    const output = [fs.readFileSync(getProjectRepoLogPath(901), 'utf8'), ...consoleLines, ...messages, JSON.stringify(status)].join('\n');
    for (const secret of [token, encoded, 'old-user', 'old-password']) assert.ok(!output.includes(secret), secret);
    assert.ok(output.includes('example.test/repo'));
    assert.ok(output.includes('[REDACTED]'));
  } finally {
    spawn.mock.restore(); log.mock.restore(); error.mock.restore();
    wsManager.unregister(socket);
    closeDb();
    if (previousRoot === undefined) delete process.env.OPENVELO_TEMP_DATA_PATH;
    else process.env.OPENVELO_TEMP_DATA_PATH = previousRoot;
    fs.rmSync(root, { recursive: true, force: true });
  }
});
