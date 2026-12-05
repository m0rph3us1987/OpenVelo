const object = (v: unknown): v is Record<string, unknown> => !!v && typeof v === 'object' && !Array.isArray(v);
const text = (v: unknown): v is string => typeof v === 'string' && v.length <= 1024 * 1024;
const count = (v: unknown) => Number.isSafeInteger(v) && (v as number) >= 0;
const optional = (v: unknown, check: (v: unknown) => boolean) => v == null || check(v);
export const validContainerId = (v: unknown): v is string => typeof v === 'string' && /^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$/.test(v);
const plan = (v: unknown): boolean => Array.isArray(v) && v.length <= 10_000 && v.every(e =>
    object(e) && text(e.content) && ['pending', 'in_progress', 'completed'].includes(e.status as string)
    && ['high', 'medium', 'low'].includes(e.priority as string));
const usage = (v: unknown): boolean => object(v)
    && ['used', 'size', 'totalTokens', 'inputTokens', 'outputTokens', 'cachedReadTokens', 'cachedWriteTokens'].every(k =>
        optional(v[k], n => typeof n === 'number' && Number.isFinite(n) && n >= 0 && n <= Number.MAX_SAFE_INTEGER))
    && optional(v.cost, c => object(c) && typeof c.amount === 'number' && Number.isFinite(c.amount) && c.amount >= 0 && text(c.currency));

/** Validate before any DB mutation or browser relay, including nested job identity. */
export function validateOrchestratorMessage(
    data: unknown, projectId: number, getJob: (id: number) => { project_id: number | null } | null | undefined,
): data is Record<string, unknown> {
    if (!object(data) || typeof data.type !== 'string') return false;
    if (data.projectId !== undefined && data.projectId !== projectId) return false;
    if (!optional(data.timestamp, text)) return false;
    if (['hello', 'ready', 'goodbye'].includes(data.type)) {
        return data.jobId === undefined && (data.type !== 'hello' || data.projectId === projectId);
    }
    if (data.type === 'get_next_jobs') return data.jobId === undefined && count(data.count) && (data.count as number) > 0 && (data.count as number) <= 100;
    if (!['job_update', 'job_retry', 'log', 'job_log_chunk', 'job_state', 'job_agent_status', 'job_plan_update', 'job_usage_update'].includes(data.type)) return false;
    if (!count(data.jobId) || data.jobId === 0 || getJob(data.jobId as number)?.project_id !== projectId) return false;
    switch (data.type) {
        case 'job_update':
            return ['PENDING', 'RUNNING', 'COMPLETED', 'FAILED', 'STOPPED'].includes(data.status as string)
                && optional(data.containerId, validContainerId)
                && optional(data.vncHostPort, n => count(n) && (n as number) <= 65535)
                && ['startedAt', 'startDateTime', 'stage', 'branch', 'verdict', 'summary', 'passed_tests', 'error'].every(k => optional(data[k], text))
                && optional(data.startedAt, v => text(v) && Number.isFinite(Date.parse(v)))
                && ['attempt', 'maxAttempts', 'agentAttempt', 'agentMaxRetries'].every(k => optional(data[k], count));
        case 'log': return text(data.message) && optional(data.logType, v => ['info', 'error', 'warn', 'status', 'stdout', 'stderr'].includes(v as string));
        case 'job_log_chunk': return text(data.chunk) && optional(data.logType, v => ['stdout', 'stderr'].includes(v as string));
        case 'job_state':
        case 'job_agent_status':
            return optional(data.state, s => object(s) && s.jobId === data.jobId && text(s.startDateTime) && text(s.stage)
                && count(s.attempt) && count(s.maxAttempts)
                && optional(s.agentAttempt, count) && optional(s.agentMaxRetries, count)
                && optional(s.plan, plan) && optional(s.usage, usage))
                && optional(data.plan, plan) && optional(data.usage, usage);
        case 'job_plan_update': return optional(data.entries, plan);
        case 'job_usage_update': return usage(data);
        default: return true;
    }
}

/** Validate in-flight updates for deleted jobs, but never dispatch them or
 * relax ownership checks for existing jobs.
 */
export function isStaleOrchestratorMessage(
    data: unknown, projectId: number, getJob: (id: number) => { project_id: number | null } | null | undefined,
): boolean {
    let missing = false;
    const valid = validateOrchestratorMessage(data, projectId, id => {
        const job = getJob(id);
        if (job) return job;
        missing = true;
        return { project_id: projectId };
    });
    return valid && missing;
}
