import { describe, it, before, after } from 'node:test';
import assert from 'node:assert';
import fs from 'fs';
import path from 'path';
import Database from 'better-sqlite3';
import { initDb, resetTestDb, closeDb, getDb, createLlmEndpoint, createLlmModel } from '@/lib/db';
import { Agent2SessionClient, MissingEndpointError, WorkflowAbortError } from '@/lib/agent2-session-client';
import { loggerService } from '@/lib/logger-service';

const FAKE = path.join(process.cwd(), 'tests', 'fixtures', 'agent2', 'fake-session-server.mjs');
const CHAT_ID = 4242;

describe('Agent2SessionClient', () => {
  const chatDir = path.join(process.cwd(), 'temp_data', 'agent2-client-test');
  const extraDir = path.join(chatDir, 'extra');
  let client: Agent2SessionClient;
  let projectId: number;
  let unconfiguredId: number;
  const logs: string[] = [];
  let unsubscribe: () => void;

  before(async () => {
    fs.chmodSync(FAKE, 0o755);
    resetTestDb(new Database(':memory:'));
    initDb();
    const ep = createLlmEndpoint({
      name: 'Local', kind: 'openai_compat', dialect: 'openai_chat',
      base_url: 'http://llm.test/v1', auth: 'api_key', api_key: 'sk-test',
    });
    createLlmModel(ep.id, { model_id: 'm1', context_tokens: 64000 });
    projectId = Number(getDb()
      .prepare(`INSERT INTO projects (name, port, default_model, planning_model) VALUES ('p', 4000, 'Local/m1', 'Local/m1')`)
      .run().lastInsertRowid);
    unconfiguredId = Number(getDb()
      .prepare(`INSERT INTO projects (name, port, default_model) VALUES ('q', 4001, '')`)
      .run().lastInsertRowid);
    unsubscribe = loggerService.subscribe(CHAT_ID, (line) => logs.push(line));
    client = new Agent2SessionClient(CHAT_ID, chatDir, process.env, { binary: FAKE, allowPaths: [extraDir], pollIntervalMs: 50 });
    await client.ensureStarted();
  });

  after(() => {
    client?.shutdown();
    unsubscribe?.();
    closeDb();
    fs.rmSync(chatDir, { recursive: true, force: true });
  });

  it('starts the server, parsing the listening line', () => {
    assert.ok(client.isRunning);
    assert.ok(logs.some((l) => /agent2 session server ready on port \d+/.test(l)));
  });

  it('sends the resolved endpoint and returns the final text, logging tool calls', async () => {
    const sessionId = await client.createSession();
    assert.match(sessionId, /^ses_/);

    const result = await client.sendMessage(sessionId, 'plan it', { projectId, phase: 'planning' });
    const reply = JSON.parse(result.parts.find((p) => p.type === 'text')!.text!);
    assert.strictEqual(result.text, result.parts[0].text);
    assert.strictEqual(reply.body.text, 'plan it');
    assert.strictEqual(reply.body.endpoint.base_url, 'http://llm.test/v1');
    assert.strictEqual(reply.body.endpoint.model, 'm1');
    assert.strictEqual(reply.body.endpoint.api_key, 'sk-test');
    assert.strictEqual(reply.body.endpoint.context_tokens, 64000);

    assert.deepStrictEqual(reply.argv.slice(0, 5), ['-session-server', '-port', '0', '-workdir', chatDir]);
    assert.ok(reply.argv.includes('-allow-path'));
    assert.ok(reply.argv.includes(path.resolve(extraDir)));
    assert.strictEqual(fs.realpathSync(reply.cwd), fs.realpathSync(chatDir));

    assert.ok(logs.some((l) => l.includes('[READING] notes.md')), `tool call logged: ${JSON.stringify(logs)}`);
    assert.ok(logs.some((l) => l.includes('Looking around')));
    assert.strictEqual(logs.filter((l) => l.includes('[READING] notes.md')).length, 1, 'each tool call is logged once');

    const reconstructed = await client.reconstructSessionLogs(sessionId);
    assert.ok(reconstructed.includes('[READING] notes.md'));
  });

  it('throws a clear error when no endpoint is configured for the phase', async () => {
    const sessionId = await client.createSession();
    await assert.rejects(
      client.sendMessage(sessionId, 'x', { projectId: unconfiguredId, phase: 'chat' }),
      (e: Error) => e instanceof MissingEndpointError
        && /No LLM endpoint configured for phase chat — configure models in Settings → LLM Endpoints/.test(e.message),
    );
    await assert.rejects(client.sendMessage(sessionId, 'x', { projectId: 9999, phase: 'planning' }), MissingEndpointError);
  });

  it('aborts an in-flight message via the signal (server abort + WorkflowAbortError)', async () => {
    const sessionId = await client.createSession();
    const ac = new AbortController();
    const pending = client.sendMessage(sessionId, 'hang', { projectId, phase: 'planning' }, true, ac.signal);
    setTimeout(() => ac.abort(), 100);
    await assert.rejects(pending, WorkflowAbortError);
    // The server-side turn was cancelled too, so the session is idle again.
    const url = `${(client as unknown as { baseUrl: string }).baseUrl}/session/${sessionId}/message`;
    let busy = true;
    for (let i = 0; i < 40 && busy; i++) {
      busy = ((await (await fetch(url)).json()) as { busy: boolean }).busy;
      if (busy) await new Promise((r) => setTimeout(r, 25));
    }
    assert.strictEqual(busy, false);
  });

  it('maps a server-side abort (409) to WorkflowAbortError', async () => {
    const sessionId = await client.createSession();
    const pending = client.sendMessage(sessionId, 'hang', { projectId, phase: 'planning' }, true);
    await new Promise((r) => setTimeout(r, 100));
    await client.abortSession(sessionId);
    await assert.rejects(pending, WorkflowAbortError);
  });

  it('fails to start with a clear error when the binary is missing', async () => {
    const c = new Agent2SessionClient(CHAT_ID, chatDir, process.env, { binary: path.join(chatDir, 'nope') });
    await assert.rejects(c.ensureStarted());
    assert.strictEqual(c.isRunning, false);
  });
});
