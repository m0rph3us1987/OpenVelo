import { describe, it, beforeEach, after } from 'node:test';
import assert from 'node:assert';
import Database from 'better-sqlite3';
import {
  initDb, resetTestDb, closeDb, getDb, createLlmEndpoint, createLlmModel, updateLlmEndpoint, updateLlmModel,
  resolveEndpointConfig, resolveProjectLlm, resolveProjectPhaseEndpoint, listModelRefs, getProject,
} from '@/lib/db';
import { buildOrchestratorConfig } from '@/lib/orchestrator-config';

function insertProject(models: Record<string, string>, overrides: Record<string, string> = {}): number {
  const columns = ['name', 'port', 'reasoning_overrides', ...Object.keys(models)];
  const values = [`p${Math.random()}`, 4000, JSON.stringify(overrides), ...Object.values(models)];
  const result = getDb()
    .prepare(`INSERT INTO projects (${columns.join(', ')}) VALUES (${columns.map(() => '?').join(', ')})`)
    .run(...values);
  return Number(result.lastInsertRowid);
}

describe('LLM endpoint resolution', () => {
  let openaiId: number;
  let gpt5Id: number;

  beforeEach(() => {
    resetTestDb(new Database(':memory:'));
    initDb();
    const openai = createLlmEndpoint({
      name: 'OpenAI', kind: 'openai_compat', dialect: 'openai_responses',
      base_url: 'https://api.openai.test/v1', auth: 'api_key', api_key: 'sk-openai', api_key_name: 'x-key',
    });
    openaiId = openai.id;
    gpt5Id = createLlmModel(openai.id, { model_id: 'gpt-5', context_tokens: 400000, max_output_tokens: 128000, supports_reasoning: true, reasoning_effort: 'medium' }).id;
    createLlmModel(openai.id, { model_id: 'org/model-x', context_tokens: 32000 });
    const claude = createLlmEndpoint({ name: 'claude', kind: 'anthropic', dialect: 'anthropic', auth: 'api_key', api_key: 'sk-ant' });
    createLlmModel(claude.id, { model_id: 'claude-sonnet', display_name: 'Sonnet', context_tokens: 200000, supports_reasoning: false, reasoning_effort: '' });
  });

  after(() => closeDb());

  it('resolves a model ref into the contract endpoint object', () => {
    assert.deepStrictEqual(resolveEndpointConfig('openai/gpt-5'), {
      provider: 'OpenAI', model: 'gpt-5', kind: 'openai_compat', dialect: 'openai_responses',
      base_url: 'https://api.openai.test/v1', api_version: '', auth: 'api_key', api_key: 'sk-openai', api_key_name: 'x-key',
      entra_tenant_id: '', entra_client_id: '', entra_client_secret: '', entra_scope: '',
      context_tokens: 400000, max_output_tokens: 128000, reasoning_effort: 'medium',
    });
    assert.strictEqual(resolveEndpointConfig('OpenAI/org/model-x')?.model, 'org/model-x', 'splits on the first slash');
    assert.strictEqual(resolveEndpointConfig('claude/claude-sonnet')?.base_url, 'https://api.anthropic.com', 'kind default base URL');
    assert.strictEqual(resolveEndpointConfig('OpenAI/gpt-5', 'high')?.reasoning_effort, 'high', 'override wins');
    assert.strictEqual(resolveEndpointConfig('claude/claude-sonnet', 'high')?.reasoning_effort, '', 'no effort without reasoning support');
    assert.strictEqual(resolveEndpointConfig('plain-model'), null);
    assert.strictEqual(resolveEndpointConfig('unknown/gpt-5'), null);
    assert.strictEqual(resolveEndpointConfig('OpenAI/missing'), null);
  });

  it('allows model-level dialect override over endpoint dialect', () => {
    // Endpoint has dialect openai_chat
    const copilot = createLlmEndpoint({
      name: 'Copilot', kind: 'github_copilot', dialect: 'openai_chat',
      base_url: 'https://api.githubcopilot.com', auth: 'api_key', api_key: 'ghp_secret',
    });
    // Model 1: inherits endpoint dialect (openai_chat)
    createLlmModel(copilot.id, { model_id: 'claude-opus-5.5', context_tokens: 200000, dialect: '' });
    // Model 2: overrides with openai_responses
    createLlmModel(copilot.id, { model_id: 'gpt-6.1-sol', context_tokens: 128000, dialect: 'openai_responses' });

    const claudeResolved = resolveEndpointConfig('Copilot/claude-opus-5.5');
    assert.strictEqual(claudeResolved?.dialect, 'openai_chat', 'empty model dialect falls back to endpoint');

    const gptResolved = resolveEndpointConfig('Copilot/gpt-6.1-sol');
    assert.strictEqual(gptResolved?.dialect, 'openai_responses', 'model dialect overrides endpoint dialect');
  });

  it('ignores disabled endpoints and models', () => {
    updateLlmModel(gpt5Id, { enabled: false });
    assert.strictEqual(resolveEndpointConfig('OpenAI/gpt-5'), null);
    assert.ok(!listModelRefs().some((m) => m.value === 'OpenAI/gpt-5'));
    updateLlmModel(gpt5Id, { enabled: true });
    updateLlmEndpoint(openaiId, { enabled: false });
    assert.strictEqual(resolveEndpointConfig('OpenAI/gpt-5'), null);
    assert.deepStrictEqual(listModelRefs().map((m) => m.value), ['claude/claude-sonnet']);
  });

  it('lists model refs without secrets', () => {
    const refs = listModelRefs();
    assert.deepStrictEqual(refs.find((m) => m.value === 'OpenAI/gpt-5'), {
      value: 'OpenAI/gpt-5', endpoint: 'OpenAI', model_id: 'gpt-5', display_name: '',
      context_tokens: 400000, supports_reasoning: true, reasoning_effort: 'medium',
    });
    assert.ok(!JSON.stringify(refs).includes('sk-'));
  });

  it('resolves llm_phases with the default model for unset phases', () => {
    const id = insertProject({ default_model: 'OpenAI/gpt-5', review_model: 'claude/claude-sonnet', documentation_model: 'gone/x' });
    const phases = resolveProjectLlm(id);
    assert.strictEqual(phases.blueprint?.model, 'gpt-5');
    assert.strictEqual(phases.execution?.provider, 'OpenAI');
    assert.strictEqual(phases.review?.model, 'claude-sonnet');
    assert.strictEqual(phases.documentation, null, 'unresolvable ref → null');
    assert.deepStrictEqual(Object.keys(phases).sort(), ['blueprint', 'documentation', 'execution', 'review']);
  });

  it('applies reasoning overrides: phase override > default override (inherited model only) > model default', () => {
    const id = insertProject(
      { default_model: 'OpenAI/gpt-5', execution_model: 'OpenAI/gpt-5', review_model: 'OpenAI/gpt-5', planning_model: 'claude/claude-sonnet' },
      { default: 'low', review: 'high', planning: 'high' },
    );
    assert.strictEqual(resolveProjectPhaseEndpoint(id, 'blueprint')?.reasoning_effort, 'low', 'inherits default override');
    assert.strictEqual(resolveProjectPhaseEndpoint(id, 'execution')?.reasoning_effort, 'medium', 'own model → model default');
    assert.strictEqual(resolveProjectPhaseEndpoint(id, 'review')?.reasoning_effort, 'high', 'phase override');
    assert.strictEqual(resolveProjectPhaseEndpoint(id, 'planning')?.reasoning_effort, '', 'model without reasoning support');
    assert.strictEqual(resolveProjectPhaseEndpoint(id, 'chat')?.model, 'gpt-5');
    assert.strictEqual(resolveProjectPhaseEndpoint(9999, 'chat'), null);
  });

  it('renaming an endpoint rewrites project model refs', () => {
    const id = insertProject({ default_model: 'openai/gpt-5', execution_model: 'claude/claude-sonnet', review_model: 'OpenAIX/foo' });
    updateLlmEndpoint(openaiId, { name: 'oai' });
    const project = getProject(id)!;
    assert.strictEqual(project.default_model, 'oai/gpt-5');
    assert.strictEqual(project.execution_model, 'claude/claude-sonnet');
    assert.strictEqual(project.review_model, 'OpenAIX/foo', 'only exact name prefix');
    assert.strictEqual(resolveProjectLlm(id).blueprint?.provider, 'oai');
  });

  it('is included in the orchestrator configure payload', () => {
    const id = insertProject({ default_model: 'claude/claude-sonnet', execution_model: 'OpenAI/gpt-5' });
    const phases = buildOrchestratorConfig(id)!.llm_phases as ReturnType<typeof resolveProjectLlm>;
    assert.strictEqual(phases.execution?.api_key, 'sk-openai');
    assert.strictEqual(phases.blueprint?.api_key, 'sk-ant');
  });
});
