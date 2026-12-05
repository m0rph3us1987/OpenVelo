# Web UI & Express API Architecture

The `web-ui` component is the central orchestration cockpit: a frontend React SPA (Vite, Tailwind, Radix UI) and an Express.js backend running on Node.js.

## 1. Directory Structure & Key Files
- `src/` (frontend SPA, Vite):
  - `pages/` — `HomePage`, `LoginPage`, `PlanPage`, `ProjectPage`, `ChangePasswordPage`, `WorkflowsPage` (workflow editor, §7).
  - `components/plan/` — per-stage chat UIs (`ChatCollecting`, `ChatDomain`, `ChatPlan`, `ChatRequirement`, `ChatUserstory`, `ChatVerify`, `ChatList`, `ChatInit`, `ChatAnalysis`, `ChatFinalAssessment`, `ChatRequirementUpload`, `ParallelLogViewer`, etc.). `ParallelLogViewer` streams live stdout/stderr from multiple in-flight agent containers in the planning view. `ChatRequirementUpload` is mounted by `PlanPage`'s mode-aware `STAGE_DISPATCH` for the `requirement` mode's upload substage (see [../core/requirement-mode.md](../core/requirement-mode.md)).
  - `components/{auth,dashboard,layout,models,projects,settings,theme,ui}/` — supporting UI (see [web-ui-subsystems.md](web-ui-subsystems.md) for the full inventory).
  - `hooks/` — 9 custom state hooks: `useChatListWebSocket`, `useChatWebSocket`, `useJobWebSocket`, `useProjectStatus`, `useStageWebSocket`, `useTheme`, `useWebSocket`, `useWorkItems`, `useIsMobile` (mobile/tablet detection — see [web-ui-mobile.md](web-ui-mobile.md)), `useWorkflows` (workflow list, §7).
  - `context/` — `AuthContext`, `ToastContext`.
  - `types/express.d.ts` — Express type augmentation for `req.user`.
- `src/api/` (backend):
  - `server.ts` — HTTP + WebSocket server (default port 3000). Owns both `wss` (frontend clients) and `orchWss` (orchestrator client) `noServer: true` upgrade handlers, heartbeat, and the orchestrator message dispatcher.
  - `router.ts` — top-level Express router. Mounts sub-routers and hosts the top-level `POST /chatCreate`, `POST /chatOpen`, `POST /chatDelete` endpoints.
  - `routes/` — `auth.ts`, `chats.ts`, `domains.ts`, `groups.ts`, `models.ts`, `plan.ts`, `projects.ts`, `settings.ts`, `themes.ts`, `uploads.ts`, `users.ts`, `workflows.ts` (§7). **Job endpoints are nested under `routes/projects.ts` as `/:id/jobs/...`** — there is no `routes/jobs.ts`.
  - `middleware/auth.ts` — `requireAuth`, `requireAdmin`, `requireProjectAccess`.
- `src/lib/` — core utilities (see [web-ui-subsystems.md](web-ui-subsystems.md)).
- `prompts/` — 12 markdown prompt templates (see [web-ui-state-machine.md](../core/web-ui-state-machine.md) for the mapping). The `plan` stage was reorganised in the kilo migration from per-entity Epic/Feature/Story prompts into a job-discovery → orchestrator → runner trio.

## 2. Database Schema (`src/lib/db.ts`)

SQLite (`better-sqlite3`) with WAL mode and foreign keys enabled.

