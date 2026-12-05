/**
 * Client for a single agent2 local session server
 * (`agent2 -session-server -port 0 -workdir <chatDir> [-allow-path <dir>]...`).
 *
 * Each instance owns one OS-level agent2 process (one per chatDir). The
 * child's stdin stays piped open so it exits when web-ui dies. While a
 * message is in flight the session transcript is polled and new tool calls
 * and assistant text are appended to the chat log.
 */

import { spawn, ChildProcess } from 'child_process';
import fs from 'fs';
import http from 'http';
import path from 'path';
import { loggerService } from '@/lib/logger-service';
import { resolveProjectPhaseEndpoint, type LlmEndpointConfig } from './db';
import type { ReasoningPhase } from './llm-endpoints';
import { redactDiagnostic } from './diagnostic-redaction';
import { getSkillsDir } from './skills';

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

/** Which project phase model to use for a message. */
export interface LlmTarget {
  projectId: number;
  phase: ReasoningPhase;
}

export interface MessagePart {
  type: string;
  text?: string;
}

export interface MessageResult {
  info: { id: string };
  parts: MessagePart[];
  text: string;
  usage?: { input_tokens: number; output_tokens: number; cached_tokens: number; reasoning_tokens: number };
}

interface TranscriptToolCall {
  id: string;
  name: string;
  arguments: string;
}

interface TranscriptMessage {
  role: 'user' | 'assistant' | 'tool';
  text: string;
  tool_calls?: TranscriptToolCall[] | null;
  tool_call_id?: string;
  is_error?: boolean;
}

// ---------------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------------

export class WorkflowAbortError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'WorkflowAbortError';
  }
}

export class MissingEndpointError extends Error {
  constructor(phase: string) {
    super(`No LLM endpoint configured for phase ${phase} — configure models in Settings → LLM Endpoints and select them in the project`);
    this.name = 'MissingEndpointError';
  }
}

/** Resolve the endpoint for a target, throwing MissingEndpointError when none is configured. */
export function resolveTargetEndpoint(target: LlmTarget | LlmEndpointConfig): LlmEndpointConfig {
  if ('kind' in target) return target;
  const endpoint = resolveProjectPhaseEndpoint(target.projectId, target.phase);
  if (!endpoint) throw new MissingEndpointError(target.phase);
  return endpoint;
}

// ---------------------------------------------------------------------------
// Binary discovery
// ---------------------------------------------------------------------------

function isExecutable(p: string): boolean {
  try {
    return fs.statSync(p).isFile();
  } catch {
    return false;
  }
}

/**
 * Locate the agent2 binary: `AGENT2_BIN`, else the dev build at
 * components/agent2/bin/agent2, else `agent2` on PATH (docker image).
 */
export function findAgent2Binary(): string | null {
  const fromEnv = process.env.AGENT2_BIN;
  if (fromEnv) return isExecutable(fromEnv) ? path.resolve(fromEnv) : null;

  const exe = process.platform === 'win32' ? 'agent2.exe' : 'agent2';
  const devCandidates = [
    path.resolve(process.cwd(), '..', 'agent2', 'bin', exe),
    path.resolve(process.cwd(), 'components', 'agent2', 'bin', exe),
  ];
  for (const c of devCandidates) {
    if (isExecutable(c)) return c;
  }
  for (const dir of (process.env.PATH ?? '').split(path.delimiter)) {
    if (!dir) continue;
    const c = path.join(dir, exe);
    if (isExecutable(c)) return c;
  }
  return null;
}

// ---------------------------------------------------------------------------
// HTTP helpers
// ---------------------------------------------------------------------------

interface HttpResult { status: number; data: unknown }

