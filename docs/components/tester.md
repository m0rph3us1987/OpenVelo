# Tester

Test jobs (`jobs.type = 'test'`) run in the **agent2** image (`components/agent2`). They use the project's
**tester workflow**, chosen in Project Settings → Execution. The system `tester` workflow is the default. The legacy
TypeScript tester component (`components/tester`, image `openvelo-tester:linux`) has been removed.

## How a test job runs
1. web-ui resolves the project's tester workflow and sends its YAML in `job_list` (`workflow_name`, `workflow_kind`,
   `workflow_yaml`). The orchestrator derives the container kind from `workflow_kind`.
2. A `tester` container gets `JOB_KIND=tester`, `TESTER_PORT` and `PORT_VNC`. Its entrypoint starts the X desktop
   (Xvfb, openbox, AT-SPI, x11vnc) and the Python **controller** MCP server (`components/agent2/docker/mcp`). That
   server wraps the AT-SPI accessibility tree and X11 helpers. Playwright MCP covers web flows.
3. The orchestrator sends the workflow YAML in the handshake (`config.workflow`). agent2 runs it with its step engine.

## System `tester` workflow
See `components/web-ui/workflows/tester.yaml`:
- `setup`
- `tester.wipe`: removes stale verdicts
- `tester.plan`: splits the test plan into entries, or resumes from `passed_tests`
- `tester.entries`: one fresh tester agent per entry, up to 3 attempts each
- `tester.verdict`: aggregates the entry verdicts into the final verdict

The finish message carries `verdict` (`pass`|`fail`), `summary` and `passed_tests`. A failing test is
`status:"success"` with `verdict:"fail"`, and web-ui then creates a self-healing fix job.

Custom tester workflows are created by cloning `tester` in the web-ui workflow editor (`/workflows`). The schema
(`components/agent2/internal/workflow/schema.json`) lists the builtins a tester workflow must contain.
