import type { ReasoningOverrides } from './llm-endpoints';

export interface Project {
  id: number;
  name: string;
  has_password: boolean;
  port: number;
  repo_host: string;
  repo_url: string;
  has_repo_pat: boolean;
  docker_image: string;
  // NULL = use the system workflow of that kind.
  coder_workflow_id: number | null;
  tester_workflow_id: number | null;
  /** Legacy, inert (no longer editable). */
  backend: string;
  default_model: string;
  execution_model: string;
  blueprint_model: string;
  analyzer_model: string;
  chat_model: string;
  requirement_model: string;
  planning_model: string;
  review_model: string;
  documentation_model: string;
  /** Per-phase reasoning effort overrides (phase → effort); missing = model default. */
  reasoning_overrides: ReasoningOverrides;
  build_cmd: string | null;
  test_cmd: string | null;
  staging_branch: string;
  poll_interval: number;
  agent_max_timeout: number;
  /** Bound (seconds) for setup.sh / build / test commands in the agent container. */
  agent_cmd_timeout: number;
  max_parallel_jobs: number;
  max_retries: number;
  agent_max_retries: number;
  remove_deleted_containers: number;
  /** 1 = mount the host Docker socket into agent/tester containers. */
  allow_docker: number;
  status: 'stopped' | 'running' | 'paused';
  pid: number | null;
  created_at: string;
  updated_at: string;
}

/** Database/worker record. Never return directly to a browser. */
export interface InternalProject extends Omit<Project, 'has_repo_pat' | 'has_password' | 'reasoning_overrides'> {
  /** JSON object text as stored in the DB. */
  reasoning_overrides: string;
  repo_pat: string | null;
  password_hash: string | null;
}

export interface Job {
  id: number;
  project_id: number | null;
  depends_on: string | null;
  title: string;
  description: string | null;
  status: 'PENDING' | 'RUNNING' | 'COMPLETED' | 'FAILED' | 'STOPPED';
  type: 'implementation' | 'test';
  feature_id: number | null;
  container_id: string | null;
  vnc_host_port: number | null;
  branch: string | null;
  retry_count: number;
  stage: string | null;
  agent_attempt: number | null;
  agent_max_retries: number | null;
  started_at: string | null;
  runtime: number;
  created_at: string;
  updated_at: string;
  test_plan_markdown: string;
  implements_job_id: number | null;
  verdict?: string | null;
  summary?: string | null;
  passed_tests?: string | null;
}

export interface WsLogMessage {
  type: 'log';
  jobId: number;
  logType: 'info' | 'error' | 'status' | 'warn';
  message: string;
}

export interface WsJobUpdateMessage {
  type: 'job_update';
  jobId: number;
  status: string;
  stage?: string;
  agentAttempt?: number;
  agentMaxRetries?: number;
  startDateTime?: string;
  attempt?: number;
  maxAttempts?: number;
  retryCount?: number;
  vncHostPort?: number;
  passed_tests?: string | null;
  timestamp: string;
}

export type PlanEntryStatus = 'pending' | 'in_progress' | 'completed';
export type PlanEntryPriority = 'high' | 'medium' | 'low';

export interface JobStatusPlanEntry {
  content: string;
  status: PlanEntryStatus;
  priority: PlanEntryPriority;
}

export interface JobStatusUsage {
  used?: number;
  size?: number;
  totalTokens?: number;
  inputTokens?: number;
  outputTokens?: number;
  cachedReadTokens?: number;
  cachedWriteTokens?: number;
  cost?: { amount: number; currency: string };
}

export interface WsJobUsageUpdateMessage {
  type: 'job_usage_update';
  jobId: number;
  used?: number;
  size?: number;
  totalTokens?: number;
  inputTokens?: number;
  outputTokens?: number;
  cachedReadTokens?: number;
  cachedWriteTokens?: number;
  cost?: { amount: number; currency: string };
  timestamp: string;
}

export interface WsJobPlanUpdateMessage {
  type: 'job_plan_update';
  jobId: number;
  entries: JobStatusPlanEntry[];
  timestamp: string;
}

