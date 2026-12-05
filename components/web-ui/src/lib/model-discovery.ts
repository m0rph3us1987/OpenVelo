import {
  DEFAULT_BASE_URLS,
  type EndpointAuth,
  type EndpointDialect,
  type EndpointKind,
  type ReasoningEffort,
} from './llm-endpoints';

export interface DiscoveredModel {
  model_id: string;
  display_name: string;
  dialect?: EndpointDialect | '';
  context_tokens: number;
  max_output_tokens: number | null;
  supports_reasoning: boolean;
  reasoning_effort: ReasoningEffort;
  already_added?: boolean;
}

export interface EndpointDiscoveryParams {
  kind: EndpointKind;
  base_url: string;
  api_version?: string;
  auth: EndpointAuth;
  api_key?: string;
  api_key_name?: string;
  entra_tenant_id?: string;
  entra_client_id?: string;
  entra_client_secret?: string;
  entra_scope?: string;
}

const DEFAULT_CONTEXT_TOKENS = 128000;
const TIMEOUT_MS = 10000;

/** Infer context tokens and reasoning capabilities based on common model families. */
export function inferModelMetadata(modelId: string): {
  context_tokens: number;
  max_output_tokens: number | null;
  supports_reasoning: boolean;
  reasoning_effort: ReasoningEffort;
} {
  const lower = modelId.toLowerCase();

  // Reasoning-specific models
  const isReasoning =
    /^o[1-9]/.test(lower) ||
    lower.includes('deepseek-reasoner') ||
    lower.includes('deepseek-r1') ||
    /(^|[-_])r1([-_]|$)/.test(lower) ||
    lower.includes('claude-3-7');

  let contextTokens = DEFAULT_CONTEXT_TOKENS;
  let maxOutput: number | null = null;

  if (/^o[1-9]/.test(lower)) {
    contextTokens = 200000;
    maxOutput = 100000;
  } else if (lower.includes('claude-3') || lower.includes('claude-2')) {
    contextTokens = 200000;
    maxOutput = 8192;
  } else if (lower.includes('gpt-4o') || lower.includes('gpt-4-turbo')) {
    contextTokens = 128000;
    maxOutput = 16384;
  } else if (lower.includes('gpt-4-32k')) {
    contextTokens = 32768;
    maxOutput = 4096;
  } else if (lower.includes('gpt-4')) {
    contextTokens = 8192;
    maxOutput = 4096;
  } else if (lower.includes('gpt-3.5-turbo-16k')) {
    contextTokens = 16384;
    maxOutput = 4096;
  } else if (lower.includes('gpt-3.5')) {
    contextTokens = 16384;
    maxOutput = 4096;
  } else if (lower.includes('gemini-1.5') || lower.includes('gemini-2')) {
    contextTokens = 1000000;
    maxOutput = 8192;
  } else if (lower.includes('llama-3.1') || lower.includes('llama-3.2') || lower.includes('llama-3.3')) {
    contextTokens = 128000;
  } else if (lower.includes('llama-3')) {
    contextTokens = 8192;
  } else if (lower.includes('deepseek')) {
    contextTokens = 128000;
  } else if (lower.includes('qwen2.5') || lower.includes('qwen-2.5')) {
    contextTokens = 128000;
  } else if (lower.includes('mistral') || lower.includes('codestral')) {
    contextTokens = 128000;
  }

  return {
    context_tokens: contextTokens,
    max_output_tokens: maxOutput,
    supports_reasoning: isReasoning,
    reasoning_effort: isReasoning ? 'medium' : '',
  };
}

/** Redact any sensitive tokens or secrets from an error message. */
function sanitizeError(err: unknown, secrets: (string | undefined)[]): Error {
  let message = err instanceof Error ? err.message : String(err);
  for (const secret of secrets) {
    if (secret && secret.length >= 4) {
      message = message.replaceAll(secret, '***');
      message = message.replaceAll(encodeURIComponent(secret), '***');
    }
  }
  return new Error(message);
}

