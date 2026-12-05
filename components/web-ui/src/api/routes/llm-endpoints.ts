import { Router, Request, Response } from 'express';
import {
  listLlmEndpoints,
  getLlmEndpoint,
  createLlmEndpoint,
  updateLlmEndpoint,
  deleteLlmEndpoint,
  listLlmModels,
  getLlmModel,
  createLlmModel,
  createLlmModelsBulk,
  updateLlmModel,
  deleteLlmModel,
  getAllProjects,
  type LlmEndpoint,
  type LlmEndpointInput,
  type LlmModel,
  type LlmModelInput,
} from '@/lib/db';
import {
  DEFAULT_BASE_URLS,
  ENDPOINT_KINDS,
  KIND_AUTHS,
  KIND_DIALECTS,
  isEndpointKind,
  isEndpointDialect,
  isReasoningEffort,
  kindUsesApiVersion,
  type EndpointAuth,
  type EndpointDialect,
  type EndpointKind,
} from '@/lib/llm-endpoints';
import {
  discoverEndpointModels,
  type DiscoveredModel,
  type EndpointDiscoveryParams,
} from '@/lib/model-discovery';
import { requireAdmin } from '@/api/middleware/auth';
import { sanitizeLlmEndpoint } from '@/lib/public-responses';
import { redactDiagnostics } from '@/lib/diagnostic-redaction';
import { pushConfigToOrchestrator } from '@/lib/orchestrator-config';

export const llmEndpointsRouter = Router();

llmEndpointsRouter.use((_req, res, next) => {
  const json = res.json.bind(res);
  res.json = (body) => json(redactDiagnostics(body));
  next();
});

