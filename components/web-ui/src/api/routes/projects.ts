import { Router } from 'express';
import {
  getAllProjects,
  getDb,
  createProject,
  getNextAvailablePort,
  initDb,
  getProject,
  getProjectByName,
  updateProject,
  deleteProject,
  markProjectRunning,
  markProjectStopped,
  getJobsByProject,
  insertLocalJob,
  deleteJobs,
  getJob,
  setJobStatus,
  isPortInUse,
  updateJob,
  resetJob,
  getProjectModels,
  listLlmEndpointSecrets,
  listModelRefs,
  resolveEndpointConfig,
  isUserAuthorizedForProject,
  getProjectsForUser,
  getPlanJobs,
  updateJobStopped,
  getWorkflow,
  DEFAULT_AGENT_IMAGE,
} from '@/lib/db';
import type { ProjectFormData, InternalProject as Project } from '@/lib/types';
import { sanitizeProject } from '@/lib/public-responses';
import { isReasoningEffort, isReasoningPhase, REASONING_PHASES, type ReasoningOverrides } from '@/lib/llm-endpoints';
import { redactDiagnostics, setDiagnosticSecrets } from '@/lib/diagnostic-redaction';
import { redactDiagnosticValue } from '@/lib/credential-redaction';
import { sendToOrchestrator, getOrchestrator, isOrchestratorConnected, orchestratorRegistry, type OrchestratorLaunch } from '@/lib/orch-registry';
import { pushConfigToOrchestrator } from '@/lib/orchestrator-config';
import { createCredentialRedactor, createRedactedStream, credentialsFromUrl } from '@/lib/credential-redaction';
import { wsManager, WsKeys } from '@/lib/websocket-manager';
import { requestJobState } from '@/lib/job-state';
import { requestJobAgentStatus } from '@/lib/agent-status';
import { requireProjectAccess, requireChatAccess, requireJobAccess, resourceMiddleware } from '../middleware/auth';
import { accessProject, accessJob, accessChat, parseResourceId, parseResourceIds, ResourceAccessError } from '@/lib/resource-access';
import bcrypt from 'bcryptjs';
import path from 'path';
import fs from 'fs';
import { spawn, execFileSync } from 'child_process';
import { validContainerId } from '@/lib/orch-messages';
import Docker from 'dockerode';
import {
  startOrAttachCloneJob,
  getCloneJobStatus,
  isProjectRepoCloned,
  RepoCloneSettings,
} from '@/lib/repo-clone';

export const projectsRouter = Router();

// Browser HTTP output includes Docker and worker diagnostics.
projectsRouter.use((req, res, next) => {
  const json = res.json.bind(res);
  const redact = createCredentialRedactor([req.body?.repo_pat, req.body?.repoPat, req.body?.password].filter((v) => typeof v === 'string'));
  res.json = (body) => json(redactDiagnosticValue(redactDiagnostics(body), redact));
  next();
});

// ─── Helpers ──────────────────────────────────────────────────────────────────


export function generateFinalRepoURL(repoUrl: string, repoPat: string, repoHost: string): string {
  if (!repoPat) return repoUrl;
  try {
    const u = new URL(repoUrl);
    if (repoHost === 'bitbucket') {
      u.username = 'x-token-auth';
    } else {
      u.username = 'token';
    }
    u.password = repoPat;
    return u.toString();
  } catch {
    return repoUrl;
  }
}

type WorkflowSlot = 'coder_workflow_id' | 'tester_workflow_id';

/**
 * Normalizes a workflow selection: null/'' = system default; otherwise the id
 * must exist and match the slot's kind. Returns an error message when invalid.
 */
function parseWorkflowSelection(value: unknown, slot: WorkflowSlot): { id: number | null } | { error: string } {
  if (value === null || value === '') return { id: null };
  const id = typeof value === 'number' ? value : typeof value === 'string' ? Number(value) : NaN;
  if (!Number.isInteger(id) || id <= 0) return { error: `${slot} must be a workflow id or null` };
  const kind = slot === 'coder_workflow_id' ? 'coder' : 'tester';
  const workflow = getWorkflow(id);
  if (!workflow) return { error: `${slot}: workflow ${id} does not exist` };
  if (workflow.kind !== kind) return { error: `${slot}: workflow "${workflow.name}" is a ${workflow.kind} workflow, expected ${kind}` };
  return { id };
}

/** Validates `reasoning_overrides` (phase → effort, '' = model default); null/undefined = {}. */
function parseReasoningOverrides(value: unknown): { overrides: ReasoningOverrides } | { error: string } {
  if (value === undefined || value === null) return { overrides: {} };
  if (typeof value !== 'object' || Array.isArray(value)) return { error: 'reasoning_overrides must be an object of phase → effort' };
  const overrides: ReasoningOverrides = {};
  for (const [phase, effort] of Object.entries(value as Record<string, unknown>)) {
    if (!isReasoningPhase(phase)) return { error: `reasoning_overrides: unknown phase "${phase}" (expected one of ${REASONING_PHASES.join(', ')})` };
    if (effort === null || effort === '') continue;
    if (!isReasoningEffort(effort)) return { error: `reasoning_overrides.${phase} must be one of none, minimal, low, medium, high` };
    overrides[phase] = effort;
  }
  return { overrides };
}

// Pasted image names often carry stray whitespace, which Docker rejects.
function imageName(value: unknown): string {
  return typeof value === 'string' ? value.trim() : '';
}

