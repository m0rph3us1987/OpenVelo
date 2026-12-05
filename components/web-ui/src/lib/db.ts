import Database from 'better-sqlite3';
import path from 'path';
import fs from 'fs';
import type { InternalProject as Project, Job, User, Group, Workflow, WorkflowKind, WorkflowSummary } from './types';
import {
  DEFAULT_BASE_URLS, isReasoningEffort, normalizeReasoningOverrides,
  type EndpointAuth, type EndpointDialect, type EndpointKind, type ModelRef,
  type ReasoningEffort, type ReasoningOverrides, type ReasoningPhase,
} from './llm-endpoints';
import { parseWorkflowYaml, validateWorkflowStructure, isWorkflowKind, rewriteWorkflowName, WORKFLOW_NAME_RE } from './workflow-validate';

interface RawUser {
  id: number;
  username: string;
  password_hash: string;
  role: 'admin' | 'user';
  enabled: number;
  password_reset_required: number;
  failed_attempts: number;
  last_failed_attempt: string | null;
  created_at: string;
  updated_at: string;
}

function getDbPath(): string {
  const envPath = process.env.OPENVELO_DB_PATH || process.env.OLYMP_DB_PATH;
  if (envPath) {
    return path.resolve(envPath);
  }
  return path.join(process.cwd(), '..', '..', 'openvelo.sqlite');
}

export let _db: Database.Database | null = null;

export function getDb(): Database.Database {
  if (!_db) {
    _db = new Database(getDbPath());
    _db.pragma('journal_mode = WAL');
    _db.pragma('foreign_keys = ON');
  }
  return _db;
}

export function resetTestDb(testDb: Database.Database): void {
  _db = testDb;
}

export function closeDb(): void {
  if (_db) {
    _db.close();
    _db = null;
  }
}

