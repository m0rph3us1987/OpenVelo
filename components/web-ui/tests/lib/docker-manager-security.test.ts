import assert from 'node:assert/strict';
import { test, mock } from 'node:test';
import childProcess from 'node:child_process';

test('Docker CLI uses argv and inherited secrets, rejects malicious IDs, and checks exit status', async () => {
    const originalPlatform = Object.getOwnPropertyDescriptor(process, 'platform')!;
    const originalMode = process.env.OPENVELO_CONTAINER_MODE;
    const originalName = process.env.COMPUTERNAME;
    Object.defineProperty(process, 'platform', { value: 'win32' });
    process.env.OPENVELO_CONTAINER_MODE = 'true';
    process.env.COMPUTERNAME = 'self-container';
    const calls: { command: string; args: string[]; options: any }[] = [];
    let fail = false;
    mock.method(childProcess, 'execFileSync', (command: string, args: string[], options: any) => {
        calls.push({ command, args, options });
        return args[0] === 'inspect' ? '[{"Mounts":[]}]' : '';
    });
    mock.method(childProcess, 'spawnSync', (command: string, args: string[], options: any) => {
        calls.push({ command, args, options });
        return { status: fail ? 1 : 0, stdout: 'a'.repeat(64), stderr: 'secret diagnostics' };
    });
    try {
        const { dockerManager } = await import('../../src/lib/docker-manager');
        const token = 'b'.repeat(64);
        await dockerManager.spawnOrchestratorContainer(1, 0, { OPENVELO_WORKER_TOKEN: token });
        const run = calls.find(call => call.args[0] === 'run')!;
        assert.ok(run.args.includes('OPENVELO_WORKER_TOKEN'));
        assert.equal(run.options.env.OPENVELO_WORKER_TOKEN, token);
        assert.equal(JSON.stringify(run.args).includes(token), false);
        const before = calls.length;
        await assert.rejects(dockerManager.stopOrchestratorContainer('abc;touch /tmp/pwn'), /Invalid container/);
        await assert.rejects(dockerManager.stopOrchestratorContainer('--help'), /Invalid container/);
        assert.equal(calls.length, before);
        await dockerManager.stopOrchestratorContainer('abc-123');
        assert.deepEqual(calls.at(-1)!.args, ['stop', 'abc-123']);
        assert.equal(calls.at(-1)!.options.timeout, 30000);
        fail = true;
        await assert.rejects(dockerManager.spawnOrchestratorContainer(2, 0, { OPENVELO_WORKER_TOKEN: token }),
            error => error instanceof Error && !error.message.includes(token) && !error.message.includes('secret diagnostics'));
        assert.deepEqual(calls.at(-1)!.args.slice(0, 2), ['rm', '-f']);
    } finally {
        mock.restoreAll();
        Object.defineProperty(process, 'platform', originalPlatform);
        if (originalMode === undefined) delete process.env.OPENVELO_CONTAINER_MODE; else process.env.OPENVELO_CONTAINER_MODE = originalMode;
        if (originalName === undefined) delete process.env.COMPUTERNAME; else process.env.COMPUTERNAME = originalName;
    }
});
