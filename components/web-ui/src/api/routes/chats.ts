import { Router, Request, Response } from 'express';
import { chatStorage, ChatStorageError } from '@/lib/chat-storage';
import { chatUpload } from '../middleware/chat-upload';
import {
  createChatSession,
  getChatSessionsByProject,

  insertChatMessage,
  getChatMessages,
  deleteChatMessage,
  getMessageOptions,

  updateChatSession,
  deleteRequirementSectionsByChatId,
  deleteRequirementOutlinesByChatId,
  deletePlanDataByChatId,
  getRequirementOutlines,
} from '@/lib/db';
import { transitionTo, runWorkflow, cancelWorkflow } from '@/lib/workflow';
import { cleanupCancelledPlanArtifacts } from '@/lib/workflow/artifacts';
import { requireProjectContext, requireChatAccess, requireMessageAccess } from '../middleware/auth';
import { serveRegistry } from '@/lib/agent2-session-registry';
import { wsManager } from '@/lib/websocket-manager';
import { stageWsManager } from '@/lib/stage-ws-manager';
import type { ChatMode } from '@/lib/types';

export const chatsRouter = Router();

interface ChatCreateBody {
  mode: ChatMode;
  name: string;
  project_id: number;
}

chatsRouter.get('/', requireProjectContext({ source: 'query', key: 'projectId' }), async (req, res) => {
  const projectId = res.locals.project.id;
  if (!projectId) {
    res.status(400).json({ error: 'projectId is required' });
    return;
  }
  const chats = getChatSessionsByProject(Number(projectId));
  res.json(chats);
});

chatsRouter.post('/chatCreate', requireProjectContext({ source: 'body', key: 'project_id' }), async (req, res) => {
  console.log(`[${new Date().toISOString()}] POST /api/chatCreate - body:`, JSON.stringify(req.body));
  const { mode, name } = req.body as ChatCreateBody;
  const project_id = res.locals.project.id;
  if (!mode || !name || !project_id) {
    res.status(400).json({ error: 'mode, name, and project_id are required' });
    return;
  }
  if (!['plan', 'requirement'].includes(mode)) {
    res.status(400).json({ error: 'mode must be plan or requirement' });
    return;
  }
  const chat = createChatSession({ mode, name, project_id });
  console.log(`[${new Date().toISOString()}] chatCreate - created chat id=${chat.id}`);
  res.status(201).json(chat);
});

interface ChatMessageBody {
  chat_id: number;
  project_id: number;
  stage: string;
  role: 'user' | 'system';
  message: string;
}

chatsRouter.post('/chatMessage', requireChatAccess({ source: 'body', key: 'chat_id' }), async (req, res) => {
  console.log(`[${new Date().toISOString()}] POST /api/chatMessage - body:`, JSON.stringify(req.body));
  const { chat_id, project_id, stage, role, message } = req.body as ChatMessageBody;
  if (!chat_id || !project_id || !stage || !role || !message) {
    res.status(400).json({ error: 'chat_id, project_id, stage, role, and message are required' });
    return;
  }
  if (!['user', 'system'].includes(role)) {
    res.status(400).json({ error: 'role must be user or system' });
    return;
  }
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat session not found' });
    return;
  }
  const chatMessage = insertChatMessage({ chat_id: chat.id, project_id: chat.project_id, stage, role, message });
  console.log(`[${new Date().toISOString()}] chatMessage - created message id=${chatMessage.id} for chat ${chat_id}`);
  res.status(201).json(chatMessage);
});

chatsRouter.get('/chatMessages', requireChatAccess({ source: 'query', key: 'chatId' }), async (req, res) => {
  const chatId = res.locals.chat.id;
  if (!chatId) {
    res.status(400).json({ error: 'chatId is required' });
    return;
  }
  const messages = getChatMessages(Number(chatId));
  const messagesWithOptions = messages.map(msg => ({
    ...msg,
    options: getMessageOptions(msg.id),
  }));
  res.json(messagesWithOptions);
});