export function migrateChatSessionsMode(db: Database.Database): void {
  const needsWiden = (() => {
    const row = db.prepare("SELECT sql FROM sqlite_master WHERE type='table' AND name='chat_sessions'").get() as { sql?: string } | undefined;
    return row?.sql ? row.sql.includes("'quick'") : false;
  })();

  const needsFkRebuild = db.prepare(`
    SELECT 1 AS hit FROM sqlite_master
    WHERE type = 'table'
      AND (sql LIKE '%chat_sessions__legacy%'
           OR sql LIKE '%__rebuild_fk%')
    LIMIT 1
  `).get() !== undefined;

  if (!needsWiden && !needsFkRebuild) return;

  db.exec(`PRAGMA foreign_keys = OFF`);
  try {
    db.transaction(() => {
      if (needsWiden) {
        db.exec(`ALTER TABLE chat_sessions RENAME TO chat_sessions__legacy`);
        db.exec(`
          CREATE TABLE chat_sessions (
            id INTEGER PRIMARY KEY AUTOINCREMENT,
            mode TEXT NOT NULL CHECK(mode IN ('plan', 'requirement')),
            project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
            name TEXT NOT NULL,
            stage TEXT NOT NULL DEFAULT 'init',
            sub_stage TEXT NOT NULL DEFAULT '',
            sub_stage_pre_error TEXT NOT NULL DEFAULT '',
            running INTEGER NOT NULL DEFAULT 0,
            error_type TEXT,
            created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
            updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
          );
          INSERT INTO chat_sessions (id, mode, project_id, name, stage, sub_stage,
                                      sub_stage_pre_error, running, error_type,
                                      created_at, updated_at)
            SELECT id, CASE WHEN mode IN ('quick', 'verify') THEN 'plan' ELSE mode END, project_id, name, stage, sub_stage,
                   sub_stage_pre_error, running, error_type,
                   created_at, updated_at
            FROM chat_sessions__legacy;
          DROP TABLE chat_sessions__legacy;
        `);
      }

      const childTables = db.prepare(`
        SELECT m.name AS tbl_name, m.sql AS tbl_sql
        FROM sqlite_master m
        WHERE m.type = 'table'
          AND m.name <> 'chat_sessions'
          AND m.name NOT LIKE 'sqlite_%'
          AND m.name NOT LIKE '%\\_\\_rebuild\\_fk' ESCAPE '\\'
          AND (m.sql LIKE '%chat_sessions__legacy%'
               OR m.sql LIKE '%__rebuild_fk%')
      `).all() as Array<{ tbl_name: string; tbl_sql: string }>;

      const rewrite = (sql: string): string => sql
        .replace(/REFERENCES\s+chat_sessions__legacy\s*\(/gi, 'REFERENCES chat_sessions(')
        .replace(/REFERENCES\s+"chat_sessions__legacy"\s*\(/gi, 'REFERENCES chat_sessions(')
        .replace(/("([^"]+)")__rebuild_fk/g, '$1')
        .replace(/((?:[A-Za-z_][A-Za-z0-9_]*))__rebuild_fk(?![\w])/g, '$1');

      // Phase 1: rename every child table to <name>__rebuild_fk. This breaks
      // FKs from siblings that point at these tables, but PRAGMA foreign_keys
      // is OFF so SQLite won't reject the renames.
      for (const { tbl_name } of childTables) {
        db.exec(`ALTER TABLE "${tbl_name}" RENAME TO "${tbl_name}__rebuild_fk"`);
      }

      // Phase 2: recreate every child table in FK-dependency order so a table
      // that points at another child table is created AFTER the table it points
      // at already exists with its canonical (non-__rebuild_fk) name. Tables
      // not in the rebuild set (e.g. projects, users) are considered
      // pre-existing; the renamed __rebuild_fk tables are NOT considered
      // pre-existing because their canonical name is in `remaining`.
      const allTableNames = (db.prepare(
        `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE '%\\_\\_rebuild\\_fk' ESCAPE '\\'`
      ).all() as Array<{ name: string }>).map(r => r.name);
      const remaining = new Set(childTables.map(c => c.tbl_name));
      const created = new Set<string>(allTableNames.filter(n => !remaining.has(n)));
      const sqlByTable = new Map(childTables.map(c => [c.tbl_name, c.tbl_sql]));

      // Extract the set of referenced (parent) table names from a CREATE TABLE
      // SQL string. Handles both unquoted and double-quoted identifiers, and
      // applies the same rewrite as Phase 2 so the dependency check sees the
      // post-rewrite canonical names (chat_sessions, plan_features, ...).
      const extractRefs = (sql: string): string[] => {
        const refs: string[] = [];
        const re = /REFERENCES\s+(?:"([^"]+)"|([A-Za-z_][A-Za-z0-9_]*))/gi;
        let m: RegExpExecArray | null;
        while ((m = re.exec(sql)) !== null) {
          let name = m[1] ?? m[2];
          if (name === 'chat_sessions__legacy') name = 'chat_sessions';
          if (name.endsWith('__rebuild_fk')) name = name.slice(0, -'__rebuild_fk'.length);
          refs.push(name);
        }
        return refs;
      };

      let safety = childTables.length * childTables.length + 1;
      while (remaining.size > 0 && safety-- > 0) {
        let progress = false;
        for (const tbl_name of [...remaining]) {
          const rawSql = sqlByTable.get(tbl_name)!;
          const refs = extractRefs(rawSql);
          if (refs.every(r => created.has(r))) {
            const rewrittenSql = rewrite(rawSql);
            db.exec(rewrittenSql);
            created.add(tbl_name);
            remaining.delete(tbl_name);
            progress = true;
          }
        }
        if (!progress) {
          throw new Error(`[db] migrateChatSessionsMode: cyclic or unresolvable FK dependencies among ${[...remaining].join(', ')}`);
        }
      }

      // Phase 3: copy data from each renamed old table into its new twin, then
      // drop the renamed old table. The new tables were created in dependency
      // order so every FK target is now a stable canonical name.
      for (const { tbl_name } of childTables) {
        const tempName = `${tbl_name}__rebuild_fk`;
        const cols = (db.prepare(`PRAGMA table_info("${tempName}")`).all() as Array<{ name: string }>)
          .map(c => `"${c.name}"`)
          .join(', ');
        db.exec(
          `INSERT INTO "${tbl_name}" (${cols}) SELECT ${cols} FROM "${tempName}"`
        );
        db.exec(`DROP TABLE "${tempName}"`);
      }
    })();
  } finally {
    db.exec(`PRAGMA foreign_keys = ON`);
  }

  const violations = db.prepare(`PRAGMA foreign_key_check`).all();
  if (violations.length > 0) {
    console.warn('[db] foreign_key_check violations after migration:', violations);
  }
}

/**
 * An earlier, incompatible workflows schema (no kind/is_system columns) would
 * survive CREATE TABLE IF NOT EXISTS; move it aside so the current one is created.
 */
function migrateLegacyWorkflowsTable(db: Database.Database): void {
  const cols = db.prepare(`PRAGMA table_info(workflows)`).all() as Array<{ name: string }>;
  if (cols.length === 0 || cols.some(c => c.name === 'kind')) return;
  const exists = (name: string) => !!db.prepare(`SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?`).get(name);
  let legacyName = 'workflows__legacy';
  for (let i = 2; exists(legacyName); i++) legacyName = `workflows__legacy${i}`;
  db.exec(`ALTER TABLE workflows RENAME TO "${legacyName}"`);
  console.warn(`[db] renamed incompatible legacy workflows table to ${legacyName}`);
}

export function initDb(): void {
  const db = getDb();
  migrateLegacyWorkflowsTable(db);
  db.exec(`
    CREATE TABLE IF NOT EXISTS projects (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      name TEXT NOT NULL UNIQUE,
      password_hash TEXT,
      port INTEGER NOT NULL,
      repo_host TEXT NOT NULL DEFAULT 'github',
      repo_url TEXT NOT NULL DEFAULT '',
      repo_pat TEXT,
      docker_image TEXT NOT NULL DEFAULT 'openvelo-agent2:linux',
      docker_image_tester TEXT NOT NULL DEFAULT 'openvelo-tester:linux',
      tester_uses_agent2 INTEGER NOT NULL DEFAULT 0,
      coder_workflow_id INTEGER,
      tester_workflow_id INTEGER,
      backend TEXT NOT NULL DEFAULT 'kilo',
      build_cmd TEXT,
      test_cmd TEXT,
      staging_branch TEXT NOT NULL DEFAULT 'staging',
      poll_interval INTEGER NOT NULL DEFAULT 60000,
      agent_max_timeout INTEGER NOT NULL DEFAULT 300,
      agent_cmd_timeout INTEGER NOT NULL DEFAULT 1800,
      max_parallel_jobs INTEGER NOT NULL DEFAULT 1,
      max_retries INTEGER NOT NULL DEFAULT 3,
      agent_max_retries INTEGER NOT NULL DEFAULT 3,
      remove_deleted_containers INTEGER NOT NULL DEFAULT 1,
      allow_docker INTEGER NOT NULL DEFAULT 0,
      status TEXT NOT NULL DEFAULT 'stopped',
      pid INTEGER,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
    );
    CREATE TABLE IF NOT EXISTS workflows (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      name TEXT NOT NULL UNIQUE,
      kind TEXT NOT NULL CHECK (kind IN ('coder', 'tester')),
      description TEXT,
      yaml TEXT NOT NULL,
      is_system INTEGER NOT NULL DEFAULT 0,
      created_by INTEGER,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
    );
    CREATE TABLE IF NOT EXISTS jobs (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      project_id INTEGER REFERENCES projects(id),
      depends_on TEXT,
      title TEXT,
      description TEXT,
      status TEXT,
      type TEXT NOT NULL DEFAULT 'implementation',
      feature_id INTEGER REFERENCES plan_features(id),
      container_id TEXT,
      vnc_host_port INTEGER,
      branch TEXT,
      retry_count INTEGER NOT NULL DEFAULT 0,
      started_at DATETIME,
      stage TEXT,
      agent_attempt INTEGER,
      agent_max_retries INTEGER,
      runtime INTEGER DEFAULT 0,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
    );
    CREATE TABLE IF NOT EXISTS ui_settings (
      key TEXT PRIMARY KEY,
      value TEXT NOT NULL
    );
    INSERT OR IGNORE INTO ui_settings (key, value) VALUES ('theme', 'dark');
    INSERT OR IGNORE INTO ui_settings (key, value) VALUES ('app_title', 'OpenVelo');
    INSERT OR IGNORE INTO ui_settings (key, value) VALUES ('debug_sse_console', 'false');
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS users (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      username TEXT NOT NULL UNIQUE COLLATE NOCASE,
      password_hash TEXT NOT NULL,
      role TEXT NOT NULL,
      enabled INTEGER NOT NULL DEFAULT 1,
      password_reset_required INTEGER NOT NULL DEFAULT 0,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
    );
    CREATE TABLE IF NOT EXISTS groups (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      name TEXT NOT NULL UNIQUE,
      description TEXT,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
    );
    CREATE TABLE IF NOT EXISTS group_members (
      group_id INTEGER REFERENCES groups(id) ON DELETE CASCADE,
      user_id INTEGER REFERENCES users(id) ON DELETE CASCADE,
      PRIMARY KEY (group_id, user_id)
    );
    CREATE TABLE IF NOT EXISTS group_projects (
      group_id INTEGER REFERENCES groups(id) ON DELETE CASCADE,
      project_id INTEGER REFERENCES projects(id) ON DELETE CASCADE,
      PRIMARY KEY (group_id, project_id)
    );
    DELETE FROM ui_settings WHERE key = 'password';
    INSERT OR IGNORE INTO ui_settings (key, value) VALUES ('security_enabled', 'false');
  `);

  // The legacy providers/models tables (models_url / `kilo models` discovery)
  // were replaced by llm_endpoints/llm_models; their data is dropped.
  db.exec(`DROP TABLE IF EXISTS models; DROP TABLE IF EXISTS providers;`);

  // LLM endpoints configured in Settings → LLM Endpoints. `api_key` and
  // `entra_client_secret` are write-only from the browser's point of view
  // (see sanitizeLlmEndpoint).
  db.exec(`
    CREATE TABLE IF NOT EXISTS llm_endpoints (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      name TEXT NOT NULL UNIQUE COLLATE NOCASE,
      kind TEXT NOT NULL CHECK (kind IN ('openai_compat', 'anthropic', 'azure_openai', 'azure_foundry', 'anthropic_foundry', 'github_copilot')),
      dialect TEXT NOT NULL CHECK (dialect IN ('openai_chat', 'openai_responses', 'anthropic')),
      base_url TEXT NOT NULL DEFAULT '',
      api_version TEXT NOT NULL DEFAULT '',
      auth TEXT NOT NULL DEFAULT 'api_key' CHECK (auth IN ('api_key', 'none', 'entra')),
      api_key TEXT NOT NULL DEFAULT '',
      api_key_name TEXT NOT NULL DEFAULT '',
      entra_tenant_id TEXT NOT NULL DEFAULT '',
      entra_client_id TEXT NOT NULL DEFAULT '',
      entra_client_secret TEXT NOT NULL DEFAULT '',
      entra_scope TEXT NOT NULL DEFAULT '',
      enabled INTEGER NOT NULL DEFAULT 1,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
    );
    CREATE TABLE IF NOT EXISTS llm_models (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      endpoint_id INTEGER NOT NULL REFERENCES llm_endpoints(id) ON DELETE CASCADE,
      model_id TEXT NOT NULL,
      display_name TEXT NOT NULL DEFAULT '',
      dialect TEXT NOT NULL DEFAULT '' CHECK (dialect IN ('', 'openai_chat', 'openai_responses', 'anthropic')),
      context_tokens INTEGER NOT NULL CHECK (context_tokens >= 2048),
      max_output_tokens INTEGER,
      supports_reasoning INTEGER NOT NULL DEFAULT 0,
      reasoning_effort TEXT NOT NULL DEFAULT '' CHECK (reasoning_effort IN ('', 'none', 'minimal', 'low', 'medium', 'high')),
      enabled INTEGER NOT NULL DEFAULT 1,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      UNIQUE(endpoint_id, model_id)
    );
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS chat_sessions (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      mode TEXT NOT NULL CHECK(mode IN ('plan', 'requirement')),
      project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
      name TEXT NOT NULL,
      stage TEXT NOT NULL DEFAULT 'init',
      sub_stage TEXT NOT NULL DEFAULT '',
      sub_stage_pre_error TEXT NOT NULL DEFAULT '',
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
    )
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS chat_messages (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
      chat_id INTEGER NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
      stage TEXT NOT NULL DEFAULT 'collecting',
      role TEXT NOT NULL CHECK(role IN ('user', 'system')),
      message TEXT NOT NULL,
      ready_for_next_stage INTEGER NOT NULL DEFAULT 0,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP
    )
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS chat_message_options (
      id INTEGER PRIMARY KEY,
      message_id INTEGER NOT NULL UNIQUE,
      options_json TEXT NOT NULL,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP
    )
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS domains (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      chat_id INTEGER NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
      name TEXT NOT NULL,
      description TEXT NOT NULL,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP
    )
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS domain_questions (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      domain_id INTEGER NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
      topic TEXT NOT NULL,
      question TEXT NOT NULL,
      options_json TEXT NOT NULL,
      recommended_index INTEGER,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP
    )
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS domain_answers (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      chat_id INTEGER NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
      question_id INTEGER NOT NULL REFERENCES domain_questions(id) ON DELETE CASCADE,
      selected_option INTEGER,
      custom_answer TEXT,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      UNIQUE(chat_id, question_id)
    )
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS requirement_outline (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      chat_id INTEGER NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
      section_index INTEGER NOT NULL,
      title TEXT NOT NULL,
      scope TEXT NOT NULL,
      status TEXT NOT NULL DEFAULT 'pending',
      logs TEXT NOT NULL DEFAULT '',
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      UNIQUE(chat_id, section_index)
    )
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS requirement_section (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      chat_id INTEGER NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
      outline_id INTEGER NOT NULL REFERENCES requirement_outline(id) ON DELETE CASCADE,
      content TEXT NOT NULL,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      UNIQUE(outline_id, chat_id)
    )
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS plan_epics (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      chat_id INTEGER NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
      epic_index INTEGER NOT NULL,
      title TEXT NOT NULL,
      description TEXT NOT NULL,
      content TEXT NOT NULL,
      build_cmd TEXT NOT NULL DEFAULT '',
      test_cmd TEXT NOT NULL DEFAULT '',
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      UNIQUE(chat_id, epic_index)
    )
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS plan_features (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      chat_id INTEGER NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
      epic_id INTEGER NOT NULL REFERENCES plan_epics(id) ON DELETE CASCADE,
      feature_index INTEGER NOT NULL,
      title TEXT NOT NULL,
      description TEXT NOT NULL,
      content TEXT NOT NULL,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      UNIQUE(chat_id, epic_id, feature_index)
    )
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS plan_stories (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      chat_id INTEGER NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
      feature_id INTEGER NOT NULL REFERENCES plan_features(id) ON DELETE CASCADE,
      story_index INTEGER NOT NULL,
      title TEXT NOT NULL,
      description TEXT NOT NULL,
      acceptance_criteria TEXT NOT NULL,
      depends_on TEXT NOT NULL DEFAULT '[]',
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      UNIQUE(chat_id, feature_id, story_index)
    )
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS plan_blocks (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      chat_id INTEGER NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
      block_index INTEGER NOT NULL,
      title TEXT NOT NULL,
      description TEXT NOT NULL,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      UNIQUE(chat_id, block_index)
    )
  `);

  db.exec(`
    CREATE TABLE IF NOT EXISTS plan_jobs (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      chat_id INTEGER NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
      job_index INTEGER NOT NULL,
      title TEXT NOT NULL,
      description TEXT NOT NULL,
      requirement_line_mapping TEXT NOT NULL,
      content TEXT,
      build_cmd TEXT NOT NULL DEFAULT '',
      test_cmd TEXT NOT NULL DEFAULT '',
      status TEXT NOT NULL DEFAULT 'pending',
      logs TEXT NOT NULL DEFAULT '',
      block_id INTEGER REFERENCES plan_blocks(id) ON DELETE SET NULL,
      block_sequence INTEGER DEFAULT 0,
      created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
      UNIQUE(chat_id, job_index)
    )
  `);

  const migrations = [
    `ALTER TABLE projects DROP COLUMN opencode_api_key`,
    `ALTER TABLE projects ADD COLUMN default_model TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE projects ADD COLUMN execution_model TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE projects ADD COLUMN analyzer_model TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE projects ADD COLUMN chat_model TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE projects ADD COLUMN requirement_model TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE projects ADD COLUMN planning_model TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE projects DROP COLUMN backend_model`,
    `ALTER TABLE jobs ADD COLUMN runtime INTEGER DEFAULT 0`,
    `ALTER TABLE users ADD COLUMN failed_attempts INTEGER NOT NULL DEFAULT 0`,
    `ALTER TABLE users ADD COLUMN last_failed_attempt DATETIME`,
    `ALTER TABLE chat_sessions ADD COLUMN running INTEGER NOT NULL DEFAULT 0`,
    `ALTER TABLE chat_sessions ADD COLUMN sub_stage_pre_error TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE chat_messages ADD COLUMN ready_for_next_stage INTEGER NOT NULL DEFAULT 0`,
    `ALTER TABLE domains DROP COLUMN key_topics_json`,
    `ALTER TABLE chat_sessions ADD COLUMN error_type TEXT`,
    `ALTER TABLE projects ADD COLUMN remove_deleted_containers INTEGER NOT NULL DEFAULT 1`,
    `ALTER TABLE projects ADD COLUMN blueprint_model TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE projects ADD COLUMN review_model TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE projects ADD COLUMN documentation_model TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE jobs ADD COLUMN feature_id INTEGER`,
    `ALTER TABLE requirement_outline ADD COLUMN status TEXT NOT NULL DEFAULT 'pending'`,
    `ALTER TABLE requirement_outline ADD COLUMN logs TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE plan_jobs ADD COLUMN status TEXT NOT NULL DEFAULT 'pending'`,
    `ALTER TABLE plan_jobs ADD COLUMN logs TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE jobs DROP COLUMN acceptance_criteria`,
    `CREATE TABLE IF NOT EXISTS plan_blocks (id INTEGER PRIMARY KEY AUTOINCREMENT, chat_id INTEGER NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE, block_index INTEGER NOT NULL, title TEXT NOT NULL, description TEXT NOT NULL, created_at DATETIME DEFAULT CURRENT_TIMESTAMP, UNIQUE(chat_id, block_index))`,
    `ALTER TABLE plan_jobs ADD COLUMN block_id INTEGER REFERENCES plan_blocks(id) ON DELETE SET NULL`,
    `ALTER TABLE plan_jobs ADD COLUMN block_sequence INTEGER DEFAULT 0`,
    `ALTER TABLE projects ADD COLUMN docker_image_tester TEXT NOT NULL DEFAULT 'openvelo-tester:linux'`,
    `ALTER TABLE projects ADD COLUMN tester_uses_agent2 INTEGER NOT NULL DEFAULT 0`,
    `ALTER TABLE jobs ADD COLUMN type TEXT NOT NULL DEFAULT 'implementation'`,
    `ALTER TABLE jobs ADD COLUMN vnc_host_port INTEGER`,
    `ALTER TABLE jobs ADD COLUMN test_plan_markdown TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE jobs ADD COLUMN implements_job_id INTEGER`,
    `ALTER TABLE plan_jobs ADD COLUMN test_plan_markdown TEXT NOT NULL DEFAULT ''`,
    `ALTER TABLE plan_jobs ADD COLUMN implements_job_id INTEGER`,
    `ALTER TABLE jobs ADD COLUMN verdict TEXT`,
    `ALTER TABLE jobs ADD COLUMN summary TEXT`,
    `ALTER TABLE jobs ADD COLUMN passed_tests TEXT`,
    `ALTER TABLE plan_jobs ADD COLUMN depends_on TEXT NOT NULL DEFAULT '[]'`,
    // Workflow selection per project; NULL = system workflow of that kind.
    `ALTER TABLE projects ADD COLUMN coder_workflow_id INTEGER`,
    `ALTER TABLE projects ADD COLUMN tester_workflow_id INTEGER`,
    // JSON object phase → reasoning effort (see REASONING_PHASES).
    `ALTER TABLE projects ADD COLUMN reasoning_overrides TEXT NOT NULL DEFAULT '{}'`,
    `ALTER TABLE llm_models ADD COLUMN dialect TEXT NOT NULL DEFAULT '' CHECK (dialect IN ('', 'openai_chat', 'openai_responses', 'anthropic'))`,
    `ALTER TABLE projects ADD COLUMN allow_docker INTEGER NOT NULL DEFAULT 0`,
    // Bound for setup.sh / build / test commands (AGENT_CMD_TIMEOUT in the
    // agent container). The agent's own default is 300s; projects with a slow
    // build raise it here.
    `ALTER TABLE projects ADD COLUMN agent_cmd_timeout INTEGER NOT NULL DEFAULT 1800`,
  ];
  for (const sql of migrations) {
    try { db.exec(sql); } catch { /* ignore */ }
  }
  try {
    db.exec(`UPDATE jobs SET depends_on = json_array(depends_on) WHERE depends_on IS NOT NULL AND depends_on NOT LIKE '[%'`);
  } catch { /* ignore */ }
  try {
    db.exec(`
      UPDATE llm_models
      SET dialect = 'openai_responses'
      WHERE (dialect IS NULL OR dialect = '') AND (
        model_id LIKE 'gpt-5%' OR model_id LIKE 'gpt-6%' OR model_id LIKE 'o1%' OR model_id LIKE 'o3%'
      ) AND endpoint_id IN (SELECT id FROM llm_endpoints WHERE kind = 'github_copilot')
    `);
  } catch { /* ignore */ }
  // All jobs run on agent2; the legacy agent image cannot run them anymore.
  try {
    db.exec(`UPDATE projects SET docker_image = '${DEFAULT_AGENT_IMAGE}' WHERE docker_image IN ('openvelo-agent:linux', '')`);
  } catch { /* ignore */ }

  try {
    migrateChatSessionsMode(db);
  } catch (err) {
    console.warn('[db] migrateChatSessionsMode failed (will retry on next start):', err);
  }
}

export function getAllProjects(): Project[] {
  const db = getDb();
  return db.prepare('SELECT * FROM projects ORDER BY created_at DESC').all() as Project[];
}

export function getProject(id: number): Project | undefined {
  const db = getDb();
  return db.prepare('SELECT * FROM projects WHERE id = ?').get(id) as Project | undefined;
}

export function getProjectByName(name: string): Project | undefined {
  const db = getDb();
  return db.prepare('SELECT * FROM projects WHERE name = ? COLLATE NOCASE').get(name) as Project | undefined;
}

export const DEFAULT_AGENT_IMAGE = 'openvelo-agent2:linux';

export type CreateProjectInput = Omit<Project, 'id' | 'created_at' | 'updated_at' | 'coder_workflow_id' | 'tester_workflow_id' | 'backend' | 'reasoning_overrides' | 'allow_docker'>
  & Partial<Pick<Project, 'coder_workflow_id' | 'tester_workflow_id' | 'backend' | 'allow_docker'>>
  & { reasoning_overrides?: ReasoningOverrides | string };

export function createProject(data: CreateProjectInput): Project {
  const db = getDb();
  const { coder_workflow_id, tester_workflow_id, backend, ...fields } = data;
  const result = db.prepare(`
    INSERT INTO projects (name, password_hash, port,
      repo_host, repo_url, repo_pat, docker_image,
      default_model, execution_model, blueprint_model, analyzer_model, chat_model, requirement_model, planning_model, review_model, documentation_model, reasoning_overrides,
      build_cmd, test_cmd, staging_branch, poll_interval, agent_max_timeout, agent_cmd_timeout, max_parallel_jobs, max_retries, agent_max_retries, remove_deleted_containers, allow_docker,
      status, pid)
    VALUES (@name, @password_hash, @port,
      @repo_host, @repo_url, @repo_pat, @docker_image,
      @default_model, @execution_model, @blueprint_model, @analyzer_model, @chat_model, @requirement_model, @planning_model, @review_model, @documentation_model, @reasoning_overrides,
      @build_cmd, @test_cmd, @staging_branch, @poll_interval, @agent_max_timeout, @agent_cmd_timeout, @max_parallel_jobs, @max_retries, @agent_max_retries, @remove_deleted_containers, @allow_docker,
      @status, @pid)
  `).run({
    ...fields,
    docker_image: fields.docker_image || DEFAULT_AGENT_IMAGE,
    allow_docker: fields.allow_docker ? 1 : 0,
    // Defaults for the call sites that do not set them (the column defaults
    // only apply when the column is omitted from the INSERT).
    agent_max_timeout: fields.agent_max_timeout ?? 300,
    agent_cmd_timeout: fields.agent_cmd_timeout ?? 1800,
    reasoning_overrides: JSON.stringify(normalizeReasoningOverrides(fields.reasoning_overrides)),
  });
  const id = result.lastInsertRowid as number;
  // Only touch the workflow columns when set, so schemas without them still work.
  if (coder_workflow_id != null || tester_workflow_id != null) {
    updateProject(id, { coder_workflow_id: coder_workflow_id ?? null, tester_workflow_id: tester_workflow_id ?? null });
  }
  if (backend) updateProject(id, { backend });
  return getProject(id)!;
}

export function updateProject(id: number, data: Partial<Omit<Project, 'id' | 'created_at'>>): Project | undefined {
  const db = getDb();
  const fields = Object.keys(data)
    .map((k) => `${k} = @${k}`)
    .join(', ');
  if (!fields) return getProject(id);
  db.prepare(`UPDATE projects SET ${fields}, updated_at = CURRENT_TIMESTAMP WHERE id = @id`).run({
    ...data,
    id,
  });
  return getProject(id);
}

export function deleteProject(id: number): void {
  const db = getDb();
  db.prepare('DELETE FROM jobs WHERE project_id = ?').run(id);
  db.prepare('DELETE FROM projects WHERE id = ?').run(id);
}

export function getJobsByProject(projectId: number): Job[] {
  const db = getDb();
  return db
    .prepare(`
      SELECT * FROM jobs WHERE project_id = ?
      ORDER BY
        CASE status
          WHEN 'RUNNING'   THEN 0
          WHEN 'PENDING'   THEN 1
          WHEN 'FAILED'    THEN 2
          WHEN 'COMPLETED' THEN 3
          ELSE 4
        END ASC,
        CASE WHEN status = 'COMPLETED' THEN created_at END ASC,
        created_at DESC
    `)
    .all(projectId) as Job[];
}

export function getJob(jobId: number): Job | undefined {
  const db = getDb();
  return db.prepare('SELECT * FROM jobs WHERE id = ?').get(jobId) as Job | undefined;
}

export function updateJob(jobId: number, data: Partial<Omit<Job, 'id' | 'created_at' | 'updated_at'>>): Job | undefined {
  const db = getDb();
  const fields = Object.keys(data)
    .map((k) => `${k} = @${k}`)
    .join(', ');
  if (!fields) return getJob(jobId);
  db.prepare(`UPDATE jobs SET ${fields}, updated_at = CURRENT_TIMESTAMP WHERE id = @id`).run({
    ...data,
    id: jobId,
  });
  return getJob(jobId);
}

export function resetJob(jobId: number, keepPassedTests = false): void {
  const db = getDb();
  if (keepPassedTests) {
    db.prepare(
      "UPDATE jobs SET status = 'PENDING', stage = NULL, agent_attempt = NULL, agent_max_retries = NULL, container_id = NULL, vnc_host_port = NULL, retry_count = 0, verdict = NULL, summary = NULL, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
    ).run(jobId);
  } else {
    db.prepare(
      "UPDATE jobs SET status = 'PENDING', stage = NULL, agent_attempt = NULL, agent_max_retries = NULL, container_id = NULL, vnc_host_port = NULL, retry_count = 0, verdict = NULL, summary = NULL, passed_tests = NULL, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
    ).run(jobId);
  }
}

export type JobStatus = 'PENDING' | 'RUNNING' | 'COMPLETED' | 'FAILED' | 'STOPPED';

export function setJobStatus(jobId: number, status: JobStatus, keepPassedTests = true): void {
  const db = getDb();
  if (status === 'PENDING') {
    if (keepPassedTests) {
      db.prepare('UPDATE jobs SET status = ?, started_at = NULL, verdict = NULL, summary = NULL, updated_at = CURRENT_TIMESTAMP WHERE id = ?').run(status, jobId);
    } else {
      db.prepare('UPDATE jobs SET status = ?, started_at = NULL, verdict = NULL, summary = NULL, passed_tests = NULL, updated_at = CURRENT_TIMESTAMP WHERE id = ?').run(status, jobId);
    }
  } else {
    db.prepare('UPDATE jobs SET status = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?').run(status, jobId);
  }
}

export function setJobStarted(jobId: number): void {
  const db = getDb();
  db.prepare(
    "UPDATE jobs SET status = 'RUNNING', started_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
  ).run(jobId);
}

export function deleteJobByAdoId(projectId: number, adoId: string): void {
  const db = getDb();
  const deletedJobs = db.prepare('SELECT id FROM jobs WHERE project_id = ? AND ado_id = ?').all(projectId, adoId) as { id: number }[];
  db.prepare('DELETE FROM jobs WHERE project_id = ? AND ado_id = ?').run(projectId, adoId);
  const deletedIds = deletedJobs.map(j => j.id);
  if (deletedIds.length > 0) {
    removeDependenciesOnJobs(projectId, deletedIds);
  }
}

export function deleteJobs(projectId: number, jobIds: number[]): void {
  const db = getDb();
  const CHUNK_SIZE = 900;
  for (let i = 0; i < jobIds.length; i += CHUNK_SIZE) {
    const chunk = jobIds.slice(i, i + CHUNK_SIZE);
    const placeholders = chunk.map(() => '?').join(', ');
    db.prepare(`DELETE FROM jobs WHERE project_id = ? AND id IN (${placeholders})`).run(projectId, ...chunk);
  }
  if (jobIds.length > 0) {
    removeDependenciesOnJobs(projectId, jobIds);
  }
}

function removeDependenciesOnJobs(projectId: number, deletedJobIds: number[]): void {
  const db = getDb();
  const deletedSet = new Set(deletedJobIds.map(id => String(id)));
  const jobs = db.prepare('SELECT id, depends_on FROM jobs WHERE project_id = ?').all(projectId) as { id: number; depends_on: string | null }[];

  for (const job of jobs) {
    if (!job.depends_on) continue;
    let deps: string[] = [];
    try {
      const parsed = JSON.parse(job.depends_on);
      if (Array.isArray(parsed)) {
        deps = parsed.map(d => String(d));
      } else {
        deps = [String(parsed)];
      }
    } catch {
      deps = [String(job.depends_on)];
    }

    const newDeps = deps.filter(d => !deletedSet.has(d));
    if (newDeps.length !== deps.length) {
      db.prepare('UPDATE jobs SET depends_on = ? WHERE id = ?').run(JSON.stringify(newDeps), job.id);
    }
  }
}

export function deleteJobsByProject(projectId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM jobs WHERE project_id = ?').run(projectId);
}

export function markProjectPaused(id: number): void {
  const db = getDb();
  db.prepare(
    "UPDATE projects SET status = 'paused', updated_at = CURRENT_TIMESTAMP WHERE id = ?"
  ).run(id);
}

export function markProjectStopped(id: number): void {
  const db = getDb();
  db.prepare(
    "UPDATE projects SET status = 'stopped', pid = NULL, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
  ).run(id);
}

export function markProjectRunning(id: number, pid: number): void {
  const db = getDb();
  db.prepare(
    "UPDATE projects SET status = 'running', pid = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
  ).run(pid, id);
}

export function getNextAvailablePort(): number {
  const db = getDb();
  const row = db.prepare('SELECT MAX(port) as max_port FROM projects').get() as { max_port: number | null };
  return (row.max_port ?? 3000) + 1;
}

export function isPortInUse(port: number, excludeId?: number): boolean {
  const db = getDb();
  if (excludeId) {
    const row = db.prepare('SELECT id FROM projects WHERE port = ? AND id != ?').get(port, excludeId);
    return !!row;
  }
  const row = db.prepare('SELECT id FROM projects WHERE port = ?').get(port);
  return !!row;
}

export function insertLocalJob(projectId: number, input: {
  title: string;
  description?: string | unknown | null;
  dependsOn?: string[] | null;
  featureId?: number | null;
  feature_id?: number | null;
  type?: 'implementation' | 'test';
  test_plan_markdown?: string;
  implements_job_id?: number | null;
}): Job {
  const db = getDb();

  const title = typeof input.title === 'string' ? input.title : JSON.stringify(input.title);
  const description = Array.isArray(input.description) ? input.description.join('\n')
    : (typeof input.description === 'object' && input.description !== null ? JSON.stringify(input.description) : input.description ?? null);

  const predecessorJson = input.dependsOn && input.dependsOn.length > 0
    ? JSON.stringify(input.dependsOn)
    : null;

  const featureId = input.featureId ?? input.feature_id ?? null;
  const jobType = input.type === 'test' ? 'test' : 'implementation';
  const testPlanMarkdown = input.test_plan_markdown ?? '';
  const implementsJobId = input.implements_job_id ?? null;

  const result = db.prepare(`
    INSERT INTO jobs (project_id, title, description, depends_on, status, feature_id, type, test_plan_markdown, implements_job_id)
    VALUES (@projectId, @title, @description, @predecessorJson, 'PENDING', @featureId, @jobType, @testPlanMarkdown, @implementsJobId)
  `).run({
    projectId,
    title,
    description,
    predecessorJson,
    featureId,
    jobType,
    testPlanMarkdown,
    implementsJobId,
  });

  const rowId = result.lastInsertRowid as number;
  return getJob(rowId)!;
}

export function getRunningJobsByProject(projectId: number): Job[] {
  const db = getDb();
  return db.prepare("SELECT * FROM jobs WHERE project_id = ? AND status = 'RUNNING'").all(projectId) as Job[];
}

export function resetAllRunningJobs(): number {
  const db = getDb();
  const result = db.prepare(
    "UPDATE jobs SET status = 'PENDING', container_id = NULL, updated_at = CURRENT_TIMESTAMP WHERE status = 'RUNNING'"
  ).run();
  return result.changes;
}

export function resetAllRunningChatSessions(): number {
  const db = getDb();
  const result = db.prepare(
    "UPDATE chat_sessions SET running = 0, updated_at = CURRENT_TIMESTAMP WHERE running = 1"
  ).run();
  return result.changes;
}

export function getPendingJobsByProject(projectId: number): Job[] {
  const db = getDb();
  return db.prepare("SELECT * FROM jobs WHERE project_id = ? AND status = 'PENDING' ORDER BY id ASC").all(projectId) as Job[];
}

export function updateJobRunning(jobId: number, containerId: string, startedAt?: string, vncHostPort?: number): void {
  const db = getDb();
  // Only set vnc_host_port on the first RUNNING transition — a later
  // retry's port differs from the previous one and we want the *current*
  // attempt's port to win.
  if (startedAt) {
    if (vncHostPort && vncHostPort > 0) {
      db.prepare(
        "UPDATE jobs SET status = 'RUNNING', container_id = ?, vnc_host_port = ?, started_at = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
      ).run(containerId, vncHostPort, startedAt, jobId);
    } else {
      db.prepare(
        "UPDATE jobs SET status = 'RUNNING', container_id = ?, started_at = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
      ).run(containerId, startedAt, jobId);
    }
  } else {
    if (vncHostPort && vncHostPort > 0) {
      db.prepare(
        "UPDATE jobs SET status = 'RUNNING', container_id = ?, vnc_host_port = ?, started_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
      ).run(containerId, vncHostPort, jobId);
    } else {
      db.prepare(
        "UPDATE jobs SET status = 'RUNNING', container_id = ?, started_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
      ).run(containerId, jobId);
    }
  }
}

export function updateJobCompleted(jobId: number, branch?: string | null, runtime?: number): void {
  const db = getDb();
  db.prepare(
    "UPDATE jobs SET status = 'COMPLETED', branch = ?, runtime = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
  ).run(branch ?? null, runtime ?? 0, jobId);
}

export function updateJobFailed(jobId: number, runtime?: number): void {
  const db = getDb();
  db.prepare(
    "UPDATE jobs SET status = 'FAILED', runtime = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
  ).run(runtime ?? 0, jobId);
}

export function updateJobStopped(jobId: number, runtime?: number): void {
  const db = getDb();
  db.prepare(
    "UPDATE jobs SET status = 'STOPPED', runtime = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
  ).run(runtime ?? 0, jobId);
}

export function updateJobStage(jobId: number, stage: string, agentAttempt?: number | null, agentMaxRetries?: number | null): void {
  const db = getDb();
  db.prepare(
    "UPDATE jobs SET stage = ?, agent_attempt = ?, agent_max_retries = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
  ).run(stage, agentAttempt ?? null, agentMaxRetries ?? null, jobId);
}

export function updateJobContainerId(jobId: number, containerId: string | null): void {
  const db = getDb();
  db.prepare("UPDATE jobs SET container_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?").run(containerId, jobId);
}

export function incrementJobRetry(jobId: number): number {
  const db = getDb();
  db.prepare(
    "UPDATE jobs SET retry_count = retry_count + 1, status = 'PENDING', updated_at = CURRENT_TIMESTAMP WHERE id = ?"
  ).run(jobId);
  const row = db.prepare("SELECT retry_count FROM jobs WHERE id = ?").get(jobId) as { retry_count: number } | undefined;
  return row?.retry_count ?? 0;
}

export function updateJobPending(jobId: number): void {
  const db = getDb();
  db.prepare(
    "UPDATE jobs SET status = 'PENDING', container_id = NULL, updated_at = CURRENT_TIMESTAMP WHERE id = ?"
  ).run(jobId);
}

export function setJobsRunning(jobIds: number[]): void {
  if (jobIds.length === 0) return;
  const db = getDb();
  const placeholders = jobIds.map(() => '?').join(',');
  db.prepare(
    `UPDATE jobs SET status = 'RUNNING', updated_at = CURRENT_TIMESTAMP WHERE id IN (${placeholders})`
  ).run(...jobIds);
}

export function getNextRunnableJobs(projectId: number, count: number): Job[] {
  const db = getDb();
  const pendingJobs = db.prepare(
    "SELECT * FROM jobs WHERE project_id = ? AND status = 'PENDING' ORDER BY id ASC"
  ).all(projectId) as Job[];

  const allJobs = db.prepare(
    "SELECT * FROM jobs WHERE project_id = ?"
  ).all(projectId) as Job[];

  const jobMap = new Map<string, Job>();
  for (const job of allJobs) {
    jobMap.set(String(job.id), job);
  }

  const runnable: Job[] = [];
  for (const job of pendingJobs) {
    if (runnable.length >= count) break;

    if (!job.depends_on) {
      runnable.push(job);
      continue;
    }

    let predecessorIds: string[];
    try {
      predecessorIds = JSON.parse(job.depends_on);
    } catch {
      predecessorIds = [job.depends_on];
    }

    let blocked = false;
    for (const predId of predecessorIds) {
      const predJob = jobMap.get(String(predId));
      if (!predJob || predJob.status !== 'COMPLETED') {
        blocked = true;
        break;
      }
    }

    if (!blocked) {
      runnable.push(job);
    }
  }

  return runnable;
}

export function getUiSetting(key: string): string | undefined {
  const db = getDb();
  const row = db.prepare('SELECT value FROM ui_settings WHERE key = ?').get(key) as { value: string } | undefined;
  return row?.value;
}

export function setUiSetting(key: string, value: string): void {
  const db = getDb();
  db.prepare('INSERT OR REPLACE INTO ui_settings (key, value) VALUES (?, ?)').run(key, value);
}

// --- LLM endpoints & models ---

export interface LlmEndpoint {
  id: number;
  name: string;
  kind: EndpointKind;
  dialect: EndpointDialect;
  base_url: string;
  api_version: string;
  auth: EndpointAuth;
  api_key: string;
  /** Header carrying the key; '' = the kind's default header. */
  api_key_name: string;
  entra_tenant_id: string;
  entra_client_id: string;
  entra_client_secret: string;
  entra_scope: string;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface LlmModel {
  id: number;
  endpoint_id: number;
  model_id: string;
  display_name: string;
  dialect: EndpointDialect | '';
  context_tokens: number;
  max_output_tokens: number | null;
  supports_reasoning: boolean;
  /** Default effort of this model; '' = not set (omitted in requests). */
  reasoning_effort: ReasoningEffort;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export type LlmEndpointInput = Partial<Omit<LlmEndpoint, 'id' | 'created_at' | 'updated_at'>>;
export type LlmModelInput = Partial<Omit<LlmModel, 'id' | 'endpoint_id' | 'created_at' | 'updated_at'>>;

const ENDPOINT_FIELDS = [
  'name', 'kind', 'dialect', 'base_url', 'api_version', 'auth', 'api_key', 'api_key_name',
  'entra_tenant_id', 'entra_client_id', 'entra_client_secret', 'entra_scope', 'enabled',
] as const;
const MODEL_FIELDS = ['model_id', 'display_name', 'dialect', 'context_tokens', 'max_output_tokens', 'supports_reasoning', 'reasoning_effort', 'enabled'] as const;

type Row = Record<string, unknown>;

function mapEndpoint(row: Row | undefined): LlmEndpoint | undefined {
  return row ? { ...(row as unknown as LlmEndpoint), enabled: row.enabled === 1 } : undefined;
}

function mapModel(row: Row | undefined): LlmModel | undefined {
  return row
    ? {
        ...(row as unknown as LlmModel),
        dialect: (row.dialect as EndpointDialect) ?? '',
        supports_reasoning: row.supports_reasoning === 1,
        enabled: row.enabled === 1,
      }
    : undefined;
}

function toSqlValue(value: unknown): unknown {
  return typeof value === 'boolean' ? (value ? 1 : 0) : value;
}

export function listLlmEndpoints(): LlmEndpoint[] {
  return (getDb().prepare('SELECT * FROM llm_endpoints ORDER BY name COLLATE NOCASE ASC').all() as Row[]).map((r) => mapEndpoint(r)!);
}

export function getLlmEndpoint(id: number): LlmEndpoint | undefined {
  return mapEndpoint(getDb().prepare('SELECT * FROM llm_endpoints WHERE id = ?').get(id) as Row | undefined);
}

export function getLlmEndpointByName(name: string): LlmEndpoint | undefined {
  return mapEndpoint(getDb().prepare('SELECT * FROM llm_endpoints WHERE name = ? COLLATE NOCASE').get(name) as Row | undefined);
}

export function createLlmEndpoint(data: LlmEndpointInput & { name: string; kind: EndpointKind; dialect: EndpointDialect }): LlmEndpoint {
  const values = Object.fromEntries(ENDPOINT_FIELDS.map((f) => [f, toSqlValue(data[f] ?? (f === 'enabled' ? true : f === 'auth' ? 'api_key' : ''))]));
  const result = getDb().prepare(`
    INSERT INTO llm_endpoints (${ENDPOINT_FIELDS.join(', ')})
    VALUES (${ENDPOINT_FIELDS.map((f) => `@${f}`).join(', ')})
  `).run(values);
  return getLlmEndpoint(result.lastInsertRowid as number)!;
}

/**
 * Fields left undefined are unchanged. Renaming rewrites the project model
 * columns that reference `<oldName>/...` so projects keep their selection.
 */
export function updateLlmEndpoint(id: number, data: LlmEndpointInput): LlmEndpoint | undefined {
  const db = getDb();
  const updates = ENDPOINT_FIELDS.filter((field) => data[field] !== undefined);
  db.transaction(() => {
    const existing = getLlmEndpoint(id);
    if (!existing || updates.length === 0) return;
    const values = Object.fromEntries(updates.map((field) => [field, toSqlValue(data[field])]));
    db.prepare(`UPDATE llm_endpoints SET ${updates.map((f) => `${f} = @${f}`).join(', ')}, updated_at = CURRENT_TIMESTAMP WHERE id = @id`)
      .run({ ...values, id });
    if (data.name !== undefined && data.name !== existing.name) {
      const oldPrefix = `${existing.name.toLowerCase()}/`;
      for (const column of PROJECT_MODEL_COLUMNS) {
        db.prepare(`
          UPDATE projects SET ${column} = @newName || substr(${column}, @len + 1)
          WHERE lower(substr(${column}, 1, @len)) = @oldPrefix
        `).run({ newName: `${data.name}/`, len: oldPrefix.length, oldPrefix });
      }
    }
  })();
  return getLlmEndpoint(id);
}

export function deleteLlmEndpoint(id: number): void {
  const db = getDb();
  db.transaction(() => {
    db.prepare('DELETE FROM llm_models WHERE endpoint_id = ?').run(id);
    db.prepare('DELETE FROM llm_endpoints WHERE id = ?').run(id);
  })();
}

export function listLlmModels(endpointId?: number): LlmModel[] {
  const rows = endpointId === undefined
    ? getDb().prepare('SELECT * FROM llm_models ORDER BY endpoint_id, model_id COLLATE NOCASE').all()
    : getDb().prepare('SELECT * FROM llm_models WHERE endpoint_id = ? ORDER BY model_id COLLATE NOCASE').all(endpointId);
  return (rows as Row[]).map((r) => mapModel(r)!);
}

export function getLlmModel(id: number): LlmModel | undefined {
  return mapModel(getDb().prepare('SELECT * FROM llm_models WHERE id = ?').get(id) as Row | undefined);
}

export function createLlmModel(endpointId: number, data: LlmModelInput & { model_id: string; context_tokens: number }): LlmModel {
  const defaults: Record<(typeof MODEL_FIELDS)[number], unknown> = {
    model_id: data.model_id,
    display_name: '',
    dialect: '',
    context_tokens: data.context_tokens,
    max_output_tokens: null,
    supports_reasoning: false,
    reasoning_effort: '',
    enabled: true,
  };
  const values = Object.fromEntries(MODEL_FIELDS.map((f) => [f, toSqlValue(data[f] ?? defaults[f])]));
  const result = getDb().prepare(`
    INSERT INTO llm_models (endpoint_id, ${MODEL_FIELDS.join(', ')})
    VALUES (@endpoint_id, ${MODEL_FIELDS.map((f) => `@${f}`).join(', ')})
  `).run({ ...values, endpoint_id: endpointId });
  return getLlmModel(result.lastInsertRowid as number)!;
}

export function createLlmModelsBulk(
  endpointId: number,
  models: (LlmModelInput & { model_id: string; context_tokens: number })[],
): LlmModel[] {
  const db = getDb();
  const insert = db.prepare(`
    INSERT OR IGNORE INTO llm_models (endpoint_id, ${MODEL_FIELDS.join(', ')})
    VALUES (@endpoint_id, ${MODEL_FIELDS.map((f) => `@${f}`).join(', ')})
  `);
  db.transaction(() => {
    for (const data of models) {
      const defaults: Record<(typeof MODEL_FIELDS)[number], unknown> = {
        model_id: data.model_id,
        display_name: '',
        dialect: '',
        context_tokens: data.context_tokens,
        max_output_tokens: null,
        supports_reasoning: false,
        reasoning_effort: '',
        enabled: true,
      };
      const values = Object.fromEntries(MODEL_FIELDS.map((f) => [f, toSqlValue(data[f] ?? defaults[f])]));
      insert.run({ ...values, endpoint_id: endpointId });
    }
  })();
  return listLlmModels(endpointId);
}

/** Fields left undefined are unchanged (`max_output_tokens: null` clears it). */
export function updateLlmModel(id: number, data: LlmModelInput): LlmModel | undefined {
  const updates = MODEL_FIELDS.filter((field) => data[field] !== undefined);
  if (updates.length > 0) {
    const values = Object.fromEntries(updates.map((field) => [field, toSqlValue(data[field])]));
    getDb().prepare(`UPDATE llm_models SET ${updates.map((f) => `${f} = @${f}`).join(', ')}, updated_at = CURRENT_TIMESTAMP WHERE id = @id`)
      .run({ ...values, id });
  }
  return getLlmModel(id);
}

export function deleteLlmModel(id: number): void {
  getDb().prepare('DELETE FROM llm_models WHERE id = ?').run(id);
}

/** Every stored endpoint secret, for diagnostic redaction. */
export function listLlmEndpointSecrets(): string[] {
  return listLlmEndpoints().flatMap((e) => [e.api_key, e.entra_client_secret]).filter(Boolean);
}

/** Enabled models of enabled endpoints, as offered in the project model selects. */
export function listModelRefs(): ModelRef[] {
  const rows = getDb().prepare(`
    SELECT e.name AS endpoint, m.model_id, m.display_name, m.context_tokens, m.supports_reasoning, m.reasoning_effort
    FROM llm_models m JOIN llm_endpoints e ON e.id = m.endpoint_id
    WHERE m.enabled = 1 AND e.enabled = 1
    ORDER BY e.name COLLATE NOCASE, m.model_id COLLATE NOCASE
  `).all() as Row[];
  return rows.map((r) => ({
    value: `${r.endpoint}/${r.model_id}`,
    endpoint: r.endpoint as string,
    model_id: r.model_id as string,
    display_name: r.display_name as string,
    context_tokens: r.context_tokens as number,
    supports_reasoning: r.supports_reasoning === 1,
    reasoning_effort: r.reasoning_effort as ReasoningEffort,
  }));
}

/**
 * Fully resolved endpoint for one model, in the shared contract's JSON shape
 * (configure.config.llm_phases.<phase> and the agent2 session-server
 * "endpoint"). Contains secrets: never log it or return it to a browser.
 */
export interface LlmEndpointConfig {
  provider: string;
  model: string;
  kind: EndpointKind;
  dialect: EndpointDialect;
  base_url: string;
  api_version: string;
  auth: EndpointAuth;
  api_key: string;
  api_key_name: string;
  entra_tenant_id: string;
  entra_client_id: string;
  entra_client_secret: string;
  entra_scope: string;
  context_tokens: number;
  max_output_tokens: number | null;
  /** Already resolved: project phase override > model default; '' = omit. */
  reasoning_effort: ReasoningEffort;
}

/** `null` = the phase model does not resolve to an enabled endpoint/model. */
export interface LlmPhases {
  blueprint: LlmEndpointConfig | null;
  execution: LlmEndpointConfig | null;
  review: LlmEndpointConfig | null;
  documentation: LlmEndpointConfig | null;
}

/**
 * Resolve a `<endpointName>/<modelId>` reference (split on the FIRST '/',
 * endpoint name case-insensitive) to its endpoint config. Returns null when
 * the endpoint or model is unknown or disabled. `effortOverride` (when
 * non-empty) replaces the model's default effort; models without reasoning
 * support always get ''.
 */
export function resolveEndpointConfig(modelRef: string, effortOverride?: string): LlmEndpointConfig | null {
  const slash = modelRef.indexOf('/');
  if (slash <= 0) return null;
  const modelId = modelRef.slice(slash + 1);
  if (!modelId) return null;
  const endpoint = getLlmEndpointByName(modelRef.slice(0, slash));
  if (!endpoint || !endpoint.enabled) return null;
  const model = mapModel(getDb().prepare('SELECT * FROM llm_models WHERE endpoint_id = ? AND model_id = ?').get(endpoint.id, modelId) as Row | undefined);
  if (!model || !model.enabled) return null;
  const override = isReasoningEffort(effortOverride) ? effortOverride : '';
  return {
    provider: endpoint.name,
    model: model.model_id,
    kind: endpoint.kind,
    dialect: (model.dialect && model.dialect.trim()) ? (model.dialect as EndpointDialect) : endpoint.dialect,
    base_url: endpoint.kind === 'github_copilot'
      ? DEFAULT_BASE_URLS.github_copilot
      : endpoint.base_url || DEFAULT_BASE_URLS[endpoint.kind],
    api_version: endpoint.api_version,
    auth: endpoint.auth,
    api_key: endpoint.api_key,
    api_key_name: endpoint.api_key_name,
    entra_tenant_id: endpoint.entra_tenant_id,
    entra_client_id: endpoint.entra_client_id,
    entra_client_secret: endpoint.entra_client_secret,
    entra_scope: endpoint.entra_scope,
    context_tokens: model.context_tokens,
    max_output_tokens: model.max_output_tokens,
    reasoning_effort: model.supports_reasoning ? (override || model.reasoning_effort) : '',
  };
}

/** Project columns holding `<endpoint>/<model>` references, by phase. */
const PHASE_MODEL_COLUMN: Record<ReasoningPhase, keyof ProjectModels> = {
  default: 'default_model',
  chat: 'chat_model',
  analyzer: 'analyzer_model',
  requirement: 'requirement_model',
  planning: 'planning_model',
  blueprint: 'blueprint_model',
  execution: 'execution_model',
  review: 'review_model',
  documentation: 'documentation_model',
};
const PROJECT_MODEL_COLUMNS = Object.values(PHASE_MODEL_COLUMN);

export function getProjectReasoningOverrides(projectId: number): ReasoningOverrides {
  return normalizeReasoningOverrides(getProject(projectId)?.reasoning_overrides);
}

/**
 * Resolve the endpoint for one project phase: the phase model (falling back
 * to the default model, see getProjectModels) with the reasoning effort
 * resolved as phase override > default-model override (only when the phase
 * inherits the default model) > model default.
 *
 * Planning stages use phases chat / analyzer / requirement / planning; the
 * agent phases are blueprint / execution / review / documentation. Returns
 * null when the project has no default model or the model doesn't resolve.
 * Contains secrets: never log it or return it to a browser.
 */
export function resolveProjectPhaseEndpoint(projectId: number, phase: ReasoningPhase): LlmEndpointConfig | null {
  const project = getProject(projectId);
  if (!project || !project.default_model) return null;
  const models = getProjectModels(projectId);
  const overrides = normalizeReasoningOverrides(project.reasoning_overrides);
  const column = PHASE_MODEL_COLUMN[phase];
  const inheritsDefault = phase === 'default' || !project[column];
  const effort = overrides[phase] || (inheritsDefault ? overrides.default : '') || '';
  return resolveEndpointConfig(models[column], effort);
}

/**
 * Resolve the agent phase models to endpoint configs for the orchestrator
 * configure payload (`llm_phases`). Contains secrets.
 */
export function resolveProjectLlm(projectId: number): LlmPhases {
  return {
    blueprint: resolveProjectPhaseEndpoint(projectId, 'blueprint'),
    execution: resolveProjectPhaseEndpoint(projectId, 'execution'),
    review: resolveProjectPhaseEndpoint(projectId, 'review'),
    documentation: resolveProjectPhaseEndpoint(projectId, 'documentation'),
  };
}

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

export function getProjectModels(projectId: number): ProjectModels {
  const project = getProject(projectId);
  if (!project) throw new Error('Project not found');

  const defaultModel = project.default_model;
  if (!defaultModel) {
    throw new Error('Project default_model is not set');
  }
  return {
    default_model: defaultModel,
    execution_model: project.execution_model || defaultModel,
    blueprint_model: project.blueprint_model || defaultModel,
    analyzer_model: project.analyzer_model || defaultModel,
    chat_model: project.chat_model || defaultModel,
    requirement_model: project.requirement_model || defaultModel,
    planning_model: project.planning_model || defaultModel,
    review_model: project.review_model || defaultModel,
    documentation_model: project.documentation_model || defaultModel,
  };
}

function mapRawUser(row: RawUser): User {
  return {
    id: row.id,
    username: row.username,
    password_hash: row.password_hash,
    role: row.role,
    enabled: row.enabled === 1,
    password_reset_required: row.password_reset_required === 1,
    failed_attempts: row.failed_attempts,
    last_failed_attempt: row.last_failed_attempt,
    created_at: row.created_at,
    updated_at: row.updated_at,
  };
}

export function recordFailedLogin(userId: number): void {
  const db = getDb();
  db.prepare('UPDATE users SET failed_attempts = failed_attempts + 1, last_failed_attempt = CURRENT_TIMESTAMP WHERE id = ?').run(userId);
}

export function resetFailedLogin(userId: number): void {
  const db = getDb();
  db.prepare('UPDATE users SET failed_attempts = 0, last_failed_attempt = NULL WHERE id = ?').run(userId);
}

export function createUser(data: Omit<User, 'id' | 'created_at' | 'updated_at'>): User {
  const db = getDb();
  const result = db.prepare(`
    INSERT INTO users (username, password_hash, role, enabled, password_reset_required)
    VALUES (@username, @password_hash, @role, @enabled, @password_reset_required)
  `).run({
    username: data.username,
    password_hash: data.password_hash,
    role: data.role,
    enabled: data.enabled ? 1 : 0,
    password_reset_required: data.password_reset_required ? 1 : 0,
  });
  return getUserById(result.lastInsertRowid as number)!;
}

export function getUserById(id: number): User | undefined {
  const db = getDb();
  const row = db.prepare('SELECT * FROM users WHERE id = ?').get(id) as RawUser | undefined;
  return row ? mapRawUser(row) : undefined;
}

export function getUserByUsername(username: string): User | undefined {
  const db = getDb();
  const row = db.prepare('SELECT * FROM users WHERE username = ? COLLATE NOCASE').get(username) as RawUser | undefined;
  return row ? mapRawUser(row) : undefined;
}

export function getAllUsers(): User[] {
  const db = getDb();
  const rows = db.prepare('SELECT * FROM users ORDER BY id ASC').all() as RawUser[];
  return rows.map(mapRawUser);
}

export function updateUser(id: number, data: Partial<Omit<User, 'id' | 'created_at'>>): User | undefined {
  const db = getDb();
  const updateData: Record<string, unknown> = {};
  if (data.username !== undefined) updateData.username = data.username;
  if (data.password_hash !== undefined) updateData.password_hash = data.password_hash;
  if (data.role !== undefined) updateData.role = data.role;
  if (data.enabled !== undefined) updateData.enabled = data.enabled ? 1 : 0;
  if (data.password_reset_required !== undefined) updateData.password_reset_required = data.password_reset_required ? 1 : 0;
  const fields = Object.keys(updateData)
    .map((k) => `${k} = @${k}`)
    .join(', ');
  if (!fields) return getUserById(id);
  db.prepare(`UPDATE users SET ${fields}, updated_at = CURRENT_TIMESTAMP WHERE id = @id`).run({
    ...updateData,
    id,
  });
  return getUserById(id);
}

export function countEnabledAdmins(): number {
  const db = getDb();
  const row = db.prepare("SELECT COUNT(*) as count FROM users WHERE role = 'admin' AND enabled = 1").get() as { count: number };
  return row.count;
}

export function setPasswordResetRequired(id: number, required: boolean): void {
  const db = getDb();
  db.prepare('UPDATE users SET password_reset_required = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?').run(required ? 1 : 0, id);
}

export function createGroup(data: { name: string; description?: string }): Group {
  const db = getDb();
  const result = db.prepare(`
    INSERT INTO groups (name, description)
    VALUES (@name, @description)
  `).run({
    name: data.name,
    description: data.description ?? null,
  });
  return db.prepare('SELECT * FROM groups WHERE id = ?').get(result.lastInsertRowid as number) as Group;
}

export function getGroupById(id: number): Group | undefined {
  const db = getDb();
  return db.prepare('SELECT * FROM groups WHERE id = ?').get(id) as Group | undefined;
}

export function getAllGroups(): Group[] {
  const db = getDb();
  return db.prepare('SELECT * FROM groups ORDER BY id ASC').all() as Group[];
}

export function updateGroup(id: number, data: { name?: string; description?: string }): Group | undefined {
  const db = getDb();
  const updateData: Record<string, unknown> = {};
  if (data.name !== undefined) updateData.name = data.name;
  if (data.description !== undefined) updateData.description = data.description;
  const fields = Object.keys(updateData)
    .map((k) => `${k} = @${k}`)
    .join(', ');
  if (!fields) return getGroupById(id);
  db.prepare(`UPDATE groups SET ${fields}, updated_at = CURRENT_TIMESTAMP WHERE id = @id`).run({
    ...updateData,
    id,
  });
  return getGroupById(id);
}

export function deleteGroup(id: number): void {
  const db = getDb();
  db.prepare('DELETE FROM groups WHERE id = ?').run(id);
}

export function addGroupMember(groupId: number, userId: number): void {
  const db = getDb();
  db.prepare('INSERT OR IGNORE INTO group_members (group_id, user_id) VALUES (?, ?)').run(groupId, userId);
}

export function removeGroupMember(groupId: number, userId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM group_members WHERE group_id = ? AND user_id = ?').run(groupId, userId);
}

export function addGroupProject(groupId: number, projectId: number): void {
  const db = getDb();
  db.prepare('INSERT OR IGNORE INTO group_projects (group_id, project_id) VALUES (?, ?)').run(groupId, projectId);
}

export function removeGroupProject(groupId: number, projectId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM group_projects WHERE group_id = ? AND project_id = ?').run(groupId, projectId);
}

export function getGroupMembers(groupId: number): User[] {
  const db = getDb();
  const rows = db.prepare(`
    SELECT u.* FROM users u
    JOIN group_members gm ON u.id = gm.user_id
    WHERE gm.group_id = ?
    ORDER BY u.id ASC
  `).all(groupId) as RawUser[];
  return rows.map(mapRawUser);
}

export function getGroupProjects(groupId: number): Project[] {
  const db = getDb();
  return db.prepare(`
    SELECT p.* FROM projects p
    JOIN group_projects gp ON p.id = gp.project_id
    WHERE gp.group_id = ?
    ORDER BY p.id ASC
  `).all(groupId) as Project[];
}

export function getUserGroups(userId: number): Group[] {
  const db = getDb();
  return db.prepare(`
    SELECT g.* FROM groups g
    JOIN group_members gm ON g.id = gm.group_id
    WHERE gm.user_id = ?
    ORDER BY g.id ASC
  `).all(userId) as Group[];
}

export function getProjectGroups(projectId: number): Group[] {
  const db = getDb();
  return db.prepare(`
    SELECT g.* FROM groups g
    JOIN group_projects gp ON g.id = gp.group_id
    WHERE gp.project_id = ?
    ORDER BY g.id ASC
  `).all(projectId) as Group[];
}

export function getProjectsForUser(userId: number, role: string): Project[] {
  if (role === 'admin') {
    return getAllProjects();
  }
  const db = getDb();
  return db.prepare(`
    SELECT DISTINCT p.* FROM projects p
    JOIN group_projects gp ON p.id = gp.project_id
    JOIN group_members gm ON gp.group_id = gm.group_id
    WHERE gm.user_id = ?
    ORDER BY p.created_at DESC
  `).all(userId) as Project[];
}

export function isUserAuthorizedForProject(userId: number, projectId: number): boolean {
  const db = getDb();
  const user = db.prepare('SELECT role FROM users WHERE id = ?').get(userId) as { role: string } | undefined;
  if (user?.role === 'admin') {
    return true;
  }
  const row = db.prepare(`
    SELECT 1 FROM groups g
    JOIN group_members gm ON g.id = gm.group_id
    JOIN group_projects gp ON g.id = gp.group_id
    WHERE gm.user_id = ? AND gp.project_id = ?
    LIMIT 1
  `).get(userId, projectId);
  return !!row;
}

// --- Chat Messages ---

export interface ChatMessageRow {
  id: number;
  project_id: number;
  chat_id: number;
  stage: string;
  role: 'user' | 'system';
  message: string;
  ready_for_next_stage: boolean;
  created_at: string;
}

export function insertChatMessage(data: {
  project_id: number;
  chat_id: number;
  stage: string;
  role: 'user' | 'system';
  message: string;
  ready_for_next_stage?: boolean;
}): ChatMessageRow {
  const db = getDb();
  const bindData = {
    project_id: data.project_id,
    chat_id: data.chat_id,
    stage: data.stage,
    role: data.role,
    message: data.message,
    ready_for_next_stage: data.ready_for_next_stage ? 1 : 0,
  };
  const result = db.prepare(`
    INSERT INTO chat_messages (project_id, chat_id, stage, role, message, ready_for_next_stage)
    VALUES (@project_id, @chat_id, @stage, @role, @message, @ready_for_next_stage)
  `).run(bindData);
  return db.prepare('SELECT * FROM chat_messages WHERE id = ?').get(result.lastInsertRowid as number) as ChatMessageRow;
}

export function getChatMessages(chatId: number): ChatMessageRow[] {
  const db = getDb();
  return db.prepare('SELECT * FROM chat_messages WHERE chat_id = ? ORDER BY created_at ASC').all(chatId) as ChatMessageRow[];
}

export function deleteChatMessage(id: number): void {
  const db = getDb();
  db.prepare('DELETE FROM chat_messages WHERE id = ?').run(id);
}

// --- Chat Message Options ---

export interface ChatMessageOptionsRow {
  id: number;
  message_id: number;
  options_json: string;
  created_at: string;
}

export function insertMessageOptions(data: { id: number; options_json: string }): void {
  const db = getDb();
  db.prepare(`
    INSERT INTO chat_message_options (id, message_id, options_json)
    VALUES (@id, @id, @options_json)
  `).run(data);
}

export function getMessageOptions(messageId: number): Array<{recommended: boolean, option: string}> {
  const db = getDb();
  const row = db.prepare('SELECT options_json FROM chat_message_options WHERE message_id = ?').get(messageId) as { options_json: string } | undefined;
  if (!row) return [];
  try {
    return JSON.parse(row.options_json) as Array<{recommended: boolean, option: string}>;
  } catch {
    return [];
  }
}

export function deleteMessageOptions(messageId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM chat_message_options WHERE message_id = ?').run(messageId);
}

// --- Chat Sessions ---

export interface ChatSessionRow {
  id: number;
  mode: string;
  project_id: number;
  name: string;
  stage: string;
  sub_stage: string;
  sub_stage_pre_error: string;
  running: boolean;
  error_type?: string | null;
  created_at: string;
  updated_at: string;
}

export function createChatSession(data: {
  mode: string;
  project_id: number;
  name: string;
}): ChatSessionRow {
  const db = getDb();
  const result = db.prepare(`
    INSERT INTO chat_sessions (mode, project_id, name, stage, sub_stage, sub_stage_pre_error, running)
    VALUES (@mode, @project_id, @name, 'init', '', '', 0)
  `).run(data);
  return db.prepare('SELECT * FROM chat_sessions WHERE id = ?').get(result.lastInsertRowid as number) as ChatSessionRow;
}

export function getChatSession(id: number): ChatSessionRow | undefined {
  const db = getDb();
  return db.prepare('SELECT * FROM chat_sessions WHERE id = ?').get(id) as ChatSessionRow | undefined;
}

export function getChatSessionsByProject(projectId: number): ChatSessionRow[] {
  const db = getDb();
  return db.prepare('SELECT * FROM chat_sessions WHERE project_id = ? ORDER BY created_at DESC').all(projectId) as ChatSessionRow[];
}

export function updateChatSession(id: number, data: Partial<{ stage: string; sub_stage: string; sub_stage_pre_error: string; running: boolean; error_type: string }>): ChatSessionRow | undefined {
  const db = getDb();
  const fields = Object.keys(data)
    .filter(k => k !== 'id')
    .map((k) => `${k} = @${k}`)
    .join(', ');
  if (!fields) return getChatSession(id);

  const bindData: Record<string, unknown> = { id };
  if (data.running !== undefined) bindData.running = data.running ? 1 : 0;
  if (data.stage !== undefined) bindData.stage = data.stage;
  if (data.sub_stage !== undefined) bindData.sub_stage = data.sub_stage;
  if (data.sub_stage_pre_error !== undefined) bindData.sub_stage_pre_error = data.sub_stage_pre_error;
  if (data.error_type !== undefined) bindData.error_type = data.error_type;

  db.prepare(`UPDATE chat_sessions SET ${fields}, updated_at = CURRENT_TIMESTAMP WHERE id = @id`).run(bindData);
  return getChatSession(id);
}

export function deleteChatSession(id: number): void {
  const db = getDb();
  db.prepare('DELETE FROM chat_sessions WHERE id = ?').run(id);
}

export function getChatDir(chatId: number, projectId: number): string {
  const tempDataPath = process.env.OPENVELO_TEMP_DATA_PATH || process.env.OLYMP_TEMP_DATA || path.join(process.cwd(), 'temp_data');
  return path.join(tempDataPath, 'chats', `${projectId}-${chatId}`);
}

export function deleteDomainsByChatId(chatId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM domain_questions WHERE domain_id IN (SELECT id FROM domains WHERE chat_id = ?)').run(chatId);
  db.prepare('DELETE FROM domains WHERE chat_id = ?').run(chatId);
}

// --- Requirement Outline ---

export interface RequirementOutlineRow {
  id: number;
  chat_id: number;
  section_index: number;
  title: string;
  scope: string;
  status: string;
  logs: string;
  created_at: string;
}

export function updateRequirementOutlineStatus(id: number, status: string): void {
  const db = getDb();
  db.prepare('UPDATE requirement_outline SET status = ? WHERE id = ?').run(status, id);
}

export function updateRequirementOutlineLogs(id: number, logs: string): void {
  const db = getDb();
  db.prepare('UPDATE requirement_outline SET logs = ? WHERE id = ?').run(logs, id);
}

export function appendRequirementOutlineLog(id: number, text: string): void {
  const db = getDb();
  db.prepare('UPDATE requirement_outline SET logs = logs || ? WHERE id = ?').run(text, id);
}

export function insertRequirementOutline(data: {
  chat_id: number;
  section_index: number;
  title: string;
  scope: string;
}): number {
  const db = getDb();
  const result = db.prepare(`
    INSERT INTO requirement_outline (chat_id, section_index, title, scope)
    VALUES (@chat_id, @section_index, @title, @scope)
  `).run(data);
  return result.lastInsertRowid as number;
}

export function getRequirementOutlines(chatId: number): RequirementOutlineRow[] {
  const db = getDb();
  return db.prepare('SELECT * FROM requirement_outline WHERE chat_id = ? ORDER BY section_index ASC').all(chatId) as RequirementOutlineRow[];
}

export function getRequirementOutlineWithoutSection(chatId: number): RequirementOutlineRow | undefined {
  const db = getDb();
  return db.prepare(`
    SELECT ro.* FROM requirement_outline ro
    LEFT JOIN requirement_section rs ON rs.outline_id = ro.id AND rs.chat_id = ro.chat_id
    WHERE ro.chat_id = ? AND rs.id IS NULL
    ORDER BY ro.section_index ASC
    LIMIT 1
  `).get(chatId) as RequirementOutlineRow | undefined;
}

export function deleteRequirementOutlinesByChatId(chatId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM requirement_outline WHERE chat_id = ?').run(chatId);
}

// --- Requirement Section ---

export interface RequirementSectionRow {
  id: number;
  chat_id: number;
  outline_id: number;
  content: string;
  created_at: string;
}

export function insertRequirementSection(data: {
  chat_id: number;
  outline_id: number;
  content: string;
}): number {
  const db = getDb();
  const result = db.prepare(`
    INSERT INTO requirement_section (chat_id, outline_id, content)
    VALUES (@chat_id, @outline_id, @content)
  `).run(data);
  return result.lastInsertRowid as number;
}

export function getRequirementSections(chatId: number): RequirementSectionRow[] {
  const db = getDb();
  return db.prepare(`
    SELECT rs.* FROM requirement_section rs
    JOIN requirement_outline ro ON ro.id = rs.outline_id
    WHERE rs.chat_id = ?
    ORDER BY ro.section_index ASC
  `).all(chatId) as RequirementSectionRow[];
}

export function deleteRequirementSectionsByChatId(chatId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM requirement_section WHERE chat_id = ?').run(chatId);
}

// --- Plan Epics ---

export interface PlanEpicRow {
  id: number;
  chat_id: number;
  epic_index: number;
  title: string;
  description: string;
  content: string;
  build_cmd: string;
  test_cmd: string;
  created_at: string;
}

export function insertPlanEpic(data: {
  chat_id: number;
  epic_index: number;
  title: string;
  description: string;
  content: string;
  build_cmd: string;
  test_cmd: string;
}): number {
  const db = getDb();
  const result = db.prepare(`
    INSERT INTO plan_epics (chat_id, epic_index, title, description, content, build_cmd, test_cmd)
    VALUES (@chat_id, @epic_index, @title, @description, @content, @build_cmd, @test_cmd)
  `).run(data);
  return result.lastInsertRowid as number;
}

export function getPlanEpics(chatId: number): PlanEpicRow[] {
  const db = getDb();
  return db.prepare('SELECT * FROM plan_epics WHERE chat_id = ? ORDER BY epic_index ASC').all(chatId) as PlanEpicRow[];
}

export function getPlanEpicWithoutFeatures(chatId: number): PlanEpicRow | undefined {
  const db = getDb();
  return db.prepare(`
    SELECT pe.* FROM plan_epics pe
    LEFT JOIN plan_features pf ON pf.epic_id = pe.id
    WHERE pe.chat_id = ? AND pf.id IS NULL
    ORDER BY pe.epic_index ASC
    LIMIT 1
  `).get(chatId) as PlanEpicRow | undefined;
}

export function getPlanFeaturesForEpic(epicId: number): PlanEpicRow[] {
  const db = getDb();
  return db.prepare('SELECT * FROM plan_features WHERE epic_id = ? ORDER BY feature_index ASC').all(epicId) as PlanEpicRow[];
}

export function getNextFeatureForEpic(chatId: number, epicId: number): PlanFeatureRow | undefined {
  const db = getDb();
  return db.prepare(`
    SELECT pf.* FROM plan_features pf
    LEFT JOIN plan_stories ps ON ps.feature_id = pf.id
    WHERE pf.chat_id = ? AND pf.epic_id = ? AND ps.id IS NULL
    ORDER BY pf.feature_index ASC
    LIMIT 1
  `).get(chatId, epicId) as PlanFeatureRow | undefined;
}

export function deletePlanEpicsByChatId(chatId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM plan_epics WHERE chat_id = ?').run(chatId);
}

// --- Plan Features ---

export interface PlanFeatureRow {
  id: number;
  chat_id: number;
  epic_id: number;
  feature_index: number;
  title: string;
  description: string;
  content: string;
  created_at: string;
}

export function insertPlanFeature(data: {
  chat_id: number;
  epic_id: number;
  feature_index: number;
  title: string;
  description: string;
  content: string;
}): number {
  const db = getDb();
  const result = db.prepare(`
    INSERT INTO plan_features (chat_id, epic_id, feature_index, title, description, content)
    VALUES (@chat_id, @epic_id, @feature_index, @title, @description, @content)
  `).run(data);
  return result.lastInsertRowid as number;
}

export function getPlanFeatures(chatId: number): PlanFeatureRow[] {
  const db = getDb();
  return db.prepare(`
    SELECT pf.* FROM plan_features pf
    JOIN plan_epics pe ON pe.id = pf.epic_id
    WHERE pf.chat_id = ?
    ORDER BY pe.epic_index ASC, pf.feature_index ASC
  `).all(chatId) as PlanFeatureRow[];
}

export function getPlanFeatureWithoutStories(chatId: number): PlanFeatureRow | undefined {
  const db = getDb();
  return db.prepare(`
    SELECT pf.* FROM plan_features pf
    JOIN plan_epics pe ON pe.id = pf.epic_id
    LEFT JOIN plan_stories ps ON ps.feature_id = pf.id
    WHERE pf.chat_id = ? AND ps.id IS NULL
    ORDER BY pe.epic_index ASC, pf.feature_index ASC
    LIMIT 1
  `).get(chatId) as PlanFeatureRow | undefined;
}

export function deletePlanFeaturesByChatId(chatId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM plan_features WHERE chat_id = ?').run(chatId);
}

export function deletePlanFeature(id: number): void {
  const db = getDb();
  db.prepare('DELETE FROM plan_features WHERE id = ?').run(id);
}

// --- Plan Stories ---

export interface PlanStoryRow {
  id: number;
  chat_id: number;
  feature_id: number;
  story_index: number;
  title: string;
  description: string;
  acceptance_criteria: string;
  depends_on: string;
  created_at: string;
}

export function insertPlanStory(data: {
  chat_id: number;
  feature_id: number;
  story_index: number;
  title: string;
  description: string;
  acceptance_criteria: string;
  depends_on: string;
}): number {
  const db = getDb();
  const result = db.prepare(`
    INSERT INTO plan_stories (chat_id, feature_id, story_index, title, description, acceptance_criteria, depends_on)
    VALUES (@chat_id, @feature_id, @story_index, @title, @description, @acceptance_criteria, @depends_on)
  `).run(data);
  return result.lastInsertRowid as number;
}

export function getPlanStories(chatId: number): PlanStoryRow[] {
  const db = getDb();
  return db.prepare(`
    SELECT ps.* FROM plan_stories ps
    JOIN plan_features pf ON pf.id = ps.feature_id
    JOIN plan_epics pe ON pe.id = pf.epic_id
    WHERE ps.chat_id = ?
    ORDER BY pe.epic_index ASC, pf.feature_index ASC, ps.story_index ASC
  `).all(chatId) as PlanStoryRow[];
}

export function getPlanStoriesForFeature(featureId: number): PlanStoryRow[] {
  const db = getDb();
  return db.prepare('SELECT * FROM plan_stories WHERE feature_id = ? ORDER BY story_index ASC').all(featureId) as PlanStoryRow[];
}

export function updatePlanStoryDependsOn(storyId: number, dependsOnJson: string): void {
  const db = getDb();
  db.prepare('UPDATE plan_stories SET depends_on = ? WHERE id = ?').run(dependsOnJson, storyId);
}

export function getPlanStory(storyId: number): PlanStoryRow | undefined {
  const db = getDb();
  return db.prepare('SELECT * FROM plan_stories WHERE id = ?').get(storyId) as PlanStoryRow | undefined;
}

export function updatePlanStory(
  storyId: number,
  updates: { title?: string; description?: string; acceptance_criteria?: string; depends_on?: string }
): void {
  const db = getDb();
  const sets: string[] = [];
  const values: Record<string, unknown> = { id: storyId };

  if (updates.title !== undefined) {
    sets.push('title = @title');
    values.title = updates.title;
  }
  if (updates.description !== undefined) {
    sets.push('description = @description');
    values.description = updates.description;
  }
  if (updates.acceptance_criteria !== undefined) {
    sets.push('acceptance_criteria = @acceptance_criteria');
    values.acceptance_criteria = updates.acceptance_criteria;
  }
  if (updates.depends_on !== undefined) {
    sets.push('depends_on = @depends_on');
    values.depends_on = updates.depends_on;
  }

  if (sets.length === 0) return;

  db.prepare(`UPDATE plan_stories SET ${sets.join(', ')} WHERE id = @id`).run(values);
}

export function deletePlanStoriesByChatId(chatId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM plan_stories WHERE chat_id = ?').run(chatId);
}

export interface PlanBlockRow {
  id: number;
  chat_id: number;
  block_index: number;
  title: string;
  description: string;
  created_at: string;
}

export interface PlanJobRow {
  id: number;
  chat_id: number;
  job_index: number;
  title: string;
  description: string;
  requirement_line_mapping: string;
  content: string | null;
  build_cmd: string;
  test_cmd: string;
  status: string;
  logs: string;
  block_id: number | null;
  block_sequence: number;
  created_at: string;
  test_plan_markdown: string;
  implements_job_id: number | null;
  depends_on: string;
}

export function updatePlanJobStatus(id: number, status: string): void {
  const db = getDb();
  db.prepare('UPDATE plan_jobs SET status = ? WHERE id = ?').run(status, id);
}

export function updatePlanJobLogs(id: number, logs: string): void {
  const db = getDb();
  db.prepare('UPDATE plan_jobs SET logs = ? WHERE id = ?').run(logs, id);
}

export function appendPlanJobLog(id: number, text: string): void {
  const db = getDb();
  db.prepare('UPDATE plan_jobs SET logs = logs || ? WHERE id = ?').run(text, id);
}

export function insertPlanBlock(data: {
  chat_id: number;
  block_index: number;
  title: string;
  description: string;
}): number {
  const db = getDb();
  const result = db.prepare(`
    INSERT INTO plan_blocks (chat_id, block_index, title, description)
    VALUES (@chat_id, @block_index, @title, @description)
  `).run(data);
  return result.lastInsertRowid as number;
}

// eslint-disable-next-line @typescript-eslint/no-unused-vars
export function getPlanBlocks(_chatId: number): PlanBlockRow[] {
  return [];
}

export function deletePlanBlocksByChatId(chatId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM plan_blocks WHERE chat_id = ?').run(chatId);
}

export function insertPlanJob(data: {
  chat_id: number;
  job_index: number;
  title: string;
  description: string;
  requirement_line_mapping: string;
  block_id?: number | null;
  block_sequence?: number;
  test_plan_markdown?: string;
  implements_job_id?: number | null;
}): number {
  const db = getDb();
  const result = db.prepare(`
    INSERT INTO plan_jobs (chat_id, job_index, title, description, requirement_line_mapping, block_id, block_sequence, test_plan_markdown, implements_job_id)
    VALUES (@chat_id, @job_index, @title, @description, @requirement_line_mapping, @block_id, @block_sequence, @test_plan_markdown, @implements_job_id)
  `).run({
    ...data,
    block_id: data.block_id ?? null,
    block_sequence: data.block_sequence ?? 0,
    test_plan_markdown: data.test_plan_markdown ?? '',
    implements_job_id: data.implements_job_id ?? null
  });
  return result.lastInsertRowid as number;
}

export function updatePlanJobContent(id: number, content: string, buildCmd: string, testCmd: string): void {
  const db = getDb();
  db.prepare(`
    UPDATE plan_jobs
    SET content = ?, build_cmd = ?, test_cmd = ?
    WHERE id = ?
  `).run(content, buildCmd, testCmd, id);
}

export function getPlanJobs(chatId: number): PlanJobRow[] {
  const db = getDb();
  return db.prepare('SELECT * FROM plan_jobs WHERE chat_id = ? ORDER BY job_index ASC').all(chatId) as PlanJobRow[];
}

export function deletePlanJobsByChatId(chatId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM plan_jobs WHERE chat_id = ?').run(chatId);
}

export function getPlanJob(id: number): PlanJobRow | undefined {
  const db = getDb();
  return db.prepare('SELECT * FROM plan_jobs WHERE id = ?').get(id) as PlanJobRow | undefined;
}

export function updatePlanJob(
  id: number,
  updates: { title?: string; description?: string; depends_on?: string; content?: string | null; test_plan_markdown?: string }
): PlanJobRow | undefined {
  const db = getDb();
  const sets: string[] = [];
  const values: Record<string, unknown> = { id };

  if (updates.title !== undefined) {
    sets.push('title = @title');
    values.title = updates.title;
  }
  if (updates.description !== undefined) {
    sets.push('description = @description');
    values.description = updates.description;
  }
  if (updates.depends_on !== undefined) {
    sets.push('depends_on = @depends_on');
    values.depends_on = updates.depends_on;
  }
  if (updates.content !== undefined) {
    sets.push('content = @content');
    values.content = updates.content;
  }
  if (updates.test_plan_markdown !== undefined) {
    sets.push('test_plan_markdown = @test_plan_markdown');
    values.test_plan_markdown = updates.test_plan_markdown;
  }

  if (sets.length === 0) return getPlanJob(id);

  db.prepare(`UPDATE plan_jobs SET ${sets.join(', ')} WHERE id = @id`).run(values);
  return getPlanJob(id);
}

export function deletePlanJob(id: number, chatId: number): void {
  const db = getDb();
  db.prepare('DELETE FROM plan_jobs WHERE id = ? AND chat_id = ?').run(id, chatId);
}

export function removeAndRewritePlanJobDependencies(
  chatId: number,
  deletedId: number,
  deletedDependsOnJson?: string
): number[] {
  const db = getDb();
  const rows = db.prepare(
    'SELECT id, depends_on FROM plan_jobs WHERE chat_id = ?'
  ).all(chatId) as { id: number; depends_on: string }[];
  const liveIds = new Set(rows.map(r => r.id));

  let deletedParent: number | null = null;
  const deletedDepSource = deletedDependsOnJson
    ?? rows.find(r => r.id === deletedId)?.depends_on;
  if (deletedDepSource) {
    try {
      const parsed = JSON.parse(deletedDepSource);
      if (Array.isArray(parsed) && parsed.length > 0) {
        const candidate = Number(parsed[0]);
        if (liveIds.has(candidate)) deletedParent = candidate;
      }
    } catch { /* ignore */ }
  }
  if (deletedParent === deletedId) deletedParent = null;

  const rewritten: number[] = [];
  const update = db.prepare('UPDATE plan_jobs SET depends_on = ? WHERE id = ?');
  for (const row of rows) {
    if (row.id === deletedId) continue;
    let parsed: unknown[] = [];
    try {
      const v = JSON.parse(row.depends_on);
      if (Array.isArray(v)) parsed = v;
    } catch { parsed = []; }

    if (parsed.length === 0) continue;
    const firstId = Number(parsed[0]);
    if (firstId !== deletedId) continue;

    const newDep = deletedParent == null ? null : String(deletedParent);
    const newJson = newDep == null ? '[]' : JSON.stringify([newDep]);
    if (newJson === row.depends_on) continue;
    update.run(newJson, row.id);
    rewritten.push(row.id);
  }
  return rewritten;
}

export function deletePlanDataByChatId(chatId: number): void {
  deletePlanStoriesByChatId(chatId);
  deletePlanFeaturesByChatId(chatId);
  deletePlanEpicsByChatId(chatId);
  deletePlanJobsByChatId(chatId);
  deletePlanBlocksByChatId(chatId);
}

export function insertDomain(data: {
  chat_id: number;
  name: string;
  description: string;
}): number {
  const db = getDb();
  const result = db.prepare(`
    INSERT INTO domains (chat_id, name, description)
    VALUES (@chat_id, @name, @description)
  `).run(data);
  return result.lastInsertRowid as number;
}

export function insertDomainQuestion(data: {
  domain_id: number;
  topic: string;
  question: string;
  options_json: string;
  recommended_index: number | null;
}): number {
  const db = getDb();
  const result = db.prepare(`
    INSERT INTO domain_questions (domain_id, topic, question, options_json, recommended_index)
    VALUES (@domain_id, @topic, @question, @options_json, @recommended_index)
  `).run(data);
  return result.lastInsertRowid as number;
}

export interface DomainRow {
  id: number;
  chat_id: number;
  name: string;
  description: string;
  created_at: string;
}

export interface DomainQuestionRow {
  id: number;
  domain_id: number;
  topic: string;
  question: string;
  options_json: string;
  recommended_index: number | null;
  created_at: string;
}

export function getDomainsByChatId(chatId: number): DomainRow[] {
  const db = getDb();
  return db.prepare('SELECT * FROM domains WHERE chat_id = ? ORDER BY id ASC').all(chatId) as DomainRow[];
}

export function getDomainQuestionsByChatId(chatId: number): DomainQuestionRow[] {
  const db = getDb();
  return db.prepare(`
    SELECT dq.* FROM domain_questions dq
    JOIN domains d ON dq.domain_id = d.id
    WHERE d.chat_id = ?
    ORDER BY d.id ASC, dq.id ASC
  `).all(chatId) as DomainQuestionRow[];
}

export interface DomainAnswerRow {
  id: number;
  chat_id: number;
  question_id: number;
  selected_option: number | null;
  custom_answer: string | null;
  created_at: string;
  updated_at: string;
}

export function saveDomainAnswer(data: {
  chat_id: number;
  question_id: number;
  selected_option: number | null;
  custom_answer: string | null;
}): void {
  const db = getDb();
  db.prepare(`
    INSERT INTO domain_answers (chat_id, question_id, selected_option, custom_answer)
    VALUES (@chat_id, @question_id, @selected_option, @custom_answer)
    ON CONFLICT(chat_id, question_id) DO UPDATE SET
      selected_option = @selected_option,
      custom_answer = @custom_answer,
      updated_at = CURRENT_TIMESTAMP
  `).run(data);
}

export function getDomainAnswersByChatId(chatId: number): DomainAnswerRow[] {
  const db = getDb();
  return db.prepare('SELECT * FROM domain_answers WHERE chat_id = ?').all(chatId) as DomainAnswerRow[];
}
// ─── Workflows ────────────────────────────────────────────────────────────────

export interface WorkflowInput {
  name: string;
  kind: WorkflowKind;
  description: string | null;
  yaml: string;
}

export interface WorkflowFallbackProject {
  id: number;
  name: string;
  slot: WorkflowKind;
}

export interface ResolvedJobWorkflow {
  name: string;
  kind: WorkflowKind;
  yaml: string;
}

/** Directory holding the system workflow YAML files (components/web-ui/workflows). */
export function defaultWorkflowsDir(): string {
  if (process.env.OPENVELO_WORKFLOWS_DIR) return path.resolve(process.env.OPENVELO_WORKFLOWS_DIR);
  const candidates = [
    path.resolve(__dirname, '..', '..', 'workflows'),
    path.resolve(process.cwd(), 'workflows'),
  ];
  return candidates.find((dir) => fs.existsSync(dir)) ?? candidates[0];
}

export function listWorkflows(): WorkflowSummary[] {
  const db = getDb();
  return db.prepare(`
    SELECT w.id, w.name, w.kind, w.description, w.is_system, w.updated_at,
      (SELECT COUNT(*) FROM projects p
        WHERE (w.kind = 'coder' AND p.coder_workflow_id = w.id)
           OR (w.kind = 'tester' AND p.tester_workflow_id = w.id)) AS used_by_projects
    FROM workflows w
    ORDER BY w.kind, w.is_system DESC, w.name
  `).all() as WorkflowSummary[];
}

export function getWorkflow(id: number): Workflow | undefined {
  return getDb().prepare('SELECT * FROM workflows WHERE id = ?').get(id) as Workflow | undefined;
}

export function getWorkflowByName(name: string): Workflow | undefined {
  return getDb().prepare('SELECT * FROM workflows WHERE name = ?').get(name) as Workflow | undefined;
}

export function getSystemWorkflow(kind: WorkflowKind): Workflow | undefined {
  return getDb()
    .prepare('SELECT * FROM workflows WHERE is_system = 1 AND kind = ? ORDER BY (name = ?) DESC, id LIMIT 1')
    .get(kind, kind) as Workflow | undefined;
}

/** Returns `base` or the first free `base-N` variant that is still a valid slug. */
export function uniqueWorkflowName(base: string, excludeId?: number): string {
  const taken = (name: string) => {
    const row = getWorkflowByName(name);
    return !!row && row.id !== excludeId;
  };
  const trimmed = base.slice(0, 64);
  if (!taken(trimmed)) return trimmed;
  for (let n = 2; ; n++) {
    const suffix = `-${n}`;
    const candidate = `${base.slice(0, 64 - suffix.length)}${suffix}`;
    if (!taken(candidate)) return candidate;
  }
}

export function createWorkflow(data: WorkflowInput & { is_system?: boolean; created_by?: number | null }): Workflow {
  const result = getDb().prepare(`
    INSERT INTO workflows (name, kind, description, yaml, is_system, created_by)
    VALUES (@name, @kind, @description, @yaml, @is_system, @created_by)
  `).run({
    name: data.name,
    kind: data.kind,
    description: data.description ?? null,
    yaml: data.yaml,
    is_system: data.is_system ? 1 : 0,
    created_by: data.created_by ?? null,
  });
  return getWorkflow(result.lastInsertRowid as number)!;
}

/** Updates a workflow; a kind change detaches projects that used it in the old slot. */
export function updateWorkflow(id: number, data: WorkflowInput): Workflow | undefined {
  const db = getDb();
  const existing = getWorkflow(id);
  if (!existing) return undefined;
  db.transaction(() => {
    db.prepare(`
      UPDATE workflows SET name = @name, kind = @kind, description = @description, yaml = @yaml,
        updated_at = CURRENT_TIMESTAMP
      WHERE id = @id
    `).run({ id, name: data.name, kind: data.kind, description: data.description ?? null, yaml: data.yaml });
    if (existing.kind !== data.kind) {
      const column = existing.kind === 'coder' ? 'coder_workflow_id' : 'tester_workflow_id';
      db.prepare(`UPDATE projects SET ${column} = NULL WHERE ${column} = ?`).run(id);
    }
  })();
  return getWorkflow(id);
}

/** Deletes a workflow; projects using it fall back to the system default. */
export function deleteWorkflow(id: number): WorkflowFallbackProject[] {
  const db = getDb();
  return db.transaction(() => {
    const coder = db.prepare('SELECT id, name FROM projects WHERE coder_workflow_id = ?').all(id) as { id: number; name: string }[];
    const tester = db.prepare('SELECT id, name FROM projects WHERE tester_workflow_id = ?').all(id) as { id: number; name: string }[];
    db.prepare('UPDATE projects SET coder_workflow_id = NULL WHERE coder_workflow_id = ?').run(id);
    db.prepare('UPDATE projects SET tester_workflow_id = NULL WHERE tester_workflow_id = ?').run(id);
    db.prepare('DELETE FROM workflows WHERE id = ?').run(id);
    return [
      ...coder.map((p) => ({ ...p, slot: 'coder' as const })),
      ...tester.map((p) => ({ ...p, slot: 'tester' as const })),
    ];
  })();
}

/**
 * Workflow a job runs: test jobs use the project's tester slot, all others the
 * coder slot. An unset, missing or wrong-kind selection falls back to the
 * system workflow of that kind; null when there is none.
 */
export function resolveJobWorkflow(
  project: Pick<Project, 'coder_workflow_id' | 'tester_workflow_id'> | null | undefined,
  job: Pick<Job, 'type'>,
): ResolvedJobWorkflow | null {
  const kind: WorkflowKind = job.type === 'test' ? 'tester' : 'coder';
  const selectedId = kind === 'tester' ? project?.tester_workflow_id : project?.coder_workflow_id;
  let workflow = selectedId != null ? getWorkflow(selectedId) : undefined;
  if (!workflow || workflow.kind !== kind) workflow = getSystemWorkflow(kind);
  if (!workflow) return null;
  return { name: workflow.name, kind: workflow.kind, yaml: workflow.yaml };
}

/**
 * Upserts every *.yaml/*.yml in `dir` as a system workflow, overwriting the
 * stored yaml/kind/description. A custom workflow occupying a system name is
 * renamed to `<name>-custom` first. Returns the names seeded.
 */
export function seedSystemWorkflows(dir: string = defaultWorkflowsDir()): string[] {
  let files: string[];
  try {
    files = fs.readdirSync(dir).filter((f) => /\.ya?ml$/i.test(f)).sort();
  } catch {
    console.warn(`[workflows] system workflow directory not found: ${dir}`);
    return [];
  }
  const db = getDb();
  const seeded: string[] = [];
  for (const file of files) {
    const filePath = path.join(dir, file);
    let text: string;
    try {
      text = fs.readFileSync(filePath, 'utf8');
    } catch (err) {
      console.warn(`[workflows] cannot read ${filePath}:`, err);
      continue;
    }
    const { doc, errors } = parseWorkflowYaml(text);
    if (!doc) {
      console.warn(`[workflows] skipping ${file}: ${errors.join('; ')}`);
      continue;
    }
    const { name, kind, description } = doc;
    if (typeof name !== 'string' || !WORKFLOW_NAME_RE.test(name) || !isWorkflowKind(kind)) {
      console.warn(`[workflows] skipping ${file}: invalid name or kind`);
      continue;
    }
    const structureErrors = validateWorkflowStructure(doc);
    if (structureErrors.length > 0) {
      console.warn(`[workflows] ${file} has structural problems: ${structureErrors.join('; ')}`);
    }
    db.transaction(() => {
      const existing = getWorkflowByName(name);
      if (existing && !existing.is_system) {
        const newName = uniqueWorkflowName(`${name}-custom`);
        let yaml = existing.yaml;
        try { yaml = rewriteWorkflowName(existing.yaml, newName); } catch { /* keep stored yaml */ }
        db.prepare('UPDATE workflows SET name = ?, yaml = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?').run(newName, yaml, existing.id);
        console.warn(`[workflows] renamed custom workflow "${name}" to "${newName}" (name reserved by a system workflow)`);
      }
      db.prepare(`
        INSERT INTO workflows (name, kind, description, yaml, is_system)
        VALUES (@name, @kind, @description, @yaml, 1)
        ON CONFLICT(name) DO UPDATE SET kind = excluded.kind, description = excluded.description,
          yaml = excluded.yaml, is_system = 1, updated_at = CURRENT_TIMESTAMP
      `).run({ name, kind, description: typeof description === 'string' ? description : null, yaml: text });
    })();
    seeded.push(name);
  }
  return seeded;
}