```
   ┌────────────────┐         ┌────────────────┐
   │     users      │ 1───N   │ group_members  │ N───1   ┌────────────┐
   └────────────────┘         └────────────────┘◄────────│   groups   │
                                                        └─────┬──────┘
                                                              │ 1
                                                              │ N
                                                     ┌────────▼──────┐
   ┌────────────────┐ 1     N    ┌────────────────┐ N      │group_projects│
   │    projects    │───────────►│     jobs       │        └──────────────┘
   └───────┬────────┘            └────────────────┘
           │ 1
           │ N
   ┌───────▼──────────┐ 1     N   ┌──────────────────┐
   │  chat_sessions   │──────────►│  chat_messages   │ 1───1 ┌───────────────────────┐
   │  (mode, stage,   │           └──────────────────┘◄─────│chat_message_options   │
   │   sub_stage,     │                                     └───────────────────────┘
   │   sub_stage_pre_ │
   │   error,         │  Global:
   │   error_type,    │    ┌──────────────────┐
   │   running)       │    │  ui_settings     │  (theme, app_title, debug_sse_console, security_enabled)
   └──────────────────┘    └──────────────────┘
                              ┌──────────────────┐
                              │     models       │  (provider, model_name)
                              └──────────────────┘

   Per-session tables: domains / domain_questions / domain_answers
                       requirement_outline / requirement_section
                       plan_epics / plan_features / plan_stories
```

- **`projects`** — name, port, repo host/url/PAT, `docker_image` (the agent2 image every job runs on, default `openvelo-agent2:linux`; legacy `openvelo-agent:linux` values are migrated on start), `coder_workflow_id` / `tester_workflow_id` (nullable → `workflows.id`; NULL = system default, §7), backend, **nine per-phase model fields** (§3), build/test commands, staging branch, poll interval, agent timeout, parallel/retries limits, remove-deleted-containers flag, status, pid. The legacy `docker_image_tester` / `tester_uses_agent2` columns remain in the schema but are unused.
- **`workflows`** — `name` (unique slug), `kind` (`coder`/`tester`), `description`, `yaml` (full workflow definition), `is_system`, `created_by`, timestamps. See §7.
- **`jobs`** — execution row. `depends_on` is a JSON array of predecessor job IDs; `feature_id` references `plan_features.id`; `container_id`, `branch`, `retry_count`, `runtime`, `agent_attempt` / `agent_max_retries` reflect live in-flight state. (The pre-kilo `acceptance_criteria` column was dropped in favour of `feature_id`.) Also carries `type` (default `'implementation'`; other value: `'test'` — dispatched to the **Tester** container, see [components/tester.md](components/tester.md)), `test_plan_markdown` (TEXT NOT NULL DEFAULT `''` — populated only on test jobs), `implements_job_id` (INTEGER, nullable FK → `jobs.id` — set on a `'test'`-type job to point at the implementation job it covers), and `vnc_host_port` (INTEGER, nullable — the published x11vnc port latched on the first RUNNING transition when the spawned container exposes one). The self-referential FK lets a test job declare which implementation it validates; `test_plan_markdown` carries the authored test plan handed to the test runner; `vnc_host_port` is consumed only by the VNC proxy (§6).
- **`chat_sessions`** — `mode` (`plan`/`quick`/`verify`/`requirement`), `stage`, `sub_stage`, `sub_stage_pre_error` (saved on every non-error transition so retry endpoints can resume), `error_type` (set on `error` sub_stage), `running` (single-runner lock). The `requirement` mode was added with an in-place CHECK-constraint migration (see [../core/requirement-mode.md](../core/requirement-mode.md)).
- **`chat_messages`** + **`chat_message_options`** — full transcript (role `user`/`system`) + LLM `options` JSON.
- **`domains`/`domain_questions`/`domain_answers`** — domain outline + Q&A state.
- **`requirement_outline`/`requirement_section`** — hierarchical requirement text. `requirement_outline` carries `status` + `logs` columns for live per-row progress streaming.
- **`plan_epics`/`plan_features`/`plan_stories`** — planning tree (kept for backwards compatibility with old chats).
- **`plan_jobs`** — new (kilo-era) flat job backlog produced by the `plan` stage. Columns: `job_index`, `title`, `description`, `requirement_line_mapping`, `content`, `build_cmd`, `test_cmd`, `status` (default `'pending'`), `logs`, plus a `UNIQUE(chat_id, job_index)` constraint. Mirrors the two test-workflow columns on `jobs`: `test_plan_markdown` (TEXT NOT NULL DEFAULT `''`) and `implements_job_id` (INTEGER, nullable) — a planned test job's `implements_job_id` points at the `plan_jobs.id` (later `jobs.id`) row of the implementation job it covers.
- **`models`** — global registry populated by `POST /api/models/refresh`.
- **`ui_settings`** — key/value bag.
- **`users`/`groups`/`group_members`/`group_projects`** — auth/ACL. See [../core/auth.md](../core/auth.md).

