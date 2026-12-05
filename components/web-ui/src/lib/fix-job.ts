import type { Job } from './types';

// Builds the implementation job the web-ui creates when a test job ends with
// verdict "fail". The implementation agent starts in a fresh container and
// only sees the job's title and description, so the description must carry
// everything it needs: the feature's original requirements, the failing test
// scenario, the tester's report and the test plan.

type FixJobSource = Pick<Job, 'id' | 'project_id' | 'type' | 'title' | 'description' | 'implements_job_id'>;

/**
 * Follows implements_job_id through implementation jobs (fix jobs point at
 * the job they fix) back to the original feature job, staying within the
 * project. Returns null when the test job names no implementation job.
 */
export function rootImplementationJob<T extends FixJobSource>(
    testJob: Pick<Job, 'project_id' | 'implements_job_id'>,
    getJob: (id: number) => T | null | undefined,
): T | null {
    let root: T | null = null;
    const seen = new Set<number>();
    for (let id = testJob.implements_job_id; id != null && !seen.has(id);) {
        seen.add(id);
        const job = getJob(id);
        if (!job || job.project_id !== testJob.project_id || job.type !== 'implementation') break;
        root = job;
        id = job.implements_job_id;
    }
    return root;
}

/** The first failing entry of a tester's passed_tests plan JSON. */
export function failedEntry(passedTests: string | null | undefined): { id: string; task: string } | null {
    if (!passedTests) return null;
    try {
        const plan = JSON.parse(passedTests) as { tasks?: unknown };
        if (!Array.isArray(plan.tasks)) return null;
        for (const t of plan.tasks as Array<Record<string, unknown>>) {
            if (t && t.verdict === 'fail' && typeof t.task === 'string' && t.task.trim() !== '') {
                return { id: typeof t.id === 'string' ? t.id : '', task: t.task };
            }
        }
    } catch {
        // not a plan: no scenario section
    }
    return null;
}

export interface FixJobInput {
    rootImpl: Pick<Job, 'id' | 'title' | 'description'> | null;
    testJob: Pick<Job, 'id' | 'title' | 'description' | 'test_plan_markdown'>;
    entry: { id: string; task: string } | null;
    summary: string | null | undefined;
    previousFixes: Array<Pick<Job, 'id' | 'title'>>;
}

export function buildFixJobDescription({ rootImpl, testJob, entry, summary, previousFixes }: FixJobInput): string {
    const report = summary?.trim() || 'Fix negative verdict from test run.';
    const sections: string[] = [];

    const feature = rootImpl ? `feature job #${rootImpl.id} "${rootImpl.title}"` : 'a feature';
    sections.push(
        `This is a fix job for ${feature}. That feature is already implemented and merged into the project's ` +
        `staging branch. Automated test job #${testJob.id} "${testJob.title}" failed against it.\n` +
        'Do NOT re-implement the feature from scratch: read the existing implementation, find why it does not ' +
        'meet the requirements below, and change it so the failing scenario passes while keeping every ' +
        'original requirement intact.',
    );
    if (entry) {
        sections.push(`## Failed test scenario${entry.id ? ` (entry ${entry.id})` : ''}\n${entry.task.trim()}`);
    }
    sections.push(`## Observed failure (tester report)\n${report}`);
    if (previousFixes.length > 0) {
        sections.push(`## Previous fix attempts\n${previousFixes.map(f => `- #${f.id} "${f.title}"`).join('\n')}`);
    }
    if (rootImpl?.description?.trim()) {
        sections.push(`## Original feature requirements (job #${rootImpl.id})\n${rootImpl.description.trim()}`);
    }
    const testPlan = testJob.test_plan_markdown?.trim() || testJob.description?.trim();
    if (testPlan) {
        sections.push(`## Full test plan (job #${testJob.id})\n${testPlan}`);
    }
    return sections.join('\n\n');
}
