# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

`agent-cli` (Go module `agent-cli`) is an autonomous coding agent shipped as one static binary inside a root Docker image with a dev toolchain (Go, Node 22, Python, .NET 10). The image is built as `openvelo-agent2:linux` (`npm run docker-image-agent2-linux` in the repo root, which stages `gbfs-binary` first) and **replaces OpenVelo's TypeScript/opencode agent** (`../agent`). The OpenVelo Go orchestrator (`../orchestrator`) starts one container per job, connects to its WebSocket on port 3001 and relays the events. README.md documents the wire protocol, env vars and job flow; keep it in sync when they change.

## Commands

The host Go is 1.22, but `go.mod` needs 1.24, so use Docker. The named volumes cache modules and builds:

```bash
G='docker run --rm -v "$PWD:/src" -w /src -v agent-gomod:/go/pkg/mod -v agent-gocache:/root/.cache/go-build golang:1.24-bookworm'
eval $G go test -race ./...                                   # all tests
eval $G go test -race ./internal/job -run TestRemoteJobWithSubagent -v
eval $G sh -c 'gofmt -l . ; go vet ./...'
(cd ../.. && npm run gbfs:stage -- agent2) && docker build -t openvelo-agent2:linux .
```

- The `internal/job` tests run real git against local bare repos (`file://`) with a scripted fake LLM. Copy that pattern for new pipeline tests: `pipe` in `job_test.go` scripts a whole job (coordinator completes every stage, implementer `work`, reviewer `verdict`, documenter `docs`) with hooks (`coord`, `sub`, `task`) to override single steps; `coordStage` tells the coordinator's current stage/attempt/step, `stageSeq` renders the stage events.
- `cmd/mcp-echo` together with `internal/mcp/mcptest` tests the MCP client.

## Architecture

- **Three modes** (`cmd/agent`):
  - `serve.go` (`-serve` / `AGENT_SERVE=true`, the image default) waits for one handshake, runs one `job.Job`, publishes `finish` and exits.
  - `main.go` is the CLI: REPL or `-p`, one agent loop, sessions without routing. `-p` always forces CLI mode.
  - `sessionserver.go` (`-session-server -port 0 -workdir D [-allow-path P]...`) runs `internal/sessionsrv`: the web-ui's local HTTP session API (one `orchestrator.Agent` per session, native tools confined by `tools.NativeConfined` to workdir + allow paths + temp dir, LLM client per request endpoint). Prints `session-server listening on http://127.0.0.1:<port>`, exits on stdin EOF or SIGINT/SIGTERM.
- **Event bus** (`internal/events`): every observable thing is a `Bus.Publish(type, data)`.
  - `events.Writer` coalesces terminal text into `stdout` events.
  - `orchestrator.UI` both prints and publishes (`delta`, `thinking`, `tool_call`, `tool_result`, `notice`) when its `Events` field is set.
  - `internal/server` forwards only `events.Forwarded` types to the orchestrator WebSocket, keeping OpenVelo's exact JSON shapes (`Event.JSON`: `finish` and `checkpoint_done` have no timestamp). SSE gets every type.
  - `Bus.AddSecret` masks the repo PAT in all event fields.
