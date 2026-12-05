#!/usr/bin/env node
// Fake `agent2 -session-server` for agent2-session-client tests: prints the
// listening line and implements the session HTTP API in memory.
//   text "hang"  → blocks until POST /abort, then 409 {"error":"aborted"}
//   otherwise    → records a read_file tool call, waits, answers with the
//                  argv and the received request body as JSON text.
import http from 'node:http';

const sessions = new Map();
let next = 0;

function send(res, status, body) {
  res.writeHead(status, { 'Content-Type': 'application/json' });
  res.end(JSON.stringify(body));
}

const server = http.createServer((req, res) => {
  let raw = '';
  req.on('data', (c) => { raw += c; });
  req.on('end', async () => {
    const body = raw ? JSON.parse(raw) : {};
    const m = req.url.match(/^\/session\/([^/]+)(?:\/(message|abort))?$/);
    if (req.method === 'POST' && req.url === '/session') {
      const id = `ses_${++next}`;
      sessions.set(id, { messages: [], busy: false, abort: null });
      return send(res, 200, { id });
    }
    const s = m && sessions.get(m[1]);
    if (!s) return send(res, 404, { error: 'unknown session' });
    if (m[2] === 'message' && req.method === 'GET') return send(res, 200, { messages: s.messages, busy: s.busy });
    if (m[2] === 'abort') { s.abort?.(); return send(res, 200, { ok: true }); }
    if (!m[2] && req.method === 'DELETE') { sessions.delete(m[1]); return send(res, 200, { ok: true }); }
    if (m[2] === 'message' && req.method === 'POST') {
      s.busy = true;
      s.messages.push({ role: 'user', text: body.text, tool_calls: [], tool_call_id: '', is_error: false });
      if (body.text === 'hang') {
        await new Promise((r) => { s.abort = r; });
        s.busy = false;
        return send(res, 409, { error: 'aborted' });
      }
      s.messages.push({ role: 'assistant', text: 'Looking around', tool_calls: [{ id: `c${s.messages.length}`, name: 'read_file', arguments: JSON.stringify({ path: 'notes.md' }) }], tool_call_id: '', is_error: false });
      s.messages.push({ role: 'tool', text: 'contents', tool_calls: [], tool_call_id: `c${s.messages.length - 1}`, is_error: false });
      await new Promise((r) => setTimeout(r, 300));
      const text = JSON.stringify({ argv: process.argv.slice(2), cwd: process.cwd(), body });
      s.messages.push({ role: 'assistant', text: 'done', tool_calls: [], tool_call_id: '', is_error: false });
      s.busy = false;
      return send(res, 200, { text, usage: { input_tokens: 1, output_tokens: 2, cached_tokens: 0, reasoning_tokens: 0 } });
    }
    send(res, 404, { error: 'not found' });
  });
});

server.listen(0, '127.0.0.1', () => {
  process.stdout.write(`session-server listening on http://127.0.0.1:${server.address().port}\n`);
  process.stderr.write('fake agent2 started\n');
});
process.stdin.on('end', () => process.exit(0));
process.stdin.resume();
