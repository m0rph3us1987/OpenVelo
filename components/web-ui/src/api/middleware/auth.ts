import { Request, Response, NextFunction } from 'express';
import type {} from '@/types/express';
import { getUiSetting, getUserById, getPlanJob, getDb } from '@/lib/db';
import { accessProject, accessChat, accessJob, assertParentId, parseResourceId, ResourceAccessError } from '@/lib/resource-access';
import { getSessionSecret } from '@/lib/session';
import { verifyJwt } from '@/lib/auth';

export function requireAuth(req: Request, res: Response, next: NextFunction): void {
  const securityEnabled = getUiSetting('security_enabled') === 'true';

  if (!securityEnabled) {
    req.user = { id: 0, username: 'system', role: 'admin' } as unknown as import('@/lib/types').User;
    next();
    return;
  }

  const cookieHeader = req.headers.cookie ?? '';
  const cookies = cookieHeader.split(';').map(c => c.trim().split('='));
  const tokens = cookies.filter(([k]) => k === 'openvelo-token');
  const token = tokens.length === 1 ? tokens[0][1] : undefined;

  if (!token) {
    res.status(401).json({ error: 'Unauthorized' });
    return;
  }

  const secret = getSessionSecret();

  verifyJwt(token, secret)
    .then(payload => {
      const user = getUserById(payload.userId);
      if (!user || !user.enabled) {
        res.status(401).json({ error: 'Unauthorized' });
        return;
      }
      req.user = user;
      next();
    })
    .catch(() => {
      res.status(401).json({ error: 'Unauthorized' });
    });
}

export function requireAdmin(req: Request, res: Response, next: NextFunction): void {
  requireAuth(req, res, () => {
    if (req.user && req.user.role !== 'admin') {
      res.status(403).json({ error: 'Forbidden' });
      return;
    }
    next();
  });
}

export function requireProjectAccess(req: Request, res: Response, next: NextFunction): void {
  requireProjectContext({ source: 'params', key: 'id' })(req, res, next);
}

export interface ResourceSelector { source: 'params' | 'query' | 'body'; key: string }

// A route chooses its authoritative selector. Other aliases can only confirm it.
function selectedId(req: Request, selector: ResourceSelector, aliases: string[]): number {
  const id = parseResourceId(req[selector.source]?.[selector.key]);
  for (const source of ['params', 'query', 'body'] as const) {
    for (const key of new Set([...aliases, selector.key])) {
      const value = req[source]?.[key];
      if (value !== undefined && parseResourceId(value) !== id) {
        throw new ResourceAccessError(400, 'Conflicting resource selectors');
      }
    }
  }
  return id;
}

function checkParents(req: Request, projectId: number, chatId?: number): void {
  for (const source of ['params', 'query', 'body'] as const) {
    for (const key of ['projectId', 'project_id']) assertParentId(req[source]?.[key], projectId);
    if (chatId !== undefined) {
      for (const key of ['chatId', 'chat_id']) assertParentId(req[source]?.[key], chatId);
    }
  }
}

export function resourceMiddleware(check: (req: Request, res: Response) => void) {
  return (req: Request, res: Response, next: NextFunction): void => {
    const run = () => {
      try { check(req, res); }
      catch (err) {
        if (err instanceof ResourceAccessError) { res.status(err.status).json({ error: err.message }); return; }
        next(err); return;
      }
      next();
    };
    if (req.user) run(); else requireAuth(req, res, run);
  };
}

export function requireProjectContext(selector: ResourceSelector) {
  return resourceMiddleware((req, res) => {
    const id = selectedId(req, selector, ['projectId', 'project_id']);
    res.locals.project = accessProject(req.user, id);
  });
}

export function requireChatAccess(selector: ResourceSelector) {
  return resourceMiddleware((req, res) => {
    const id = selectedId(req, selector, ['chatId', 'chat_id']);
    const chat = accessChat(req.user, id, req.params.id);
    checkParents(req, chat.project_id, chat.id);
    res.locals.chat = chat;
  });
}

export const requireJobAccess = resourceMiddleware((req, res) => {
  const id = selectedId(req, { source: 'params', key: 'jobId' }, ['jobId', 'job_id']);
  const job = accessJob(req.user, id, parseResourceId(req.params.id));
  checkParents(req, job.project_id!);
  res.locals.job = job;
});

export const requireMessageAccess = resourceMiddleware((req, res) => {
  const id = selectedId(req, { source: 'body', key: 'id' }, ['messageId', 'message_id']);
  const message = getDb().prepare('SELECT * FROM chat_messages WHERE id = ?').get(id) as { id: number; chat_id: number } | undefined;
  if (!message) throw new ResourceAccessError(404, 'Message not found');
  const chat = accessChat(req.user, message.chat_id);
  checkParents(req, chat.project_id, chat.id);
  res.locals.message = message;
  res.locals.chat = chat;
});

export const requirePlanJobAccess = resourceMiddleware((req, res) => {
  const id = selectedId(req, { source: 'params', key: 'jobId' }, ['jobId', 'job_id']);
  const job = getPlanJob(id);
  if (!job) throw new ResourceAccessError(404, 'Plan job not found');
  assertParentId(req.params.chatId, job.chat_id);
  const chat = accessChat(req.user, job.chat_id);
  checkParents(req, chat.project_id, chat.id);
  res.locals.planJob = job;
  res.locals.chat = chat;
});

export const requireDomainQuestionAccess = resourceMiddleware((req, res) => {
  const id = selectedId(req, { source: 'body', key: 'questionId' }, ['questionId', 'question_id']);
  const question = getDb().prepare(`SELECT q.*, d.chat_id FROM domain_questions q
    JOIN domains d ON d.id = q.domain_id WHERE q.id = ?`).get(id) as { id: number; chat_id: number; domain_id: number } | undefined;
  if (!question) throw new ResourceAccessError(404, 'Domain question not found');
  assertParentId(parseResourceId(req.body?.chatId), question.chat_id);
  for (const source of [req.query, req.body ?? {}]) {
    for (const key of ['domainId', 'domain_id']) assertParentId(source[key], question.domain_id);
  }
  const chat = accessChat(req.user, question.chat_id);
  checkParents(req, chat.project_id, chat.id);
  res.locals.question = question;
  res.locals.chat = chat;
});