function httpRequest(method: string, url: string, body?: unknown, signal?: AbortSignal, timeoutMs = 3_600_000): Promise<HttpResult> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(new WorkflowAbortError('Aborted before request started'));
      return;
    }
    const payload = body === undefined ? undefined : JSON.stringify(body);
    const parsed = new URL(url);
    const headers: Record<string, string | number> = { Accept: 'application/json' };
    if (payload !== undefined) {
      headers['Content-Type'] = 'application/json';
      headers['Content-Length'] = Buffer.byteLength(payload);
    }
    let settled = false;
    const finish = (fn: () => void) => {
      if (settled) return;
      settled = true;
      if (signal) signal.removeEventListener('abort', onAbort);
      fn();
    };
    const req = http.request({
      hostname: parsed.hostname,
      port: parseInt(parsed.port, 10),
      path: parsed.pathname,
      method,
      headers,
    }, (res) => {
      let raw = '';
      res.setEncoding('utf8');
      res.on('data', (c) => { raw += c; });
      res.on('end', () => {
        let data: unknown = raw;
        try { data = JSON.parse(raw); } catch { /* keep raw */ }
        finish(() => resolve({ status: res.statusCode ?? 0, data }));
      });
      res.on('error', (err) => finish(() => reject(new Error(`Response stream error: ${err.message}`))));
    });
    req.setTimeout(timeoutMs, () => {
      req.destroy();
      finish(() => reject(new Error(`Request timed out after ${Math.round(timeoutMs / 1000)}s: ${method} ${parsed.pathname}`)));
    });
    req.on('error', (err) => finish(() => reject(err)));
    function onAbort() {
      try { req.destroy(); } catch { /* ignore */ }
      finish(() => reject(new WorkflowAbortError(`Aborted: ${method} ${parsed.pathname}`)));
    }
    if (signal) signal.addEventListener('abort', onAbort, { once: true });
    if (payload !== undefined) req.write(payload);
    req.end();
  });
}

function errorText(data: unknown): string {
  if (data && typeof data === 'object' && typeof (data as { error?: unknown }).error === 'string') {
    return (data as { error: string }).error;
  }
  return typeof data === 'string' ? data : JSON.stringify(data);
}

// ---------------------------------------------------------------------------
// Tool-call log formatting
// ---------------------------------------------------------------------------

function parseArgs(raw: string): Record<string, unknown> {
  try {
    const v = JSON.parse(raw || '{}');
    return v && typeof v === 'object' ? v as Record<string, unknown> : {};
  } catch {
    return {};
  }
}

function formatTodos(input: Record<string, unknown>): string {
  const todos = input['todos'] as Array<{ content?: string; status?: string } | undefined> | undefined;
  if (!Array.isArray(todos)) return '[TODOS]';
  const lines = ['[TODOS]:'];
  for (const todo of todos) {
    if (!todo) continue;
    const check = (todo.status ?? '').toLowerCase() === 'completed' ? '✓' : '○';
    lines.push(`  [${check}] ${todo.content ?? ''}`);
  }
  return lines.join('\n');
}

export function formatToolLog(name: string, rawArgs: string): string {
  const input = parseArgs(rawArgs);
  const str = (k: string) => (typeof input[k] === 'string' ? input[k] as string : '');
  switch (name) {
    case 'read_file':
      return `[READING] ${str('path') || 'unknown'}`;
    case 'write_file':
      return `[WRITING] ${str('path') || 'unknown'}`;
    case 'replace_file_content':
      return `[EDIT] ${str('path') || 'unknown'}`;
    case 'list_directory':
      return `[LIST] ${str('path') || '.'}`;
    case 'grep_search':
      return `[GREP] "${str('query')}" in ${str('path') || '.'}`;
    case 'bash_execute':
      return `[BASH]\n  - ${str('command')}`;
    case 'todo_write':
      return formatTodos(input);
    case 'git_inspect': {
      const args = Array.isArray(input['args']) ? (input['args'] as unknown[]).map(String).join(' ') : '';
      return `[GIT] ${str('subcommand')}${args ? ' ' + args : ''}`;
    }
    default:
      return `[TOOL] ${name}: ${JSON.stringify(input)}`;
  }
}

