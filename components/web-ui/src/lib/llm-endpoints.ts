// Shared (browser + server) LLM endpoint enumerations. Must match the
// web-ui ⇄ orchestrator ⇄ agent2 endpoint contract.

export const ENDPOINT_KINDS = ['openai_compat', 'anthropic', 'azure_openai', 'azure_foundry', 'anthropic_foundry', 'github_copilot'] as const;
export type EndpointKind = (typeof ENDPOINT_KINDS)[number];

export const ENDPOINT_DIALECTS = ['openai_chat', 'openai_responses', 'anthropic'] as const;
export type EndpointDialect = (typeof ENDPOINT_DIALECTS)[number];

export const ENDPOINT_AUTHS = ['api_key', 'none', 'entra'] as const;
export type EndpointAuth = (typeof ENDPOINT_AUTHS)[number];

export const REASONING_EFFORTS = ['', 'none', 'minimal', 'low', 'medium', 'high'] as const;
export type ReasoningEffort = (typeof REASONING_EFFORTS)[number];

/** Project model phases; each maps to the project column `<phase>_model`. */
export const REASONING_PHASES = ['default', 'chat', 'analyzer', 'requirement', 'planning', 'blueprint', 'execution', 'review', 'documentation'] as const;
export type ReasoningPhase = (typeof REASONING_PHASES)[number];
export type ReasoningOverrides = Partial<Record<ReasoningPhase, ReasoningEffort>>;

export const KIND_LABELS: Record<EndpointKind, string> = {
  openai_compat: 'OpenAI compatible',
  anthropic: 'Anthropic',
  azure_openai: 'Azure OpenAI',
  azure_foundry: 'Azure AI Foundry',
  anthropic_foundry: 'Anthropic on Azure Foundry',
  github_copilot: 'GitHub Copilot',
};

export const DIALECT_LABELS: Record<EndpointDialect, string> = {
  openai_chat: 'Chat Completions',
  openai_responses: 'Responses',
  anthropic: 'Anthropic Messages',
};

export const AUTH_LABELS: Record<EndpointAuth, string> = {
  api_key: 'API key',
  none: 'None',
  entra: 'Microsoft Entra ID',
};

const OPENAI_DIALECTS: readonly EndpointDialect[] = ['openai_chat', 'openai_responses'];
const ANTHROPIC_DIALECTS: readonly EndpointDialect[] = ['anthropic'];

export const KIND_DIALECTS: Record<EndpointKind, readonly EndpointDialect[]> = {
  openai_compat: OPENAI_DIALECTS,
  azure_openai: OPENAI_DIALECTS,
  azure_foundry: OPENAI_DIALECTS,
  github_copilot: OPENAI_DIALECTS,
  anthropic: ANTHROPIC_DIALECTS,
  anthropic_foundry: ANTHROPIC_DIALECTS,
};

export const KIND_AUTHS: Record<EndpointKind, readonly EndpointAuth[]> = {
  openai_compat: ['api_key', 'none'],
  anthropic: ['api_key', 'none'],
  azure_openai: ['api_key', 'entra'],
  azure_foundry: ['api_key', 'entra'],
  anthropic_foundry: ['api_key', 'entra'],
  github_copilot: ['api_key'],
};

/** Default base URL per kind ('' = required, no default). */
export const DEFAULT_BASE_URLS: Record<EndpointKind, string> = {
  openai_compat: '',
  anthropic: 'https://api.anthropic.com',
  azure_openai: '',
  azure_foundry: '',
  anthropic_foundry: '',
  github_copilot: 'https://api.githubcopilot.com',
};

/** Kinds that accept an `api-version` query parameter. */
export function kindUsesApiVersion(kind: EndpointKind): boolean {
  return kind === 'azure_openai' || kind === 'azure_foundry' || kind === 'anthropic_foundry';
}

export function isEndpointKind(value: unknown): value is EndpointKind {
  return typeof value === 'string' && (ENDPOINT_KINDS as readonly string[]).includes(value);
}

export function isEndpointDialect(value: unknown): value is EndpointDialect {
  return typeof value === 'string' && (ENDPOINT_DIALECTS as readonly string[]).includes(value);
}

export function isReasoningEffort(value: unknown): value is ReasoningEffort {
  return typeof value === 'string' && (REASONING_EFFORTS as readonly string[]).includes(value);
}

export function isReasoningPhase(value: unknown): value is ReasoningPhase {
  return typeof value === 'string' && (REASONING_PHASES as readonly string[]).includes(value);
}

/** Parse a stored/sent overrides value; drops unknown phases and empty/invalid efforts. */
export function normalizeReasoningOverrides(value: unknown): ReasoningOverrides {
  let raw = value;
  if (typeof raw === 'string') {
    try { raw = JSON.parse(raw); } catch { return {}; }
  }
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return {};
  const out: ReasoningOverrides = {};
  for (const [phase, effort] of Object.entries(raw as Record<string, unknown>)) {
    if (isReasoningPhase(phase) && isReasoningEffort(effort) && effort) out[phase] = effort;
  }
  return out;
}

/** One selectable model as returned by GET /api/models. */
export interface ModelRef {
  /** `<endpointName>/<modelId>`, stored in the project `*_model` columns. */
  value: string;
  endpoint: string;
  model_id: string;
  display_name: string;
  context_tokens: number;
  supports_reasoning: boolean;
  reasoning_effort: ReasoningEffort;
}
