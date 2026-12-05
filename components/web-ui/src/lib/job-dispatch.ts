import { DEFAULT_AGENT_IMAGE, resolveJobWorkflow } from './db';
import type { InternalProject as Project, Job } from './types';

export interface DispatchJob {
  id: number;
  title: string;
  description: string | null;
  retry_count: number;
  type: 'implementation' | 'test';
  docker_image: string;
  passed_tests: string | null;
  workflow_name: string | null;
  workflow_kind: string | null;
  workflow_yaml: string | null;
}

/** Builds the job_list payload: every job runs on agent2 with its resolved workflow. */
export function buildJobDispatch(project: Project | undefined, jobs: Job[]): DispatchJob[] {
  const dockerImage = project?.docker_image || DEFAULT_AGENT_IMAGE;
  return jobs.map((j) => {
    const type = j.type === 'test' ? 'test' : 'implementation';
    const workflow = resolveJobWorkflow(project, { type });
    if (!workflow) console.warn(`[dispatch] no workflow available for job ${j.id} (${type})`);
    return {
      id: j.id,
      title: j.title,
      description: j.description,
      retry_count: j.retry_count,
      type,
      docker_image: dockerImage,
      passed_tests: j.passed_tests || null,
      workflow_name: workflow?.name ?? null,
      workflow_kind: workflow?.kind ?? null,
      workflow_yaml: workflow?.yaml ?? null,
    };
  });
}