/** Log lines for transcript entries (assistant text and tool calls). */
function transcriptLogLines(messages: TranscriptMessage[]): string[] {
  const lines: string[] = [];
  for (const msg of messages) {
    if (msg.role !== 'assistant') continue;
    if (msg.text) lines.push(msg.text.endsWith('\n') ? msg.text : msg.text + '\n');
    for (const tc of msg.tool_calls ?? []) {
      lines.push(`\n${formatToolLog(tc.name, tc.arguments)}\n`);
    }
  }
  return lines;
}

// ---------------------------------------------------------------------------
// Main class
// ---------------------------------------------------------------------------

export interface Agent2SessionClientOptions {
  /** Binary to run (defaults to findAgent2Binary()). */
  binary?: string;
  /** Extra -allow-path directories (the SKILLS dir is always added). */
  allowPaths?: string[];
  /** Poll interval for tool-call logging (ms). */
  pollIntervalMs?: number;
  /** Start timeout (ms). */
  startTimeoutMs?: number;
}

export class Agent2SessionClient {
  private chatId: number;
  private _chatDir: string;
  private env: Record<string, string | undefined>;
  private opts: Agent2SessionClientOptions;

  private serverProcess: ChildProcess | null = null;
  private port = 0;
  private baseUrl = '';
  private startPromise: Promise<void> | null = null;

  /** Number of transcript entries already logged, per session. */
  private loggedCounts = new Map<string, number>();

  constructor(chatId: number, chatDir: string, env: Record<string, string | undefined>, opts: Agent2SessionClientOptions = {}) {
    this.chatId = chatId;
    this._chatDir = chatDir;
    this.env = env;
    this.opts = opts;
  }

  get chatDir(): string {
    return this._chatDir;
  }

  get isRunning(): boolean {
    return this.serverProcess !== null && this.port > 0;
  }

  // ---------------------------------------------------------------------------
  // Lifecycle
  // ---------------------------------------------------------------------------

  /** Ensure the server is running. Idempotent — safe to call multiple times. */
  async ensureStarted(): Promise<void> {
    if (this.startPromise) return this.startPromise;
    this.startPromise = this._start().catch((err) => {
      this.startPromise = null;
      throw err;
    });
    return this.startPromise;
  }

  private allowPaths(): string[] {
    const dirs = [getSkillsDir(), ...(this.opts.allowPaths ?? [])];
    return [...new Set(dirs.filter(Boolean).map((d) => path.resolve(d)))];
  }