/** Fetch an Entra ID bearer token via client credentials. */
async function fetchEntraToken(
  tenant: string,
  clientId: string,
  clientSecret: string,
  scope: string,
  signal: AbortSignal,
): Promise<string> {
  const url = `https://login.microsoftonline.com/${encodeURIComponent(tenant)}/oauth2/v2.0/token`;
  const body = new URLSearchParams({
    grant_type: 'client_credentials',
    client_id: clientId,
    client_secret: clientSecret,
    scope: scope || 'https://cognitiveservices.azure.com/.default',
  });

  const res = await fetch(url, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/x-www-form-urlencoded',
      Accept: 'application/json',
    },
    body: body.toString(),
    signal,
  });

  if (!res.ok) {
    const errText = await res.text().catch(() => '');
    throw new Error(`Entra ID authentication failed (${res.status}): ${errText.slice(0, 150)}`);
  }

  const json = (await res.json()) as { access_token?: string };
  if (!json.access_token) {
    throw new Error('Entra ID returned no access_token in response');
  }
  return json.access_token;
}

/** Discover models from an OpenAI-compatible endpoint. */
async function discoverOpenAiCompat(
  params: EndpointDiscoveryParams,
  signal: AbortSignal,
): Promise<DiscoveredModel[]> {
  let base = params.base_url.replace(/\/+$/, '');
  const headers: Record<string, string> = { Accept: 'application/json' };

  if (params.auth === 'api_key' && params.api_key) {
    if (params.api_key_name) {
      headers[params.api_key_name] = params.api_key;
    } else {
      headers.Authorization = `Bearer ${params.api_key}`;
    }
  }

  // Determine potential URL candidates:
  // 1. If base ends with /v1, use <base>/models
  // 2. Otherwise try <base>/models first, fallback to <base>/v1/models
  const urls: string[] = [];
  if (base.endsWith('/v1')) {
    urls.push(`${base}/models`);
  } else {
    urls.push(`${base}/models`);
    urls.push(`${base}/v1/models`);
    urls.push(`${base}/api/tags`); // Ollama native endpoint
  }

  let lastStatus = 0;
  let lastError = '';

  for (const targetUrl of urls) {
    try {
      const res = await fetch(targetUrl, { method: 'GET', headers, signal });
      lastStatus = res.status;
      if (res.status === 404 && urls.indexOf(targetUrl) < urls.length - 1) {
        continue;
      }
      if (!res.ok) {
        lastError = await res.text().catch(() => '');
        continue;
      }

      const json = (await res.json()) as Record<string, unknown>;

      // Standard OpenAI or OpenRouter format: { data: [{ id: "...", ... }] }
      if (Array.isArray(json.data)) {
        return (json.data as Record<string, unknown>[])
          .filter((item) => typeof item.id === 'string' && item.id.trim())
          .map((item) => {
            const id = String(item.id).trim();
            const inferred = inferModelMetadata(id);
            const contextTokens =
              typeof item.context_length === 'number' && item.context_length >= 2048
                ? item.context_length
                : inferred.context_tokens;

            const topProvider = item.top_provider as Record<string, unknown> | undefined;
            const maxOutput =
              typeof topProvider?.max_completion_tokens === 'number'
                ? topProvider.max_completion_tokens
                : inferred.max_output_tokens;

            let dialect: EndpointDialect | '' = '';
            if (Array.isArray(item.supported_endpoints)) {
              const endpoints = (item.supported_endpoints as unknown[]).map((e) => String(e).toLowerCase());
              if (endpoints.includes('/responses') && !endpoints.includes('/chat/completions')) {
                dialect = 'openai_responses';
              } else if (endpoints.includes('/chat/completions') && !endpoints.includes('/responses')) {
                dialect = 'openai_chat';
              }
            } else if (/^gpt-[5-9]/.test(id.toLowerCase())) {
              dialect = 'openai_responses';
            }

            return {
              model_id: id,
              display_name: typeof item.name === 'string' && item.name.trim() ? item.name.trim() : '',
              dialect,
              context_tokens: contextTokens,
              max_output_tokens: maxOutput,
              supports_reasoning: inferred.supports_reasoning,
              reasoning_effort: inferred.reasoning_effort,
            };
          })
          .sort((a, b) => a.model_id.localeCompare(b.model_id));
      }

      // Ollama native format: { models: [{ name: "...", ... }] }
      if (Array.isArray(json.models)) {
        return (json.models as Record<string, unknown>[])
          .filter((item) => typeof item.name === 'string' && item.name.trim())
          .map((item) => {
            const id = String(item.name).trim();
            const inferred = inferModelMetadata(id);
            return {
              model_id: id,
              display_name: id,
              context_tokens: inferred.context_tokens,
              max_output_tokens: inferred.max_output_tokens,
              supports_reasoning: inferred.supports_reasoning,
              reasoning_effort: inferred.reasoning_effort,
            };
          })
          .sort((a, b) => a.model_id.localeCompare(b.model_id));
      }
    } catch (err) {
      if ((err as Error)?.name === 'AbortError') throw err;
      lastError = err instanceof Error ? err.message : String(err);
    }
  }

  throw new Error(
    `Failed to fetch models (HTTP ${lastStatus || 'error'}): ${lastError.slice(0, 200) || 'no models found in response'}`,
  );
}

