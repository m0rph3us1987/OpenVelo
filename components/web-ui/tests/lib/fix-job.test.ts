import assert from 'node:assert';
import { describe, it } from 'node:test';
import { buildFixJobDescription, failedEntry, rootImplementationJob } from '@/lib/fix-job';

type J = {
  id: number; project_id: number | null; type: 'implementation' | 'test'; title: string;
  description: string | null; implements_job_id: number | null;
};

const jobs: Record<number, J> = {
  439: { id: 439, project_id: 2, type: 'implementation', title: 'Backend Auth', description: 'SPEC: CSRF, Zod, rate limits', implements_job_id: null },
  449: { id: 449, project_id: 2, type: 'implementation', title: 'Backend Auth 1.00', description: 'symptom only', implements_job_id: 439 },
  500: { id: 500, project_id: 3, type: 'implementation', title: 'Other project', description: 'x', implements_job_id: null },
};
const getJob = (id: number) => jobs[id] ?? null;

const passedTests = JSON.stringify({ tasks: [
  { id: '001', task: 'Setup flow: GET / redirects to /setup', verdict: 'pass', summary: 'ok' },
  { id: '002', task: 'Login: POST /login sets an HttpOnly session cookie', verdict: 'fail', summary: 'no cookie' },
  { id: '003', task: 'Logout', verdict: 'pending' },
] });

const testJob = { id: 440, title: 'Test: Auth Flow', description: 'desc', test_plan_markdown: 'PLAN: setup, login, logout' };

describe('fix-job', () => {
  it('finds the original feature job directly and through earlier fix jobs', () => {
    assert.strictEqual(rootImplementationJob({ project_id: 2, implements_job_id: 439 }, getJob)?.id, 439);
    assert.strictEqual(rootImplementationJob({ project_id: 2, implements_job_id: 449 }, getJob)?.id, 439);
  });

  it('ignores jobs of other projects and missing links', () => {
    assert.strictEqual(rootImplementationJob({ project_id: 2, implements_job_id: 500 }, getJob), null);
    assert.strictEqual(rootImplementationJob({ project_id: 2, implements_job_id: null }, getJob), null);
    assert.strictEqual(rootImplementationJob({ project_id: 2, implements_job_id: 999 }, getJob), null);
  });

  it('picks the first failing entry of passed_tests', () => {
    assert.deepStrictEqual(failedEntry(passedTests), { id: '002', task: 'Login: POST /login sets an HttpOnly session cookie' });
    assert.strictEqual(failedEntry(''), null);
    assert.strictEqual(failedEntry('not json'), null);
    assert.strictEqual(failedEntry(JSON.stringify({ tasks: [{ id: '001', task: 'a', verdict: 'pass' }] })), null);
  });

  it('builds a description with requirements, scenario, report and test plan', () => {
    const d = buildFixJobDescription({
      rootImpl: jobs[439],
      testJob,
      entry: failedEntry(passedTests),
      summary: 'POST /login returned 200 without Set-Cookie.',
      previousFixes: [{ id: 449, title: 'Backend Auth 1.00' }],
    });
    assert.match(d, /fix job for feature job #439 "Backend Auth"/);
    assert.match(d, /Do NOT re-implement the feature from scratch/);
    assert.match(d, /## Failed test scenario \(entry 002\)\nLogin: POST \/login sets an HttpOnly session cookie/);
    assert.match(d, /## Observed failure \(tester report\)\nPOST \/login returned 200 without Set-Cookie\./);
    assert.match(d, /## Previous fix attempts\n- #449 "Backend Auth 1\.00"/);
    assert.match(d, /## Original feature requirements \(job #439\)\nSPEC: CSRF, Zod, rate limits/);
    assert.match(d, /## Full test plan \(job #440\)\nPLAN: setup, login, logout/);
    assert.doesNotMatch(d, /symptom only/);
  });

  it('skips missing sections and falls back to the old text without a summary', () => {
    const d = buildFixJobDescription({
      rootImpl: null,
      testJob: { ...testJob, test_plan_markdown: '' },
      entry: null,
      summary: null,
      previousFixes: [],
    });
    assert.match(d, /## Observed failure \(tester report\)\nFix negative verdict from test run\./);
    assert.match(d, /## Full test plan \(job #440\)\ndesc/);
    assert.doesNotMatch(d, /## Failed test scenario|## Previous fix attempts|## Original feature requirements/);
  });
});
