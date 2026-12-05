# agent-cli

An autonomous coding agent shipped as a single static Go binary. It runs as **root** in a Docker image with a full development toolchain: gcc/make/cmake, Go, Node 22, Python 3, the .NET 10 SDK and git. It works with any OpenAI-compatible `/chat/completions` endpoint, such as Ollama, vLLM, llama.cpp, OpenRouter or OpenAI, and with the OpenAI Responses API (`AGENT_API_TYPE=responses`, or a base URL ending in `/responses`). Per-phase endpoints also support Anthropic (Messages API), Azure OpenAI / Azure AI Foundry (API key or Entra ID), Anthropic on Foundry and GitHub Copilot (see [Per-phase LLM endpoints](#per-phase-llm-endpoints)).

It has three modes:

- **Server mode** (`-serve`, the image default): the container is the **OpenVelo agent**, and it runs one job per container.
  - It listens on a WebSocket for the orchestrator's handshake and streams progress back over the same socket, using the protocol of the former TypeScript/opencode agent.
  - It also serves every structured event as **Server-Sent Events**.
  - A coordinator LLM loop runs the coding work and spawns **subagents** that share the repository. They run one at a time: a spawn while another subagent is still running is queued and starts when the previous one finished (`AGENT_MAX_SUBAGENTS`).
- **CLI mode**: an interactive REPL or a one-shot prompt (`-p`) on a working directory.
- **Session server** (`-session-server`): a local HTTP API for the web-ui's planning/verify chats (see [Session server](#session-server)).

## Quick start

```bash
cp .env.example .env              # set AGENT_API_BASE / AGENT_API_KEY / AGENT_MODEL
npm run gbfs:stage -- agent2      # in the OpenVelo repo root: stages gbfs-binary
docker build -t openvelo-agent2:linux .

# server mode on :3001 (what the OpenVelo orchestrator starts per job)
docker run --rm -p 3001:3001 --env-file .env -e JOB_ID=1 openvelo-agent2:linux
curl -N localhost:3001/events     # watch everything the agent does

# CLI mode on a local checkout
docker run --rm -it --env-file .env -e AGENT_SERVE=false -v "$PWD/repo:/repo" openvelo-agent2:linux
docker run --rm --env-file .env -v "$PWD/repo:/repo" openvelo-agent2:linux -p "fix the failing tests"
```

For OpenVelo, build the image with `npm run docker-image-agent2-linux` in the OpenVelo repo root (it stages gbfs and tags `openvelo-agent2:linux`); select it with the project's `docker_image`. The Go orchestrator (`components/orchestrator`) starts the container with `AGENT_LLM_<PHASE>_*` for every phase that has a Providers-configured model, and the global `AGENT_API_BASE` / `AGENT_API_KEY` / `AGENT_MODEL` / `AGENT_PROVIDER` remain the fallback.

## Server protocol

There is one HTTP server on `AGENT_PORT` (default 3001):

| Endpoint | Purpose |
|---|---|
| `/` (WebSocket) | OpenVelo agent protocol. One client at a time. |
| `GET /events` | SSE stream of all events. Reconnects resume with `Last-Event-ID` (or `?after=<id>`). New clients get the buffered history. `?types=stage,finish` filters by event type. |
| `GET /healthz` | `{"ok":true,"job_id":"…","started":false}` |

**WebSocket messages in:**
- `{"type":"handshake","job_id":N,"config":{…}}` starts the job. The config fields are `repo_url` (PAT embedded), `repo_host` (`github`/`gitea`/`bitbucket`/`azure-devops`), `repo_pat`, `execution_model`, `blueprint_model`, `review_model`, `documentation_model`, `build_cmd`, `test_cmd`, `staging_branch`, `job_title`, `story` and `agent_max_timeout` (seconds without LLM output before a request is abandoned; retried if nothing was streamed yet). `workflow` (optional) is the job's workflow definition as YAML text (see [Workflows](#workflows)); without it the embedded system workflow of the pipeline runs (`coder`, or `tester` for `JOB_KIND=tester`/`tester2`). An invalid `workflow` ends the job at once with `finish` `status:"error"`, `error:"handshake workflow: invalid workflow: …"`. `backend` is accepted and ignored.
- `{"type":"checkpoint"}` commits and pushes the work in progress to `feature-<JOB_ID>`, then the agent replies `checkpoint_done`.
- Extensions:
  - `{"type":"message","text":"…"}` sends a follow-up to the coordinator, which reads it before its next step.
  - `{"type":"cancel"}` stops the job.

**WebSocket messages out** (same shapes as the TS agent):
- `{job_id,type:"stdout",message,timestamp}`: the terminal log, coalesced in chunks of about 100ms. It carries the agents' answers and their reasoning (marked with `💭`, `AGENT_SHOW_REASONING`), the tool calls (`⏺ name(args)`) and their output.
- `{job_id,type:"stage",stage,attempt?,max_retries?,timestamp}`, where `stage` is `setup`, `blueprinting`, `implementing`, `testing`, `reviewing`, `documenting` or `pushing`.
- `{job_id,type:"plan",entries:[{content,status,priority}],timestamp}`: the merged `todo_write` lists, coordinator first, then each running subagent's items prefixed `[w1] ` (removed when it ends). `status` is `pending`/`in_progress`/`completed` (`cancelled` is sent as `completed`). Sent only on change.
- `{job_id,type:"usage",usage:{totalTokens,inputTokens?,outputTokens?,cachedReadTokens?,cachedWriteTokens?},timestamp}`: cumulative over every agent of the job (coordinator, subagents, setup) input = uncached + cache read + cache write (cache tokens are a subset of input, not on top), output includes reasoning, total = input + output (the legacy agent added the cache counters again, which double-counted them). Compaction summaries are included. Sent only on change.
- `{job_id,type:"context",used,size,timestamp}`: the coordinator's context tokens and limit (its phase's context window, see `AGENT_LLM_<PHASE>_CONTEXT_TOKENS`) after each of its steps, on change.
- `{job_id,type:"checkpoint_done"}`
- `{job_id,type:"finish",status:"success"|"error",branch?,error?,maxRetriesReached?,result?,verdict?,summary?,passed_tests?}`. The process exits about 1s later. Tester jobs set `verdict` (`pass`|`fail`, also `fail` on errors), `summary` and `passed_tests` (the plan JSON with per-entry verdicts, sent back in the next handshake to resume); a failing test is `status:"success"` with `verdict:"fail"`, like the legacy tester.
- `info`, `warn` and `error` lines.

**Socket lifecycle:** if the client that sent the handshake disconnects, the agent exits with status 1, as the TS agent did. Connections without a handshake, such as probes, don't stop the agent.

**SSE-only events:**
- `delta` and `thinking`: streamed text, per agent.
- `tool_call {agent,call_id,name,args}` and `tool_result {agent,call_id,name,ok,output}`
- `subagent {id,role,title,state,steps,result?,error?}`
- `notice`: an agent's info or warning line.
- `result {agent,stage,text}`: the coordinator's answer at the end of a stage turn.
- `llm_request {request}`: one record per LLM request (also failed ones and compaction summaries): agent, role, model, stage (coordinator), kind (`step`/`summary`), step, message count, estimated prompt/tool-schema tokens, the largest tool outputs in the prompt by tool, the reported prompt/cached/cache-write/output/reasoning tokens and the latency. The same records go to the token log (`AGENT_TOKEN_LOG`).

The `agent` field is `coordinator`, `setup`, `testprep` or the subagent id (`w1`, `w2`, …). The repository token is masked in all events and logs.

## What a job does

The code is in `internal/job`, ported from OpenVelo's `workflow.ts`. The steps below are those of the `coder` system workflow (`workflows/coder.yaml`); see [Workflows](#workflows) for how they are declared.

1. **setup** (deterministic, stage `setup` attempt 1/`AGENT_MAX_RETRIES`):
   - **gbfs mode** (default when `/shared_repo` exists, or `AGENT_REPO_MODE=gbfs`): runs `git fetch --prune origin` in the orchestrator's shared clone, mounts a view of the staging branch at `/repo` with `gbfs mount <staging> /repo` (cwd `/shared_repo`, detached), waits up to 10s for `/repo/.git`, and resets staging "remote wins": `origin/<staging>` if it exists, else the local staging branch, else a new staging branch from the default branch (pushed). `/shared_repo` without `.git` fails the job at once. The image needs `fuse3` and the container `--device /dev/fuse --cap-add SYS_ADMIN --security-opt apparmor:unconfined` (the orchestrator sets them); `scripts/gbfs-smoke.sh` tests this against the real gbfs.
   - **clone mode** (`AGENT_REPO_MODE=clone`, or no `/shared_repo`): clones `repo_url` into `/repo`. For an empty repository it bootstraps `main` and the staging branch.
   - Creates the work branch `feature-<JOB_ID>-<timestamp>` from `origin/<staging>` (or the local staging branch when the remote lacks it). If a checkpoint `origin/feature-<JOB_ID>` exists, the work branch resumes from it and the checkpoint branch is deleted.
   - Registers private NuGet feeds for .NET repos.
   - Up to `AGENT_MAX_RETRIES` times: runs `setup.sh` (repo root, else `.openvelo/setup.sh`), the build and, if it passed, the tests, each bounded by `AGENT_CMD_TIMEOUT`. `setup.sh` prepares the environment only (toolchains and dependencies) — the harness owns the build and the tests, so a setup script that builds and tests as well would compile and test the project twice per job. If the build or the tests fail, a fresh setup agent reports a verdict with the `setup_verdict` tool (fallback: the file `/tmp/VERDICT`): `SETUP_OK` / `EMPTY_PROJECT` continue, `IN_SCOPE_FAILURE` continues and tells the coordinator (job brief) that the baseline failures are part of the job, `SETUP_ADJUSTED` commits the edited `setup.sh` and runs the next iteration, `BUILD_ERROR` or no verdict end the job with `maxRetriesReached:true`.
2. **plan → implement → test → review loop** (the workflow engine `internal/job/engine.go` running the coder workflow's steps, legacy `workflow.ts` `execute()`): a deterministic state machine owns the stages, their order, the retries and the gates; one persistent coordinator conversation (the "mastermind") directs how each coordinator stage is done. Each coordinator stage is a user turn `[Harness] Stage: <name> (attempt n/max)` with the goal, the allowed subagent roles, the artifact paths and the failure of the previous round; the job brief comes with the first one. From the second stage on, the coordinator's earlier turns are replaced by the brief plus a recap of the finished stages (`AGENT_COORDINATOR_STAGE_RESET`), so later stages don't resend the whole job. Up to `AGENT_MAX_RETRIES` rounds (stage events carry `attempt`/`max_retries`):
   - **blueprinting** (roles `planner`, `general`): the plan file (`/tmp/IMPLEMENTATION_PLAN.md`) must be written during the stage and be non-empty, else the round fails ("missing plan" costs an attempt). A plan containing `[ALREADY_IMPLEMENTED]` skips implementing.
   - **implementing** (roles `implementer`, `general`): the coordinator splits the plan across implementers with disjoint files and runs them one after another (a spawn while an implementer is still running is queued). Outcome `blocked` returns to blueprinting.
   - **testing** (harness only): `.gitignore` is updated, `git add -A` stages everything, a fresh test-prep agent (role `testprep`) cleans the checkout to the staged state ("State X", `git clean -fd`) and restores dependencies, then `build_cmd` and `test_cmd` run bounded by `AGENT_CMD_TIMEOUT` (stdin closed, `CI=true`, watch flags `--watch`/`--watchAll`/`-w` stripped). A failure goes back to blueprinting as `Build/test failed with:\n\n<last 8000 chars>\n\nFix all remaining errors. Do not revert any previously applied fix.`
   - **reviewing** (role `reviewer`, always a fresh one): the old `/root/REVIEW.json` is removed first; only a verdict written during the stage counts. Missing or invalid JSON counts as a pass (legacy); any other verdict than `pass` goes back to blueprinting with its `repair_hint` (else `findings`).
   - When the rounds run out, the job ends with `finish` `maxRetriesReached:true`.
   - The coordinator ends a stage with `complete_stage {stage, outcome: done|blocked, summary}`. It is rejected for another stage than the current one, while subagents still run or are queued, and (outcome `done`) when the artifact is missing (no fresh plan, no valid verdict). An accepted call ends the coordinator's turn (`orchestrator.Agent.Halt`). Without it the coordinator is reminded twice, then the gates above decide. `AGENT_COORDINATOR_MAX_STEPS` applies per stage. An LLM/transport error re-runs the stage once (`[Harness] The previous turn failed …`) without costing an attempt. Subagents still running (or queued) at the end of a stage are cancelled.
   - Coordinator tools: read-only tools (`read_file`, `list_directory`, `grep_search`, `git_inspect`), `write_file`/`replace_file_content` limited to the plan file and only during blueprinting, `todo_write`, `subagent_spawn` (roles checked per stage at call time, so the tool list stays byte-identical), `subagent_wait`, `subagent_list`, `subagent_status`, `subagent_send`, `subagent_cancel`, `complete_stage` and `install_tool`.
   - `install_tool {command}` runs exactly one allowlisted installer without a shell (`apt-get update`, `apt-get install -y …`, `npm install|i -g …`, `pip|pip3 install …`, `dotnet tool install -g …`, `go install …`, `cargo install …`), rejects shell metacharacters, is bounded by `AGENT_CMD_TIMEOUT` and logged. It is meant for subagents blocked by a missing tool or runtime.
   - Each subagent gets a role (`planner`, `implementer`, `reviewer`, `documenter` or `general`). The role's prompt (the role's inline `prompt_text` in the workflow, ported from the legacy agent) plus its `note` is put in front of its brief. Prompts use `{{KEY}}` placeholders and `{{#KEY}}…{{/KEY}}` / `{{^KEY}}…{{/KEY}}` sections.
   - Models per role:
     - coordinator and planner: `blueprint_model`
     - implementer, testprep, setup and general: `execution_model`
     - reviewer (and the tester's verdict agent): `review_model`
     - The model follows the role's `phase` in the workflow (blueprint/execution/review/documentation).
     - documenter: `documentation_model`
     - Each falls back to `execution_model`, then `AGENT_MODEL`. `AGENT_PROVIDER/` is stripped from the model name.
     - When the role's phase has its own endpoint, `AGENT_LLM_<PHASE>_MODEL` overrides these (see below).
   - Tool permissions (`internal/job/policy.go`, from the role's `tools` and `write` rules in the workflow):
     - planner: read-only tools; writes only the plan file
     - reviewer: read-only tools; writes only `/root/REVIEW.json`
     - documenter: read-only tools; writes only under `<repo>/docs/`
     - implementer, testprep, setup and general: all tools; `write_file`/`replace_file_content` are confined to the repository, `/tmp` and `/data`. `bash_execute` runs as root and is not confined, so this is a guard against mistakes, not a sandbox.
     - Every agent has `todo_write` and the MCP tools not matched by `AGENT_MCP_DENY`.
3. **documenting** (role `documenter`, attempt = the last round): OKF v0.1 documentation under `docs/` (catalog `docs/index.md`). If `docs/` changed it is committed on its own as `docs: update documentation to OKF v0.1 format`.
4. **pushing** (attempt = the last round): `implementer-notes.md`, `kilo.json` and `opencode.json` are deleted from the repository root (`implementer-notes.md` is also untracked and added to `.gitignore`). If `origin/<staging>` is missing it pushes the local staging branch as the PR base. Without changes against the merge base it stops (no PR). Otherwise it commits `feat: <title>`, rebases onto `origin/<staging>` (or the local staging branch), stops if nothing is left after the rebase, runs `push --force-with-lease`, then creates and merges the PR on GitHub, Gitea, Bitbucket or Azure DevOps. The checkpoint branch and the local work branch are deleted afterwards, also when the PR fails.

While a bounded command or `subagent_wait` blocks, the job logs a `[heartbeat]` line every min(60s, `agent_max_timeout`/3) so the orchestrator's inactivity watchdog (reset only by stdout/stderr/status events) doesn't kill it.

Without a `repo_url`, the job works on `/repo` as is: no setup, clone, push or PR, and the testing stage runs only the build and tests (no `git add`, no test-prep agent, no docs commit). Use this to drive the container as a plain coding agent: `{"type":"handshake","config":{"story":"…","test_cmd":"…"}}`.

## Workflows

A job runs a **workflow**: a YAML graph of steps and routes, executed by the Go engine (`internal/job/engine.go`). Conditions, builtins and outcome reporters are a fixed Go set; the YAML only wires them together and carries the role prompts inline.

- **System workflows:** `coder` and `tester`. The source of truth is `components/web-ui/workflows/{coder,tester}.yaml` (the web-ui seeds its DB from them and always sends the full YAML in the handshake). Byte-identical copies are embedded from `internal/workflow/workflows/` as the fallback when the handshake has no `workflow`; `TestEmbeddedMatchWebUI` checks they match.
- **Kind** (`kind: coder|tester`) decides the job type: coder jobs push a PR; tester jobs report `verdict`/`summary`/`passed_tests` (`outcome: tester`).
- **Schema:** `internal/workflow/schema.json` is the machine-readable registry (step types, builtins, conditions, phases, tool modes, kinds, placeholders and the YAML field names), generated from the Go registries in `internal/workflow/registry.go`. `TestSchemaJSONCurrent` fails when it drifts; regenerate with `UPDATE_SCHEMA=1 go test ./internal/workflow`.
- **Validation:** `agent -validate <file|->` parses and validates a workflow and prints `{"ok":bool,"kind"?,"name"?,"errors":[…]}` (exit 0 valid, 1 invalid, 2 unreadable). All problems are reported, not just the first.

Top-level fields: `name` (`^[a-z][a-z0-9_-]{0,63}$`), `kind` (required), `description`, `roles`, `artifacts`, `exhausted` (failure text when the attempts run out), `outcome`, `steps`. Fields starting with `x-` (e.g. `x-layout`) are ignored.

- **Role:** `phase` (`blueprint`|`execution`|`review`|`documentation`, picks the model/endpoint), `prompt_text` (inline prompt, `{{KEY}}` placeholders and `{{#KEY}}…{{/KEY}}`/`{{^KEY}}…{{/KEY}}` sections), `note` (appended for coordinator subagents), `intro` (in front of task-agent prompts), `tools` (`full`|`read_only`), `write` (`[{file|under, stages?}]`), `mcp_deny` (regex), `serial_tools`, `max_steps`.
- **Artifact:** `{path, label}`; paths use placeholders (`{{PLAN_PATH}}`, …).
- **Step:** `id` plus exactly one of `builtin: <name>`, `coordinator: {roles, goal, artifacts, pass_failure, require}`, `agent: {role, task, require, retries}`, `run: <bash>`; optional `attempt` (entering the step starts a new round; past `AGENT_MAX_RETRIES` rounds the job ends with `maxRetriesReached` and the `exhausted` text), `progress` (stage event: default `attempt n/max`, `first` = `1/max`, `once` = `1/1`, `none` = no event), `local` (`skip` = not in local mode, `only` = only in local mode), `before` (`["remove:<artifact>"]`), `routes` and `next` (step id or `end`; default the following step).
- **Route:** `{if, failure, log, next}`; the first route whose condition holds is taken. `failure` sets `{{FAILURE}}` (passed to the next coordinator stage with `pass_failure`), `log` is printed, `next` overrides the step's `next`. Route texts may use `{{SUMMARY}}`, `{{DETAIL}}`, `{{FAILURE}}`, `{{ATTEMPT}}`, `{{MAX}}`. Conditions: `blocked`, `failed`, `fresh:<artifact>`, `exists:<artifact>`, `json:<artifact>`, `review_failed:<artifact>`, `contains:<artifact>:<text>`; `!` negates.

## Configuration

| Variable | Default |
|---|---|
| `AGENT_API_BASE` | required unless `AGENT_LLM_<PHASE>_*` endpoints are set; a root URL (`…/v1`) |
| `AGENT_API_TYPE` | `auto` (a base ending in `/responses` selects the Responses API), `chat` or `responses` |
| `AGENT_MODEL` | required in CLI mode; in server mode the handshake can supply it |
| `AGENT_API_KEY` | `local` |
| `AGENT_PROVIDER` | unset; strips `<provider>/` from handshake models |
| `AGENT_MAX_TIMEOUT` | `0` (none); seconds without LLM output, the handshake's `agent_max_timeout` wins |
| `AGENT_CMD_TIMEOUT` | `300`; seconds (or a Go duration) for `setup.sh`, the build and the tests; the process group is killed at the timeout. The orchestrator sets it from the project's `agent_cmd_timeout` setting (default 1800s). |
| `AGENT_BG_MAX_SECONDS` | `1800`; how long a background process (a build or a server started via `bash_execute` / `run.sh`) may run before it is killed; its log then says so |
| `AGENT_MAX_SLEEP_SECONDS` | `30`; the longest fixed `sleep` `bash_execute` runs (outside a loop body); a command with a longer one is not executed and the agent is told to use `wait_until`. `0` = no limit |
| `AGENT_REPO_MODE` | unset: `gbfs` when `SHARED_REPO_PATH` exists, else `clone` |
| `SHARED_REPO_PATH` | `/shared_repo` (the orchestrator's shared clone) |
| `GBFS_BINARY` / `OPENVELO_GBFS_PATH` | unset; gbfs binary override (else `/gbfs/gbfs`, then `PATH`). In gbfs mode the server checks it at startup and exits if it doesn't run |
| `AGENT_LLM_<PHASE>_*` | unset; per-phase endpoints, see below |
| `AGENT_SERVE` / `AGENT_PORT` / `JOB_ID` | `false` (image: `true`) / `3001` / `0` |
| `AGENT_MAX_RETRIES` (or `MAX_RETRIES`) | `3` plan → implement → test → review rounds (and setup iterations) |
| `AGENT_MAX_SUBAGENTS` | `1`: subagents that may run at the same time (a spawn while another one runs is queued and starts when the previous one finished); `0` = unlimited |
| `AGENT_COORDINATOR_MAX_STEPS` (per stage) / `AGENT_SUBAGENT_MAX_STEPS` / `AGENT_MAX_STEPS` (CLI) | `200` / `150` / `50` |
| `AGENT_MAX_CONTEXT_TOKENS` / `AGENT_COMPACT_THRESHOLD` | `128000` / `0.75`; context window of roles whose phase sets no `AGENT_LLM_<PHASE>_CONTEXT_TOKENS` |
| `AGENT_CLEAR_TOOL_KEEP` / `AGENT_CLEAR_TOOL_MIN_TOKENS` / `AGENT_CLEAR_TOOL_TRIGGER` | `8` / `1000` / `15000`: before each step, tool outputs of at least MIN_TOKENS outside the newest KEEP units are replaced by a stub (`[output of <tool> cleared …; re-run the tool if you need it again]`) once they add up to TRIGGER tokens (batched, so the prompt cache breaks rarely). `subagent_wait` and `complete_stage` results are never cleared. `AGENT_CLEAR_TOOL_KEEP=-1` turns it off |
| `AGENT_COORDINATOR_STAGE_RESET` | `true`: each coordinator stage after the first starts from the job brief plus a recap of the finished stages (outcome, summary, artifacts, subagent results, user messages) instead of the whole earlier conversation; `false` keeps one conversation for the whole job |
| `AGENT_TOKEN_LOG` | unset: the server writes one JSON line per LLM request to `$AGENT_STATE_DIR/tokens-<JOB_ID>.jsonl`; a path overrides it, `off` disables the file. The job log ends with a token report (per agent, per coordinator stage, per model, cache hit ratio, resend cost per tool) |
| `AGENT_WORKDIR` (or `REPO_PATH`) | `/repo` |
| `REPO_API_BASE` | unset: API root of the repository host (e.g. `https://ghe.example.com/api/v3`) |
| `AGENT_STATE_DIR` | `/root/.agent_state` (session transcripts of every agent) |
| `CARGO_HOME` / `RUSTUP_HOME` / `CARGO_TARGET_DIR` / `npm_config_cache` / `PIP_CACHE_DIR` | image defaults on the persistent project volume: `/data/cargo`, `/data/rustup`, `/data/target`, `/data/npm-cache`, `/data/pip-cache`. They keep the toolchain and the build caches between jobs and take the Rust build off the gbfs/FUSE mount that carries the repository. `BASH_ENV=/etc/agent/job-env.sh` holds the same values; a project's `setup.sh` may rewrite it. |
| `AGENT_PERSONALITY_PATH` | `/etc/agent/PERSONALITY.md` |
| `AGENT_VISION` | `false` (`true` for the tester pipeline) |
| `AGENT_SHOW_REASONING` | `true`: the models reasoning (thinking) text is streamed into the job log, marked with `💭`, next to its answers and the tool calls. `false` hides it |
| `AGENT_DATA_DIR` | `/data` (CLI persistent memory, used if the directory exists) |
| `AGENT_MCP_DENY` | `(^\|__)(ask_user\|question\|task)$`; comma-separated regexes matched against the namespaced MCP tool names (`mcp__server__tool`) of job agents, `none` disables the list |
| `AGENT_MCP_CONFIG` | `/etc/agent/mcp_servers.json:$AGENT_STATE_DIR/mcp_servers.json:$AGENT_WORKDIR/mcp.json` (merged, later wins; the tester pipeline adds `/etc/agent/mcp_servers.tester.json` after the first) |

The skill library is the first directory of `/SKILLS` (`C:\SKILLS` on Windows), `../../data/SKILLS`, `./data/SKILLS` and `./prompts/SKILLS` (relative to the working directory); without one the prompts tell the agents to skip the skills step. The image installs the legacy background-process helpers at `/app/mcp/run.sh` (also `/usr/local/bin/run.sh`) and `/app/mcp/stop.sh`.

`bash_execute` runs builds and servers in the background (see `AGENT_BG_MAX_SECONDS`): the tool returns the pid and the log file, the exit code is the last line of that log, and a process that outlives its deadline is killed. Wait for it with `process_wait` (pid): it returns as soon as the process exits, with the exit code and the end of the log. A command that starts with `sleep N` (N ≥ 10, after optional `cd`s) while background processes run waits for them instead, at most N seconds. To wait for anything else (a service getting healthy, a scheduled run showing up), `wait_until` runs a check command every few seconds and returns as soon as it exits 0. A fixed `sleep` longer than `AGENT_MAX_SLEEP_SECONDS` (default 30) is not executed: the agent gets a note pointing it to `wait_until` / `process_wait` (a `sleep` inside a `do … done` poll loop is fine). Peek at a log with `tail -n 50 <log>`, never with `cat <log>`: that blocks until the process exits. Compound commands are split so only the final build goes to the background: at newlines and, for simple commands without `if`/`for`/subshells, at top-level `;` and `&&` (with `&&` the build only starts when the part before it succeeded). Every native tool gives up when the workspace does not answer (a hung FUSE mount): `bash_execute` touches the working directory only inside its timeout, and the file tools run under a 90s deadline.

### Per-phase LLM endpoints

The orchestrator sets these per phase (`PHASE` is `BLUEPRINT`, `EXECUTION`, `REVIEW` or `DOCUMENTATION`):

| Variable | Meaning |
|---|---|
| `AGENT_LLM_<PHASE>_KIND` | `openai_compat` (default), `anthropic`, `azure_openai`, `azure_foundry`, `anthropic_foundry` or `github_copilot`; a phase counts as configured when `KIND` or `BASE_URL` is set |
| `AGENT_LLM_<PHASE>_DIALECT` | `openai_chat` (default) or `openai_responses`; `anthropic` for the Anthropic kinds (their default) |
| `AGENT_LLM_<PHASE>_BASE_URL` | root URL without the API path; defaults: `https://api.anthropic.com` (anthropic), `https://api.githubcopilot.com` (github_copilot) |
| `AGENT_LLM_<PHASE>_API_VERSION` | appended as `?api-version=` (Azure / Foundry kinds) |
| `AGENT_LLM_<PHASE>_AUTH` | `api_key` (default with a key), `none` (default without) or `entra` (Azure / Foundry kinds) |
| `AGENT_LLM_<PHASE>_API_KEY` / `_API_KEY_NAME` | key; sent as `Authorization: Bearer <key>` (`api-key` for Azure, `x-api-key` + `anthropic-version` for Anthropic) unless a header name is set (`<name>: <key>`); for `github_copilot` a fine-grained PAT with the *Copilot Requests* permission |
| `AGENT_LLM_<PHASE>_ENTRA_{TENANT_ID,CLIENT_ID,CLIENT_SECRET,SCOPE}` | Entra ID client credentials (`auth=entra`); scope defaults to `https://cognitiveservices.azure.com/.default` (`https://ai.azure.com/.default` for anthropic_foundry); tokens are cached until 60 s before expiry |
| `AGENT_LLM_<PHASE>_MODEL` | overrides the handshake model of the phase's roles |
| `AGENT_LLM_<PHASE>_PROVIDER` | stripped as `<provider>/` from handshake models when the phase has no model |
| `AGENT_LLM_<PHASE>_CONTEXT_TOKENS` | context window of the phase's model in tokens (integer; values below 2048 are ignored); sizes compaction of the phase's roles, else `AGENT_MAX_CONTEXT_TOKENS` |
| `AGENT_LLM_<PHASE>_MAX_OUTPUT_TOKENS` | Responses `max_output_tokens`, Anthropic `max_tokens` (default 8192); not sent on Chat Completions |
| `AGENT_LLM_<PHASE>_REASONING_EFFORT` | `none`, `minimal`, `low`, `medium` or `high`: Chat `reasoning_effort`, Responses `reasoning.effort`, Anthropic extended thinking (budget 1024/2048/8192/24576 tokens, at most `max_tokens`-1024); empty or `none` sends nothing |

URLs: `openai_compat` / `github_copilot` → `<base>/chat/completions` or `<base>/responses`; `azure_openai` → `<base>/openai/v1/chat/completions` or `…/responses`; `azure_foundry` → `<base>/chat/completions` or `<base>/responses`; `anthropic` / `anthropic_foundry` → `<base>/v1/messages`. GitHub Copilot sends the PAT directly as a bearer token with `Copilot-Integration-Id: copilot-developer-cli` (no token exchange), see `internal/llm/copilot.go`.

Roles map to phases: coordinator and planner use `BLUEPRINT`; implementer, testprep, setup and general use `EXECUTION`; reviewer uses `REVIEW`; documenter uses `DOCUMENTATION`. The CLI uses `EXECUTION`. A role whose phase is not configured uses the global `AGENT_API_*` settings. Roles with the same endpoint, key and model share one client.

## Session server

`agent-cli -session-server -port 0 -workdir <dir> [-allow-path <dir>]...` binds `127.0.0.1` (port 0 = any free port), prints exactly one line `session-server listening on http://127.0.0.1:<port>` to stdout and exits on SIGINT/SIGTERM or when stdin closes. It needs no `AGENT_API_*` / `AGENT_LLM_*` settings: every message carries its endpoint.

| Request | Response |
|---|---|
| `GET /healthz` | `{"ok":true}` |
| `POST /session` `{"title"?}` | `{"id":"…"}` |
| `POST /session/{id}/message` `{"text","endpoint","system"?,"max_steps"?}` | blocks until the turn ends: `{"text","usage":{"input_tokens","output_tokens","cached_tokens","reasoning_tokens"}}`; errors `{"error"}` (400 bad request, 409 busy or `aborted`, 502 LLM failure) |
| `GET /session/{id}/message` | `{"messages":[{"role","text","tool_calls":[{"id","name","arguments"}],"tool_call_id","is_error"}],"busy"}` (includes the running turn) |
| `POST /session/{id}/abort` | `{"ok":true}`; cancels the running message |
| `DELETE /session/{id}` | `{"ok":true}` |

`endpoint` is the shared endpoint object (the `AGENT_LLM_<PHASE>_*` fields in snake_case: `kind`, `dialect`, `base_url`, `api_key`, `model`, `context_tokens`, …). Each session keeps its conversation (compacted at `context_tokens`) and runs the agent loop with the native tools (`bash_execute`, `read_file`, `write_file`, `replace_file_content`, `list_directory`, `grep_search`, `git_inspect`, `todo_write`); no MCP, no subagents. The file tools may only access the workdir, the `-allow-path` directories and the temp dir. Sessions run in parallel; one message at a time per session. `max_steps` defaults to 200.

## MCP servers

The image configures `fetch` in `/etc/agent/mcp_servers.json`. Tester jobs also get `controller` (desktop: mouse, keyboard, AT-SPI `elements()`, screenshots) and `playwright` (headed Chromium on the Xvfb display) from `/etc/agent/mcp_servers.tester.json`; only the entry tester sees those two, not the planner or verdict agent. To add servers or override them, use `$AGENT_STATE_DIR/mcp_servers.json` or `/repo/mcp.json`. See `examples/mcp_servers.json`.

Each server entry is either:
- a **command-based** server (`command` set), which runs over stdio, or
- a **URL-based** server (`url` set), which uses Streamable HTTP. With no `transport` set, it falls back to legacy SSE.

Optional keys: `env`, `cwd`, `headers`, `insecure_skip_verify`, `timeout`, `disabled`. `${VAR}` and `${VAR:-default}` are expanded from the environment. In server mode the MCP servers start in the background, and the job waits for them.

## CLI

REPL commands: `/sessions`, `/new [title]`, `/switch <n|id>`, `/tools`, `/context`, `/compact`, `/exit`.

Flags: `-p`, `-session new|last|<id>`, `-resume`, `-workdir`, `-model`, `-api-base`, `-max-steps`, `-v`, `-validate <file|->` (validate a workflow YAML and exit), `-analyze-tokens <file|->` (print the token report of a token log, see `AGENT_TOKEN_LOG`).

## Development

```bash
docker run --rm -v "$PWD:/src" -w /src golang:1.24-bookworm go test -race ./...
```

| Path | Contents |
|---|---|
| `cmd/agent` | entry point: `serve.go` (server mode), `main.go` (CLI) |
| `internal/server` | WebSocket (OpenVelo protocol) + SSE endpoints |
| `internal/events` | event bus with replay; coalescing stdout writer |
| `internal/job` | OpenVelo job: workflow engine, git, setup, coordinator/subagents, gates, push |
| `internal/workflow` | workflow schema, validation, `schema.json`, embedded system workflows |
| `internal/repohost` | create and merge PRs (GitHub, Gitea, Bitbucket, Azure DevOps) |
| `internal/workers` | subagent manager and coordinator tools |
| `internal/orchestrator` | ReAct loop, system prompts, terminal/event UI |
| `internal/llm` | streaming client (chat completions and Responses API) |
| `internal/context` | token counting, clamping, compaction, stale tool-output clearing, image pruning |
| `internal/tools` | native tools (bash, files, grep, list) |
| `internal/mcp` | MCP client: stdio, Streamable HTTP, SSE |
| `internal/session` | session transcripts |
