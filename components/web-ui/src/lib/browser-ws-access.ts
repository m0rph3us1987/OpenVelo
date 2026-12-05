import type { IncomingMessage } from 'http';
import { getUiSetting, getUserById } from './db';
import { verifyJwt } from './auth';
import { getSessionSecret } from './session';
import type { User } from './types';
import { accessProject, accessChat, accessJob, parseResourceId, ResourceAccessError } from './resource-access';

export async function authenticateBrowserUpgrade(req: IncomingMessage): Promise<User | null> {
  if (getUiSetting('security_enabled') !== 'true') {
    return { id: 0, username: 'system', role: 'admin', enabled: true } as User;
  }
  const tokens = (req.headers.cookie ?? '').split(';').map(c => c.trim().split('='))
    .filter(([key]) => key === 'openvelo-token');
  if (tokens.length !== 1 || !tokens[0][1]) return null;
  try {
    const payload = await verifyJwt(tokens[0][1], getSessionSecret());
    const user = getUserById(payload.userId);
    return user?.enabled ? user : null;
  } catch { return null; }
}

export type BrowserSubscription =
  | { kind: 'project' | 'chat' | 'job'; id: number }
  | { kind: 'stage'; id: number; stage: string }
  | { kind: 'vnc'; id: number };

// Must run before handleUpgrade, registration, state delivery, or VNC dialing.
export function authorizeBrowserSubscription(url: URL, user: User | null): BrowserSubscription {
  if (!user) throw new ResourceAccessError(401, 'Unauthorized');
  const selectors = ['projectId', 'chatId', 'jobId'];
  const entries = [...url.searchParams];
  if (entries.some(([key]) => !selectors.includes(key))) {
    throw new ResourceAccessError(400, 'Unknown subscription selector');
  }
  if (url.pathname === '/ws') {
    if (entries.length !== 1) throw new ResourceAccessError(400, 'Exactly one subscription selector is required');
    const [key, raw] = entries[0];
    const id = parseResourceId(raw);
    if (key === 'projectId') { accessProject(user, id); return { kind: 'project', id }; }
    if (key === 'chatId') { accessChat(user, id); return { kind: 'chat', id }; }
    accessJob(user, id);
    return { kind: 'job', id };
  }
  const stage = /^\/ws\/stage\/([a-zA-Z0-9_-]+)$/.exec(url.pathname);
  if (stage) {
    if (entries.length !== 1 || entries[0][0] !== 'chatId') {
      throw new ResourceAccessError(400, 'Exactly one chat selector is required');
    }
    const chat = accessChat(user, entries[0][1]);
    return { kind: 'stage', id: chat.id, stage: stage[1] };
  }
  const vnc = /^\/api\/vnc\/([1-9][0-9]*)$/.exec(url.pathname);
  if (vnc && entries.length === 0) {
    const job = accessJob(user, vnc[1]);
    return { kind: 'vnc', id: job.id };
  }
  throw new ResourceAccessError(400, 'Invalid subscription path');
}