chatsRouter.delete('/chatMessage', requireMessageAccess, async (req, res) => {
  console.log(`[${new Date().toISOString()}] DELETE /api/chatMessage - body:`, JSON.stringify(req.body));
  const { id } = req.body as { id?: number };
  if (!id) {
    res.status(400).json({ error: 'id is required' });
    return;
  }

  deleteChatMessage(res.locals.message.id);
  console.log(`[${new Date().toISOString()}] chatMessage - deleted message id=${id}`);
  res.json({ success: true });
});

chatsRouter.post('/collectNext', requireChatAccess({ source: 'body', key: 'chatId' }), async (req, res) => {
  console.log(`[${new Date().toISOString()}] POST /api/collectNext - body:`, JSON.stringify(req.body));
  const { chatId } = req.body as { chatId?: number };
  if (!chatId) {
    res.status(400).json({ error: 'chatId is required' });
    return;
  }
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat session not found' });
    return;
  }
  transitionTo(Number(chatId), 'collecting', 'system');
  console.log(`[${new Date().toISOString()}] collectNext - triggered for chat ${chatId}`);
  res.json({ success: true });
});

chatsRouter.post('/startDomainPlanning', requireChatAccess({ source: 'body', key: 'chatId' }), async (req, res) => {
  const { chatId } = req.body as { chatId?: number };
  if (!chatId) {
    res.status(400).json({ error: 'chatId is required' });
    return;
  }
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat session not found' });
    return;
  }
  transitionTo(Number(chatId), 'domain', 'plan');
  res.json({ success: true });
});

chatsRouter.post('/generateRequirement', requireChatAccess({ source: 'body', key: 'chatId' }), async (req, res) => {
  const { chatId } = req.body as { chatId?: number };
  if (!chatId) {
    res.status(400).json({ error: 'chatId is required' });
    return;
  }
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat not found' });
    return;
  }
  transitionTo(Number(chatId), 'requirement', '');
  res.json({ success: true });
});

chatsRouter.post('/:chatId/requirement/regenerate', requireChatAccess({ source: 'params', key: 'chatId' }), async (req, res) => {
  const { chatId } = req.params;
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat not found' });
    return;
  }

  try {
    const storage = chatStorage(chat.id, chat.project_id);
    storage.removeDirectory('plan');
    storage.delete('REQUIREMENT.md');
  } catch (err) {
    res.status(err instanceof ChatStorageError ? 400 : 500).json({ error: 'Failed to clean chat artifacts' });
    return;
  }

  deleteRequirementSectionsByChatId(Number(chatId));
  deleteRequirementOutlinesByChatId(Number(chatId));
  deletePlanDataByChatId(Number(chatId));

  updateChatSession(Number(chatId), { running: false });
  transitionTo(Number(chatId), 'requirement', 'outline');

  res.json({ success: true });
});

chatsRouter.post('/:chatId/requirement/retry', requireChatAccess({ source: 'params', key: 'chatId' }), (req, res) => {
  const { chatId } = req.params;
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat not found' });
    return;
  }

  updateChatSession(Number(chatId), { running: false });
  transitionTo(Number(chatId), chat.stage, chat.sub_stage_pre_error);

  res.json({ success: true });
});

chatsRouter.post('/:chatId/verify/retry', requireChatAccess({ source: 'params', key: 'chatId' }), (req, res) => {
  const { chatId } = req.params;
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat session not found' });
    return;
  }

  updateChatSession(Number(chatId), { running: false });
  transitionTo(Number(chatId), chat.stage, chat.sub_stage_pre_error);

  res.json({ success: true });
});

chatsRouter.post('/:chatId/domain/retry', requireChatAccess({ source: 'params', key: 'chatId' }), (req, res) => {
  const { chatId } = req.params;
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat session not found' });
    return;
  }

  updateChatSession(Number(chatId), { running: false });
  transitionTo(Number(chatId), chat.stage, chat.sub_stage_pre_error);

  res.json({ success: true });
});