function createDockerClient(): Docker {
  if (process.platform === 'win32') return new Docker();
  const socketPath = process.env.DOCKER_HOST
    ? process.env.DOCKER_HOST.replace(/^unix:\/\//, '')
    : fs.existsSync('/home/' + (process.env.USER || process.env.LOGNAME || 'root') + '/.docker/desktop/docker.sock')
      ? '/home/' + (process.env.USER || process.env.LOGNAME || 'root') + '/.docker/desktop/docker.sock'
      : '/var/run/docker.sock';
  return new Docker({ socketPath });
}

// ─── Projects CRUD ────────────────────────────────────────────────────────────

projectsRouter.post('/validate', resourceMiddleware((req) => {
  if (req.body?.id !== undefined) accessProject(req.user, req.body.id);
}), async (req, res) => {
  const { id, name, port, step } = req.body;
  const docker_image = imageName(req.body.docker_image);
  
  try {
    initDb();
    
    switch (step) {
      case 'name': {
        if (!name) {
          return res.json({ success: false, message: 'Project name is required' });
        }
        const existing = getProjectByName(name);
        if (existing && (!id || existing.id !== parseInt(id))) {
          return res.json({ success: false, message: 'Project name already exists' });
        }
        return res.json({ success: true });
      }

      case 'port': {
        if (!port) {
          return res.json({ success: false, message: 'Port is required' });
        }
        if (isPortInUse(port, id ? parseInt(id) : undefined)) {
          return res.json({ success: false, message: 'Port is already in use by another project' });
        }
        return res.json({ success: true });
      }

      case 'coding':
      case 'planning':
      case 'repo': {
        // Repository connectivity is no longer pre-checked here; the actual
        // clone happens via POST /api/projects/:id/clone_repo and surfaces
        // detailed errors over the project WebSocket channel.
        return res.json({ success: true });
      }

      case 'docker': {
        if (docker_image) {
          const docker = createDockerClient();
          try {
            await docker.getImage(docker_image).inspect();
            return res.json({ success: true });
          } catch {
            return res.json({ success: false, message: `Docker image '${docker_image}' not found locally.` });
          }
        }
        return res.json({ success: true });
      }

      case 'models': {
        const { default_model } = req.body;
        if (!default_model) {
          return res.json({ success: false, message: 'Default model is required. Please select a model in the Models tab.' });
        }
        if (!resolveEndpointConfig(default_model)) {
          return res.json({ success: false, message: `Default model "${default_model}" is not a configured model. Add it in Settings → LLM Endpoints or select a valid model.` });
        }
        return res.json({ success: true });
      }

      default:
        return res.status(400).json({ error: 'Invalid validation step' });
    }
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.get('/', (req, res) => {
  if (!req.user) { res.status(401).json({ error: 'Unauthorized' }); return; }
  try {
    initDb();
    const projects = req.user.role === 'admin'
      ? getAllProjects()
      : getProjectsForUser(req.user.id, req.user.role);
    res.json(projects.map(sanitizeProject));
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.get('/next-port', (_req, res) => {
  try {
    initDb();
    const port = getNextAvailablePort();
    res.json({ port });
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.post('/', async (req, res) => {
  if (!req.user) { res.status(401).json({ error: 'Unauthorized' }); return; }
  if (req.user.role !== 'admin') { res.status(403).json({ error: 'Forbidden' }); return; }
  const body = req.body as ProjectFormData;
  try {
    initDb();
    const workflowIds: Partial<Record<WorkflowSlot, number | null>> = {};
    for (const slot of ['coder_workflow_id', 'tester_workflow_id'] as const) {
      if (body[slot] === undefined) continue;
      const parsed = parseWorkflowSelection(body[slot], slot);
      if ('error' in parsed) { res.status(400).json({ error: parsed.error }); return; }
      workflowIds[slot] = parsed.id;
    }
    const overrides = parseReasoningOverrides(body.reasoning_overrides);
    if ('error' in overrides) { res.status(400).json({ error: overrides.error }); return; }
    const password_hash = body.password ? await bcrypt.hash(body.password, 10) : null;
    const port = parseInt(String(body.port));

    const project = createProject({
      name: body.name,
      password_hash,
      port,
      repo_host: body.repo_host || 'github',
      repo_url: body.repo_url ?? '',
      repo_pat: body.repo_pat || null,
      docker_image: imageName(body.docker_image) || DEFAULT_AGENT_IMAGE,
      ...workflowIds,
      default_model: body.default_model || '',
      execution_model: body.execution_model || '',
      analyzer_model: body.analyzer_model || '',
      chat_model: body.chat_model || '',
      requirement_model: body.requirement_model || '',
      planning_model: body.planning_model || '',
      blueprint_model: body.blueprint_model || '',
      review_model: body.review_model || '',
      documentation_model: body.documentation_model || '',
      reasoning_overrides: overrides.overrides,
      build_cmd: body.build_cmd || null,
      test_cmd: body.test_cmd || null,
      staging_branch: body.staging_branch || 'staging',
      poll_interval: body.poll_interval || 60000,
      agent_max_timeout: body.agent_max_timeout !== undefined ? body.agent_max_timeout : 300,
      agent_cmd_timeout: body.agent_cmd_timeout !== undefined ? body.agent_cmd_timeout : 1800,
      max_parallel_jobs: body.max_parallel_jobs || 1,
      max_retries: body.max_retries ?? 3,
      agent_max_retries: body.agent_max_retries ?? 3,
      remove_deleted_containers: body.remove_deleted_containers === undefined ? 1 : (body.remove_deleted_containers ? 1 : 0),
      allow_docker: body.allow_docker ? 1 : 0,
      status: 'stopped',
      pid: null,
    });

    res.status(201).json(sanitizeProject(project));
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.get('/:id', requireProjectAccess, (req, res) => {
  if (!req.user) { res.status(401).json({ error: 'Unauthorized' }); return; }
  const { id } = req.params;
  try {
    initDb();
    const project = getProject(parseInt(id));
    if (!project) { res.status(404).json({ error: 'Not found' }); return; }
    if (req.user.role !== 'admin' && !isUserAuthorizedForProject(req.user.id, project.id)) {
      res.status(403).json({ error: 'Forbidden' }); return;
    }
    res.json(sanitizeProject(project));
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.get('/:id/models', requireProjectAccess, (req, res) => {
  const { id } = req.params;
  try {
    initDb();
    const models = getProjectModels(parseInt(id));
    res.json(models);
  } catch (err) {
    res.status(404).json({ error: String(err) });
  }
});

projectsRouter.put('/:id', requireProjectAccess, async (req, res) => {
  if (!req.user) { res.status(401).json({ error: 'Unauthorized' }); return; }
  const { id } = req.params;
  try {
    initDb();
    if (req.user.role !== 'admin' && !isUserAuthorizedForProject(req.user.id, parseInt(id))) {
      res.status(403).json({ error: 'Forbidden' }); return;
    }
    const {
      name,
      repo_host,
      repo_url,
      repo_pat,
      docker_image,
      coder_workflow_id,
      tester_workflow_id,
      default_model,
      execution_model,
      analyzer_model,
      chat_model,
      requirement_model,
      planning_model,
      blueprint_model,
      review_model,
      documentation_model,
      reasoning_overrides,
      build_cmd,
      test_cmd,
      staging_branch,
      poll_interval,
      agent_max_timeout,
      agent_cmd_timeout,
      max_parallel_jobs,
      max_retries,
      agent_max_retries,
      remove_deleted_containers,
      allow_docker,
      password,
    } = req.body as Partial<Omit<Project, 'reasoning_overrides'> & { password: string; reasoning_overrides: unknown }>;

    const updates: Partial<Project> = {};
    for (const [slot, value] of [['coder_workflow_id', coder_workflow_id], ['tester_workflow_id', tester_workflow_id]] as const) {
      if (value === undefined) continue;
      const parsed = parseWorkflowSelection(value, slot);
      if ('error' in parsed) { res.status(400).json({ error: parsed.error }); return; }
      updates[slot] = parsed.id;
    }
    if (name !== undefined) updates.name = name;
    if (repo_host !== undefined) updates.repo_host = repo_host;
    if (repo_url !== undefined) {
      const existing = getProject(parseResourceId(id));
      // The public URL has no userinfo. An unchanged edit must retain it internally.
      if (!existing || repo_url !== sanitizeProject(existing).repo_url) updates.repo_url = repo_url;
    }
    if (typeof repo_pat === 'string' && repo_pat.length > 0) updates.repo_pat = repo_pat;
    if (docker_image !== undefined) updates.docker_image = imageName(docker_image);
    if (default_model !== undefined) updates.default_model = default_model;
    if (execution_model !== undefined) updates.execution_model = execution_model;
    if (analyzer_model !== undefined) updates.analyzer_model = analyzer_model;
    if (chat_model !== undefined) updates.chat_model = chat_model;
    if (requirement_model !== undefined) updates.requirement_model = requirement_model;
    if (planning_model !== undefined) updates.planning_model = planning_model;
    if (blueprint_model !== undefined) updates.blueprint_model = blueprint_model;
    if (review_model !== undefined) updates.review_model = review_model;
    if (documentation_model !== undefined) updates.documentation_model = documentation_model;
    if (reasoning_overrides !== undefined) {
      const parsed = parseReasoningOverrides(reasoning_overrides);
      if ('error' in parsed) { res.status(400).json({ error: parsed.error }); return; }
      updates.reasoning_overrides = JSON.stringify(parsed.overrides);
    }
    if (build_cmd !== undefined) updates.build_cmd = build_cmd;
    if (test_cmd !== undefined) updates.test_cmd = test_cmd;
    if (staging_branch !== undefined) updates.staging_branch = staging_branch;
    if (poll_interval !== undefined) updates.poll_interval = poll_interval;
    if (agent_max_timeout !== undefined) updates.agent_max_timeout = agent_max_timeout;
    if (agent_cmd_timeout !== undefined) updates.agent_cmd_timeout = agent_cmd_timeout;
    if (max_parallel_jobs !== undefined) updates.max_parallel_jobs = max_parallel_jobs;
    if (max_retries !== undefined) updates.max_retries = max_retries;
    if (agent_max_retries !== undefined) updates.agent_max_retries = agent_max_retries;

    if (!updates.repo_pat) delete updates.repo_pat;
    if (!updates.planning_model) delete updates.planning_model;
    
    if (password) {
      updates.password_hash = await bcrypt.hash(password, 10);
    }

    if (typeof remove_deleted_containers === 'boolean') {
      updates.remove_deleted_containers = remove_deleted_containers ? 1 : 0;
    }
    if (typeof allow_docker === 'boolean') {
      updates.allow_docker = allow_docker ? 1 : 0;
    }

    const projectId = parseInt(id);
    const project = updateProject(projectId, updates);
    if (!project) { res.status(404).json({ error: 'Not found' }); return; }

    // If the orchestrator is currently running for this project, push the
    // updated configuration over its WebSocket so the next job picks up
    // the new models/repo/timeout values without requiring a restart.
    pushConfigToOrchestrator(projectId);

    res.json(sanitizeProject(project));
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.delete('/:id', requireProjectAccess, async (req, res) => {
  if (!req.user) { res.status(401).json({ error: 'Unauthorized' }); return; }
  if (req.user.role !== 'admin') { res.status(403).json({ error: 'Forbidden' }); return; }
  const { id } = req.params;
  try {
    initDb();
    const project = getProject(parseInt(id));
    if (!project) { res.status(404).json({ error: 'Not found' }); return; }
    deleteProject(parseInt(id));
    // The persistent per-project volume holds the toolchain caches of every
    // job. It is never pruned, so it is removed with the project.
    try {
      const { dockerManager: dm } = await import('@/lib/docker-manager');
      await dm.removeProjectVolume(parseInt(id));
    } catch (err) {
      console.warn(`[projects] could not remove the project volume: ${err}`);
    }
    res.json(sanitizeProject(project));
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.get('/:id/status', requireProjectAccess, (req, res) => {
  const projectId = parseInt(req.params.id);
  res.json({ status: isOrchestratorConnected(projectId) ? 'running' : 'stopped' });
});

// ─── Shared Repository Clone ──────────────────────────────────────────────────

projectsRouter.post('/:id/clone_repo', requireProjectAccess, (req, res) => {
  if (!req.user) { res.status(401).json({ error: 'Unauthorized' }); return; }
  const projectId = parseInt(req.params.id);
  try {
    initDb();
    const project = getProject(projectId);
    if (!project) { res.status(404).json({ error: 'Project not found' }); return; }

    const body = (req.body || {}) as Partial<RepoCloneSettings & {
      repo_url: string; repo_pat: string | null; repo_host: string; staging_branch: string;
    }>;

    const requestedUrl = body.repoUrl ?? body.repo_url;
    const repoUrl = requestedUrl === sanitizeProject(project).repo_url
      ? project.repo_url : requestedUrl ?? project.repo_url;
    const repoPat = body.repoPat ?? body.repo_pat ?? project.repo_pat ?? '';
    const repoHost = body.repoHost ?? body.repo_host ?? project.repo_host ?? 'github';
    const stagingBranch = body.stagingBranch ?? body.staging_branch ?? project.staging_branch ?? 'staging';

    if (!repoUrl) {
      res.status(400).json({ error: 'Repository URL is not configured for this project' });
      return;
    }

    const settings: RepoCloneSettings = {
      repoUrl,
      repoPat: repoPat || null,
      repoHost,
      stagingBranch,
    };

    const jobId = startOrAttachCloneJob(projectId, settings);
    res.json({ jobId, projectId });
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.get('/:id/clone_repo/status', requireProjectAccess, (req, res) => {
  if (!req.user) { res.status(401).json({ error: 'Unauthorized' }); return; }
  const projectId = parseInt(req.params.id);
  try {
    initDb();
    const project = getProject(projectId);
    if (!project) { res.status(404).json({ error: 'Project not found' }); return; }

    const status = getCloneJobStatus(projectId);
    const cloned = isProjectRepoCloned(projectId);
    if (!status) {
      res.json({ running: false, stage: 'done', message: null, startedAt: null, completedAt: null, error: null, cloned });
      return;
    }
    res.json({
      running: status.running,
      stage: status.stage,
      message: status.message ?? null,
      startedAt: status.startedAt,
      completedAt: status.completedAt,
      error: status.error,
      branch: status.branch ?? null,
      jobId: status.jobId,
      cloned,
    });
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

// ─── Orchestrator Control ─────────────────────────────────────────────────────

projectsRouter.post('/:id/start', requireProjectAccess, async (req, res) => {
  const id = String(req.params.id);
  if (!/^[1-9]\d*$/.test(id) || !Number.isSafeInteger(Number(id))) { res.status(400).json({ error: 'Invalid project ID' }); return; }
  let launch: OrchestratorLaunch | undefined;
  try {
    initDb();
    const project = getProject(parseInt(id));
    if (!project) { res.status(404).json({ error: 'Not found' }); return; }

    const models = getProjectModels(parseInt(id));
    if (!models.execution_model) {
      res.status(400).json({ error: 'Execution model is not set and no default model is configured. Please configure a default model in the Models tab of project settings.' });
      return;
    }

    // Unresolvable models only warn: the agent falls back to its global
    // endpoint, and a failing dispatch reports a more actionable error.
    const configured = new Set(listModelRefs().map((m) => m.value.toLowerCase()));
    for (const [field, value] of Object.entries(models)) {
      if (value && !configured.has(value.toLowerCase())) {
        console.warn(`[projects] Model "${value}" (${field}) is not a configured LLM endpoint model — starting orchestrator anyway.`);
      }
    }

    if (project.status === 'paused') {
      const sent = sendToOrchestrator(parseInt(id), { type: 'resume' });
      if (sent) { res.json({ success: true, mode: 'resumed' }); return; }
    }

    launch = orchestratorRegistry.reserve(project.id, () => cleanupOrchestratorLaunch(project.id));
    if (!launch) { res.status(409).json({ error: 'Orchestrator already running or starting' }); return; }
    setDiagnosticSecrets(launch.token, [launch.token]);
    const containerMode = process.env.OPENVELO_CONTAINER_MODE === 'true';

    if (containerMode) {
      await spawnOrchestratorContainer(launch, res);
    } else {
      await spawnOrchestratorProcess(launch, project, res);
    }
  } catch (err) {
    if (launch) {
      orchestratorRegistry.revoke(launch);
      setDiagnosticSecrets(launch.token, []);
    }
    res.status(500).json({ error: 'Orchestrator startup failed. Build the Go orchestrator with make in components/orchestrator and check server logs.' });
  }
});

function cleanupOrchestratorLaunch(projectId: number) {
  markProjectStopped(projectId);
  for (const job of getJobsByProject(projectId)) {
    if (job.status === 'RUNNING') {
      setJobStatus(job.id, 'PENDING');
      updateJob(job.id, { container_id: null });
    }
  }
  wsManager.broadcast(WsKeys.projectKey(projectId), {
    type: 'orchestrator_stopped', projectId, timestamp: new Date().toISOString(),
  });
}

async function spawnOrchestratorProcess(launch: OrchestratorLaunch, project: ReturnType<typeof getProject>, res: import('express').Response) {
  const id = launch.projectId;
  const cwd = path.resolve(process.cwd(), '..', 'orchestrator');
  const executable = path.join(cwd, process.platform === 'win32' ? 'openvelo-orchestrator.exe' : 'openvelo-orchestrator');
  fs.accessSync(executable, fs.constants.X_OK);
  const logDir = path.join(
    process.env.OPENVELO_TEMP_DATA_PATH ?? path.join(process.cwd(), 'temp_data'),
    'logs'
  );
  if (!fs.existsSync(logDir)) fs.mkdirSync(logDir, { recursive: true });
  const logFile = path.join(logDir, `orchestrator-${id}.log`);
  const logFd = fs.openSync(logFile, 'a');

  const models = getProjectModels(id);
  const resolvedExecutionModel = models.execution_model;
  console.log(`[projects] Spawning orchestrator process for project ${id}`);
  const child = spawn(executable, [`--project-id=${id}`], {
    cwd,
    detached: false,
    stdio: ['ignore', 'pipe', 'pipe'],
    shell: false,
    env: {
      ...process.env,
      OPENVELO_WORKER_TOKEN: launch.token,
      OPENVELO_TEMP_DATA_PATH: path.resolve(process.env.OPENVELO_TEMP_DATA_PATH ?? 'temp_data'),
      OPENVELO_TEMP_DATA_HOST_PATH: path.resolve(process.env.OPENVELO_TEMP_DATA_HOST_PATH ?? process.env.OPENVELO_TEMP_DATA_PATH ?? 'temp_data'),
      WEB_UI_URL: `ws://127.0.0.1:${process.env.PORT || 3000}`,
      DOCKER_IMAGE: project?.docker_image || DEFAULT_AGENT_IMAGE,
      BACKEND: project?.backend || 'gemini',
      BACKEND_MODEL: resolvedExecutionModel,
      STAGING_BRANCH: project?.staging_branch || 'staging',
      MAX_PARALLEL_JOBS: String(project?.max_parallel_jobs ?? 1),
      MAX_RETRIES: String(project?.max_retries ?? 3),
    },
  });

  const knownSecrets = new Set([launch.token, project?.repo_pat ?? '', ...credentialsFromUrl(project?.repo_url ?? '')]);
  const redact = (text: string) => {
    const currentProject = getProject(id);
    if (currentProject?.repo_pat) knownSecrets.add(currentProject.repo_pat);
    for (const secret of credentialsFromUrl(currentProject?.repo_url ?? '')) knownSecrets.add(secret);
    // Endpoint secrets are forwarded to agents via llm_phases.
    try { for (const secret of listLlmEndpointSecrets()) knownSecrets.add(secret); } catch { /* ignore */ }
    return createCredentialRedactor([...knownSecrets])(text);
  };
  const stdout = createRedactedStream(redact, text => fs.writeSync(logFd, text));
  const stderr = createRedactedStream(redact, text => fs.writeSync(logFd, text));
  child.stdout?.setEncoding('utf8').on('data', text => stdout.write(text));
  child.stderr?.setEncoding('utf8').on('data', text => stderr.write(text));
  let closed = false;
  child.once('close', () => {
    if (!closed) { stdout.flush(); stderr.flush(); fs.closeSync(logFd); closed = true; }
    setDiagnosticSecrets(launch.token, []);
  });
  launch.cleanup = () => {
    child.kill('SIGTERM');
    const killTimer = setTimeout(() => { if (child.exitCode === null && child.signalCode === null) child.kill('SIGKILL'); }, 10_000);
    killTimer.unref();
    cleanupOrchestratorLaunch(id);
  };
  child.once('exit', () => orchestratorRegistry.revoke(launch));
  child.once('error', () => orchestratorRegistry.revoke(launch));
  child.unref();

  const projectId = id;
  for (let i = 0; i < 20; i++) {
    await new Promise(resolve => setTimeout(resolve, 500));
    if (!orchestratorRegistry.current(launch)) break;
    if (launch.ready && isOrchestratorConnected(projectId)) {
      markProjectRunning(projectId, child.pid ?? 0);
      res.json({ success: true, mode: 'spawned' });
      return;
    }
  }

  orchestratorRegistry.revoke(launch);
  res.status(500).json({
    error: 'Orchestrator failed to become ready. Rebuild the Go orchestrator with make in components/orchestrator and check server logs.',
  });
}

async function spawnOrchestratorContainer(launch: OrchestratorLaunch, res: import('express').Response) {
  const id = launch.projectId;
  const { dockerManager: dm } = await import('@/lib/docker-manager');
  if (!orchestratorRegistry.current(launch)) throw new Error('Launch ended');
  
  let webUiUrl = process.env.WEB_UI_URL || 'ws://host.docker.internal:3000';
  
  // If running inside docker, the docker-compose.yml often hardcodes host.docker.internal.
  // We actively rewrite this to the container's internal hostname to use the internal Docker network.
  if (process.env.OPENVELO_CONTAINER_MODE === 'true' && process.env.HOSTNAME) {
    if (webUiUrl.includes('host.docker.internal')) {
      const internalPort = process.env.PORT || '3000';
      webUiUrl = `ws://${process.env.HOSTNAME}:${internalPort}`;
      console.log(`[projects] Rewrote WEB_UI_URL to internal network: ${webUiUrl}`);
    }
  }

  const tempDataHostPath = process.env.OPENVELO_TEMP_DATA_HOST_PATH || process.env.OPENVELO_TEMP_DATA_PATH || '';
  const skillsHostPath = process.env.OPENVELO_SKILLS_HOST_PATH || '';

  try {
    console.log(`[projects] Spawning orchestrator container for project ${id}`);

    const { containerId } = await dm.spawnOrchestratorContainer(
      id,
      0,
      {
        OPENVELO_WORKER_TOKEN: launch.token,
        WEB_UI_URL: webUiUrl,
        OPENVELO_TEMP_DATA_HOST_PATH: tempDataHostPath,
        OPENVELO_SKILLS_HOST_PATH: skillsHostPath,
        OPENVELO_HOST_HOME: process.env.OPENVELO_HOST_HOME || '',
      }
    );

    if (!orchestratorRegistry.current(launch)) {
      await dm.stopOrchestratorContainer(containerId);
      throw new Error('Launch ended');
    }
    launch.cleanup = () => {
      void dm.stopOrchestratorContainer(containerId)
        .catch(() => console.error('[projects] Container cleanup failed'))
        .finally(() => setDiagnosticSecrets(launch.token, []));
      cleanupOrchestratorLaunch(id);
    };
    const projectId = id;
    for (let i = 0; i < 30; i++) {
      await new Promise(resolve => setTimeout(resolve, 500));
      if (!orchestratorRegistry.current(launch)) break;
      if (launch.ready && isOrchestratorConnected(projectId)) {
        markProjectRunning(projectId, 0);
        res.json({ success: true, mode: 'container', containerId });
        return;
      }
    }

    orchestratorRegistry.revoke(launch);
    res.status(500).json({ error: 'Orchestrator container started but did not connect.' });
  } catch (err) {
    orchestratorRegistry.revoke(launch);
    setDiagnosticSecrets(launch.token, []);
    res.status(500).json({ error: 'Orchestrator container startup failed. Rebuild the orchestrator image and check Docker availability.' });
  }
}

projectsRouter.post('/:id/stop', requireProjectAccess, async (req, res) => {
  const id = String(req.params.id);
  if (!/^[1-9]\d*$/.test(id) || !Number.isSafeInteger(Number(id))) { res.status(400).json({ error: 'Invalid project ID' }); return; }
  initDb();
  const project = getProject(parseInt(id));
  if (!project) { res.json({ success: true }); return; }

  const body = (req.body ?? {}) as { checkpoint?: boolean };
  sendToOrchestrator(parseInt(id), {
    type: 'shutdown',
    checkpoint: body.checkpoint ?? false,
  });

  const launch = orchestratorRegistry.get(project.id);
  if (launch) orchestratorRegistry.revoke(launch);
  else {
    // After a web-ui restart no persisted PID is trusted as a launch identity.
    cleanupOrchestratorLaunch(project.id);
  }

  res.json({ success: true });
});


// ─── Work Items / Jobs ────────────────────────────────────────────────────────

projectsRouter.post('/:id/updateBuildTest', requireProjectAccess, (req, res) => {
  const { id } = req.params;
  const { build_cmd, test_cmd } = req.body as { build_cmd?: string; test_cmd?: string };
  try {
    initDb();
    const project = getProject(parseInt(id));
    if (!project) { res.status(404).json({ error: 'Not found' }); return; }
    const updates: Partial<Project> = {};
    if (build_cmd !== undefined) updates.build_cmd = build_cmd;
    if (test_cmd !== undefined) updates.test_cmd = test_cmd;
    const updated = updateProject(parseInt(id), updates);
    res.json(sanitizeProject(updated));
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.post('/:id/create-jobs-from-stories', requireChatAccess({ source: 'body', key: 'chatId' }), (req, res) => {
  const { id } = req.params;
  const { chatId } = req.body;
  if (!chatId) {
    res.status(400).json({ error: 'chatId is required' });
    return;
  }
  try {
    initDb();
    const project = getProject(parseInt(id));
    if (!project) {
      res.status(404).json({ error: 'Project not found' });
      return;
    }
    const planJobs = getPlanJobs(res.locals.chat.id);
    if (planJobs.length === 0) {
      res.status(400).json({ error: 'No planned jobs found for chatId', chatId });
      return;
    }

    const projectIdNum = parseInt(id);
    const materialized: Array<{ id: number; type: 'implementation' | 'test' }> = [];

    for (const planJob of planJobs) {
      const isTest =
        planJob.title.startsWith('Test: ') ||
        (typeof planJob.test_plan_markdown === 'string' &&
          planJob.test_plan_markdown.trim().length > 0);
      const description = isTest
        ? (planJob.test_plan_markdown || '')
        : (planJob.content || planJob.description || '');
      const job = insertLocalJob(projectIdNum, {
        title: planJob.title,
        description,
        dependsOn: [],
        type: isTest ? 'test' : 'implementation',
        test_plan_markdown: isTest ? (planJob.test_plan_markdown || '') : '',
      });
      materialized.push({ id: job.id, type: isTest ? 'test' : 'implementation' });
    }

    let currentImplId: number | null = null;
    let lastJobId: number | null = null;
    for (let i = 0; i < materialized.length; i++) {
      const row = materialized[i];
      if (row.type === 'implementation') {
        let newDependsOn: string | null;
        if (i === 0) {
          newDependsOn = null;
        } else if (lastJobId !== null) {
          newDependsOn = JSON.stringify([String(lastJobId)]);
        } else {
          console.warn(`[projects] plan-push: implementation job ${row.id} at position ${i} has no preceding job; starting the chain.`);
          newDependsOn = null;
        }
        updateJob(row.id, { depends_on: newDependsOn });
        currentImplId = row.id;
        lastJobId = row.id;
      } else {
        if (currentImplId === null) {
          console.warn(`[projects] plan-push: skipping orphan test job ${row.id} (no preceding implementation in this plan).`);
          continue;
        }
        updateJob(row.id, {
          depends_on: JSON.stringify([String(currentImplId)]),
          implements_job_id: currentImplId,
        });
        lastJobId = row.id;
      }
    }

    const jobIds = materialized.map((m) => m.id);
    res.json({ success: true, jobsCreated: jobIds.length, jobIds });
  } catch (err) {
    console.error('create-jobs error:', err);
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.get('/:id/jobs', requireProjectAccess, (req, res) => {
  const { id } = req.params;
  try {
    initDb();
    res.json(getJobsByProject(parseInt(id)));
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

const requireJobReferences = resourceMiddleware((req) => {
  const projectId = parseResourceId(req.params.id);
  const body = req.body ?? {};
  if (body.dependsOn != null) {
    const ids = parseResourceIds(body.dependsOn);
    for (const id of ids) accessJob(req.user, id, projectId);
    body.dependsOn = ids.map(String);
  }
  // Only the camel-case dependency field is accepted by these endpoints.
  if (body.depends_on !== undefined) throw new ResourceAccessError(400, 'Use dependsOn');
  if (body.featureId !== undefined && body.feature_id !== undefined &&
      body.featureId !== body.feature_id) throw new ResourceAccessError(400, 'Conflicting feature selectors');
  const featureId = body.featureId ?? body.feature_id;
  if (featureId != null) {
    const id = parseResourceId(featureId);
    const feature = getDb().prepare('SELECT chat_id FROM plan_features WHERE id = ?').get(id) as { chat_id: number } | undefined;
    if (!feature) throw new ResourceAccessError(404, 'Feature not found');
    accessChat(req.user, feature.chat_id, projectId);
    body.featureId = id;
    body.feature_id = id;
  }
  if (body.implements_job_id != null) {
    body.implements_job_id = accessJob(req.user, body.implements_job_id, projectId).id;
  }
});

const requireJobBatch = resourceMiddleware((req, res) => {
  const projectId = parseResourceId(req.params.id);
  const ids = parseResourceIds(req.body?.jobIds);
  // Resolve every member before the handler can mutate or broadcast anything.
  res.locals.jobs = ids.map(id => accessJob(req.user, id, projectId));
  req.body.jobIds = ids;
  if (req.method === 'POST' && !['PENDING', 'RUNNING', 'COMPLETED', 'FAILED', 'STOPPED'].includes(req.body.status)) {
    throw new ResourceAccessError(400, 'Invalid job status');
  }
});

projectsRouter.post('/:id/jobs', requireProjectAccess, requireJobReferences, (req, res) => {
  const body = req.body;
  try {
    initDb();
    const job = insertLocalJob(res.locals.project.id, {
      ...body,
      status: 'PENDING',
    });
    res.status(201).json(job);
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.patch('/:id/jobs/:jobId', requireJobAccess, requireJobReferences, (req, res) => {
  const body = req.body;
  try {
    initDb();
    const job = updateJob(res.locals.job.id, {
      title: body.title,
      description: body.description,
      depends_on: body.dependsOn ? JSON.stringify(body.dependsOn) : null,
      type: body.type === 'test' ? 'test' : 'implementation',
    });
    if (!job) return res.status(404).json({ error: 'Job not found' });
    res.json(job);
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.post('/:id/jobs/set-status', requireProjectAccess, requireJobBatch, (req, res) => {
  const projectId = res.locals.project.id;
  const { jobIds, status } = req.body;
  try {
    initDb();
    jobIds.forEach((jobId: number) => {
      setJobStatus(jobId, status);
    });
    jobIds.forEach((jobId: number) => {
      wsManager.broadcast(WsKeys.projectKey(projectId), {
        type: 'job_update',
        jobId,
        status,
        timestamp: new Date().toISOString(),
      });
    });
    res.json({ success: true });
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.delete('/:id/jobs', requireProjectAccess, requireJobBatch, (req, res) => {
  const { jobIds } = req.body;
  try {
    initDb();
    deleteJobs(res.locals.project.id, jobIds);
    res.json({ success: true });
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.post('/:id/jobs/:jobId/reset', requireJobAccess, (req, res) => {
  const { id: jobId, project_id: projectId } = res.locals.job;
  try {
    initDb();
    resetJob(jobId);
    wsManager.broadcast(WsKeys.projectKey(projectId), {
      type: 'job_update',
      jobId,
      status: 'PENDING',
      timestamp: new Date().toISOString(),
    });
    res.json({ success: true });
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.post('/:id/jobs/:jobId/reset-plan', requireJobAccess, (req, res) => {
  const { id: jobId, project_id: projectId } = res.locals.job;
  try {
    initDb();
    updateJob(jobId, { passed_tests: null });
    wsManager.broadcast(WsKeys.projectKey(projectId), {
      type: 'job_update',
      jobId,
      status: 'PENDING',
      passed_tests: null,
      timestamp: new Date().toISOString(),
    });
    res.json({ success: true });
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.post('/:id/jobs/:jobId/stop', requireJobAccess, (req, res) => {
  const { id: jobId, project_id: projectId } = res.locals.job;
  try {
    initDb();
    const job = res.locals.job;
    if (!job) {
      res.status(404).json({ error: 'Job not found' });
      return;
    }

    if (job.status === 'RUNNING') {
      sendToOrchestrator(projectId, { type: 'stop_job', jobId });
    } else {
      updateJobStopped(jobId, job.runtime || 0);
      wsManager.broadcast(WsKeys.projectKey(projectId), {
        type: 'job_update',
        jobId,
        status: 'STOPPED',
        timestamp: new Date().toISOString(),
      });
    }
    res.json({ success: true });
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

projectsRouter.get('/:id/jobs/:jobId/started-at', requireJobAccess, (req, res) => {
  try {
    initDb();
    const job = res.locals.job;
    if (!job || !validContainerId(job.container_id)) {
      res.json({ startedAt: null });
      return;
    }

    const startedAt = execFileSync(
      'docker', ['inspect', '--format={{.State.StartedAt}}', job.container_id],
      { encoding: 'utf-8', timeout: 5000 }
    ).trim();
    res.json({ startedAt: startedAt || null });
  } catch {
    res.json({ startedAt: null });
  }
});

projectsRouter.get('/:id/jobs/:jobId/container-logs', requireJobAccess, async (req, res) => {
  try {
    initDb();
    const job = res.locals.job;
    if (!job || !job.container_id) {
      return res.json({ logs: 'No container ID' });
    }
    const docker = createDockerClient();
    const container = docker.getContainer(job.container_id);
    const logs = await container.logs({
      stdout: true,
      stderr: true,
      tail: 2000,
    });
    // Logs are returned as Buffers with 8-byte headers. Strip headers.
    let logString = '';
    let offset = 0;
    while (offset < logs.length) {
      const size = logs.readUInt32BE(offset + 4);
      logString += logs.toString('utf8', offset + 8, offset + 8 + size);
      offset += 8 + size;
    }
    res.json({ logs: logString });
  } catch (err) {
    res.json({ logs: `Error fetching logs: ${String(err)}` });
  }
});

projectsRouter.get('/:id/jobs/:jobId/state', requireJobAccess, async (req, res) => {
  const projectId = res.locals.job.project_id;
  const jobIdNum = res.locals.job.id;

  const orchWs = getOrchestrator(projectId);
  if (!orchWs || (orchWs.readyState as number) !== 1 /* OPEN */) {
    res.json({ state: null, plan: null, usage: null, reason: 'orchestrator_offline' });
    return;
  }

  try {
    const { state, plan, usage } = await requestJobState(orchWs, jobIdNum);
    if (state === null) {
      res.json({ state: null, plan: null, usage: null, reason: 'timeout' });
    } else {
      res.json({ state, plan, usage });
    }
  } catch (err) {
    res.json({ state: null, plan: null, usage: null, reason: 'error', error: String(err) });
  }
});

projectsRouter.get('/:id/jobs/:jobId/agent-status', requireJobAccess, async (req, res) => {
  const projectId = res.locals.job.project_id;
  const jobIdNum = res.locals.job.id;

  const orchWs = getOrchestrator(projectId);
  if (!orchWs || (orchWs.readyState as number) !== 1 /* OPEN */) {
    res.json({ state: null, plan: null, usage: null, reason: 'orchestrator_offline' });
    return;
  }

  try {
    const { state, plan, usage } = await requestJobAgentStatus(orchWs, jobIdNum);
    if (state === null) {
      res.json({ state: null, plan: null, usage: null, reason: 'timeout' });
    } else {
      res.json({ state, plan, usage });
    }
  } catch (err) {
    res.json({ state: null, plan: null, usage: null, reason: 'error', error: String(err) });
  }
});