// The name is the `<endpoint>/` prefix of project model references.
const NAME_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/;
// RFC 7230 header field-name token.
const HEADER_RE = /^[!#$%&'*+.^_`|~0-9A-Za-z-]{1,128}$/;
// Smallest context window the agent accepts (agent2 ctxengine.MinMaxTokens).
const MIN_CONTEXT_TOKENS = 2048;

type Body = Record<string, unknown>;
type Result<T> = { input: T } | { error: string };

function isHttpUrl(value: string): boolean {
  try {
    const url = new URL(value);
    return url.protocol === 'http:' || url.protocol === 'https:';
  } catch {
    return false;
  }
}

/** Trimmed string, `fallback` when absent, null when not a string. */
function str(body: Body, key: string, fallback = ''): string | null {
  const value = body[key];
  if (value === undefined || value === null) return fallback;
  return typeof value === 'string' ? value.trim() : null;
}

function bool(body: Body, key: string, fallback: boolean): boolean | null {
  const value = body[key];
  if (value === undefined || value === null) return fallback;
  return typeof value === 'boolean' ? value : null;
}

/** Positive safe integer (number or digit string); undefined = invalid. */
function parseInteger(value: unknown): number | undefined {
  const n = typeof value === 'string' && /^\s*\d+\s*$/.test(value) ? Number(value) : value;
  return typeof n === 'number' && Number.isSafeInteger(n) && n > 0 ? n : undefined;
}

/** Validate and normalize an endpoint body merged over `existing` (for PUT). */
function validateEndpoint(body: Body, existing?: LlmEndpoint): Result<LlmEndpointInput & { name: string; kind: EndpointKind; dialect: EndpointDialect }> {
  const name = str(body, 'name', existing?.name ?? '');
  if (name === null || !name) return { error: 'name is required' };
  if (!NAME_RE.test(name)) return { error: 'name may only contain letters, digits, ".", "_" and "-" (max 64 characters)' };

  const kind = body.kind ?? existing?.kind;
  if (!isEndpointKind(kind)) return { error: `kind must be one of ${ENDPOINT_KINDS.join(', ')}` };

  const dialects = KIND_DIALECTS[kind];
  const rawDialect = body.dialect ?? (existing && dialects.includes(existing.dialect) ? existing.dialect : dialects[0]);
  if (typeof rawDialect !== 'string' || !dialects.includes(rawDialect as EndpointDialect)) {
    return { error: `dialect for kind ${kind} must be one of ${dialects.join(', ')}` };
  }
  const dialect = rawDialect as EndpointDialect;

  const auths = KIND_AUTHS[kind];
  const rawAuth = body.auth ?? (existing && auths.includes(existing.auth) ? existing.auth : auths[0]);
  if (typeof rawAuth !== 'string' || !auths.includes(rawAuth as EndpointAuth)) {
    return { error: `auth for kind ${kind} must be one of ${auths.join(', ')}` };
  }
  const auth = rawAuth as EndpointAuth;

  let baseUrl = str(body, 'base_url', existing?.base_url ?? '');
  if (baseUrl === null) return { error: 'base_url must be a string' };
  if (kind === 'github_copilot') baseUrl = DEFAULT_BASE_URLS.github_copilot;
  if (!baseUrl) baseUrl = DEFAULT_BASE_URLS[kind];
  if (!baseUrl) return { error: `base_url is required for kind ${kind}` };
  if (!isHttpUrl(baseUrl)) return { error: 'base_url must be an http(s) URL' };

  let apiVersion = str(body, 'api_version', existing?.api_version ?? '');
  if (apiVersion === null) return { error: 'api_version must be a string' };
  if (!kindUsesApiVersion(kind)) apiVersion = '';

  let apiKeyName = str(body, 'api_key_name', existing?.api_key_name ?? '');
  if (apiKeyName === null) return { error: 'api_key_name must be a string' };
  if (auth !== 'api_key' || kind === 'github_copilot') apiKeyName = '';
  if (apiKeyName && !HEADER_RE.test(apiKeyName)) return { error: 'api_key_name must be a valid HTTP header name' };

  const entra: Record<'entra_tenant_id' | 'entra_client_id' | 'entra_scope', string> = { entra_tenant_id: '', entra_client_id: '', entra_scope: '' };
  for (const key of Object.keys(entra) as (keyof typeof entra)[]) {
    const value = str(body, key, existing?.[key] ?? '');
    if (value === null) return { error: `${key} must be a string` };
    entra[key] = auth === 'entra' ? value : '';
  }

  const enabled = bool(body, 'enabled', existing?.enabled ?? true);
  if (enabled === null) return { error: 'enabled must be a boolean' };

  for (const key of ['api_key', 'entra_client_secret'] as const) {
    if (body[key] !== undefined && body[key] !== null && typeof body[key] !== 'string') return { error: `${key} must be a string` };
  }
  // Write-only secrets: only a non-empty string replaces the stored one.
  const newKey = typeof body.api_key === 'string' ? body.api_key.trim() : '';
  const newSecret = typeof body.entra_client_secret === 'string' ? body.entra_client_secret.trim() : '';

  if (auth === 'entra') {
    if (!entra.entra_tenant_id) return { error: 'entra_tenant_id is required for Entra ID auth' };
    if (!entra.entra_client_id) return { error: 'entra_client_id is required for Entra ID auth' };
    if (!newSecret && !existing?.entra_client_secret) return { error: 'entra_client_secret is required for Entra ID auth' };
  }

  const input: LlmEndpointInput & { name: string; kind: EndpointKind; dialect: EndpointDialect } = {
    name, kind, dialect, auth, enabled,
    base_url: baseUrl,
    api_version: apiVersion,
    api_key_name: apiKeyName,
    ...entra,
  };
  if (newKey) input.api_key = newKey;
  if (auth !== 'entra') input.entra_client_secret = '';
  else if (newSecret) input.entra_client_secret = newSecret;
  return { input };
}

/** Validate a model body merged over `existing` (for PUT). */
function validateModel(body: Body, existing?: LlmModel): Result<LlmModelInput & { model_id: string; context_tokens: number }> {
  const modelId = str(body, 'model_id', existing?.model_id ?? '');
  if (modelId === null || !modelId) return { error: 'model_id is required' };
  if (/\s/.test(modelId)) return { error: 'model_id must not contain whitespace' };
  if (modelId.length > 256) return { error: 'model_id is too long' };

  const displayName = str(body, 'display_name', existing?.display_name ?? '');
  if (displayName === null) return { error: 'display_name must be a string' };

  const rawDialect = body.dialect ?? existing?.dialect ?? '';
  if (rawDialect !== '' && !isEndpointDialect(rawDialect)) {
    return { error: 'dialect must be one of "", openai_chat, openai_responses, anthropic' };
  }
  const dialect = (rawDialect || '') as EndpointDialect | '';

  const rawContext = body.context_tokens ?? existing?.context_tokens;
  const contextTokens = parseInteger(rawContext);
  if (contextTokens === undefined || contextTokens < MIN_CONTEXT_TOKENS) {
    return { error: `context_tokens is required and must be an integer >= ${MIN_CONTEXT_TOKENS}` };
  }

  let maxOutput: number | null = existing?.max_output_tokens ?? null;
  if (body.max_output_tokens !== undefined) {
    const raw = body.max_output_tokens;
    if (raw === null || (typeof raw === 'string' && !raw.trim())) maxOutput = null;
    else {
      const parsed = parseInteger(raw);
      if (parsed === undefined) return { error: 'max_output_tokens must be a positive integer' };
      maxOutput = parsed;
    }
  }

  const supportsReasoning = bool(body, 'supports_reasoning', existing?.supports_reasoning ?? false);
  if (supportsReasoning === null) return { error: 'supports_reasoning must be a boolean' };

  const effort = body.reasoning_effort ?? existing?.reasoning_effort ?? '';
  if (!isReasoningEffort(effort)) return { error: 'reasoning_effort must be one of "", none, minimal, low, medium, high' };

  const enabled = bool(body, 'enabled', existing?.enabled ?? true);
  if (enabled === null) return { error: 'enabled must be a boolean' };

  return {
    input: {
      model_id: modelId,
      display_name: displayName,
      dialect,
      context_tokens: contextTokens,
      max_output_tokens: maxOutput,
      supports_reasoning: supportsReasoning,
      reasoning_effort: supportsReasoning ? effort : '',
      enabled,
    },
  };
}

function isUniqueViolation(err: unknown): boolean {
  return String(err).includes('UNIQUE constraint failed');
}

/** Endpoint changes alter `llm_phases`; refresh running orchestrators. */
function pushConfigToAll(): void {
  for (const project of getAllProjects()) {
    try { pushConfigToOrchestrator(project.id); } catch { /* project models may be unset */ }
  }
}

function parseId(raw: unknown): number | null {
  const id = Number(raw);
  return Number.isInteger(id) && id > 0 ? id : null;
}

function publicEndpoint(endpoint: LlmEndpoint) {
  return sanitizeLlmEndpoint(endpoint, listLlmModels(endpoint.id));
}

/** Resolves `:id` to an endpoint or answers 404. */
function endpointParam(req: Request, res: Response): LlmEndpoint | undefined {
  const id = parseId(req.params.id);
  const endpoint = id ? getLlmEndpoint(id) : undefined;
  if (!endpoint) res.status(404).json({ error: 'Endpoint not found' });
  return endpoint;
}

/** Resolves `:modelId` (the row id) within the endpoint or answers 404. */
function modelParam(req: Request, res: Response, endpoint: LlmEndpoint): LlmModel | undefined {
  const id = parseId(req.params.modelId);
  const model = id ? getLlmModel(id) : undefined;
  if (!model || model.endpoint_id !== endpoint.id) {
    res.status(404).json({ error: 'Model not found' });
    return undefined;
  }
  return model;
}

llmEndpointsRouter.get('/', requireAdmin, (_req: Request, res: Response) => {
  try {
    res.json(listLlmEndpoints().map(publicEndpoint));
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

llmEndpointsRouter.post('/discover', requireAdmin, async (req: Request, res: Response) => {
  const result = validateEndpoint((req.body ?? {}) as Body);
  if ('error' in result) { res.status(400).json({ error: result.error }); return; }
  try {
    const input = result.input;
    const params: EndpointDiscoveryParams = {
      kind: input.kind,
      base_url: input.base_url,
      api_version: input.api_version,
      auth: input.auth,
      api_key: input.api_key,
      api_key_name: input.api_key_name,
      entra_tenant_id: input.entra_tenant_id,
      entra_client_id: input.entra_client_id,
      entra_client_secret: input.entra_client_secret,
      entra_scope: input.entra_scope,
    };
    const models = await discoverEndpointModels(params);
    res.json(models);
  } catch (err) {
    res.status(500).json({ error: err instanceof Error ? err.message : String(err) });
  }
});

llmEndpointsRouter.post('/:id/discover', requireAdmin, async (req: Request, res: Response) => {
  const existing = endpointParam(req, res);
  if (!existing) return;

  const body = (req.body ?? {}) as Body;
  const result = validateEndpoint(body, existing);
  if ('error' in result) { res.status(400).json({ error: result.error }); return; }

  const input = result.input;
  const params: EndpointDiscoveryParams = {
    kind: input.kind,
    base_url: input.base_url,
    api_version: input.api_version,
    auth: input.auth,
    api_key: input.api_key || existing.api_key,
    api_key_name: input.api_key_name,
    entra_tenant_id: input.entra_tenant_id,
    entra_client_id: input.entra_client_id,
    entra_client_secret: input.entra_client_secret || existing.entra_client_secret,
    entra_scope: input.entra_scope,
  };

  try {
    const discovered = await discoverEndpointModels(params);
    const existingModels = listLlmModels(existing.id);
    const existingIds = new Set(existingModels.map((m) => m.model_id.toLowerCase()));

    const annotated: DiscoveredModel[] = discovered.map((m) => ({
      ...m,
      already_added: existingIds.has(m.model_id.toLowerCase()),
    }));

    res.json(annotated);
  } catch (err) {
    res.status(500).json({ error: err instanceof Error ? err.message : String(err) });
  }
});

llmEndpointsRouter.post('/:id/models/bulk', requireAdmin, (req: Request, res: Response) => {
  const endpoint = endpointParam(req, res);
  if (!endpoint) return;

  const rawModels = req.body?.models;
  if (!Array.isArray(rawModels) || rawModels.length === 0) {
    res.status(400).json({ error: 'models must be a non-empty array' });
    return;
  }

  const validModels: (LlmModelInput & { model_id: string; context_tokens: number })[] = [];
  for (const item of rawModels) {
    const validated = validateModel(item as Body);
    if ('error' in validated) {
      res.status(400).json({ error: `Invalid model "${(item as Body)?.model_id}": ${validated.error}` });
      return;
    }
    validModels.push(validated.input);
  }

  try {
    const updatedList = createLlmModelsBulk(endpoint.id, validModels);
    pushConfigToAll();
    res.status(201).json(updatedList);
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

llmEndpointsRouter.post('/', requireAdmin, (req: Request, res: Response) => {
  const result = validateEndpoint((req.body ?? {}) as Body);
  if ('error' in result) { res.status(400).json({ error: result.error }); return; }
  try {
    const endpoint = createLlmEndpoint(result.input);
    pushConfigToAll();
    res.status(201).json(publicEndpoint(endpoint));
  } catch (err) {
    if (isUniqueViolation(err)) { res.status(409).json({ error: 'Endpoint name already exists' }); return; }
    res.status(500).json({ error: String(err) });
  }
});

llmEndpointsRouter.put('/:id', requireAdmin, (req: Request, res: Response) => {
  const existing = endpointParam(req, res);
  if (!existing) return;
  const result = validateEndpoint((req.body ?? {}) as Body, existing);
  if ('error' in result) { res.status(400).json({ error: result.error }); return; }
  try {
    const endpoint = updateLlmEndpoint(existing.id, result.input);
    pushConfigToAll();
    res.json(publicEndpoint(endpoint!));
  } catch (err) {
    if (isUniqueViolation(err)) { res.status(409).json({ error: 'Endpoint name already exists' }); return; }
    res.status(500).json({ error: String(err) });
  }
});

llmEndpointsRouter.delete('/:id', requireAdmin, (req: Request, res: Response) => {
  const existing = endpointParam(req, res);
  if (!existing) return;
  try {
    deleteLlmEndpoint(existing.id);
    pushConfigToAll();
    res.json({ ok: true });
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});

llmEndpointsRouter.post('/:id/models', requireAdmin, (req: Request, res: Response) => {
  const endpoint = endpointParam(req, res);
  if (!endpoint) return;
  const result = validateModel((req.body ?? {}) as Body);
  if ('error' in result) { res.status(400).json({ error: result.error }); return; }
  try {
    const model = createLlmModel(endpoint.id, result.input);
    pushConfigToAll();
    res.status(201).json(model);
  } catch (err) {
    if (isUniqueViolation(err)) { res.status(409).json({ error: 'Model already exists for this endpoint' }); return; }
    res.status(500).json({ error: String(err) });
  }
});

llmEndpointsRouter.put('/:id/models/:modelId', requireAdmin, (req: Request, res: Response) => {
  const endpoint = endpointParam(req, res);
  if (!endpoint) return;
  const existing = modelParam(req, res, endpoint);
  if (!existing) return;
  const result = validateModel((req.body ?? {}) as Body, existing);
  if ('error' in result) { res.status(400).json({ error: result.error }); return; }
  try {
    const model = updateLlmModel(existing.id, result.input);
    pushConfigToAll();
    res.json(model);
  } catch (err) {
    if (isUniqueViolation(err)) { res.status(409).json({ error: 'Model already exists for this endpoint' }); return; }
    res.status(500).json({ error: String(err) });
  }
});

llmEndpointsRouter.delete('/:id/models/:modelId', requireAdmin, (req: Request, res: Response) => {
  const endpoint = endpointParam(req, res);
  if (!endpoint) return;
  const existing = modelParam(req, res, endpoint);
  if (!existing) return;
  try {
    deleteLlmModel(existing.id);
    pushConfigToAll();
    res.json({ ok: true });
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});