  private _start(): Promise<void> {
    return new Promise((resolve, reject) => {
      const binary = this.opts.binary ?? findAgent2Binary();
      if (!binary) {
        const msg = 'agent2 binary not found — set AGENT2_BIN, build it with `npm run build:agent2`, or put `agent2` on PATH';
        loggerService.append(this.chatId, `${msg}\n`);
        reject(new Error(msg));
        return;
      }

      fs.mkdirSync(this._chatDir, { recursive: true });
      const args = ['-session-server', '-port', '0', '-workdir', this._chatDir];
      for (const dir of this.allowPaths()) args.push('-allow-path', dir);

      loggerService.append(this.chatId, `Starting agent2 session server…\n`);

      let proc: ChildProcess;
      try {
        proc = spawn(binary, args, {
          cwd: this._chatDir,
          env: this.env,
          stdio: ['pipe', 'pipe', 'pipe'],
        });
      } catch (err) {
        loggerService.append(this.chatId, `agent2 spawn failed: ${err}\n`);
        reject(new Error(`Failed to spawn agent2: ${err}`));
        return;
      }
      this.serverProcess = proc;
      // Swallow EPIPE when the child exits; stdin is kept open on purpose.
      proc.stdin?.on('error', () => { /* ignore */ });

      let ready = false;
      const timeoutMs = this.opts.startTimeoutMs ?? 15_000;
      const timeout = setTimeout(() => {
        if (ready) return;
        try { proc.kill(); } catch { /* ignore */ }
        reject(new Error(`agent2 session server did not report its port within ${Math.round(timeoutMs / 1000)} s`));
      }, timeoutMs);

      const tryParseLine = (line: string) => {
        if (ready) return;
        const m = line.match(/session-server listening on http:\/\/(127\.0\.0\.1|localhost):(\d+)/i);
        if (!m) return;
        ready = true;
        clearTimeout(timeout);
        this.port = parseInt(m[2], 10);
        this.baseUrl = `http://127.0.0.1:${this.port}`;
        loggerService.append(this.chatId, `agent2 session server ready on port ${this.port}\n`);
        resolve();
      };

      let stdoutBuf = '';
      proc.stdout?.on('data', (chunk: Buffer) => {
        stdoutBuf += chunk.toString();
        const lines = stdoutBuf.split('\n');
        stdoutBuf = lines.pop() ?? '';
        for (const l of lines) tryParseLine(l);
      });

      let stderrBuf = '';
      proc.stderr?.on('data', (chunk: Buffer) => {
        stderrBuf += chunk.toString();
        const lines = stderrBuf.split('\n');
        stderrBuf = lines.pop() ?? '';
        for (const l of lines) {
          if (l.trim()) loggerService.append(this.chatId, `[agent2 stderr] ${redactDiagnostic(l)}\n`);
        }
      });

      proc.on('error', (err) => {
        clearTimeout(timeout);
        loggerService.append(this.chatId, `agent2 session server error: ${err}\n`);
        if (this.serverProcess === proc) this.serverProcess = null;
        if (!ready) reject(err);
      });

      proc.on('exit', (code, sig) => {
        clearTimeout(timeout);
        loggerService.append(this.chatId, `agent2 session server exited (${sig ? `signal ${sig}` : `code ${code}`})\n`);
        if (this.serverProcess === proc) {
          this.serverProcess = null;
          this.startPromise = null;
          this.port = 0;
          this.baseUrl = '';
        }
        if (!ready) reject(new Error(`agent2 session server exited with ${sig ? `signal ${sig}` : `code ${code}`} before it was ready`));
      });
    });
  }

  /** Kill the server and clean up. */
  shutdown(): void {
    loggerService.flush(this.chatId);
    const proc = this.serverProcess;
    this.serverProcess = null;
    this.startPromise = null;
    this.port = 0;
    this.baseUrl = '';
    this.loggedCounts.clear();
    if (proc) {
      try { proc.stdin?.end(); } catch { /* ignore */ }
      try { proc.kill('SIGTERM'); } catch { /* ignore */ }
    }
  }

  private requireUrl(): string {
    if (!this.baseUrl) throw new Error('agent2 session server is not running');
    return this.baseUrl;
  }

  // ---------------------------------------------------------------------------
  // Session management
  // ---------------------------------------------------------------------------

  async createSession(title?: string): Promise<string> {
    const result = await httpRequest('POST', `${this.requireUrl()}/session`, title ? { title } : {}, undefined, 30_000);
    if (result.status >= 400) {
      throw new Error(`createSession HTTP ${result.status}: ${errorText(result.data)}`);
    }
    const id = (result.data as { id?: string } | null)?.id;
    if (!id) throw new Error(`createSession: unexpected response: ${JSON.stringify(result.data)}`);
    return id;
  }