chatsRouter.post('/:chatId/final_assessment/retry', requireChatAccess({ source: 'params', key: 'chatId' }), (req, res) => {
  const { chatId } = req.params;
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat session not found' });
    return;
  }

  updateChatSession(Number(chatId), { running: false });
  transitionTo(Number(chatId), chat.stage, chat.sub_stage_pre_error);

  res.json({ success: true });
});

chatsRouter.post('/continueFinalAssessment', requireChatAccess({ source: 'body', key: 'chatId' }), async (req, res) => {
  const { chatId } = req.body as { chatId?: number };
  if (!chatId) {
    res.status(400).json({ error: 'chatId is required' });
    return;
  }
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat session not found' });
    return;
  }
  transitionTo(Number(chatId), 'final_assessment', 'system');
  res.json({ success: true });
});

chatsRouter.post('/generatePlan', requireChatAccess({ source: 'body', key: 'chatId' }), async (req, res) => {
  const { chatId } = req.body as { chatId?: number };
  if (!chatId) {
    res.status(400).json({ error: 'chatId is required' });
    return;
  }
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat session not found' });
    return;
  }
  transitionTo(Number(chatId), 'plan', '');
  res.json({ success: true });
});

chatsRouter.get('/requirementFile', requireChatAccess({ source: 'query', key: 'chatId' }), async (req, res) => {
  const chatId = req.query.chatId;
  if (!chatId) {
    res.status(400).json({ error: 'chatId is required' });
    return;
  }
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat not found' });
    return;
  }
  try {
    const content = chatStorage(chat.id, chat.project_id).read('REQUIREMENT.md');
    if (content === undefined) {
      res.status(404).json({ error: 'Requirement file not found' });
      return;
    }
    res.type('text/markdown').send(content);
  } catch (err) {
    res.status(err instanceof ChatStorageError ? 400 : 500).json({ error: 'Failed to read requirement' });
  }
});

chatsRouter.post('/saveRequirement', requireChatAccess({ source: 'body', key: 'chatId' }), async (req, res) => {
  const { chatId, content } = req.body as { chatId?: number; content?: string };
  if (!chatId) {
    res.status(400).json({ error: 'chatId is required' });
    return;
  }
  if (typeof content !== 'string') {
    res.status(400).json({ error: 'content must be a string' });
    return;
  }
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat session not found' });
    return;
  }
  try {
    chatStorage(chat.id, chat.project_id).write('REQUIREMENT.md', content);
    res.json({ success: true });
  } catch (err) {
    res.status(err instanceof ChatStorageError ? 400 : 500).json({ error: 'Failed to save requirement' });
  }
});

chatsRouter.post('/:chatId/upload-requirement', requireChatAccess({ source: 'params', key: 'chatId' }), async (req: Request, res: Response) => {
  chatUpload.single('requirement')(req, res, async (err) => {
    if (err) {
      console.error(`[upload] upload-requirement error: ${err.message}`);
      const multerErr = err as Error & { code?: string };
      if (multerErr.code === 'LIMIT_FILE_SIZE' || err.message.includes('File too large')) {
        res.status(413).json({ error: 'File too large' });
        return;
      }
      if (err.message === 'Only .md and .txt files are accepted') {
        res.status(400).json({ error: 'Only .md and .txt files are accepted' });
        return;
      }
      if (multerErr.code === 'LIMIT_UNEXPECTED_FILE' || err.message === 'Unexpected field') {
        res.status(400).json({ error: 'No file uploaded' });
        return;
      }
      res.status(400).json({ error: 'Upload failed' });
      return;
    }

    // Multipart fields arrive after the path guard; reject conflicting parents too.
    requireChatAccess({ source: 'params', key: 'chatId' })(req, res, (accessError?: unknown) => {
    if (accessError) {
      res.status(500).json({ error: 'Failed to authorize chat' });
      return;
    }
    const chatId = res.locals.chat.id;
    const file = req.file;

    if (!file) {
      res.status(400).json({ error: 'No file uploaded' });
      return;
    }

    if (file.size <= 0) {
      res.status(400).json({ error: 'Empty file' });
      return;
    }

    const chat = res.locals.chat;
    if (!chat) {
      res.status(404).json({ error: 'Chat session not found' });
      return;
    }

    if (chat.stage !== 'verify' || chat.sub_stage !== 'upload') {
      res.status(400).json({ error: 'Chat is not in the upload substage' });
      return;
    }

    if (chat.mode !== 'requirement') {
      res.status(409).json({ error: 'Upload is only supported in requirement mode' });
      return;
    }

    const nextStage = 'requirement';
    const nextSubStage = 'requirement';

    try {
      const storage = chatStorage(chat.id, chat.project_id);
      if (!storage.directory()) {
        res.status(404).json({ error: 'Chat directory not found' });
        return;
      }
      storage.write('REQUIREMENT.md', file.buffer);
    } catch (saveErr) {
      res.status(saveErr instanceof ChatStorageError ? 400 : 500).json({ error: 'Failed to save file' });
      return;
    }

    try {
      transitionTo(chatId, nextStage, nextSubStage);
    } catch (transitionErr) {
      console.error(`[upload] upload-requirement - transitionTo failed: ${transitionErr}`);
      // The atomic replacement succeeded; do not delete user data on a DB error.
      res.status(500).json({ error: 'Failed to update chat session' });
      return;
    }

    res.status(200).json({ success: true });
    });
  });
});

