import { it, mock } from 'node:test';
import assert from 'node:assert/strict';
import { DEFAULTS, toFormData } from '@/components/projects/ProjectForm';
import { mobileToFormData } from '@/components/mobile/MobileProjectForm';
import { projectToFormData, projectRequestData, runUpdateValidation } from '@/lib/project-validation';
import type { Project } from '@/lib/types';

const project = { ...DEFAULTS, id: 1, has_repo_pat: true, has_password: false, repo_pat: 'must-not-hydrate', remove_deleted_containers: 1 } as unknown as Project;

it('desktop/mobile/shared initializers never hydrate a PAT, even from a stale raw response', () => {
  for (const initialize of [toFormData, mobileToFormData, projectToFormData]) {
    const data = initialize(project);
    assert.equal(data.repo_pat, '');
    assert.equal('repo_pat' in projectRequestData(data), false);
  }
});

it('validation requests omit even newly entered credentials', () => {
  const data = { ...DEFAULTS, repo_pat: 'new-token', password: 'new-password' };
  assert.equal('repo_pat' in projectRequestData(data, true), false);
  assert.equal('password' in projectRequestData(data, true), false);
  assert.equal(projectRequestData(data).repo_pat, 'new-token');
});

it('unrelated edit plus clone fallback omits blank PATs in both PUT and clone POST', async () => {
  const calls: { url: string; body: Record<string, unknown> }[] = [];
  const originalWindow = globalThis.window;
  const originalSocket = globalThis.WebSocket;
  Object.assign(globalThis, { window: { location: { protocol: 'http:', hostname: 'localhost', port: '3000' } } });
  class Socket {
    onmessage?: (event: { data: string }) => void;
    constructor() { setImmediate(() => this.onmessage?.({ data: JSON.stringify({ type: 'repo_clone_complete', jobId: 'clone', status: 'success' }) })); }
    close() {}
  }
  Object.assign(globalThis, { WebSocket: Socket });
  const fetchMock = mock.method(globalThis, 'fetch', async (url: string, init?: RequestInit) => {
    const body = JSON.parse(String(init?.body || '{}'));
    calls.push({ url, body });
    const result = url.endsWith('/status') ? { cloned: false } : url.endsWith('/clone_repo') ? { jobId: 'clone' } : { success: true };
    return new Response(JSON.stringify(result));
  });
  try {
    let complete = false;
    await runUpdateValidation(project, { ...projectToFormData(project), name: 'unrelated' }, {
      onStepStatus() {}, onValidationFailed() { assert.fail('validation failed'); },
      onError(message) { assert.fail(message); }, onNoChanges() {}, onComplete() { complete = true; },
    });
    assert.equal(complete, true);
    assert.ok(calls.some(({ url }) => url.endsWith('/clone_repo')));
    for (const { body } of calls) assert.equal('repo_pat' in body, false);
  } finally {
    fetchMock.mock.restore();
    Object.assign(globalThis, { window: originalWindow, WebSocket: originalSocket });
  }
});
