import { Router, type Request, type Response } from 'express';
import {
  initDb,
  listWorkflows,
  getWorkflow,
  getWorkflowByName,
  createWorkflow,
  updateWorkflow,
  deleteWorkflow,
  uniqueWorkflowName,
} from '@/lib/db';
import { validateWorkflowYaml, rewriteWorkflowName, WORKFLOW_NAME_RE } from '@/lib/workflow-validate';
import { requireAdmin } from '../middleware/auth';

export const workflowsRouter = Router();

function parseId(req: Request, res: Response): number | null {
  const id = Number(req.params.id);
  if (!Number.isInteger(id) || id <= 0) {
    res.status(400).json({ error: 'Invalid workflow id' });
    return null;
  }
  return id;
}

function nameTakenExcept(excludeId?: number) {
  return (name: string) => {
    const row = getWorkflowByName(name);
    return !!row && row.id !== excludeId;
  };
}

function createFromBody(req: Request, res: Response): void {
  try {
    initDb();
    const result = validateWorkflowYaml(req.body?.yaml, { isNameTaken: nameTakenExcept() });
    if (!result.ok || !result.workflow) {
      res.status(400).json({ error: 'Invalid workflow', errors: result.errors });
      return;
    }
    const { name, kind, description } = result.workflow;
    const workflow = createWorkflow({
      name, kind, description, yaml: req.body.yaml, created_by: req.user?.id || null,
    });
    res.status(201).json(workflow);
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
}

workflowsRouter.get('/', (_req, res) => {
  try {
    initDb();
    res.json(listWorkflows());
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

workflowsRouter.post('/validate', requireAdmin, (req, res) => {
  try {
    initDb();
    const excludeId = req.body?.id !== undefined ? Number(req.body.id) : undefined;
    const result = validateWorkflowYaml(req.body?.yaml, { isNameTaken: nameTakenExcept(excludeId) });
    res.json({ ok: result.ok, errors: result.errors });
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

workflowsRouter.post('/', requireAdmin, createFromBody);
workflowsRouter.post('/import', requireAdmin, createFromBody);

workflowsRouter.get('/:id', (req, res) => {
  const id = parseId(req, res);
  if (id === null) return;
  try {
    initDb();
    const workflow = getWorkflow(id);
    if (!workflow) { res.status(404).json({ error: 'Not found' }); return; }
    res.json(workflow);
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

workflowsRouter.get('/:id/export', (req, res) => {
  const id = parseId(req, res);
  if (id === null) return;
  try {
    initDb();
    const workflow = getWorkflow(id);
    if (!workflow) { res.status(404).json({ error: 'Not found' }); return; }
    res.setHeader('Content-Type', 'text/yaml; charset=utf-8');
    res.setHeader('Content-Disposition', `attachment; filename="${workflow.name}.yaml"`);
    res.send(workflow.yaml);
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

workflowsRouter.post('/:id/clone', requireAdmin, (req, res) => {
  const id = parseId(req, res);
  if (id === null) return;
  try {
    initDb();
    const source = getWorkflow(id);
    if (!source) { res.status(404).json({ error: 'Not found' }); return; }
    const requested = req.body?.name;
    let name: string;
    if (requested !== undefined && requested !== null && requested !== '') {
      if (typeof requested !== 'string' || !WORKFLOW_NAME_RE.test(requested)) {
        res.status(400).json({ error: 'Invalid workflow', errors: ['name must match ^[a-z][a-z0-9_-]{0,63}$'] });
        return;
      }
      if (getWorkflowByName(requested)) {
        res.status(409).json({ error: 'Invalid workflow', errors: [`a workflow named "${requested}" already exists`] });
        return;
      }
      name = requested;
    } else {
      name = uniqueWorkflowName(`${source.name}-copy`);
    }
    const workflow = createWorkflow({
      name,
      kind: source.kind,
      description: source.description,
      yaml: rewriteWorkflowName(source.yaml, name),
      created_by: req.user?.id || null,
    });
    res.status(201).json(workflow);
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

workflowsRouter.put('/:id', requireAdmin, (req, res) => {
  const id = parseId(req, res);
  if (id === null) return;
  try {
    initDb();
    const existing = getWorkflow(id);
    if (!existing) { res.status(404).json({ error: 'Not found' }); return; }
    if (existing.is_system) { res.status(403).json({ error: 'System workflows cannot be modified' }); return; }
    const result = validateWorkflowYaml(req.body?.yaml, { isNameTaken: nameTakenExcept(id) });
    if (!result.ok || !result.workflow) {
      res.status(400).json({ error: 'Invalid workflow', errors: result.errors });
      return;
    }
    const { name, kind, description } = result.workflow;
    res.json(updateWorkflow(id, { name, kind, description, yaml: req.body.yaml }));
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

workflowsRouter.delete('/:id', requireAdmin, (req, res) => {
  const id = parseId(req, res);
  if (id === null) return;
  try {
    initDb();
    const existing = getWorkflow(id);
    if (!existing) { res.status(404).json({ error: 'Not found' }); return; }
    if (existing.is_system) { res.status(403).json({ error: 'System workflows cannot be deleted' }); return; }
    const affected = deleteWorkflow(id);
    res.json({ success: true, affected_projects: affected });
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});
