import { describe, it, beforeEach, after } from 'node:test';
import assert from 'node:assert';
import express from 'express';
import Database from 'better-sqlite3';
import supertest from 'supertest';
import bcrypt from 'bcryptjs';
import { initDb, resetTestDb, closeDb, createUser, setUiSetting, getLlmEndpoint, getDb, listLlmModels } from '@/lib/db';
import { llmEndpointsRouter } from '@/api/routes/llm-endpoints';
import { modelsRouter } from '@/api/routes/models';
import { authRouter } from '@/api/routes/auth';
import { requireAuth, requireAdmin } from '@/api/middleware/auth';

const SECRET = 'sk-super-secret-endpoint-key';
const ENTRA_SECRET = 'entra-super-secret-value';

const VALID = {
  name: 'openai',
  kind: 'openai_compat',
  dialect: 'openai_responses',
  base_url: 'https://api.openai.test/v1',
  auth: 'api_key',
  api_key: SECRET,
};

describe('llm-endpoints routes', () => {
  let app: express.Express;
  let adminCookie: string;
  let userCookie: string;

  async function login(username: string, role: 'admin' | 'user'): Promise<string> {
    const hash = await bcrypt.hash('Passw0rd!', 4);
    createUser({ username, password_hash: hash, role, enabled: true, password_reset_required: false });
    const res = await supertest(app).post('/api/auth/login').send({ username, password: 'Passw0rd!' });
    const header = res.headers['set-cookie'];
    const cookies = Array.isArray(header) ? header : [String(header)];
    return cookies.find((c) => c.startsWith('openvelo-token='))?.split(';')[0] ?? '';
  }

  const post = (body: unknown) => supertest(app).post('/api/llm-endpoints').set('Cookie', adminCookie).send(body as object);

  beforeEach(async () => {
    resetTestDb(new Database(':memory:'));
    initDb();
    setUiSetting('security_enabled', 'true');
    app = express();
    app.use(express.json());
    app.use('/api/auth', authRouter);
    app.use('/api/llm-endpoints', requireAuth, requireAdmin, llmEndpointsRouter);
    app.use('/api/models', modelsRouter);
    adminCookie = await login('admin', 'admin');
    userCookie = await login('bob', 'user');
  });

  after(() => closeDb());

  function assertNoSecret(body: unknown) {
    const json = JSON.stringify(body);
    assert.ok(!json.includes(SECRET) && !json.includes(ENTRA_SECRET), 'secrets must never be returned');
    assert.ok(!json.includes('"api_key":') && !json.includes('"entra_client_secret":'), 'secret fields must never be returned');
  }

  it('requires authentication and admin role', async () => {
    assert.strictEqual((await supertest(app).get('/api/llm-endpoints')).status, 401);
    assert.strictEqual((await supertest(app).get('/api/llm-endpoints').set('Cookie', userCookie)).status, 403);
    assert.strictEqual((await supertest(app).post('/api/llm-endpoints').set('Cookie', userCookie).send(VALID)).status, 403);
  });

  it('creates, lists, updates and deletes endpoints with write-only secrets', async () => {
    const created = await post(VALID);
    assert.strictEqual(created.status, 201);
    assertNoSecret(created.body);
    assert.strictEqual(created.body.has_api_key, true);
    assert.deepStrictEqual(created.body.models, []);
    assert.strictEqual(getLlmEndpoint(created.body.id)?.api_key, SECRET);

    const list = await supertest(app).get('/api/llm-endpoints').set('Cookie', adminCookie);
    assert.strictEqual(list.status, 200);
    assert.strictEqual(list.body.length, 1);
    assertNoSecret(list.body);

    const updated = await supertest(app).put(`/api/llm-endpoints/${created.body.id}`).set('Cookie', adminCookie)
      .send({ ...VALID, name: 'oai', api_key: '', api_key_name: 'x-api-key' });
    assert.strictEqual(updated.status, 200);
    assert.strictEqual(updated.body.name, 'oai');
    assert.strictEqual(getLlmEndpoint(created.body.id)?.api_key, SECRET, 'empty key keeps the stored one');

    assert.strictEqual((await supertest(app).delete(`/api/llm-endpoints/${created.body.id}`).set('Cookie', adminCookie)).status, 200);
    assert.strictEqual(getLlmEndpoint(created.body.id), undefined);
    assert.strictEqual((await supertest(app).delete(`/api/llm-endpoints/${created.body.id}`).set('Cookie', adminCookie)).status, 404);
  });

  it('rejects duplicate names case-insensitively with 409', async () => {
    assert.strictEqual((await post(VALID)).status, 201);
    assert.strictEqual((await post({ ...VALID, name: 'OpenAI' })).status, 409);
  });

  it('validates fields per kind', async () => {
    assert.strictEqual((await post({ ...VALID, kind: 'bogus' })).status, 400);
    assert.strictEqual((await post({ ...VALID, base_url: '' })).status, 400, 'openai_compat requires a base URL');
    assert.strictEqual((await post({ ...VALID, base_url: 'ftp://x' })).status, 400);
    assert.strictEqual((await post({ ...VALID, api_key_name: 'bad header' })).status, 400);
    assert.strictEqual((await post({ ...VALID, kind: 'azure_openai', dialect: 'openai_chat', auth: 'entra' })).status, 400, 'entra fields required');

    assert.strictEqual((await post({ name: 'ant', kind: 'anthropic', dialect: 'openai_chat' })).status, 400, 'dialect limited per kind');
    const anthropic = await post({ name: 'ant', kind: 'anthropic', auth: 'api_key', api_key: SECRET, api_version: '2024' });
    assert.strictEqual(anthropic.status, 201);
    assert.strictEqual(anthropic.body.base_url, 'https://api.anthropic.com', 'default base URL');
    assert.strictEqual(anthropic.body.dialect, 'anthropic', 'first allowed dialect by default');
    assert.strictEqual(anthropic.body.api_version, '', 'api_version only for azure_*/anthropic_foundry');

    assert.strictEqual((await post({ name: 'gh', kind: 'github_copilot', auth: 'none' })).status, 400, 'auth limited per kind');
    const copilot = await post({ name: 'gh', kind: 'github_copilot', dialect: 'openai_chat', base_url: 'https://evil.test', api_key: SECRET });
    assert.strictEqual(copilot.status, 201);
    assert.strictEqual(copilot.body.base_url, 'https://api.githubcopilot.com', 'copilot base URL is fixed');
    assert.strictEqual(copilot.body.auth, 'api_key');

    const azure = await post({
      name: 'az', kind: 'azure_openai', dialect: 'openai_chat', base_url: 'https://r.openai.azure.com', api_version: '2024-10-21',
      auth: 'entra', entra_tenant_id: 't', entra_client_id: 'c', entra_client_secret: ENTRA_SECRET,
    });
    assert.strictEqual(azure.status, 201);
    assertNoSecret(azure.body);
    assert.strictEqual(azure.body.has_entra_client_secret, true);
    assert.strictEqual(azure.body.api_version, '2024-10-21');
    assert.strictEqual(getLlmEndpoint(azure.body.id)?.entra_client_secret, ENTRA_SECRET);
  });

  it('manages models and exposes them via GET /api/models', async () => {
    const endpoint = (await post(VALID)).body;
    const base = `/api/llm-endpoints/${endpoint.id}/models`;
    const add = (body: object) => supertest(app).post(base).set('Cookie', adminCookie).send(body);

    assert.strictEqual((await add({ model_id: 'gpt 5', context_tokens: 4096 })).status, 400, 'no whitespace');
    assert.strictEqual((await add({ model_id: 'gpt-5' })).status, 400, 'context_tokens required');
    assert.strictEqual((await add({ model_id: 'gpt-5', context_tokens: 1000 })).status, 400, 'context_tokens >= 2048');
    assert.strictEqual((await add({ model_id: 'gpt-5', context_tokens: 4096, max_output_tokens: -1 })).status, 400);
    assert.strictEqual((await add({ model_id: 'gpt-5', context_tokens: 4096, reasoning_effort: 'extreme', supports_reasoning: true })).status, 400);

    const model = await add({ model_id: 'gpt-5', context_tokens: 400000, supports_reasoning: true, reasoning_effort: 'high' });
    assert.strictEqual(model.status, 201);
    assert.strictEqual(model.body.reasoning_effort, 'high');
    assert.strictEqual((await add({ model_id: 'gpt-5', context_tokens: 4096 })).status, 409);

    const plain = await add({ model_id: 'mini', context_tokens: 8192, reasoning_effort: 'high' });
    assert.strictEqual(plain.body.reasoning_effort, '', 'effort cleared without reasoning support');

    const edited = await supertest(app).put(`${base}/${model.body.id}`).set('Cookie', adminCookie)
      .send({ model_id: 'gpt-5', display_name: 'GPT-5', context_tokens: 300000, supports_reasoning: true, reasoning_effort: '' });
    assert.strictEqual(edited.status, 200);
    assert.strictEqual(edited.body.display_name, 'GPT-5');

    const models = await supertest(app).get('/api/models');
    assert.strictEqual(models.status, 200);
    assert.deepStrictEqual(models.body.find((m: { model_id: string }) => m.model_id === 'gpt-5'), {
      value: 'openai/gpt-5', endpoint: 'openai', model_id: 'gpt-5', display_name: 'GPT-5',
      context_tokens: 300000, supports_reasoning: true, reasoning_effort: '',
    });
    assertNoSecret(models.body);

    assert.strictEqual((await supertest(app).delete(`${base}/${plain.body.id}`).set('Cookie', adminCookie)).status, 200);
    assert.strictEqual((await supertest(app).delete(`/api/llm-endpoints/9999/models/${model.body.id}`).set('Cookie', adminCookie)).status, 404);

    await supertest(app).delete(`/api/llm-endpoints/${endpoint.id}`).set('Cookie', adminCookie);
    assert.deepStrictEqual(listLlmModels(), [], 'deleting an endpoint removes its models');
    assert.strictEqual((getDb().prepare('SELECT COUNT(*) AS n FROM llm_models').get() as { n: number }).n, 0);
  });

  it('discovers models on draft and saved endpoints and supports bulk import', async () => {
    const origFetch = global.fetch;
    try {
      global.fetch = (async (input: unknown) => {
        const u = String(input);
        if (u.includes('/models')) {
          return Response.json({
            data: [
              { id: 'gpt-4o', object: 'model' },
              { id: 'o3-mini', object: 'model' },
            ],
          });
        }
        return new Response('Not found', { status: 404 });
      }) as typeof fetch;

      // 1. Discover on draft endpoint
      const draftRes = await supertest(app)
        .post('/api/llm-endpoints/discover')
        .set('Cookie', adminCookie)
        .send(VALID);
      assert.strictEqual(draftRes.status, 200);
      assert.strictEqual(draftRes.body.length, 2);
      assert.strictEqual(draftRes.body[0].model_id, 'gpt-4o');
      assert.strictEqual(draftRes.body[1].model_id, 'o3-mini');
      assert.strictEqual(draftRes.body[1].supports_reasoning, true);

      // Requires admin
      const unauthDraft = await supertest(app).post('/api/llm-endpoints/discover').send(VALID);
      assert.strictEqual(unauthDraft.status, 401);

      // 2. Create endpoint and add 1 model manually
      const endpoint = (await post(VALID)).body;
      await supertest(app)
        .post(`/api/llm-endpoints/${endpoint.id}/models`)
        .set('Cookie', adminCookie)
        .send({ model_id: 'gpt-4o', context_tokens: 128000 });

      // 3. Discover on saved endpoint -> gpt-4o should have already_added: true
      const savedRes = await supertest(app)
        .post(`/api/llm-endpoints/${endpoint.id}/discover`)
        .set('Cookie', adminCookie)
        .send({});
      assert.strictEqual(savedRes.status, 200);
      assert.strictEqual(savedRes.body.length, 2);
      const gpt4o = savedRes.body.find((m: { model_id: string }) => m.model_id === 'gpt-4o');
      const o3 = savedRes.body.find((m: { model_id: string }) => m.model_id === 'o3-mini');
      assert.strictEqual(gpt4o?.already_added, true);
      assert.strictEqual(o3?.already_added, false);

      // 4. Bulk import models
      const bulkRes = await supertest(app)
        .post(`/api/llm-endpoints/${endpoint.id}/models/bulk`)
        .set('Cookie', adminCookie)
        .send({
          models: [
            { model_id: 'gpt-4o', context_tokens: 128000 }, // duplicate, should be ignored
            { model_id: 'o3-mini', context_tokens: 200000, dialect: 'openai_responses', supports_reasoning: true, reasoning_effort: 'medium' },
          ],
        });
      assert.strictEqual(bulkRes.status, 201);
      assert.strictEqual(bulkRes.body.length, 2);
      const allDbModels = listLlmModels(endpoint.id);
      assert.strictEqual(allDbModels.length, 2);
      const o3Db = allDbModels.find((m) => m.model_id === 'o3-mini');
      assert.strictEqual(o3Db?.dialect, 'openai_responses');
    } finally {
      global.fetch = origFetch;
    }
  });
});
