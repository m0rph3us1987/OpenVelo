import assert from 'node:assert/strict';
import { test, mock } from 'node:test';
import { EventEmitter } from 'node:events';
import { PassThrough } from 'node:stream';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import childProcess from 'node:child_process';
import express from 'express';
import supertest from 'supertest';
import Database from 'better-sqlite3';
import { initDb, resetTestDb, closeDb, setUiSetting, getDb, getProject } from '@/lib/db';
import { orchestratorRegistry } from '@/lib/orch-registry';
import type { WebSocket } from 'ws';

test('local launch reserves before spawn, passes token only in env, and stale exit cannot stop replacement', async () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'openvelo-launch-test-'));
    const originalTemp = process.env.OPENVELO_TEMP_DATA_PATH;
    const originalMode = process.env.OPENVELO_CONTAINER_MODE;
    process.env.OPENVELO_TEMP_DATA_PATH = dir;
    process.env.OPENVELO_CONTAINER_MODE = 'false';
    const db = new Database(':memory:');
    resetTestDb(db); initDb(); setUiSetting('security_enabled', 'false');
    getDb().prepare("INSERT INTO users (username, password_hash, role) VALUES ('admin', 'hash', 'admin')").run();
    getDb().prepare("INSERT INTO projects (id, name, port, default_model) VALUES (1, 'test', 3001, 'test/model')").run();
    const children: any[] = [];
    const launches: any[] = [];
    let failStartup = false;
    let spawned!: () => void;
    const didSpawn = new Promise<void>(resolve => { spawned = resolve; });
    mock.method(fs, 'accessSync', () => {});
    mock.method(childProcess, 'spawn', (executable: string, args: string[], options: any) => {
        const launch = orchestratorRegistry.get(1)!;
        launches.push(launch);
        assert.ok(launch, 'reservation exists before spawning');
        assert.match(executable, /orchestrator\/openvelo-orchestrator$/);
        assert.equal(options.cwd, path.dirname(executable));
        assert.equal(options.shell, false);
        assert.equal(options.env.OPENVELO_WORKER_TOKEN, launch.token);
        assert.equal(args.join(' ').includes(launch.token), false);
        const child = Object.assign(new EventEmitter(), {
            stdout: new PassThrough(), stderr: new PassThrough(), pid: 123 + children.length,
            exitCode: null, signalCode: null, unref() {}, kills: [] as string[],
            kill(signal: string) { this.kills.push(signal); this.signalCode = signal; return true; },
        });
        children.push(child);
        spawned();
        if (failStartup) queueMicrotask(() => {
            child.emit('error', new Error('synthetic launch failure'));
            child.emit('close', 1);
        });
        return child;
    });
    try {
        const { projectsRouter } = await import('@/api/routes/projects');
        const app = express(); app.use(express.json()); app.use('/projects', projectsRouter);
        const firstResponse = supertest(app).post('/projects/1/start').send({}).then(r => r);
        await didSpawn;
        const duplicate = await supertest(app).post('/projects/1/start').send({});
        assert.equal(duplicate.status, 409);
        assert.equal(children.length, 1);
        const first = launches[0];
        const socket = { readyState: 1, close() {}, send() {} } as unknown as WebSocket;
        orchestratorRegistry.attach(first, socket);
        orchestratorRegistry.markReady(first, socket);
        const response = await firstResponse;
        assert.equal(response.status, 200);
        assert.equal(JSON.stringify(response.body).includes(first.token), false);
        const token = first.token;
        children[0].stdout.write(token.slice(0, 30));
        children[0].stdout.write(token.slice(30) + '\n');
        const stopped = await supertest(app).post('/projects/1/stop').send({});
        assert.equal(stopped.status, 200);
        assert.equal(orchestratorRegistry.get(1), undefined);
        assert.deepEqual(children[0].kills, ['SIGTERM']);
        const second = orchestratorRegistry.reserve(1)!;
        getDb().prepare("UPDATE projects SET status='running' WHERE id=1").run();
        children[0].emit('exit', 0);
        children[0].emit('close', 0);
        assert.equal(orchestratorRegistry.get(1), second);
        assert.equal(getProject(1)?.status, 'running');
        const log = fs.readFileSync(path.join(dir, 'logs', 'orchestrator-1.log'), 'utf8');
        assert.equal(log.includes(token), false);
        assert.match(log, /REDACTED/);
        orchestratorRegistry.revoke(second);
        failStartup = true;
        const failed = await supertest(app).post('/projects/1/start').send({});
        assert.equal(failed.status, 500);
        assert.equal(orchestratorRegistry.get(1), undefined);
        assert.equal(getProject(1)?.status, 'stopped');
        assert.deepEqual(children[1].kills, ['SIGTERM']);
        assert.equal(JSON.stringify(failed.body).includes(launches[1].token), false);
    } finally {
        const launch = orchestratorRegistry.get(1); if (launch) orchestratorRegistry.revoke(launch);
        mock.restoreAll(); closeDb();
        if (originalTemp === undefined) delete process.env.OPENVELO_TEMP_DATA_PATH; else process.env.OPENVELO_TEMP_DATA_PATH = originalTemp;
        if (originalMode === undefined) delete process.env.OPENVELO_CONTAINER_MODE; else process.env.OPENVELO_CONTAINER_MODE = originalMode;
        fs.rmSync(dir, { recursive: true, force: true });
    }
});