/** Discover models from Anthropic API. */
async function discoverAnthropic(
  params: EndpointDiscoveryParams,
  signal: AbortSignal,
): Promise<DiscoveredModel[]> {
  const base = (params.base_url || DEFAULT_BASE_URLS.anthropic).replace(/\/+$/, '');
  const url = `${base}/v1/models`;
  const headers: Record<string, string> = {
    Accept: 'application/json',
    'anthropic-version': '2023-06-01',
  };

  if (params.auth === 'api_key' && params.api_key) {
    headers['x-api-key'] = params.api_key;
  }

  const res = await fetch(url, { method: 'GET', headers, signal });
  if (!res.ok) {
    const errText = await res.text().catch(() => '');
    throw new Error(`Anthropic models request failed (${res.status}): ${errText.slice(0, 150)}`);
  }

  const json = (await res.json()) as { data?: Record<string, unknown>[] };
  if (!Array.isArray(json.data)) {
    throw new Error('Unexpected response format from Anthropic /v1/models');
  }

  return json.data
    .filter((item) => typeof item.id === 'string' && item.id.trim())
    .map((item) => {
      const id = String(item.id).trim();
      const displayName = typeof item.display_name === 'string' ? item.display_name.trim() : '';
      const inferred = inferModelMetadata(id);
      return {
        model_id: id,
        display_name: displayName,
        context_tokens: inferred.context_tokens,
        max_output_tokens: inferred.max_output_tokens,
        supports_reasoning: inferred.supports_reasoning,
        reasoning_effort: inferred.reasoning_effort,
      };
    })
    .sort((a, b) => a.model_id.localeCompare(b.model_id));
}

/** Discover model deployments from Azure OpenAI. */
async function discoverAzureOpenAi(
  params: EndpointDiscoveryParams,
  signal: AbortSignal,
): Promise<DiscoveredModel[]> {
  const base = params.base_url.replace(/\/+$/, '');
  const apiVersion = params.api_version || '2024-10-21';
  const url = `${base}/openai/deployments?api-version=${encodeURIComponent(apiVersion)}`;
  const headers: Record<string, string> = { Accept: 'application/json' };

  if (params.auth === 'api_key') {
    if (!params.api_key) throw new Error('API key is required for Azure OpenAI');
    headers['api-key'] = params.api_key;
  } else if (params.auth === 'entra') {
    if (!params.entra_tenant_id || !params.entra_client_id || !params.entra_client_secret) {
      throw new Error('Entra ID credentials (tenant, client ID, secret) are required');
    }
    const token = await fetchEntraToken(
      params.entra_tenant_id,
      params.entra_client_id,
      params.entra_client_secret,
      params.entra_scope || 'https://cognitiveservices.azure.com/.default',
      signal,
    );
    headers.Authorization = `Bearer ${token}`;
  }

  const res = await fetch(url, { method: 'GET', headers, signal });
  if (!res.ok) {
    const errText = await res.text().catch(() => '');
    throw new Error(`Azure OpenAI deployments request failed (${res.status}): ${errText.slice(0, 150)}`);
  }

  const json = (await res.json()) as { data?: Record<string, unknown>[] };
  if (!Array.isArray(json.data)) {
    throw new Error('Unexpected response format from Azure OpenAI deployments API');
  }

  return json.data
    .filter((item) => typeof item.id === 'string' && item.id.trim())
    .map((item) => {
      const deploymentId = String(item.id).trim();
      const underlyingModel = typeof item.model === 'string' ? item.model.trim() : '';
      const inferred = inferModelMetadata(underlyingModel || deploymentId);
      const displayName =
        underlyingModel && underlyingModel !== deploymentId
          ? `${deploymentId} (${underlyingModel})`
          : deploymentId;

      return {
        model_id: deploymentId,
        display_name: displayName,
        context_tokens: inferred.context_tokens,
        max_output_tokens: inferred.max_output_tokens,
        supports_reasoning: inferred.supports_reasoning,
        reasoning_effort: inferred.reasoning_effort,
      };
    })
    .sort((a, b) => a.model_id.localeCompare(b.model_id));
}

