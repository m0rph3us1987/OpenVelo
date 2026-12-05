import './_dom';
import '../mobile/_setup';
import { describe, it, beforeEach, afterEach } from 'node:test';
import assert from 'node:assert';
import * as React from 'react';
import { render, cleanup, fireEvent, act } from '@testing-library/react';
import { ToastProvider } from '@/context/ToastContext';
import { LlmEndpointsTab, applyKind } from '@/components/settings/LlmEndpointsTab';

async function flush() {
  for (let i = 0; i < 3; i++) {
    await act(async () => {
      await new Promise<void>((resolve) => setTimeout(resolve, 0));
    });
  }
}

const MODEL = {
  id: 3, endpoint_id: 7, model_id: 'gpt-5', display_name: '', dialect: '' as const, context_tokens: 400000, max_output_tokens: null,
  supports_reasoning: true, reasoning_effort: 'medium', enabled: true,
};

const ENDPOINT = {
  id: 7, name: 'openai', kind: 'openai_compat', dialect: 'openai_responses', base_url: 'https://api.openai.test/v1',
  api_version: '', auth: 'api_key', api_key_name: '', entra_tenant_id: '', entra_client_id: '', entra_scope: '',
  enabled: true, has_api_key: true, has_entra_client_secret: false, models: [MODEL],
};

type Call = { url: string; method: string; body?: Record<string, unknown> };

function mockFetch(calls: Call[], list: unknown[] = [ENDPOINT]) {
  global.fetch = (async (url: unknown, init?: RequestInit) => {
    const method = init?.method ?? 'GET';
    const body = init?.body ? JSON.parse(String(init.body)) : undefined;
    calls.push({ url: String(url), method, body });
    if (method === 'GET') return Response.json(list) as Response;
    if (String(url).endsWith('/discover')) {
      return Response.json([
        { model_id: 'gpt-5', display_name: '', dialect: 'openai_responses', context_tokens: 400000, max_output_tokens: null, supports_reasoning: true, reasoning_effort: 'medium', already_added: true },
        { model_id: 'gpt-4o', display_name: 'GPT-4o', dialect: 'openai_chat', context_tokens: 128000, max_output_tokens: 16384, supports_reasoning: false, reasoning_effort: '', already_added: false },
        { model_id: 'o3-mini', display_name: '', dialect: 'openai_responses', context_tokens: 200000, max_output_tokens: null, supports_reasoning: true, reasoning_effort: 'medium', already_added: false },
      ]) as Response;
    }
    if (String(url).endsWith('/models/bulk')) {
      return Response.json([MODEL, ...(body?.models ?? []).map((m: object, i: number) => ({ ...m, id: 10 + i, endpoint_id: 7 }))], { status: 201 }) as Response;
    }
    if (String(url).includes('/models')) return Response.json({ ...MODEL, ...body, id: 4 }, { status: 201 }) as Response;
    if (method === 'POST') return Response.json({ ...ENDPOINT, ...body, id: 8, models: [] }, { status: 201 }) as Response;
    if (method === 'PUT') return Response.json({ ...ENDPOINT, ...body }) as Response;
    return Response.json({ ok: true }) as Response;
  }) as typeof fetch;
}

const root = () => document.body;

function input(id: string): HTMLInputElement {
  const el = root().querySelector(`#${id}`) as HTMLInputElement;
  assert.ok(el, `input #${id} must render`);
  return el;
}

function button(text: string): HTMLButtonElement {
  const el = Array.from(root().querySelectorAll('button')).find((b) => b.textContent?.trim() === text);
  assert.ok(el, `button "${text}" must render`);
  return el as HTMLButtonElement;
}

function renderTab() {
  return render(React.createElement(ToastProvider, null, React.createElement(LlmEndpointsTab)));
}

