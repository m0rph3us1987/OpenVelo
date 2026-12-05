import { getChatSession, getProject } from '@/lib/db';
import { chatStorage } from '@/lib/chat-storage';
import { serveRegistry } from '@/lib/agent2-session-registry';
import { transitionTo } from './index';
import { stageWsManager } from '@/lib/stage-ws-manager';
import { loggerService } from '@/lib/logger-service';

export async function handleInit(chatId: number): Promise<void> {
  const chat = getChatSession(chatId);
  if (!chat) {
    loggerService.appendVerbose(chatId, 'workflow:init', `Chat ${chatId} not found`);
    return;
  }

  loggerService.appendVerbose(chatId, 'workflow:init', `Starting init for chat ${chatId}`);

  const storage = chatStorage(chat.id, chat.project_id);
  const project = getProject(chat.project_id);

  if (!project) {
    loggerService.appendVerbose(chatId, 'workflow:init', `Project ${chat.project_id} not found for chat ${chatId}`);
    return;
  }

  transitionTo(chatId, 'init', 'preparing');
  stageWsManager.broadcastToStage(chatId, 'init', { type: 'sub_stage', sub_stage: 'preparing' });
  transitionTo(chatId, 'init', 'cloning');
  stageWsManager.broadcastToStage(chatId, 'init', { type: 'sub_stage', sub_stage: 'cloning' });
  transitionTo(chatId, 'init', 'mounting');
  stageWsManager.broadcastToStage(chatId, 'init', { type: 'sub_stage', sub_stage: 'mounting' });

  if (!project.repo_url) {
    loggerService.appendVerbose(chatId, 'workflow:init', `No repo_url for project ${chat.project_id}`);
    return;
  }

  storage.directory('uploads', true);
  const chatDir = storage.directory()!;

  transitionTo(chatId, 'init', 'starting');
  stageWsManager.broadcastToStage(chatId, 'init', { type: 'sub_stage', sub_stage: 'starting' });
  const client = serveRegistry.getOrCreate(chatId, chatDir, process.env);
  await client.ensureStarted();
  transitionTo(chatId, 'analyzing', '');
}