/** Discover models from GitHub Copilot internal API. */
async function discoverCopilot(
  params: EndpointDiscoveryParams,
  signal: AbortSignal,
): Promise<DiscoveredModel[]> {
  const url = `${DEFAULT_BASE_URLS.github_copilot}/models`;
  const token = params.api_key || '';
  if (!token) throw new Error('GitHub Copilot fine-grained PAT is required');

  const headers: Record<string, string> = {
    Accept: 'application/json',
    Authorization: `Bearer ${token}`,
    'Copilot-Integration-Id': 'copilot-developer-cli',
    'Editor-Version': 'OpenVelo-agent2/1.0',
    'User-Agent': 'OpenVelo-agent2/1.0',
  };

  const res = await fetch(url, { method: 'GET', headers, signal });
  if (!res.ok) {
    const errText = await res.text().catch(() => '');
    throw new Error(`GitHub Copilot models request failed (${res.status}): ${errText.slice(0, 150)}`);
  }

  const json = (await res.json()) as { data?: Record<string, unknown>[] };
  if (!Array.isArray(json.data)) {
    throw new Error('Unexpected response format from GitHub Copilot models API');
  }

  return json.data
    .filter((item) => typeof item.id === 'string' && item.id.trim())
    .map((item) => {
      const id = String(item.id).trim();
      const name = typeof item.name === 'string' ? item.name.trim() : '';
      const inferred = inferModelMetadata(id);

      const caps = item.capabilities as Record<string, unknown> | undefined;
      const limits = caps?.limits as Record<string, unknown> | undefined;

      const promptTokens =
        typeof limits?.max_prompt_tokens === 'number' && limits.max_prompt_tokens >= 2048
          ? limits.max_prompt_tokens
          : inferred.context_tokens;

      const maxOutput =
        typeof limits?.max_output_tokens === 'number' && limits.max_output_tokens > 0
          ? limits.max_output_tokens
          : inferred.max_output_tokens;

      let dialect: EndpointDialect | '' = '';
      if (Array.isArray(item.supported_endpoints)) {
        const endpoints = (item.supported_endpoints as unknown[]).map((e) => String(e).toLowerCase());
        const hasResponses = endpoints.includes('/responses');
        const hasChat = endpoints.includes('/chat/completions');
        if (hasResponses && !hasChat) {
          dialect = 'openai_responses';
        } else if (hasChat && !hasResponses) {
          dialect = 'openai_chat';
        }
      }
      if (!dialect) {
        const lower = id.toLowerCase();
        if (/^gpt-[5-9]/.test(lower) || /^o[1-9]/.test(lower) || lower.includes('codex') || lower.includes('sol') || lower.includes('luna')) {
          dialect = 'openai_responses';
        } else if (lower.includes('claude')) {
          dialect = 'openai_chat';
        }
      }

      return {
        model_id: id,
        display_name: name,
        dialect,
        context_tokens: promptTokens,
        max_output_tokens: maxOutput,
        supports_reasoning: inferred.supports_reasoning,
        reasoning_effort: inferred.reasoning_effort,
      };
    })
    .sort((a, b) => a.model_id.localeCompare(b.model_id));
}

/**
 * Discovers available models for any supported LLM endpoint configuration.
 * Requests are bounded by a 10s timeout, and secrets are stripped from errors.
 */
export async function discoverEndpointModels(
  params: EndpointDiscoveryParams,
): Promise<DiscoveredModel[]> {
  const secrets = [params.api_key, params.entra_client_secret];
  const controller = new AbortController();
  const timeoutId = setTimeout(() => controller.abort(), TIMEOUT_MS);

  try {
    switch (params.kind) {
      case 'anthropic':
        return await discoverAnthropic(params, controller.signal);
      case 'azure_openai':
        return await discoverAzureOpenAi(params, controller.signal);
      case 'github_copilot':
        return await discoverCopilot(params, controller.signal);
      case 'openai_compat':
      case 'azure_foundry':
      case 'anthropic_foundry':
      default:
        return await discoverOpenAiCompat(params, controller.signal);
    }
  } catch (err) {
    if ((err as Error)?.name === 'AbortError') {
      throw new Error(`Discovery request timed out after ${TIMEOUT_MS / 1000} seconds`);
    }
    throw sanitizeError(err, secrets);
  } finally {
    clearTimeout(timeoutId);
  }
}
