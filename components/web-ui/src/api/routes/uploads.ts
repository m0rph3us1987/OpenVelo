import { Router, Request, Response } from 'express';
import { requireAuth } from '../middleware/auth';
import { chatUpload } from '../middleware/chat-upload';
import { getChatSession, isUserAuthorizedForProject } from '@/lib/db';
import { chatStorage, ChatStorageError } from '@/lib/chat-storage';
import { transitionTo } from '@/lib/workflow';

export const uploadRouter = Router();

function positiveId(value: unknown): number | undefined {
  if (typeof value !== 'number' && (typeof value !== 'string' || !/^[1-9]\d*$/.test(value))) return;
  const id = Number(value);
  return Number.isSafeInteger(id) && id > 0 ? id : undefined;
}

function authorizedChat(req: Request, res: Response, value: unknown) {
  const id = positiveId(value);
  if (!id) { res.status(400).json({ error: 'Invalid chatId' }); return; }
  const chat = getChatSession(id);
  if (!chat) { res.status(404).json({ error: 'Chat session not found' }); return; }
  // Additional selectors cannot override the route's authoritative source.
  for (const source of [req.query, req.body ?? {}]) {
    for (const key of ['chatId', 'chat_id', 'projectId', 'project_id']) {
      if (source[key] === undefined) continue;
      const supplied = positiveId(source[key]);
      if (!supplied) { res.status(400).json({ error: `Invalid ${key}` }); return; }
      if (supplied !== (key.startsWith('project') ? chat.project_id : chat.id)) {
        res.status(404).json({ error: 'Chat context mismatch' }); return;
      }
    }
  }
  if (!req.user) { res.status(401).json({ error: 'Unauthorized' }); return; }
  if (req.user.role !== 'admin' && !isUserAuthorizedForProject(req.user.id, chat.project_id)) {
    res.status(403).json({ error: 'Forbidden' }); return;
  }
  return chat;
}

function storageError(res: Response, err: unknown) {
  res.status(err instanceof ChatStorageError ? 400 : 500)
    .json({ error: err instanceof ChatStorageError ? err.message : 'Chat storage operation failed' });
}

uploadRouter.post('/chatUpload', requireAuth, (req: Request, res: Response) => {
  chatUpload.single('file')(req, res, (err) => {
    if (err) {
      res.status(err.code === 'LIMIT_FILE_SIZE' ? 413 : 400).json({ error: err.message });
      return;
    }

    const { chatId } = (req.body ?? {}) as { chatId?: string };
    const file = req.file;

    if (!chatId || !file) {
      res.status(400).json({ error: 'chatId and file are required' });
      return;
    }

    const chat = authorizedChat(req, res, chatId);
    if (!chat) return;
    const filename = file.originalname;

    try {
      const filepath = chatStorage(chat.id, chat.project_id).write(filename, file.buffer, 'uploads', true);
      res.json({ success: true, path: filepath, filename });
    } catch (saveErr) {
      storageError(res, saveErr);
    }
  });
});

uploadRouter.get('/chatFiles', requireAuth, (req: Request, res: Response) => {
  const chat = authorizedChat(req, res, req.query.chatId);
  if (!chat) return;
  try {
    const files = chatStorage(chat.id, chat.project_id).list('uploads');
    res.json({ files });
  } catch (err) {
    storageError(res, err);
  }
});

uploadRouter.delete('/chatFile', requireAuth, (req: Request, res: Response) => {
  const chat = authorizedChat(req, res, req.body?.chatId);
  if (!chat) return;
  try {
    if (!chatStorage(chat.id, chat.project_id).delete(req.body?.filename, 'uploads')) {
      res.status(404).json({ error: 'File not found' });
      return;
    }
    res.json({ success: true });
  } catch (err) {
    storageError(res, err);
  }
});

uploadRouter.post('/uploadOldRequirement', requireAuth, (req: Request, res: Response) => {
  chatUpload.single('file')(req, res, (err) => {
    if (err) {
      const message = err.message === 'Only .md and .txt files are accepted'
        ? 'Only .md and .txt files are allowed' : err.message;
      res.status(err.code === 'LIMIT_FILE_SIZE' ? 413 : 400).json({ error: message });
      return;
    }

    const { chatId } = (req.body ?? {}) as { chatId?: string | number };
    const file = req.file;

    if (!chatId || !file) {
      res.status(400).json({ error: 'chatId and file are required' });
      return;
    }

    const chat = authorizedChat(req, res, chatId);
    if (!chat) return;
    const chatIdNum = chat.id;

    if (chat.stage !== 'verify' || chat.sub_stage !== 'upload') {
      res.status(400).json({ error: 'Chat is not in the upload phase' });
      return;
    }

    if (file.size > 5 * 1024 * 1024) {
      res.status(400).json({ error: 'File too large' });
      return;
    }

    if (!file.buffer || file.buffer.length === 0) {
      res.status(400).json({ error: 'File must not be empty' });
      return;
    }

    try {
      const filepath = chatStorage(chat.id, chat.project_id).write('OLD_REQUIREMENT.md', file.buffer);

      transitionTo(chatIdNum, 'verify', 'analysis');

      res.status(201).json({ success: true, path: filepath, filename: 'OLD_REQUIREMENT.md' });
    } catch (saveErr) {
      storageError(res, saveErr);
    }
  });
});