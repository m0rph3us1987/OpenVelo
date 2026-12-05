import multer from 'multer';
import path from 'path';
import { validateChatFilename } from '@/lib/chat-storage';

// Body-selected chats cannot be authorized until all fields have arrived.
// Never accept an app-injected disk storage engine at this boundary.
export const chatUpload = multer({
  storage: multer.memoryStorage(),
  preservePath: true,
  limits: { fileSize: 5 * 1024 * 1024, files: 1, fields: 8, parts: 10, fieldSize: 1024, fieldNameSize: 100 },
  fileFilter: (_req, file, cb) => {
    try {
      validateChatFilename(file.originalname);
      if (!['.md', '.txt'].includes(path.extname(file.originalname).toLowerCase())) {
        throw new Error('Only .md and .txt files are accepted');
      }
      cb(null, true);
    } catch (err) { cb(err as Error); }
  },
});
