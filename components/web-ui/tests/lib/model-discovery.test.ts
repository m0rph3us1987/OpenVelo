import { describe, it, beforeEach, afterEach } from 'node:test';
import assert from 'node:assert';
import {
  discoverEndpointModels,
  inferModelMetadata,
  type EndpointDiscoveryParams,
} from '@/lib/model-discovery';

describe('model-discovery', () => {
  let origFetch: typeof global.fetch;

  beforeEach(() => {
    origFetch = global.fetch;
  });

  afterEach(() => {
    global.fetch = origFetch;
  });

  describe('inferModelMetadata', () => {
    it('infers context and reasoning for reasoning models', () => {
      const o1 = inferModelMetadata('o1-mini');
      assert.strictEqual(o1.context_tokens, 200000);
      assert.strictEqual(o1.supports_reasoning, true);
      assert.strictEqual(o1.reasoning_effort, 'medium');

      const o3 = inferModelMetadata('o3-mini-2025-01-31');
      assert.strictEqual(o3.context_tokens, 200000);
      assert.strictEqual(o3.supports_reasoning, true);

      const r1 = inferModelMetadata('deepseek-r1');
      assert.strictEqual(r1.supports_reasoning, true);

      const claude37 = inferModelMetadata('claude-3-7-sonnet-20250219');
      assert.strictEqual(claude37.context_tokens, 200000);
      assert.strictEqual(claude37.supports_reasoning, true);
    });

    it('infers context for standard models without reasoning', () => {
      const gpt4o = inferModelMetadata('gpt-4o');
      assert.strictEqual(gpt4o.context_tokens, 128000);
      assert.strictEqual(gpt4o.supports_reasoning, false);

      const claude35 = inferModelMetadata('claude-3-5-sonnet-20241022');
      assert.strictEqual(claude35.context_tokens, 200000);
      assert.strictEqual(claude35.supports_reasoning, false);

      const gemini = inferModelMetadata('gemini-1.5-pro');
      assert.strictEqual(gemini.context_tokens, 1000000);

      const unknown = inferModelMetadata('custom-corporate-model-v1');
      assert.strictEqual(unknown.context_tokens, 128000);
      assert.strictEqual(unknown.supports_reasoning, false);
    });
  });

  describe('discoverEndpointModels - openai_compat', () => {
    it('discovers models from standard OpenAI format', async () => {
      const capturedHeaders: Record<string, string> = {};
      global.fetch = (async (input: unknown, init?: RequestInit) => {
        const headers = (init?.headers ?? {}) as Record<string, string>;
        Object.assign(capturedHeaders, headers);
        return Response.json({
          data: [
            { id: 'gpt-4o', object: 'model' },
            { id: 'o1-mini', object: 'model' },
          ],
        });
      }) as typeof fetch;

      const params: EndpointDiscoveryParams = {
        kind: 'openai_compat',
        base_url: 'https://api.openai.com/v1',
        auth: 'api_key',
        api_key: 'sk-test-secret-12345',
      };

      const models = await discoverEndpointModels(params);
      assert.strictEqual(models.length, 2);
      assert.strictEqual(models[0].model_id, 'gpt-4o');
      assert.strictEqual(models[0].context_tokens, 128000);
      assert.strictEqual(models[0].supports_reasoning, false);

      assert.strictEqual(models[1].model_id, 'o1-mini');
      assert.strictEqual(models[1].context_tokens, 200000);
      assert.strictEqual(models[1].supports_reasoning, true);

      assert.strictEqual(capturedHeaders.Authorization, 'Bearer sk-test-secret-12345');
    });

    it('supports custom api_key_name header', async () => {
      const capturedHeaders: Record<string, string> = {};
      global.fetch = (async (input: unknown, init?: RequestInit) => {
        const headers = (init?.headers ?? {}) as Record<string, string>;
        Object.assign(capturedHeaders, headers);
        return Response.json({ data: [{ id: 'custom-model' }] });
      }) as typeof fetch;

      const params: EndpointDiscoveryParams = {
        kind: 'openai_compat',
        base_url: 'https://proxy.example.com',
        auth: 'api_key',
        api_key: 'custom-key',
        api_key_name: 'X-Api-Key',
      };

      await discoverEndpointModels(params);
      assert.strictEqual(capturedHeaders['X-Api-Key'], 'custom-key');
      assert.strictEqual(capturedHeaders.Authorization, undefined);
    });

    it('extracts native context_length from OpenRouter', async () => {
      global.fetch = (async () => {
        return Response.json({
          data: [
            {
              id: 'meta-llama/llama-3.1-405b-instruct',
              name: 'Meta: Llama 3.1 405B Instruct',
              context_length: 131072,
              top_provider: { max_completion_tokens: 4096 },
            },
          ],
        });
      }) as typeof fetch;

      const params: EndpointDiscoveryParams = {
        kind: 'openai_compat',
        base_url: 'https://openrouter.ai/api/v1',
        auth: 'api_key',
        api_key: 'sk-or-test',
      };

      const models = await discoverEndpointModels(params);
      assert.strictEqual(models.length, 1);
      assert.strictEqual(models[0].model_id, 'meta-llama/llama-3.1-405b-instruct');
      assert.strictEqual(models[0].display_name, 'Meta: Llama 3.1 405B Instruct');
      assert.strictEqual(models[0].context_tokens, 131072);
      assert.strictEqual(models[0].max_output_tokens, 4096);
    });

    it('supports Ollama native models format', async () => {
      global.fetch = (async () => {
        return Response.json({
          models: [{ name: 'llama3.2:latest' }, { name: 'qwen2.5-coder:32b' }],
        });
      }) as typeof fetch;

      const params: EndpointDiscoveryParams = {
        kind: 'openai_compat',
        base_url: 'http://localhost:11434',
        auth: 'none',
      };

      const models = await discoverEndpointModels(params);
      assert.strictEqual(models.length, 2);
      assert.strictEqual(models[0].model_id, 'llama3.2:latest');
      assert.strictEqual(models[1].model_id, 'qwen2.5-coder:32b');
    });
  });

  describe('discoverEndpointModels - anthropic', () => {
    it('queries Anthropic /v1/models with correct headers', async () => {
      const capturedHeaders: Record<string, string> = {};
      let calledUrl = '';

      global.fetch = (async (input: unknown, init?: RequestInit) => {
        calledUrl = String(input);
        const headers = (init?.headers ?? {}) as Record<string, string>;
        Object.assign(capturedHeaders, headers);
        return Response.json({
          data: [
            { id: 'claude-3-5-sonnet-20241022', display_name: 'Claude 3.5 Sonnet' },
            { id: 'claude-3-7-sonnet-20250219', display_name: 'Claude 3.7 Sonnet' },
          ],
        });
      }) as typeof fetch;

      const params: EndpointDiscoveryParams = {
        kind: 'anthropic',
        base_url: 'https://api.anthropic.com',
        auth: 'api_key',
        api_key: 'sk-ant-test-secret',
      };

      const models = await discoverEndpointModels(params);
      assert.strictEqual(calledUrl, 'https://api.anthropic.com/v1/models');
      assert.strictEqual(capturedHeaders['x-api-key'], 'sk-ant-test-secret');
      assert.strictEqual(capturedHeaders['anthropic-version'], '2023-06-01');

      assert.strictEqual(models.length, 2);
      assert.strictEqual(models[0].model_id, 'claude-3-5-sonnet-20241022');
      assert.strictEqual(models[0].display_name, 'Claude 3.5 Sonnet');
      assert.strictEqual(models[0].supports_reasoning, false);

      assert.strictEqual(models[1].model_id, 'claude-3-7-sonnet-20250219');
      assert.strictEqual(models[1].display_name, 'Claude 3.7 Sonnet');
      assert.strictEqual(models[1].supports_reasoning, true);
    });
  });

  describe('discoverEndpointModels - azure_openai', () => {
    it('discovers deployments using api-key', async () => {
      let calledUrl = '';
      const capturedHeaders: Record<string, string> = {};

      global.fetch = (async (input: unknown, init?: RequestInit) => {
        calledUrl = String(input);
        const headers = (init?.headers ?? {}) as Record<string, string>;
        Object.assign(capturedHeaders, headers);
        return Response.json({
          data: [
            { id: 'production-gpt4o', model: 'gpt-4o', status: 'succeeded' },
            { id: 'reasoning-o1', model: 'o1', status: 'succeeded' },
          ],
        });
      }) as typeof fetch;

      const params: EndpointDiscoveryParams = {
        kind: 'azure_openai',
        base_url: 'https://my-resource.openai.azure.com',
        api_version: '2024-10-21',
        auth: 'api_key',
        api_key: 'azure-secret-key',
      };

      const models = await discoverEndpointModels(params);
      assert.ok(calledUrl.includes('/openai/deployments?api-version=2024-10-21'));
      assert.strictEqual(capturedHeaders['api-key'], 'azure-secret-key');
      assert.strictEqual(models.length, 2);
      assert.strictEqual(models[0].model_id, 'production-gpt4o');
      assert.strictEqual(models[0].display_name, 'production-gpt4o (gpt-4o)');
      assert.strictEqual(models[0].context_tokens, 128000);

      assert.strictEqual(models[1].model_id, 'reasoning-o1');
      assert.strictEqual(models[1].supports_reasoning, true);
    });

    it('authenticates via Entra ID before querying deployments', async () => {
      const calls: string[] = [];
      global.fetch = (async (input: unknown) => {
        const u = String(input);
        calls.push(u);
        if (u.includes('login.microsoftonline.com')) {
          return Response.json({ access_token: 'mock-entra-bearer-token' });
        }
        return Response.json({
          data: [{ id: 'entra-gpt4o-deployment', model: 'gpt-4o' }],
        });
      }) as typeof fetch;

      const params: EndpointDiscoveryParams = {
        kind: 'azure_openai',
        base_url: 'https://my-resource.openai.azure.com',
        auth: 'entra',
        entra_tenant_id: 'tenant-123',
        entra_client_id: 'client-456',
        entra_client_secret: 'super-secret-entra-val',
      };

      const models = await discoverEndpointModels(params);
      assert.strictEqual(calls.length, 2);
      assert.ok(calls[0].includes('login.microsoftonline.com/tenant-123/oauth2/v2.0/token'));
      assert.ok(calls[1].includes('/openai/deployments'));
      assert.strictEqual(models.length, 1);
      assert.strictEqual(models[0].model_id, 'entra-gpt4o-deployment');
    });
  });

  describe('discoverEndpointModels - github_copilot', () => {
    it('discovers models from GitHub Copilot with capability limits', async () => {
      let calledUrl = '';
      const capturedHeaders: Record<string, string> = {};

      global.fetch = (async (input: unknown, init?: RequestInit) => {
        calledUrl = String(input);
        const headers = (init?.headers ?? {}) as Record<string, string>;
        Object.assign(capturedHeaders, headers);
        return Response.json({
          data: [
            {
              id: 'gpt-4o',
              name: 'GPT-4o',
              capabilities: {
                limits: { max_prompt_tokens: 128000, max_output_tokens: 4096 },
              },
            },
            {
              id: 'claude-3.5-sonnet',
              name: 'Claude 3.5 Sonnet',
              capabilities: {
                limits: { max_prompt_tokens: 200000, max_output_tokens: 8192 },
              },
            },
          ],
        });
      }) as typeof fetch;

      const params: EndpointDiscoveryParams = {
        kind: 'github_copilot',
        base_url: 'https://api.githubcopilot.com',
        auth: 'api_key',
        api_key: 'ghp_copilot_pat_token',
      };

      const models = await discoverEndpointModels(params);
      assert.strictEqual(calledUrl, 'https://api.githubcopilot.com/models');
      assert.strictEqual(capturedHeaders.Authorization, 'Bearer ghp_copilot_pat_token');
      assert.strictEqual(capturedHeaders['Copilot-Integration-Id'], 'copilot-developer-cli');
      assert.strictEqual(models.length, 2);
      assert.strictEqual(models[0].model_id, 'claude-3.5-sonnet');
      assert.strictEqual(models[0].context_tokens, 200000);
      assert.strictEqual(models[0].max_output_tokens, 8192);

      assert.strictEqual(models[1].model_id, 'gpt-4o');
      assert.strictEqual(models[1].context_tokens, 128000);
      assert.strictEqual(models[1].max_output_tokens, 4096);
    });

    it('detects model dialect from supported_endpoints or naming', async () => {
      global.fetch = (async () => {
        return Response.json({
          data: [
            {
              id: 'gpt-6.1-sol',
              name: 'GPT-6.1 Sol',
              supported_endpoints: ['/responses'],
            },
            {
              id: 'claude-opus-5.5',
              name: 'Claude Opus 5.5',
              supported_endpoints: ['/chat/completions'],
            },
          ],
        });
      }) as typeof fetch;

      const params: EndpointDiscoveryParams = {
        kind: 'github_copilot',
        base_url: 'https://api.githubcopilot.com',
        auth: 'api_key',
        api_key: 'ghp_pat',
      };

      const models = await discoverEndpointModels(params);
      assert.strictEqual(models.length, 2);
      const claude = models.find((m) => m.model_id === 'claude-opus-5.5');
      const gpt = models.find((m) => m.model_id === 'gpt-6.1-sol');

      assert.strictEqual(claude?.dialect, 'openai_chat');
      assert.strictEqual(gpt?.dialect, 'openai_responses');
    });
  });

  describe('error handling & redaction', () => {
    it('redacts secrets from error messages when provider returns an error', async () => {
      const SECRET = 'sk-sensitive-api-token-xyz';
      global.fetch = (async () => {
        return new Response(`Invalid key: ${SECRET}`, { status: 401 });
      }) as typeof fetch;

      const params: EndpointDiscoveryParams = {
        kind: 'openai_compat',
        base_url: 'https://api.example.com',
        auth: 'api_key',
        api_key: SECRET,
      };

      await assert.rejects(
        async () => {
          await discoverEndpointModels(params);
        },
        (err: Error) => {
          assert.ok(!err.message.includes(SECRET), 'secret must be redacted from error');
          assert.ok(err.message.includes('***'));
          return true;
        },
      );
    });
  });
});