## 3. Model Specialization (`getProjectModels()`)

The `projects` table stores **nine** model fields:

| Field | Purpose | Fallback |
|-------|---------|----------|
| `default_model` | Primary identifier | (required) |
| `execution_model` | Agent implementation | `default_model` |
| `blueprint_model` | Agent architecture/blueprint | `default_model` |
| `analyzer_model` | Code analysis (planning stages) | `default_model` |
| `chat_model` | Planning conversational AI | `default_model` |
| `requirement_model` | Requirements elicitation | `default_model` |
| `planning_model` | Story breakdown & estimation | `default_model` |
| `review_model` | Agent code review | `default_model` |
| `documentation_model` | Agent documentation | `default_model` |

`getProjectModels(projectId)` resolves all nine, substituting `default_model` for any unset. The `models` table gates project startup: `POST /api/projects/:id/start` validates that any non-default value for `blueprint_model`, `execution_model`, `review_model`, or `documentation_model` exists in `models` (else 400).

The orchestrator's `configure` payload (sent in response to its `hello` — **not** on connection) carries the four agent-side models: `execution_model`, `blueprint_model`, `review_model`, `documentation_model`. The other five live on the project row but are consumed by the web-ui's planning stages only.

## 4. WebSockets (`server.ts`)

Two `noServer: true` WebSocket servers share the HTTP `upgrade` dispatcher.

### A. Orchestrator Endpoint — `/api/orchestrator/ws?projectId=X`
No JWT auth (internal). Requires `?projectId=<id>`, else close 1008. 30 s `ws.ping()` heartbeat; missed pong → terminate + `handleOrchestratorDeath(projectId)`.

Message flow (orchestrator → server):

| Type | Server action |
|------|---------------|
| `hello` | Reset stale RUNNING jobs to PENDING, send `configure`. |
| `ready` | No-op (pull model). |
| `get_next_jobs { count }` | `getNextRunnableJobs(projectId, count)`, `setJobsRunning(jobIds)`, reply with `job_list` (built by `src/lib/job-dispatch.ts`: every job gets `docker_image` = project image or `openvelo-agent2:linux`, plus `workflow_name`, `workflow_kind`, `workflow_yaml` from `resolveJobWorkflow`). |
| `job_update` | Update `jobs` (status, containerId, startedAt, stage, agentAttempt, agentMaxRetries). Broadcast on project channel. |
| `job_retry` | `incrementJobRetry()`. If > `max_retries`, mark FAILED. Else reset to PENDING and broadcast. |
| `log` | Broadcast to project room. |
| `job_log_chunk` | Broadcast to per-job channel (`WsKeys.jobKey(jobId)`). |
| `goodbye` | Reset RUNNING jobs to PENDING, remove orchestrator, broadcast `orchestrator_stopped`. |

`handleOrchestratorDeath()` resets RUNNING jobs to PENDING, removes the orchestrator, marks the project stopped, broadcasts `orchestrator_stopped`.

### B. Frontend Streaming Endpoints
- `/ws?projectId=X` — project room.
- `/ws?chatId=X` — chat room (`useChatWebSocket`).
- `/ws?jobId=X` — per-job stdout/stderr (`useJobWebSocket`).
- `/ws/stage/<stage>?chatId=X` — per-stage sub_stage channel.

All protected by `authenticateUpgrade()`. The orchestrator endpoint is exempt.

## 5. Repository Validation & URL Generation (`src/api/routes/projects.ts`)

