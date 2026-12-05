#!/usr/bin/env node
// Builds the agent2 binary used by web-ui's planning/verify stages
// (agent2 -session-server) into components/agent2/bin/agent2.
//
// Uses the host Go toolchain when it can build the module, otherwise the
// golang:1.24-bookworm docker image (the host Go may be older than go.mod).
// Skips the build when the binary is newer than every Go source file.
//
// Usage: node scripts/build-agent2.mjs [--optional] [--force]
//   --optional  never fail (print a warning instead) — used by `predev`
//   --force     rebuild even if the binary looks up to date

import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const args = new Set(process.argv.slice(2));
const optional = args.has('--optional');
const force = args.has('--force');

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const agentDir = path.join(root, 'components', 'agent2');
const exe = process.platform === 'win32' ? 'agent2.exe' : 'agent2';
const out = path.join(agentDir, 'bin', exe);

function newestSource(dir) {
  let newest = 0;
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    if (entry.name.startsWith('.') || ['bin', 'repo', 'state', 'data', 'workspace', 'swarm', 'node_modules'].includes(entry.name)) continue;
    const p = path.join(dir, entry.name);
    if (entry.isDirectory()) newest = Math.max(newest, newestSource(p));
    else if (/\.(go|yaml|json|md)$|^go\.(mod|sum)$/.test(entry.name)) newest = Math.max(newest, fs.statSync(p).mtimeMs);
  }
  return newest;
}

function run(cmd, cmdArgs, opts = {}) {
  const r = spawnSync(cmd, cmdArgs, { stdio: 'inherit', ...opts });
  return r.status === 0;
}

function fail(msg) {
  if (optional) {
    console.warn(`[build:agent2] WARNING: ${msg} — planning/verify will not work until agent2 is built (or AGENT2_BIN is set).`);
    process.exit(0);
  }
  console.error(`[build:agent2] ${msg}`);
  process.exit(1);
}

if (!fs.existsSync(path.join(agentDir, 'go.mod'))) fail(`components/agent2 not found at ${agentDir}`);

if (!force && fs.existsSync(out) && fs.statSync(out).mtimeMs >= newestSource(agentDir)) {
  console.log(`[build:agent2] up to date: ${path.relative(root, out)}`);
  process.exit(0);
}

fs.mkdirSync(path.dirname(out), { recursive: true });
const buildArgs = ['build', '-trimpath', '-ldflags', '-s -w', '-o', out, './cmd/agent'];
const env = { ...process.env, CGO_ENABLED: '0' };

console.log('[build:agent2] building with host go…');
if (run('go', buildArgs, { cwd: agentDir, env })) {
  console.log(`[build:agent2] built ${path.relative(root, out)}`);
  process.exit(0);
}

console.log('[build:agent2] host go failed or is too old, building with docker golang:1.24-bookworm…');
const goos = { win32: 'windows', darwin: 'darwin' }[process.platform] ?? 'linux';
const goarch = { x64: 'amd64', arm64: 'arm64' }[process.arch] ?? 'amd64';
const owner = typeof process.getuid === 'function' ? `${process.getuid()}:${process.getgid()}` : '';
const inner = `CGO_ENABLED=0 GOOS=${goos} GOARCH=${goarch} go build -trimpath -ldflags "-s -w" -o bin/${exe} ./cmd/agent`
  + (owner ? ` && chown ${owner} bin/${exe}` : '');
const ok = run('docker', [
  'run', '--rm',
  '-v', `${agentDir}:/src`, '-w', '/src',
  '-v', 'agent-gomod:/go/pkg/mod',
  '-v', 'agent-gocache:/root/.cache/go-build',
  'golang:1.24-bookworm', 'sh', '-c', inner,
]);
if (!ok) fail('could not build agent2 (need Go >= 1.24 or docker)');
console.log(`[build:agent2] built ${path.relative(root, out)}`);