export interface JobStatus {
  jobId: number;
  startDateTime: string;
  stage: string;
  attempt: number;
  maxAttempts: number;
  agentAttempt?: number;
  agentMaxRetries?: number;
  usage?: JobStatusUsage;
  plan?: JobStatusPlanEntry[];
}

interface WsConnectedMessage {
  type: 'connected';
  timestamp: string;
}

export interface WsRepoCloneUpdateMessage {
  type: 'repo_clone_update';
  jobId: string;
  stage: 'cloning' | 'pulling' | 'checkout' | 'starting' | 'done';
  message?: string;
}

export interface WsRepoCloneCompleteMessage {
  type: 'repo_clone_complete';
  jobId: string;
  status: 'success' | 'error';
  error?: string;
  branch?: string;
}

export type WsMessage =
  | WsLogMessage
  | WsJobUpdateMessage
  | WsJobUsageUpdateMessage
  | WsJobPlanUpdateMessage
  | WsConnectedMessage
  | WsRepoCloneUpdateMessage
  | WsRepoCloneCompleteMessage;

export interface ProjectModels {
  default_model: string;
  execution_model: string;
  blueprint_model: string;
  analyzer_model: string;
  chat_model: string;
  requirement_model: string;
  planning_model: string;
  review_model: string;
  documentation_model: string;
}

export interface ProjectFormData {
  name: string;
  password: string;
  port: number;
  repo_host: string;
  repo_url: string;
  repo_pat: string;
  docker_image: string;
  coder_workflow_id: number | null;
  tester_workflow_id: number | null;
  default_model: string;
  execution_model: string;
  analyzer_model: string;
  chat_model: string;
  requirement_model: string;
  planning_model: string;
  blueprint_model: string;
  review_model: string;
  documentation_model: string;
  reasoning_overrides: ReasoningOverrides;
  build_cmd: string;
  test_cmd: string;
  staging_branch: string;
  poll_interval: number;
  agent_max_timeout: number;
  /** Bound (seconds) for setup.sh / build / test commands in the agent container. */
  agent_cmd_timeout: number;
  max_parallel_jobs: number;
  max_retries: number;
  agent_max_retries: number;
  remove_deleted_containers: boolean;
  allow_docker: boolean;
}

export interface ThemeColors {
  background: string;
  foreground: string;
  card: string;
  'card-foreground': string;
  popover: string;
  'popover-foreground': string;
  primary: string;
  'primary-foreground': string;
  secondary: string;
  'secondary-foreground': string;
  muted: string;
  'muted-foreground': string;
  accent: string;
  'accent-foreground': string;
  destructive: string;
  'destructive-foreground': string;
  border: string;
  input: string;
  ring: string;
  radius: string;
}

export interface ThemeDefinition {
  name: string;
  logo?: string;
  colors: ThemeColors;
}

export interface ThemeInfo {
  key: string;
  name: string;
}

export interface User {
  id: number;
  username: string;
  password_hash: string;
  role: 'admin' | 'user';
  enabled: boolean;
  password_reset_required: boolean;
  failed_attempts: number;
  last_failed_attempt: string | null;
  created_at: string;
  updated_at: string;
}

export interface Group {
  id: number;
  name: string;
  description: string | null;
  created_at: string;
  updated_at: string;
}

export interface GroupWithRelations extends Group {
  members: PublicUser[];
  projects: Project[];
}

export type PublicUser = Omit<User, 'password_hash'>;

export type ChatMode = 'plan' | 'requirement';

export interface ChatSession {
  id: number;
  mode: ChatMode;
  project_id: string;
  name: string;
  stage: string;
  sub_stage: string;
  sub_stage_pre_error: string;
  error_type?: string | null;
  running?: number;
  status?: string | null;
  created_at: string;
  updated_at: string;
}
export type WorkflowKind = 'coder' | 'tester';

export interface Workflow {
  id: number;
  name: string;
  kind: WorkflowKind;
  description: string | null;
  yaml: string;
  is_system: number;
  created_by: number | null;
  created_at: string;
  updated_at: string;
}

/** GET /api/workflows list entry (no yaml). */
export interface WorkflowSummary {
  id: number;
  name: string;
  kind: WorkflowKind;
  description: string | null;
  is_system: number;
  updated_at: string;
  used_by_projects: number;
}