chatsRouter.get('/:chatId/requirement/outlines', requireChatAccess({ source: 'params', key: 'chatId' }), (req, res) => {
  const { chatId } = req.params;
  try {
    const outlines = getRequirementOutlines(Number(chatId));
    res.json(outlines);
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

chatsRouter.post('/:chatId/stop', requireChatAccess({ source: 'params', key: 'chatId' }), async (req, res) => {
  const chatId = Number(req.params.chatId);
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat not found' });
    return;
  }

  // 1. Signal any in-flight stage handler so cooperative aborts fire
  //    before we tear down the underlying serve process.
  const cancelResult = await cancelWorkflow(chatId);

  // 2. Try to abort active agent sessions gracefully so the upstream
  //    agent can break out cleanly rather than just letting the socket die.
  const activeStages = ['plan-discovery', 'plan-generation', 'plan-test'];
  for (const stage of activeStages) {
    const sessionId = serveRegistry.getSession(chatId, stage);
    if (sessionId) {
      await serveRegistry.abortSession(chatId, sessionId);
    }
  }

  // 3. Tear down the agent2 session server process.
  serveRegistry.shutdown(chatId);

  // 4. Clean up partial artifacts written by the cancelled run so the next
  //    /resume starts from a known state.
  cleanupCancelledPlanArtifacts(chatId, chat.project_id, chat.stage);

  // 5. Flip running flag and broadcast the cancelled state.
  const updated = updateChatSession(chatId, { running: 0 });
  if (!updated) {
    res.status(500).json({ error: 'Failed to update chat session' });
    return;
  }

  // Restore the chat to its pre-error (i.e. pre-run) sub_stage so the UI can
  // surface a "cancelled" state distinct from "error". If sub_stage_pre_error
  // is empty (very first run), keep the current sub_stage.
  const targetSubStage = chat.sub_stage_pre_error || chat.sub_stage;
  updateChatSession(chatId, { sub_stage: targetSubStage, error_type: null });

  wsManager.broadcastToProject(chat.project_id, {
    type: 'chat_updated',
    chatId: chatId,
    stage: chat.stage,
    sub_stage: targetSubStage,
    running: 0,
    status: 'cancelled',
  });

  stageWsManager.broadcastToStage(chatId, chat.stage, {
    type: 'running_status',
    running: false,
    status: 'cancelled',
  });

  res.json({ success: true, cancelled: cancelResult.cancelled });
});

chatsRouter.post('/:chatId/resume', requireChatAccess({ source: 'params', key: 'chatId' }), (req, res) => {
  const chatId = Number(req.params.chatId);
  const chat = res.locals.chat;
  if (!chat) {
    res.status(404).json({ error: 'Chat not found' });
    return;
  }

  runWorkflow(chatId);
  res.json({ success: true });
});

export default chatsRouter;