- **Job** (`internal/job`): deterministic Go wraps one LLM-driven middle.
  - Deterministic parts:
    - `git.go`: repository mode (gbfs or clone), staging and work branch, checkpoint resume, commit/rebase/push (legacy `finish()` base-ref logic).
    - `gbfs.go`: gbfs mount of `/shared_repo`'s staging view at `/repo` behind the `Mounter` interface (tests use a clone-based fake; `scripts/gbfs-smoke.sh` runs the `gbfssmoke`-tagged test against the real binary), remote-wins staging reset, `CheckGbfs`.
    - `setup.go`: `setup.sh` (repo root, `.openvelo/` fallback) → build → test loop, the setup agent's `setup_verdict` (5 verdicts, `/tmp/VERDICT` fallback), .NET NuGet feeds.
    - `exec.go`: `runBounded` (`AGENT_CMD_TIMEOUT`, process-group kill, "Command timed out."), `buildTest` (watch flags stripped), heartbeat lines while commands or `subagent_wait` block.
    - **Workflow engine** (`engine.go` `runWorkflow`/`runSteps`): the job's control flow is a declarative workflow (`internal/workflow`, YAML) — no hardcoded pipeline. The handshake's `workflow` (YAML text) is parsed and validated in `New` (`loadWorkflow`, `workflow.go`; invalid → `finish` status error "handshake workflow: …"), else `workflow.Default(kind)` (pipeline `tester` → `tester`, else `coder`). Steps are `builtin` (`builtins.go`: workdir, setup, build_test, commit_docs, push, tester.wipe/plan/entries/verdict), `coordinator` (a stage turn of the one coordinator), `agent` (fresh task agent of a role, `steps.go`) or `run` (bash). Routes evaluate Go conditions (`gates.go` `conditions`: blocked, failed, fresh/exists/json/review_failed/contains on artifacts, `!` negation). `attempt: true` steps count rounds up to `MaxRetries` (→ `maxRetries(exhausted)`). `outcome: tester` (`outcomeReporters`) fills the tester finish fields. Adding a builtin/condition/outcome means: implement it here, register it in `internal/workflow/registry.go`, regenerate `schema.json` (`UPDATE_SCHEMA=1 go test ./internal/workflow`); `TestRegistriesMatchSchema` and `TestSchemaJSONCurrent` catch drift.
    - The `coder` system workflow is the legacy `execute()`: setup, then rounds of blueprinting (require: fresh plan; `[ALREADY_IMPLEMENTED]` → testing) → implementing (`blocked` → blueprinting) → testing (`build_test`: `git add -A`, test-prep agent, bounded build/test; failure → blueprinting) → reviewing (old verdict removed first; review_failed → blueprinting), then documenting, `commit_docs` and `push`. `pipeline.go` keeps the coordinator stage mechanics (`stageTurn`, `complete_stage`, `allowRole`); `pipeline_tester.go` the tester builtins (plan, per-entry 3 attempts with `passed_tests` resume, verdict aggregation).
    - **System workflows** live in `../web-ui/workflows/{coder,tester}.yaml` (source of truth; the web-ui DB re-seeds from them). `internal/workflow/workflows/` holds byte-identical embedded copies — edit both (`TestEmbeddedMatchWebUI`). Prompts are inline role `prompt_text`. `go run ./cmd/agent -validate file.yaml` checks a workflow (JSON `{ok,errors}`).
    - `policy.go`: `registryFor(role, owner)` builds every agent's tools from the workflow role (`tools`, `write` rules with optional `stages`, `mcp_deny`). Read-only roles (coordinator, planner, reviewer, documenter) get `tools.ReadOnly` plus write tools behind a `tools.Guard` (plan file / review file / `docs/`); the others get `tools.NativeWith` with writes confined to repo, `/tmp`, `/data` (bash is not confined). Also the coordinator's `install_tool` (allowlisted installers, no shell; tests inject `Job.installRun`) and the `AGENT_MCP_DENY` filter.
    - `telemetry.go`: `plan` (merged `todo_write` lists), `usage` (all agents via `Agent.OnUsage`, legacy semantics) and `context` (coordinator `Agent.Usage()` from `OnStep`) events, each published only on change.
    - `internal/repohost`: create and merge the PR.
  - The coordinator (`agents.go`) is ONE persistent `orchestrator.Agent` across the job: each coordinator stage is a `[Harness] Stage: <name> (attempt n/max)` user turn (`stageTurn`; the job brief rides on the first). It ends a stage with `complete_stage` (rejects wrong stage, running subagents, missing artifact), which sets `pipeState` so `Agent.Halt` ends the turn; otherwise 2 nudges, then the gates decide. One retry of the stage after an LLM/transport error. `CoordinatorMaxSteps` is per stage.
    - Stage-dependent rules are checked at call time so the system prompt and tool list stay byte-identical: `workers.CoordinatorOptions.AllowRole` (`allowRole`, roles per stage from the coordinator step's `roles`) and the coordinator's plan write guard (blueprinting only).
    - The coordinator is read-only (no shell, no git); `install_tool` only for subagents blocked by a missing tool.
    - `retriesError` (`maxRetries(...)`) maps to `finish.maxRetriesReached`.
  - Without `repo_url` the job runs locally on the workdir (no setup, git, test-prep agent, docs commit or PR).
- **Subagents** (`internal/workers`):
  - `Manager.SpawnRole` queues the job and `startNext` runs it as a goroutine. Each has its own `Agent`, its own shell rooted at the **shared** repo, and an optional session transcript.
  - The queue is FIFO and `Manager.Max` (`AGENT_MAX_SUBAGENTS`, default 1) is how many jobs may run at once: with the default the subagents run **one at a time** and a spawn during a running job is queued, not rejected. `Active()` counts running + queued (`complete_stage` and `stopSubagents` use it), `Running()` only the running ones.
  - The coordinator talks to them through `CoordinatorTools`. `subagent_wait` blocks on `Manager.Wait()`, so orchestration happens inside one `Agent.Run`.
  - A finished job's event is queued under the same lock as its state change, so `Wait` can't miss it.
  - Role prompts are ports of the legacy agent's prompts (`../agent/prompts`), inline as the workflow roles' `prompt_text`, rendered with `{{KEY}}` placeholders and `{{#KEY}}…{{/KEY}}` / `{{^KEY}}…{{/KEY}}` sections (`renderText`). `roleIntro` (prompt + `note`) goes into `Runtime.Intro`, in front of the brief. The harness's own task agents (`newTaskAgent`: `setup`, `testprep`, tester roles) run on `taskPrompt` (role `intro` + prompt). Never hardcode paths in prompts (`TestPromptsNoHardcodedPaths`): `{{PLAN_PATH}}`, `{{REVIEW_PATH}}`, `{{SKILLS_PATH}}` (`resolveSkillsDir`, empty = unavailable), `{{DATA_PATH}}`, `{{REPO_PATH}}`.
- **ReAct loop** (`internal/orchestrator/loop.go`):
  - The loop streams the completion, runs tool calls concurrently and appends the results. It compacts the context when needed, and drains `Inbox` (labelled by `InboxLabel`) before each step. `Halt`, if set, is checked after each round of tool calls and ends `Run` early.
  - `Chatter.Chat` takes `llm.Sinks{Text, Reasoning}`: the answer and the models reasoning (thinking) text are streamed to the UI (`UI.Stream` / `UI.Thinking`). A reasoning model that answers with a tool call has no answer text, so the reasoning is what the job log shows; `UI.ShowReasoning` (`AGENT_SHOW_REASONING`) prints it, marked with `💭`. A provider that does not stream the reasoning has it printed once at the end of the request.
  - `OnRequest` gets a `RequestStat` per LLM request (step and summary); the job turns it into `tokenlog` records (`llm_request` event, `AGENT_TOKEN_LOG` JSONL, end-of-job token report, `-analyze-tokens`). `Reset` replaces the history after the system prompt (the job's coordinator stage reset, `job/stagerecap.go`). `CacheKey` is sent as `prompt_cache_key` (OpenAI dialects; dropped and remembered on a 400 that names it).
  - **System prompts must stay byte-identical across requests** (no timestamps or counters) so prompt caches hit. Put per-job data in the user turns (`coordinatorBrief`, `stageTurn`), never in the system prompt.
- **Context engine** (`internal/context`, imported as `ctxengine`):
  - tiktoken token counting
  - tool output clamped to the first 30 and last 70 lines (tools can opt out via `Unclamped` / `Func.NoClamp`)
  - LLM-summarized compaction that keeps the last `KeepUnits` tool-call units
  - `Clearer` (`clear.go`, `Compactor.Clear`): before each step, stubs large tool outputs outside the newest units, in batches (`AGENT_CLEAR_TOOL_*`). It edits older messages and so breaks the prompt cache from there; keep it batched
  - `Sanitize` repairs orphaned tool calls
- **LLM client** (`internal/llm`):
  - `NewClientWith(Options)` takes full endpoint URLs, the API type (`auto`/`chat`/`responses`), the key and key header name, the model and an idle timeout. `NewClient(base, key, model)` is the legacy wrapper (a base ending in `/responses` selects the Responses API).
  - Chat Completions, streaming or blocking (it falls back to blocking automatically). Chat streaming sends `stream_options.include_usage` (dropped and remembered if the server rejects it).
  - `Usage` carries cached, cache-write and reasoning tokens from both APIs; `orchestrator.Agent.OnUsage` receives it per completion (and per compaction summary). The `usage` event's input already includes the cache counters, so total = input + output.
  - Anthropic prompt caching uses all 4 breakpoints: tools, system, the end of the turn before the last assistant turn (the previous request's cache entry) and the end of the conversation.
  - Retries (429/408/409/5xx, network, idle timeout) happen only before any text was streamed. `PolicyError` (policy markers in an HTTP body or mid-stream error event, or `content_filter` finish/incomplete reason) is never retried and rolls back the rejected turn.
  - `llm_test.go` + `conformance_test.go`: the conformance suite runs every scenario against httptest fixtures for both APIs; add new client behaviour there.
- **LLM config** (`internal/config`): `LLMFor(role)` resolves `AGENT_LLM_<PHASE>_*` (role→phase via the job workflow's role `phase`, `LLMForPhase`; `PhaseFor` is the fallback without a job), falling back to the global `AGENT_API_BASE`/`AGENT_API_KEY`/`AGENT_API_TYPE` (`GlobalEndpoint`, an `openai_compat` endpoint). Endpoints are `llm.Endpoint` (the shared JSON endpoint object: kind, dialect, base_url, auth, …); `llm.NewClientForEndpoint` builds the URL (`Endpoint.URL`), the `Authorizer` (bearer / custom header / Azure `api-key` / Anthropic `x-api-key` / Entra client credentials in `entra.go` / GitHub Copilot PAT in `copilot.go`) and picks the dialect (Chat, Responses or Anthropic Messages in `anthropic.go`; signed thinking blocks ride in `Message.Thinking` and are replayed). `cmd/agent/llmclients.go` caches one client per endpoint; `job.Options.LLM(role, model)` and `job.Options.RoleModel` (phase model overrides handshake models). The handshake's `agent_max_timeout` (else `AGENT_MAX_TIMEOUT`) becomes the client idle timeout. `ContextTokensFor(role)` is the role's context window (phase `_CONTEXT_TOKENS` → `AGENT_MAX_CONTEXT_TOKENS` → `ctxengine.DefaultMaxTokens`); `job.Options.NewCompactor(role)` sizes each agent's compactor with it, and the CLI uses the `general` role.
- **Process groups:** `internal/tools/proc_*.go` and `internal/job/proc_*.go` run commands in their own process group so a timeout kills the whole tree. `job.run` also sets `WaitDelay`, so background children holding the pipes can't hang the gate.
- **Background processes** (`internal/tools/background.go`, `command.go`): `bash_execute` runs builds and servers detached (via `run.sh`, or its own launcher) and returns the pid and the log path; `process_wait` blocks until such a process exits and returns its exit code and log tail, and a leading `sleep N` in `bash_execute` is turned into that wait (`sleepThenPoll`) so agents don't poll. `wait_until` polls a check command until it exits 0; `sleepRefusal` (`longSleep`, `AGENT_MAX_SLEEP_SECONDS`, default 30) refuses any other command (or the foreground prefix of a backgrounded one) with a top-level `sleep` longer than the limit; sleeps inside `do … done` are allowed. The registry kills a process that outlives `AGENT_BG_MAX_SECONDS` (default 30m) and marks its log. `splitBackgroundCommand` sends only the last statement of a compound command to the background (split at newlines, and at top-level `;`/`&&` when `hasCompound` is false; `&&` starts the build only if the prefix succeeded), so the file writes in front of a build run in the foreground. `shell.Run` gives up on a process that ignores the kill (uninterruptible I/O on a hung filesystem) instead of blocking the agent for good, and touches the cwd only inside the bash script (an in-process `os.Stat` on a hung FUSE mount never returns); the in-process file tools are wrapped by `Shell.bounded` (`fsguard.go`, `fsToolTimeout`). gbfs no longer implements `flock` (the kernel handles it locally): forwarding a blocking flock on its single FUSE thread deadlocked the mount when two cargo builds shared `target/`. Log names come from the program the command runs (`logBaseName`), never from every line of a multi-line command.

## OpenVelo integration contract

- **Don't change these without changing the orchestrator** (`../orchestrator/internal/agentws`, container env in `../orchestrator/internal/docker/agent.go` `agentEnv`):
  - The WebSocket is at path `/`, with one client and no auth.
  - Messages in: `handshake` / `checkpoint`.
  - Messages out: `stdout` / `stage` / `plan` / `usage` / `context` / `checkpoint_done` / `finish` (shapes: `AgentIncomingMessage` in `agentws/protocol.go`; `internal/job/telemetry_test.go` decodes into a copy of it).
  - The agent exits when the handshake client disconnects.
- **Other constraints:**
  - The listener must be up within about 10s of container start, because the orchestrator retries for 10 × 1s. That is why MCP servers start in the background.
  - The orchestrator sets `AGENT_LLM_<PHASE>_{PROVIDER,MODEL,KIND,DIALECT,BASE_URL,API_VERSION,AUTH,API_KEY,API_KEY_NAME,ENTRA_TENANT_ID,ENTRA_CLIENT_ID,ENTRA_CLIENT_SECRET,ENTRA_SCOPE,CONTEXT_TOKENS,MAX_OUTPUT_TOKENS,REASONING_EFFORT}` (configured when KIND or BASE_URL is set) (PHASE = BLUEPRINT, EXECUTION, REVIEW, DOCUMENTATION) for each phase with a Providers-configured endpoint, plus `AGENT_MAX_RETRIES` / `AGENT_MAX_TIMEOUT`. The global `AGENT_API_BASE` / `AGENT_API_KEY` / `AGENT_MODEL` / `AGENT_PROVIDER` / `AGENT_API_TYPE` are the fallback. Handshake model names are kilo-style `provider/model`.
- **Line endings:** OpenVelo's files use CRLF. Preserve them when you edit that repo.

## Local files to be careful with

- The `.env*` files contain endpoints and keys. `.env.agent0`–`.env.agent3` are leftovers from the removed swarm mode and are unused.
- `repo/`, `state/`, `data/`, `workspace/` and `swarm/` hold runtime data and are gitignored.
