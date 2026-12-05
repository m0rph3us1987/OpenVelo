#!/usr/bin/env node
// Builds the host orchestrator binary that web-ui spawns in dev mode
// (components/orchestrator/openvelo-orchestrator).
//
// Uses the host Go toolchain when it can build the module, otherwise the
// golang:1.25-bookworm docker image. Without --force the build is skipped
// when the binary is newer than every Go source file. `predev` always runs
// with --force (and without --optional) so `npm run dev` never starts with a
// stale orchestrator: a failed build aborts dev.
//
// Usage: node scripts/build-orchestrator.mjs [--optional] [--force]
//   --optional  never fail (print a warning instead)
//   --force     rebuild even if the binary looks up to date

import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const args = new Set(process.argv.slice(2));
const optional = args.has('--optional');
const force = args.has('--force');

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const orchDir = path.join(root, 'components', 'orchestrator');
const exe = process.platform === 'win32' ? 'openvelo-orchestrator.exe' : 'openvelo-orchestrator';
const out = path.join(orchDir, exe);

function newestSource(dir) {
  let newest = 0;
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    if (entry.name.startsWith('.') || ['bin', 'node_modules', 'temp_data', 'data'].includes(entry.name)) continue;
    const p = path.join(dir, entry.name);
    if (entry.isDirectory()) newest = Math.max(newest, newestSource(p));
    else if (/\.go$|^go\.(mod|sum)$/.test(entry.name)) newest = Math.max(newest, fs.statSync(p).mtimeMs);
  }
  return newest;
}

function run(cmd, cmdArgs, opts = {}) {
  const r = spawnSync(cmd, cmdArgs, { stdio: 'inherit', ...opts });
  return r.status === 0;
}

function fail(msg) {
  if (optional) {
    console.warn(`[build:orchestrator] WARNING: ${msg} — starting projects in process mode will use a stale/missing orchestrator binary.`);
    process.exit(0);
  }
  console.error(`[build:orchestrator] ${msg}`);
  process.exit(1);
}

if (!fs.existsSync(path.join(orchDir, 'go.mod'))) fail(`components/orchestrator not found at ${orchDir}`);

if (!force && fs.existsSync(out) && fs.statSync(out).mtimeMs >= newestSource(orchDir)) {
  console.log(`[build:orchestrator] up to date: ${path.relative(root, out)}`);
  process.exit(0);
}

// Build to a temp file and rename so a running orchestrator is never left
// with a half-written executable.
const tmp = `${out}.build`;
const env = { ...process.env, CGO_ENABLED: '0' };

console.log('[build:orchestrator] building with host go…');
let ok = run('go', ['build', '-trimpath', '-ldflags', '-s -w', '-o', tmp, 'main.go'], { cwd: orchDir, env });

if (!ok) {
  console.log('[build:orchestrator] host go failed, building with docker golang:1.25-bookworm…');
  const goos = { win32: 'windows', darwin: 'darwin' }[process.platform] ?? 'linux';
  const goarch = { x64: 'amd64', arm64: 'arm64' }[process.arch] ?? 'amd64';
  const owner = typeof process.getuid === 'function' ? `${process.getuid()}:${process.getgid()}` : '';
  const name = path.basename(tmp);
  const inner = `CGO_ENABLED=0 GOOS=${goos} GOARCH=${goarch} go build -trimpath -ldflags "-s -w" -o ${name} main.go`
    + (owner ? ` && chown ${owner} ${name}` : '');
  ok = run('docker', [
    'run', '--rm',
    '-v', `${orchDir}:/src`, '-w', '/src',
    '-v', 'orch-gomod:/go/pkg/mod',
    '-v', 'orch-gocache:/root/.cache/go-build',
    'golang:1.25-bookworm', 'sh', '-c', inner,
  ]);
}
if (!ok) {
  fs.rmSync(tmp, { force: true });
  fail('could not build the orchestrator (need Go >= 1.25 or docker)');
}
fs.renameSync(tmp, out);
console.log(`[build:orchestrator] built ${path.relative(root, out)}`);
