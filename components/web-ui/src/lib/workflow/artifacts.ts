import { chatStorage } from '@/lib/chat-storage';
import { loggerService } from '@/lib/logger-service';

/**
 * Remove partial artifacts produced by an in-flight plan generation that was
 * cancelled. Called from the /api/chats/:chatId/stop route so the chat's
 * on-disk state matches its UI status and a fresh /resume starts clean.
 */
export function cleanupCancelledPlanArtifacts(chatId: number, projectId: number, stage: string): void {
  try {
    const area = stage === 'plan' ? 'plan' : stage === 'requirement' ? 'requirement-sections' : undefined;
    if (!area) return;
    const storage = chatStorage(chatId, projectId);
    for (const file of storage.list(area)) {
      if (stage === 'plan' ? file.startsWith('job-') && file.endsWith('.json') :
          file.startsWith('section-') && file.endsWith('.md')) {
        storage.delete(file, area);
      }
    }
  } catch (err) {
    loggerService.appendVerbose(chatId, 'workflow:stop', `cleanupCancelledPlanArtifacts failed: ${err}`);
  }
}