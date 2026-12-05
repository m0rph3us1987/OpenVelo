import { getChatSession, getJob, getProject, isUserAuthorizedForProject } from './db';
import type { User } from './types';

export class ResourceAccessError extends Error {
  constructor(public readonly status: 400 | 401 | 403 | 404, message: string) {
    super(message);
  }
}

export function parseResourceId(value: unknown): number {
  if ((typeof value !== 'number' && typeof value !== 'string') ||
      (typeof value === 'string' && !/^[1-9][0-9]*$/.test(value)) ||
      !Number.isSafeInteger(Number(value)) || Number(value) <= 0) {
    throw new ResourceAccessError(400, 'Invalid resource ID');
  }
  return Number(value);
}

export function assertParentId(value: unknown, actual: number): void {
  if (value !== undefined && parseResourceId(value) !== actual) {
    throw new ResourceAccessError(404, 'Resource not found in parent');
  }
}

export function accessProject(user: Pick<User, 'id' | 'role'> | null | undefined, id: unknown) {
  if (!user) throw new ResourceAccessError(401, 'Unauthorized');
  const project = getProject(parseResourceId(id));
  if (!project) throw new ResourceAccessError(404, 'Project not found');
  if (user.role !== 'admin' && !isUserAuthorizedForProject(user.id, project.id)) {
    throw new ResourceAccessError(403, 'Forbidden');
  }
  return project;
}

export function accessChat(user: Pick<User, 'id' | 'role'> | null | undefined, id: unknown, parentId?: unknown) {
  if (!user) throw new ResourceAccessError(401, 'Unauthorized');
  const chat = getChatSession(parseResourceId(id));
  if (!chat) throw new ResourceAccessError(404, 'Chat session not found');
  assertParentId(parentId, chat.project_id);
  accessProject(user, chat.project_id);
  return chat;
}

export function accessJob(user: Pick<User, 'id' | 'role'> | null | undefined, id: unknown, parentId?: unknown) {
  if (!user) throw new ResourceAccessError(401, 'Unauthorized');
  const job = getJob(parseResourceId(id));
  if (!job || job.project_id == null) throw new ResourceAccessError(404, 'Job not found');
  assertParentId(parentId, job.project_id);
  accessProject(user, job.project_id);
  return job;
}

export function parseResourceIds(value: unknown): number[] {
  if (!Array.isArray(value)) throw new ResourceAccessError(400, 'Expected an ID array');
  const ids = value.map(parseResourceId);
  if (new Set(ids).size !== ids.length) throw new ResourceAccessError(400, 'Duplicate resource IDs');
  return ids;
}