describe('LlmEndpointsTab', () => {
  let origFetch: typeof global.fetch;

  beforeEach(() => { origFetch = global.fetch; });
  afterEach(() => { global.fetch = origFetch; cleanup(); });

  it('lists endpoints with kind, model count and credential status', async () => {
    mockFetch([]);
    renderTab();
    await flush();
    const text = root().textContent || '';
    assert.ok(text.includes('openai'));
    assert.ok(text.includes('OpenAI-compatible') || text.includes('OpenAI compatible'), text);
    assert.ok(text.includes('Key saved'));
    assert.ok(root().querySelector('button[aria-label="Edit openai"]'));
    assert.ok(root().querySelector('button[aria-label="Delete openai"]'));
  });

  it('creates an endpoint in a wide dialog and stays open to add models', async () => {
    const calls: Call[] = [];
    mockFetch(calls, []);
    renderTab();
    await flush();
    await act(async () => { fireEvent.click(button('Add Endpoint')); });
    assert.ok(root().querySelector('.max-w-5xl'), 'wide dialog');
    assert.ok(root().querySelector('.md\\:grid-cols-2'), 'two-column layout');
    assert.ok((root().textContent || '').includes('Save the endpoint to add models'));
    assert.ok(button('Add model').disabled);
    assert.ok(button('Create').disabled, 'name and base URL required');

    await act(async () => {
      fireEvent.change(input('endpoint-name'), { target: { value: 'local' } });
      fireEvent.change(input('endpoint-base-url'), { target: { value: 'http://localhost:1234/v1' } });
      fireEvent.change(input('endpoint-api-key'), { target: { value: 'sk-123' } });
    });
    await act(async () => { fireEvent.click(button('Create')); });
    await flush();
    const post = calls.find((c) => c.method === 'POST');
    assert.strictEqual(post?.url, '/api/llm-endpoints');
    assert.strictEqual(post?.body?.name, 'local');
    assert.strictEqual(post?.body?.kind, 'openai_compat');
    assert.strictEqual(post?.body?.api_key, 'sk-123');

    assert.ok((root().textContent || '').includes('Edit LLM Endpoint'), 'dialog switches to edit mode');
    assert.ok(!button('Add model').disabled, 'models panel enabled after create');
  });

  it('edits an endpoint keeping the saved key and adds a model', async () => {
    const calls: Call[] = [];
    mockFetch(calls);
    renderTab();
    await flush();
    await act(async () => {
      fireEvent.click(root().querySelector('button[aria-label="Edit openai"]') as HTMLButtonElement);
    });
    assert.strictEqual(input('endpoint-name').value, 'openai');
    assert.strictEqual(input('endpoint-api-key').value, '');
    assert.ok(input('endpoint-api-key').placeholder.includes('Saved'));
    assert.ok((root().textContent || '').includes('gpt-5'));

    await act(async () => { fireEvent.click(button('Add model')); });
    await act(async () => {
      fireEvent.change(input('model-new-id'), { target: { value: 'o3' } });
      fireEvent.change(input('model-new-ctx'), { target: { value: '1000' } });
    });
    const addBtn = Array.from(root().querySelectorAll('button')).filter((b) => b.textContent?.trim() === 'Add model').pop()!;
    assert.ok(addBtn.disabled, 'context tokens must be >= 2048');
    await act(async () => { fireEvent.change(input('model-new-ctx'), { target: { value: '200000' } }); });
    await act(async () => { fireEvent.click(addBtn); });
    await flush();
    const modelPost = calls.find((c) => c.method === 'POST');
    assert.strictEqual(modelPost?.url, '/api/llm-endpoints/7/models');
    assert.deepStrictEqual(modelPost?.body, {
      model_id: 'o3', display_name: '', dialect: '', context_tokens: 200000, max_output_tokens: null,
      supports_reasoning: false, reasoning_effort: '', enabled: true,
    });

    await act(async () => { fireEvent.change(input('endpoint-name'), { target: { value: 'renamed' } }); });
    await act(async () => { fireEvent.click(button('Save')); });
    await flush();
    const put = calls.find((c) => c.method === 'PUT');
    assert.strictEqual(put?.url, '/api/llm-endpoints/7');
    assert.strictEqual(put?.body?.name, 'renamed');
    assert.ok(!('api_key' in (put?.body ?? {})), 'empty key must not be sent');
  });

  it('confirms before deleting', async () => {
    const calls: Call[] = [];
    mockFetch(calls);
    renderTab();
    await flush();
    await act(async () => {
      fireEvent.click(root().querySelector('button[aria-label="Delete openai"]') as HTMLButtonElement);
    });
    assert.ok((root().textContent || '').includes('Delete Endpoint'));
    assert.ok(!calls.some((c) => c.method === 'DELETE'));
    await act(async () => { fireEvent.click(button('Delete')); });
    await flush();
    assert.strictEqual(calls.find((c) => c.method === 'DELETE')?.url, '/api/llm-endpoints/7');
  });

  it('resets kind-specific defaults when the kind changes', () => {
    const base = {
      name: 'x', kind: 'openai_compat' as const, dialect: 'openai_responses' as const, base_url: 'https://x.test', api_version: '',
      auth: 'none' as const, api_key: '', api_key_name: 'x-key', entra_tenant_id: '', entra_client_id: '', entra_client_secret: '',
      entra_scope: '', enabled: true,
    };
    const anthropic = applyKind(base, 'anthropic', true);
    assert.strictEqual(anthropic.dialect, 'anthropic');
    assert.strictEqual(anthropic.auth, 'api_key');
    assert.strictEqual(anthropic.base_url, 'https://api.anthropic.com');
    assert.strictEqual(anthropic.api_key_name, '');
    const copilot = applyKind(base, 'github_copilot', false);
    assert.strictEqual(copilot.base_url, 'https://api.githubcopilot.com');
    assert.strictEqual(copilot.auth, 'api_key');
  });

  it('discovers and bulk imports models with discovery modal', async () => {
    const calls: Call[] = [];
    mockFetch(calls);
    renderTab();
    await flush();

    await act(async () => {
      fireEvent.click(root().querySelector('button[aria-label="Edit openai"]') as HTMLButtonElement);
    });

    const discoverBtn = button('Discover models');
    assert.ok(discoverBtn, 'Discover models button must be rendered');

    await act(async () => {
      fireEvent.click(discoverBtn);
    });
    await flush();

    assert.ok((root().textContent || '').includes('Discover Models — openai'));
    assert.ok((root().textContent || '').includes('Found 3 models'));
    assert.ok((root().textContent || '').includes('Already added'));

    const filterInput = root().querySelector('input[aria-label="Filter models"]') as HTMLInputElement;
    assert.ok(filterInput, 'Filter input must be rendered');
    await act(async () => {
      fireEvent.change(filterInput, { target: { value: 'o3' } });
    });
    assert.ok((root().textContent || '').includes('o3-mini'));
    assert.ok(!(root().textContent || '').includes('gpt-4o'));

    await act(async () => {
      fireEvent.change(filterInput, { target: { value: '' } });
    });
    assert.ok((root().textContent || '').includes('gpt-4o'));

    const importBtn = button('Import Selected (2)');
    assert.ok(importBtn, 'Import button with selected count must be rendered');
    await act(async () => {
      fireEvent.click(importBtn);
    });
    await flush();

    const bulkCall = calls.find((c) => c.url.endsWith('/models/bulk'));
    assert.ok(bulkCall, 'bulk import API must be called');
    assert.strictEqual(bulkCall.body?.models?.length, 2);
    const gptModel = bulkCall.body?.models?.find((m: { model_id: string }) => m.model_id === 'gpt-4o');
    const o3Model = bulkCall.body?.models?.find((m: { model_id: string }) => m.model_id === 'o3-mini');
    assert.strictEqual(gptModel?.dialect, 'openai_chat');
    assert.strictEqual(o3Model?.dialect, 'openai_responses');
    assert.ok(!calls.some((c) => c.body?.models?.some((m: { model_id: string }) => m.model_id === 'gpt-5')));
  });
});