  /**
   * Send a message to the given session and block until the agent turn is
   * complete. The endpoint is resolved from the project's phase model.
   *
   * @param target       `{ projectId, phase }` (or an already resolved endpoint)
   * @param skipMainLog  Don't stream tool calls / text into the main chat log
   * @param signal       Aborts the in-flight turn (server-side too) → WorkflowAbortError
   */
  async sendMessage(
    sessionId: string,
    text: string,
    target: LlmTarget | LlmEndpointConfig,
    skipMainLog = false,
    signal?: AbortSignal,
  ): Promise<MessageResult> {
    const endpoint = resolveTargetEndpoint(target);
    const baseUrl = this.requireUrl();
    if (signal?.aborted) throw new WorkflowAbortError('Aborted before request started');

    if (!skipMainLog && !this.loggedCounts.has(sessionId)) {
      // Only log what this turn adds.
      await this._skipExisting(sessionId);
    }

    let polling = false;
    const poll = async () => {
      if (polling) return;
      polling = true;
      try { await this._pollTranscript(sessionId); } catch { /* ignore */ } finally { polling = false; }
    };
    const pollInterval = skipMainLog ? null : setInterval(() => { void poll(); }, this.opts.pollIntervalMs ?? 500);

    const onAbort = () => { void this._postAbort(sessionId); };
    signal?.addEventListener('abort', onAbort, { once: true });

    try {
      const result = await httpRequest('POST', `${baseUrl}/session/${sessionId}/message`, { text, endpoint }, signal);
      if (result.status === 409 && errorText(result.data) === 'aborted') {
        throw new WorkflowAbortError(`Aborted: session ${sessionId}`);
      }
      if (result.status >= 400) {
        throw new Error(`sendMessage HTTP ${result.status}: ${redactDiagnostic(errorText(result.data))}`);
      }
      const data = result.data as { text?: string; usage?: MessageResult['usage'] };
      const finalText = data?.text ?? '';
      return {
        info: { id: sessionId },
        parts: [{ type: 'text', text: finalText }],
        text: finalText,
        usage: data?.usage,
      };
    } finally {
      signal?.removeEventListener('abort', onAbort);
      if (pollInterval) clearInterval(pollInterval);
      if (!skipMainLog) {
        while (polling) await new Promise((r) => setTimeout(r, 20));
        await poll();
        loggerService.flush(this.chatId);
      }
    }
  }

  private async _fetchTranscript(sessionId: string): Promise<TranscriptMessage[] | null> {
    if (!this.baseUrl) return null;
    const res = await httpRequest('GET', `${this.baseUrl}/session/${sessionId}/message`, undefined, undefined, 30_000);
    if (res.status !== 200) return null;
    const messages = (res.data as { messages?: TranscriptMessage[] } | null)?.messages;
    return Array.isArray(messages) ? messages : null;
  }

  private async _skipExisting(sessionId: string): Promise<void> {
    try {
      const messages = await this._fetchTranscript(sessionId);
      this.loggedCounts.set(sessionId, messages?.length ?? 0);
    } catch {
      this.loggedCounts.set(sessionId, 0);
    }
  }

  private async _pollTranscript(sessionId: string): Promise<void> {
    const messages = await this._fetchTranscript(sessionId);
    if (!messages) return;
    const from = this.loggedCounts.get(sessionId) ?? 0;
    if (messages.length <= from) return;
    this.loggedCounts.set(sessionId, messages.length);
    for (const line of transcriptLogLines(messages.slice(from))) {
      loggerService.append(this.chatId, line);
    }
  }

  async reconstructSessionLogs(sessionId: string): Promise<string> {
    try {
      const messages = await this._fetchTranscript(sessionId);
      if (!messages) return '';
      return redactDiagnostic(transcriptLogLines(messages).join(''));
    } catch {
      return '';
    }
  }

  private async _postAbort(sessionId: string): Promise<void> {
    if (!this.baseUrl) return;
    try {
      await httpRequest('POST', `${this.baseUrl}/session/${sessionId}/abort`, {}, undefined, 10_000);
    } catch { /* ignore — session may already be gone */ }
  }

  async abortSession(sessionId: string): Promise<void> {
    loggerService.flush(this.chatId);
    this.loggedCounts.delete(sessionId);
    await this._postAbort(sessionId);
  }

  async deleteSession(sessionId: string): Promise<void> {
    loggerService.flush(this.chatId);
    this.loggedCounts.delete(sessionId);
    if (!this.baseUrl) return;
    try {
      await httpRequest('DELETE', `${this.baseUrl}/session/${sessionId}`, undefined, undefined, 10_000);
    } catch { /* ignore */ }
  }
}
