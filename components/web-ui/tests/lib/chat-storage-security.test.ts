import { afterEach, beforeEach, describe, it, mock } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'fs';
import path from 'path';
import os from 'os';
import { chatStorage, ChatStorageError, validateChatFilename } from '@/lib/chat-storage';
import { cleanupCancelledPlanArtifacts } from '@/lib/workflow/artifacts';

describe('confined chat storage', () => {
  let root: string;
  let previous: string | undefined;
  beforeEach(() => {
    root = fs.mkdtempSync(path.join(os.tmpdir(), 'chat-storage-security-'));
    previous = process.env.OPENVELO_TEMP_DATA_PATH;
    process.env.OPENVELO_TEMP_DATA_PATH = path.join(root, 'storage');
  });
  afterEach(() => {
    mock.restoreAll();
    if (previous === undefined) delete process.env.OPENVELO_TEMP_DATA_PATH;
    else process.env.OPENVELO_TEMP_DATA_PATH = previous;
    fs.rmSync(root, { recursive: true, force: true });
  });

  it('rejects traversal, separators, Windows forms, invalid types and identities', () => {
    for (const name of ['', '.', '..', '../a', '..\\a', '/a', 'C:\\a', 'C:a', '\\\\host\\a',
      'a\0.md', 'a\n.md', 'a/b.md', 'a\\b.md', 'NUL.txt', 'a.', 'a ', 'a:stream', [], {}, null]) {
      assert.throws(() => validateChatFilename(name), ChatStorageError);
    }
    for (const id of [0, -1, NaN, Infinity, 1.5, Number.MAX_SAFE_INTEGER + 1]) {
      assert.throws(() => chatStorage(id, 1), ChatStorageError);
    }
    assert.equal(fs.existsSync(process.env.OPENVELO_TEMP_DATA_PATH!), false);
  });

  it('reads/lists/deletes missing storage without creating it and writes atomically', () => {
    const storage = chatStorage(1, 1);
    assert.equal(storage.read('REQUIREMENT.md'), undefined);
    assert.deepEqual(storage.list('uploads'), []);
    assert.equal(storage.delete('a.md', 'uploads'), false);
    assert.equal(fs.existsSync(process.env.OPENVELO_TEMP_DATA_PATH!), false);
    storage.write('a.md', 'first', 'uploads', true);
    storage.write('a.md', 'second', 'uploads');
    assert.equal(storage.read('a.md', 'uploads'), 'second');
    assert.deepEqual(storage.list('uploads'), ['a.md']);
    assert.equal(storage.delete('a.md', 'uploads'), true);
    assert.deepEqual(storage.list('uploads'), []);
  });

  it('anchors to the canonical configured root but rejects symlinked descendants', () => {
    const real = path.join(root, 'real');
    fs.mkdirSync(real);
    fs.symlinkSync(real, process.env.OPENVELO_TEMP_DATA_PATH!, 'dir');
    const storage = chatStorage(1, 1);
    const dest = storage.write('a.md', 'safe', 'uploads', true);
    assert.equal(dest, path.join(real, 'chats', '1-1', 'uploads', 'a.md'));
    const other = chatStorage(2, 1);
    other.write('secret.md', 'secret', 'uploads', true);
    fs.rmSync(storage.directory('uploads')!, { recursive: true });
    fs.symlinkSync(other.directory('uploads')!, path.join(storage.directory()!, 'uploads'), 'dir');
    for (const action of [() => storage.list('uploads'), () => storage.read('secret.md', 'uploads'),
      () => storage.write('secret.md', 'bad', 'uploads'), () => storage.delete('secret.md', 'uploads')]) {
      assert.throws(action, ChatStorageError);
    }
    assert.equal(other.read('secret.md', 'uploads'), 'secret');
  });

  for (const level of ['chats', 'chat', 'uploads']) {
    it(`rejects ${level} directory links including dangling links`, () => {
      const storage = chatStorage(1, 1);
      storage.directory('uploads', true);
      const linked = level === 'chats' ? path.join(process.env.OPENVELO_TEMP_DATA_PATH!, 'chats') :
        level === 'chat' ? storage.directory()! : storage.directory('uploads')!;
      fs.rmSync(linked, { recursive: true });
      fs.symlinkSync(path.join(root, 'absent'), linked, 'dir');
      assert.throws(() => storage.write('a.md', 'bad', 'uploads', true), ChatStorageError);
      assert.throws(() => storage.list('uploads'), ChatStorageError);
      assert.equal(fs.existsSync(path.join(root, 'absent')), false);
    });
  }

  it('rejects final symlinks, hard links, directories and dangling links', () => {
    const storage = chatStorage(1, 1);
    const dir = storage.directory('uploads', true)!;
    const sentinel = path.join(root, 'sentinel');
    fs.writeFileSync(sentinel, 'unchanged');
    fs.symlinkSync(sentinel, path.join(dir, 'link.md'));
    fs.symlinkSync(path.join(root, 'absent'), path.join(dir, 'dangling.md'));
    fs.linkSync(sentinel, path.join(dir, 'hard.md'));
    fs.mkdirSync(path.join(dir, 'directory.md'));
    storage.write('safe.md', 'safe', 'uploads');
    assert.deepEqual(storage.list('uploads'), ['safe.md']);
    for (const name of ['link.md', 'dangling.md', 'hard.md', 'directory.md']) {
      assert.throws(() => storage.read(name, 'uploads'), ChatStorageError);
      assert.throws(() => storage.write(name, 'bad', 'uploads'), ChatStorageError);
      assert.throws(() => storage.delete(name, 'uploads'), ChatStorageError);
    }
    assert.equal(fs.readFileSync(sentinel, 'utf8'), 'unchanged');
  });

  it('ignores predictable temp symlinks and cleans only owned random temporary files on failure', () => {
    const storage = chatStorage(1, 1);
    const dir = storage.directory('', true)!;
    const sentinel = path.join(root, 'sentinel');
    fs.writeFileSync(sentinel, 'unchanged');
    fs.symlinkSync(sentinel, path.join(dir, 'REQUIREMENT.md.tmp'));
    storage.write('REQUIREMENT.md', 'original');
    const realOpen = fs.openSync;
    const flags: number[] = [];
    mock.method(fs, 'openSync', (name: fs.PathLike, flag: number, mode?: fs.Mode) => {
      flags.push(flag);
      return realOpen(name, flag, mode);
    });
    mock.method(fs, 'renameSync', () => { throw new Error('disk failure'); });
    assert.throws(() => storage.write('REQUIREMENT.md', 'replacement'), /disk failure/);
    assert.ok(flags.every(flag => (flag & fs.constants.O_EXCL) && (flag & fs.constants.O_NOFOLLOW)));
    assert.deepEqual(fs.readdirSync(dir).sort(), ['REQUIREMENT.md', 'REQUIREMENT.md.tmp']);
    assert.equal(storage.read('REQUIREMENT.md'), 'original');
    assert.equal(fs.readFileSync(sentinel, 'utf8'), 'unchanged');
  });

  it('does not remove an existing file if exclusive temporary creation fails', () => {
    const storage = chatStorage(1, 1);
    storage.write('REQUIREMENT.md', 'original', '', true);
    mock.method(fs, 'openSync', () => { throw Object.assign(new Error('exists'), { code: 'EEXIST' }); });
    const unlink = mock.method(fs, 'unlinkSync');
    assert.throws(() => storage.write('REQUIREMENT.md', 'bad'), /exists/);
    assert.equal(unlink.mock.callCount(), 0);
  });

  it('preflights cleanup trees and does not follow cross-chat artifact links', () => {
    const storage = chatStorage(1, 1);
    const other = chatStorage(2, 1);
    storage.write('job-1.json', '{}', 'plan', true);
    other.write('job-2.json', 'secret', 'plan', true);
    fs.symlinkSync(other.directory('plan')!, path.join(storage.directory('plan')!, 'nested'), 'dir');
    assert.throws(() => storage.removeDirectory('plan'), ChatStorageError);
    assert.equal(storage.read('job-1.json', 'plan'), '{}');
    cleanupCancelledPlanArtifacts(1, 1, 'plan');
    assert.equal(other.read('job-2.json', 'plan'), 'secret');
    assert.equal(storage.read('job-1.json', 'plan'), undefined);
    fs.unlinkSync(path.join(storage.directory('plan')!, 'nested'));
    storage.removeDirectory('plan');
    assert.equal(storage.directory('plan'), undefined);
  });
});