`POST /projects/validate` runs the step named in the body:
- `name` — uniqueness check
- `port` — in-use check
- `repo` — `git ls-remote <authenticated_url>` (10 s timeout). The authenticated URL is built with the host-aware `generateFinalRepoURL` (see below), so the `repoHost` in the body is forwarded to the URL builder.
- `docker` — `docker.getImage(name).inspect()` (local image present)
- `models` — default_model exists in `models` table
- `coding` / `planning` — no-op success

`generateFinalRepoURL(repoUrl, repoPat, repoHost)` builds the authenticated URL (host-aware, three-arg signature):

| `repoHost` | Username | Password |
|------------|----------|----------|
| `bitbucket` | `x-token-auth` | PAT |
| `github` / `gitea` / `azure-devops` / (default) | `token` | PAT |

Returns the original URL unchanged if `repoPat` is empty or the URL is malformed.

## 6. VNC Proxy & Viewer Page (Tester only)

The tester runs a real X11 desktop (Xvfb + x11vnc) inside its container and publishes a host-mapped x11vnc port. The web-ui surfaces that desktop through a single WebSocket proxy so the client never learns the port directly.

- **Proxy** — `server.ts:586-...` (path `/api/vnc/:jobId`): on HTTP upgrade the server authenticates the user (`authenticateUpgrade` -> `requireProjectAccess`), reads `jobs.vnc_host_port` for `:jobId`, and bridges the WebSocket to the tester's x11vnc TCP port over `net.createConnection`. The handler deliberately does **not** parse the RFB protocol — `noVNC` on the client side parses RFB itself. Rejection modes: `vnc_unreachable` / `vnc_closed` / `tcp_closed` / `vnc_not_running` (see `VncViewerPage.classifyClose`).
- **Port latching** — `server.ts:402-414` reads `vncHostPort` from each orchestrator `job_update` and calls `db.updateJobRunning(jobId, containerId, startedAt, vncHostPort)`. The DB update **only** writes `vnc_host_port` on the first RUNNING transition so a later `job_update` carrying `vncHostPort: 0` (e.g. a follow-up `finish`) doesn't clobber the value.
- **Viewer page** — `src/pages/VncViewerPage.tsx` mounts noVNC via `@novnc/novnc` plus a live `LogViewer` + `StateBadge` + `JobTypeBadge` panel. Routed at `/projects/:id/jobs/:jobId/vnc` (`App.tsx:114-115`, lazy-loaded with a `MobileVncViewer` split for mobile).

## 7. Workflows

Jobs run on agent2 driven by a workflow YAML. Top-level fields the web-ui reads are `name` (slug `^[a-z][a-z0-9_-]{0,63}$`), `kind` (`coder` | `tester`) and `description`; everything else (`roles`, `steps`, …) is passed through to the orchestrator unchanged.

- **System workflows** ship as `components/web-ui/workflows/*.yaml` (override the directory with `OPENVELO_WORKFLOWS_DIR`). On server start `seedSystemWorkflows()` upserts each file as `is_system = 1`, overwriting `yaml`/`kind`/`description`; a custom workflow already using a system name is renamed to `<name>-custom`. A missing directory only logs a warning.
- **Custom workflows** are created, cloned, edited and deleted by admins. System workflows are read-only (clone them to customise).
- **Selection**: each project picks a coder and a tester workflow in Project Settings → Build & Exec (`coder_workflow_id` / `tester_workflow_id`, NULL = system default). `resolveJobWorkflow(project, job)` uses the tester slot for `type = 'test'` jobs and the coder slot otherwise; a missing, deleted or wrong-kind selection falls back to the system workflow of that kind. Deleting a workflow resets referencing projects to NULL.
- **Validation** (`src/lib/workflow-validate.ts`) mirrors agent2's `-validate` (`components/agent2/internal/workflow/workflow.go` `Validate`). It loads `src/lib/workflow-schema.json`, a vendored byte-identical copy of `components/agent2/internal/workflow/schema.json` (the web-ui Docker build context cannot reach agent2; `tests/lib/workflow-validate.test.ts` fails when the copies differ). Decoding first rejects unknown fields (keys starting with `x-` are ignored) and wrong types; then `validateWorkflowStructure(doc, schema?)` checks name/kind/outcome, roles (phase, tools, write rules incl. stage step ids, a prompt where one is needed), artifacts, steps (unique ids, exactly one of `builtin`/`coordinator`/`agent`/`run`, builtin names, kind compatibility and required roles, builtins required per kind, a `coordinator` role for coordinator steps), conditions and their artifact arguments, `before` actions, `progress`/`local` values and every `next` target. `validateWorkflowYaml` adds YAML parsing and name uniqueness; the API runs it on create, import, validate and update, the editor runs it live.

