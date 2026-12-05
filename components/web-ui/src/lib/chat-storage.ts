import fs from 'fs';
import path from 'path';
import { randomBytes } from 'crypto';

export class ChatStorageError extends Error {
  constructor(message = 'Unsafe chat storage path') {
    super(message);
  }
}

export function validateChatFilename(value: unknown): asserts value is string {
  if (typeof value !== 'string' || !value || value === '.' || value === '..' ||
      /[\\/<>:"|?*]/.test(value) || /[. ]$/.test(value) ||
      [...value].some(char => char.charCodeAt(0) < 32 || char.charCodeAt(0) === 127) ||
      /^(con|prn|aux|nul|com[1-9]|lpt[1-9])(?:\.|$)/i.test(value) ||
      Buffer.byteLength(value) > 255) {
    throw new ChatStorageError('Invalid filename');
  }
}

function statIfPresent(filename: string): fs.Stats | undefined {
  try { return fs.lstatSync(filename); } catch (err) {
    if ((err as NodeJS.ErrnoException).code === 'ENOENT') return undefined;
    throw err;
  }
}

function directory(filename: string, create: boolean): boolean {
  let stat = statIfPresent(filename);
  if (!stat && create) {
    try { fs.mkdirSync(filename, { mode: 0o700 }); } catch (err) {
      if ((err as NodeJS.ErrnoException).code !== 'EEXIST') throw err;
    }
    stat = fs.lstatSync(filename);
  }
  if (!stat) return false;
  if (!stat.isDirectory() || stat.isSymbolicLink()) throw new ChatStorageError();
  return true;
}

function regularFile(filename: string): fs.Stats | undefined {
  const stat = statIfPresent(filename);
  if (stat && (!stat.isFile() || stat.isSymbolicLink() || stat.nlink !== 1)) {
    throw new ChatStorageError();
  }
  return stat;
}

// The configured root is trusted configuration and may itself be a symlink.
// Descendants are checked on every operation. This is not openat-style isolation
// against a local process racing to replace ancestor directories.
export function chatStorage(chatId: number, projectId: number) {
  if (![chatId, projectId].every(id => Number.isSafeInteger(id) && id > 0)) {
    throw new ChatStorageError('Invalid chat identity');
  }
  const configuredRoot = path.resolve(process.env.OPENVELO_TEMP_DATA_PATH ||
    process.env.OLYMP_TEMP_DATA || path.join(process.cwd(), 'temp_data'));

  function getDirectory(area = '', create = false): string | undefined {
    if (area) validateChatFilename(area);
    let root = configuredRoot;
    const missing: string[] = [];
    while (!statIfPresent(root)) {
      missing.unshift(path.basename(root));
      root = path.dirname(root);
    }
    root = fs.realpathSync(root);
    if (!directory(root, false)) return undefined;
    for (const component of [...missing, 'chats', `${projectId}-${chatId}`, ...(area ? [area] : [])]) {
      root = path.join(root, component);
      if (!directory(root, create)) return undefined;
    }
    return root;
  }

  function filePath(filename: string, area: string, create = false): string | undefined {
    validateChatFilename(filename);
    const dir = getDirectory(area, create);
    return dir ? path.join(dir, filename) : undefined;
  }

  return {
    directory: getDirectory,
    read(filename: string, area = ''): string | undefined {
      const target = filePath(filename, area);
      if (!target || !regularFile(target)) return undefined;
      const fd = fs.openSync(target, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK);
      try {
        const stat = fs.fstatSync(fd);
        if (!stat.isFile() || stat.nlink !== 1) throw new ChatStorageError();
        return fs.readFileSync(fd, 'utf8');
      } finally { fs.closeSync(fd); }
    },
    write(filename: string, content: string | Buffer, area = '', create = false): string {
      const target = filePath(filename, area, create);
      if (!target) throw new Error('Chat directory not found');
      regularFile(target);
      const tmp = path.join(path.dirname(target), `.upload-${randomBytes(24).toString('hex')}.tmp`);
      let fd: number | undefined;
      let owned = false;
      try {
        fd = fs.openSync(tmp, fs.constants.O_WRONLY | fs.constants.O_CREAT |
          fs.constants.O_EXCL | fs.constants.O_NOFOLLOW, 0o600);
        owned = true;
        if (!fs.fstatSync(fd).isFile()) throw new ChatStorageError();
        fs.writeFileSync(fd, content);
        fs.closeSync(fd);
        fd = undefined;
        if (filePath(filename, area) !== target) throw new ChatStorageError();
        regularFile(target);
        fs.renameSync(tmp, target);
        owned = false;
        return target;
      } finally {
        if (fd !== undefined) fs.closeSync(fd);
        if (owned) {
          try { fs.unlinkSync(tmp); } catch { /* Only our exclusive temporary file. */ }
        }
      }
    },
    list(area = ''): string[] {
      const dir = getDirectory(area);
      if (!dir) return [];
      return fs.readdirSync(dir).filter(name => {
        try {
          validateChatFilename(name);
          return !!regularFile(path.join(dir, name));
        } catch (err) {
          if (err instanceof ChatStorageError) return false;
          throw err;
        }
      });
    },
    delete(filename: string, area = ''): boolean {
      const target = filePath(filename, area);
      if (!target || !regularFile(target)) return false;
      fs.unlinkSync(target);
      return true;
    },
    removeDirectory(area: string): void {
      validateChatFilename(area);
      const dir = getDirectory(area);
      if (!dir) return;
      // Preflight the entire tree before deleting anything; never descend links.
      const files: string[] = [];
      const dirs: string[] = [];
      function inspect(current: string) {
        for (const name of fs.readdirSync(current)) {
          validateChatFilename(name);
          const child = path.join(current, name);
          const stat = fs.lstatSync(child);
          if (stat.isSymbolicLink()) throw new ChatStorageError();
          if (stat.isDirectory()) inspect(child);
          else { regularFile(child); files.push(child); }
        }
        dirs.push(current);
      }
      inspect(dir);
      for (const file of files) fs.unlinkSync(file);
      for (const child of dirs) fs.rmdirSync(child);
    },
  };
}