API (`src/api/routes/workflows.ts`, mounted at `/api/workflows`):

| Method & path | Access | Description |
|---|---|---|
| `GET /` | authenticated | `[{ id, name, kind, description, is_system, updated_at, used_by_projects }]` (no yaml). |
| `GET /:id` | authenticated | Full row incl. `yaml`. |
| `GET /:id/export` | authenticated | `text/yaml` download (`<name>.yaml`). |
| `POST /` , `POST /import` | admin | Body `{ yaml }` → 201 row; 400 `{ error, errors[] }` when invalid. |
| `POST /validate` | admin | Body `{ yaml, id? }` → `{ ok, errors[] }` (`id` excludes that row from the name-uniqueness check). |
| `POST /:id/clone` | admin | Body `{ name? }` → 201 custom copy (default `<name>-copy`, uniquified; the YAML `name:` is rewritten). |
| `PUT /:id` | admin | Body `{ yaml }`; the YAML `name` is authoritative. System → 403. |
| `DELETE /:id` | admin | System → 403; returns `{ success, affected_projects: [{ id, name, slot }] }`. |

### Workflow editor

`src/pages/WorkflowsPage.tsx`, routed at `/workflows/:id?`, is linked from the header (workflow icon next to Settings) for admins, or for everyone when security is disabled. Others can still open the URL, read-only.

- **Left pane** (`components/workflows/WorkflowList.tsx`): workflows grouped by kind, with a *system* badge and the number of projects using each one. Admin actions:
  - **New**: a kind plus an optional name; clones the system workflow of that kind.
  - **Import**: upload a `.yaml`/`.yml` file → `POST /import`; rejection errors are shown in a dialog.
- **Editor** (`components/workflows/WorkflowEditor.tsx`):
  - Header actions: **Export** (download), **Clone** (on system workflows: *Clone to edit*) and **Delete**. Delete asks for confirmation, warns that projects using the workflow fall back to the system workflow, then lists `affected_projects`.
  - **Save** (`PUT`) is enabled only for a dirty, valid custom workflow. Server-side errors are listed next to the live errors.
  - System workflows, and every workflow for non-admins, render read-only.
  - Tabs:
    - **General**: name, kind (read-only), description, outcome, exhausted.
    - **Roles**: add, rename or remove roles; phase, tools, max_steps, serial_tools, prompt_text, note, intro, write rules and mcp_deny.
    - **Artifacts**: key, path and label.
    - **Steps**: an ordered list (add, move, delete) with a form per step type, plus attempt, progress, local, before removals, routes and next. Routes use a condition builder: negate, condition, artifact and text argument.
    - **YAML**: the raw text.
- **Two-way sync** (`components/workflows/workflow-model.ts`, a pure module tested in `tests/components/workflows/workflow-model.test.ts`):
  - `yamlToForm` parses YAML into the form model. YAML edits update the form whenever the text parses to a mapping; the form tabs are disabled while it does not.
  - `formToYaml(form, baseYaml)` applies form edits onto the previous YAML through the `yaml` Document API. Only the fields that changed are rewritten, so comments, key order and unknown `x-*` keys survive.
  - Renaming a step, role or artifact also updates its references.
- **Validation and unsaved changes**: the editor runs `validateWorkflowYaml` locally, debounced at 300 ms, and lists the errors. Unsaved changes trigger a confirm before leaving through in-app links, list selection, or reload/close.

