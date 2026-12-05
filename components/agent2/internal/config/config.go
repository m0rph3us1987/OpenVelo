// Package config loads agent settings from environment variables and CLI flags.
// Flags always take precedence over environment variables.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/llm"
)

// TesterMCPConfig is the MCP config baked into the image for the tester
// pipeline: the controller (desktop) and playwright (browser) servers.
const TesterMCPConfig = "/etc/agent/mcp_servers.tester.json"

// Config holds every runtime setting of the agent.
type Config struct {
	APIBase          string
	APIKey           string
	Model            string
	Provider         string              // "<provider>/" is stripped from handshake model names
	APIType          string              // AGENT_API_TYPE: auto (legacy "/responses" suffix detection), chat or responses
	Phases           map[string]PhaseLLM // AGENT_LLM_<PHASE>_*: per-phase endpoints from the orchestrator
	MaxContextTokens int                 // AGENT_MAX_CONTEXT_TOKENS; a phase's _CONTEXT_TOKENS wins (ContextTokensFor)
	CompactThreshold float64
	PersonalityPath  string
	Workdir          string // the repository / working directory
	StateDir         string
	ClearKeep        int    // AGENT_CLEAR_TOOL_KEEP: newest units whose tool outputs are never cleared (8; <0 = clearing off)
	ClearMinTokens   int    // AGENT_CLEAR_TOOL_MIN_TOKENS: smallest tool output cleared (1000)
	ClearTrigger     int    // AGENT_CLEAR_TOOL_TRIGGER: clear once this many tokens are clearable (15000)
	StageReset       bool   // AGENT_COORDINATOR_STAGE_RESET: later coordinator stages start from brief + recap (default true)
	TokenLog         string // AGENT_TOKEN_LOG: per-request JSONL token log of a served job ("" = <StateDir>/tokens-<JOB_ID>.jsonl, "off" = none)
	MaxSteps         int
	MCPConfigPaths   []string
	MCPDeny          []*regexp.Regexp // AGENT_MCP_DENY: MCP tools hidden from job agents (nil = the job default)

	Vision  bool   // send tool images to the model
	DataDir string // persistent memory/knowledge directory (interactive CLI)

	// Session server mode (-session-server): local HTTP API on 127.0.0.1:Port
	// for the web-ui; file tools confined to Workdir, AllowPaths and the
	// temp dir.
	SessionServer bool
	AllowPaths    []string

	// Server mode: WebSocket (OpenVelo agent protocol) + SSE on Port.
	Serve               bool
	Port                int
	JobID               string
	Pipeline            string // "agent" (default) or "tester" — chosen from JOB_KIND / AGENT_PIPELINE in serve.go
	MaxRetries          int    // build/test/review gate attempts per job (agent) or setup retries (tester)
	MaxTimeout          int    // AGENT_MAX_TIMEOUT: seconds without LLM output (0 = none); the handshake's agent_max_timeout wins
	MaxSubagents        int    // subagents that may run at the same time (<= 0: unlimited)
	SubagentMaxSteps    int
	CoordinatorMaxSteps int

	// Tester-pipeline per-role max-step overrides. Each default is generous
	// because each tester entry runs in its own fresh subagent and may need
	// many tool calls. The verdict role is small and bounded.
	TesterPlannerMaxSteps int // AGENT_TESTER_PLANNER_MAX_STEPS
	TesterEntryMaxSteps   int // AGENT_TESTER_ENTRY_MAX_STEPS
	TesterVerdictMaxSteps int // AGENT_TESTER_VERDICT_MAX_STEPS

	CmdTimeout time.Duration // AGENT_CMD_TIMEOUT: bound of setup.sh / build / test (seconds or a Go duration; default 300s)

	// Repository mode (server jobs): AGENT_REPO_MODE gbfs|clone ("" = gbfs
	// when SharedRepoPath exists, else clone); SHARED_REPO_PATH (/shared_repo).
	RepoMode       string
	SharedRepoPath string

	RepoAPIBase string // REPO_API_BASE: API root of the repository host (e.g. GitHub Enterprise)

	Session string // "new", "last" or a session id (interactive CLI)

	Prompt  string // one-shot prompt; empty means interactive REPL
	Verbose bool
	// ShowReasoning prints the models reasoning (thinking) text in the job
	// log (AGENT_SHOW_REASONING).
	ShowReasoning bool
}

// Load reads the environment, then applies CLI flags from args.
func Load(args []string) (*Config, error) {
	c := &Config{
		APIBase:          strings.TrimRight(env("AGENT_API_BASE", ""), "/"),
		APIKey:           env("AGENT_API_KEY", "local"),
		Model:            env("AGENT_MODEL", ""),
		Provider:         env("AGENT_PROVIDER", ""),
		APIType:          strings.ToLower(env("AGENT_API_TYPE", llm.APIAuto)),
		Phases:           LoadPhases(os.Getenv),
		PersonalityPath:  env("AGENT_PERSONALITY_PATH", "/etc/agent/PERSONALITY.md"),
		Workdir:          env("AGENT_WORKDIR", env("REPO_PATH", "/repo")),
		StateDir:         env("AGENT_STATE_DIR", "/root/.agent_state"),
		TokenLog:         strings.TrimSpace(env("AGENT_TOKEN_LOG", "")),
		ClearKeep:        ctxengine.DefaultClearKeep,
		ClearMinTokens:   ctxengine.DefaultClearMin,
		ClearTrigger:     ctxengine.DefaultClearTrigger,
		StageReset:       envBool("AGENT_COORDINATOR_STAGE_RESET", true),
		MaxContextTokens: ctxengine.DefaultMaxTokens,
		CompactThreshold: ctxengine.DefaultThreshold,
		MaxSteps:         50,
		Vision:           envBool("AGENT_VISION", false),
		ShowReasoning:    envBool("AGENT_SHOW_REASONING", true),
		DataDir:          env("AGENT_DATA_DIR", "/data"),
		Serve:            envBool("AGENT_SERVE", false),
		Port:             3001,
		JobID:            env("JOB_ID", "0"),
		MaxRetries:       3,
		MaxSubagents:     1,
		SubagentMaxSteps: 150,
		Session:          env("AGENT_SESSION", "new"),
	}
	c.CoordinatorMaxSteps = 200
	c.CmdTimeout = 300 * time.Second
	c.RepoMode = strings.ToLower(strings.TrimSpace(env("AGENT_REPO_MODE", "")))
	c.SharedRepoPath = env("SHARED_REPO_PATH", "/shared_repo")
	c.RepoAPIBase = strings.TrimRight(env("REPO_API_BASE", ""), "/")

	var errs []error
	intEnv := func(key string, dst *int) {
		if v := os.Getenv(key); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key, err))
				return
			}
			*dst = n
		}
	}
	intEnv("AGENT_MAX_CONTEXT_TOKENS", &c.MaxContextTokens)
	intEnv("AGENT_MAX_STEPS", &c.MaxSteps)
	intEnv("MAX_RETRIES", &c.MaxRetries) // TS agent fallback name
	intEnv("AGENT_MAX_RETRIES", &c.MaxRetries)
	intEnv("AGENT_MAX_TIMEOUT", &c.MaxTimeout)
	intEnv("AGENT_MAX_SUBAGENTS", &c.MaxSubagents)
	intEnv("AGENT_SUBAGENT_MAX_STEPS", &c.SubagentMaxSteps)
	intEnv("AGENT_COORDINATOR_MAX_STEPS", &c.CoordinatorMaxSteps)
	intEnv("AGENT_CLEAR_TOOL_KEEP", &c.ClearKeep)
	intEnv("AGENT_CLEAR_TOOL_MIN_TOKENS", &c.ClearMinTokens)
	intEnv("AGENT_CLEAR_TOOL_TRIGGER", &c.ClearTrigger)
	// Operator overrides of the tester workflow roles' max_steps (the
	// system workflow's defaults: planner 20, tester 300, verdict 10).
	intEnv("AGENT_TESTER_PLANNER_MAX_STEPS", &c.TesterPlannerMaxSteps)
	intEnv("AGENT_TESTER_ENTRY_MAX_STEPS", &c.TesterEntryMaxSteps)
	intEnv("AGENT_TESTER_VERDICT_MAX_STEPS", &c.TesterVerdictMaxSteps)
	if c.Pipeline == "" {
		switch strings.ToLower(strings.TrimSpace(os.Getenv("JOB_KIND"))) {
		case "tester", "tester2":
			// Both `tester` (legacy) and `tester2` (the orchestrator's
			// internal alias for the agent2 image running the tester
			// pipeline) select the tester pipeline.
			c.Pipeline = "tester"
		}
		if p := strings.ToLower(strings.TrimSpace(os.Getenv("AGENT_PIPELINE"))); p != "" {
			c.Pipeline = p
		}
	}
	if c.Pipeline == "" {
		c.Pipeline = "agent"
	}
	if c.Pipeline != "agent" && c.Pipeline != "tester" {
		return nil, fmt.Errorf("AGENT_PIPELINE / JOB_KIND must be agent or tester (got %q)", c.Pipeline)
	}
	// The tester drives the GUI by screenshots like the legacy tester
	// (kilo always forwarded MCP images): vision defaults on for it.
	// AGENT_VISION=false turns it off for a model without image input.
	if c.Pipeline == "tester" && os.Getenv("AGENT_VISION") == "" {
		c.Vision = true
	}
	// Port resolution: the orchestrator's SpawnAgent publishes the
	// container's WS port as TESTER_PORT for tester jobs (so the host
	// port equals the in-container port), and as AGENT_PORT for agent
	// jobs. The tester pipeline used to live in a separate image that
	// read TESTER_PORT; now that agent2 runs both pipelines, prefer
	// TESTER_PORT when we're a tester, AGENT_PORT otherwise. The
	// Dockerfile default (3001) is the agent2 WebSocket port.
	if c.Pipeline == "tester" {
		intEnv("TESTER_PORT", &c.Port)
	} else {
		intEnv("AGENT_PORT", &c.Port)
	}
	if v := strings.TrimSpace(os.Getenv("AGENT_CMD_TIMEOUT")); v != "" {
		d, err := parseSeconds(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("AGENT_CMD_TIMEOUT must be a positive number of seconds or a duration (got %q)", v))
		} else {
			c.CmdTimeout = d
		}
	}
	if v, ok := os.LookupEnv("AGENT_MCP_DENY"); ok && strings.TrimSpace(v) != "" {
		deny, err := ParseMCPDeny(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("AGENT_MCP_DENY: %w", err))
		}
		c.MCPDeny = deny
	}
	switch c.RepoMode {
	case "", "gbfs", "clone":
	default:
		errs = append(errs, fmt.Errorf("AGENT_REPO_MODE must be gbfs or clone (got %q)", c.RepoMode))
	}
	if v := os.Getenv("AGENT_COMPACT_THRESHOLD"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			errs = append(errs, fmt.Errorf("AGENT_COMPACT_THRESHOLD: %w", err))
		}
		c.CompactThreshold = f
	}

	fs := flag.NewFlagSet("agent-cli", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.Prompt, "p", "", "run a single prompt non-interactively and exit")
	fs.StringVar(&c.Prompt, "prompt", "", "run a single prompt non-interactively and exit")
	fs.StringVar(&c.Model, "model", c.Model, "model name (overrides AGENT_MODEL)")
	fs.StringVar(&c.APIBase, "api-base", c.APIBase, "API base URL (overrides AGENT_API_BASE)")
	fs.IntVar(&c.MaxSteps, "max-steps", c.MaxSteps, "maximum tool-call iterations per prompt")
	fs.StringVar(&c.Workdir, "workdir", c.Workdir, "working directory / repository")
	resume := fs.Bool("resume", false, "continue the most recently used session (same as -session last)")
	fs.StringVar(&c.Session, "session", c.Session, "session for the first request: new, last or a session id")
	fs.BoolVar(&c.Vision, "vision", c.Vision, "send tool images to the model (needs a vision-capable model)")
	fs.BoolVar(&c.Serve, "serve", c.Serve, "server mode: WebSocket (OpenVelo agent protocol) and SSE on -port")
	fs.IntVar(&c.Port, "port", c.Port, "server mode listen port (overrides AGENT_PORT)")
	fs.BoolVar(&c.SessionServer, "session-server", false, "local session server on 127.0.0.1:-port (0 = any free port)")
	fs.Var((*stringList)(&c.AllowPaths), "allow-path", "session server: extra directory the file tools may access (repeatable)")
	fs.BoolVar(&c.Verbose, "verbose", false, "verbose logging (full tool output, compaction events)")
	fs.BoolVar(&c.Verbose, "v", false, "shorthand for -verbose")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, err
		}
		return nil, fmt.Errorf("%w\n\n%s", err, Usage())
	}
	// Remaining positional args form the prompt: agent-cli "fix the tests"
	if c.Prompt == "" && fs.NArg() > 0 {
		c.Prompt = strings.Join(fs.Args(), " ")
	}
	if *resume {
		c.Session = "last"
	}
	if c.SessionServer {
		c.Serve, c.Prompt = false, ""
	}
	if c.Prompt != "" {
		c.Serve = false // a one-shot prompt always runs the CLI (the image defaults to AGENT_SERVE=true)
	}
	c.APIBase = strings.TrimRight(c.APIBase, "/")
	if v := os.Getenv("AGENT_MCP_CONFIG"); v != "" {
		c.MCPConfigPaths = filepath.SplitList(v)
	} else {
		c.MCPConfigPaths = []string{"/etc/agent/mcp_servers.json"} // baked into the image (fetch)
		if c.Pipeline == "tester" {
			// controller (desktop) + playwright (browser), as the legacy tester
			c.MCPConfigPaths = append(c.MCPConfigPaths, TesterMCPConfig)
		}
		c.MCPConfigPaths = append(c.MCPConfigPaths,
			filepath.Join(c.StateDir, "mcp_servers.json"),
			filepath.Join(c.Workdir, "mcp.json"),
		)
	}

	if !validAPIType(c.APIType) {
		errs = append(errs, fmt.Errorf("AGENT_API_TYPE must be auto, chat or responses (got %q)", c.APIType))
	}
	for _, ph := range PhaseNames {
		if p, ok := c.Phases[ph]; ok {
			if err := p.Validate(); err != nil {
				errs = append(errs, fmt.Errorf("AGENT_LLM_%s_*: %w", ph, err))
			}
		}
		for _, k := range []string{"CONTEXT_TOKENS", "MAX_OUTPUT_TOKENS"} {
			if v := strings.TrimSpace(os.Getenv("AGENT_LLM_" + ph + "_" + k)); v != "" {
				// Too-small context windows (e.g. a provider reporting a tiny
				// window) are ignored by LoadPhases rather than failing the job.
				if n, err := strconv.Atoi(v); err != nil || (n < 0 && k == "MAX_OUTPUT_TOKENS") {
					errs = append(errs, fmt.Errorf("AGENT_LLM_%s_%s must be a non-negative integer (got %q)", ph, k, v))
				}
			}
		}
	}
	if c.APIBase == "" && len(c.Phases) == 0 && !c.SessionServer {
		errs = append(errs, errors.New("AGENT_API_BASE (or AGENT_LLM_<PHASE>_KIND / _BASE_URL) is required"))
	}
	if !c.Serve && !c.SessionServer {
		// The CLI runs one general-purpose agent (EXECUTION phase or global).
		if r, err := c.LLMFor("general"); err != nil {
			if c.APIBase != "" || len(c.Phases) > 0 {
				errs = append(errs, err)
			}
		} else if c.Model == "" && r.Model == "" {
			// In server mode the model can come from the handshake (execution_model).
			errs = append(errs, errors.New("AGENT_MODEL is required"))
		}
	}
	if c.SessionServer && (c.Port < 0 || c.Port > 65535) {
		errs = append(errs, fmt.Errorf("-port must be 0 or a TCP port (got %d)", c.Port))
	}
	if c.Serve && (c.Port < 1 || c.Port > 65535) {
		errs = append(errs, fmt.Errorf("AGENT_PORT must be a TCP port (got %d)", c.Port))
	}
	if c.MaxContextTokens < ctxengine.MinMaxTokens {
		errs = append(errs, fmt.Errorf("AGENT_MAX_CONTEXT_TOKENS must be >= %d (got %d)", ctxengine.MinMaxTokens, c.MaxContextTokens))
	}
	if c.CompactThreshold <= 0 || c.CompactThreshold >= 1 {
		errs = append(errs, fmt.Errorf("AGENT_COMPACT_THRESHOLD must be in (0,1) (got %v)", c.CompactThreshold))
	}
	if c.MaxSteps < 1 || c.SubagentMaxSteps < 1 || c.CoordinatorMaxSteps < 1 {
		errs = append(errs, fmt.Errorf("step limits must be >= 1 (got %d, %d, %d)", c.MaxSteps, c.SubagentMaxSteps, c.CoordinatorMaxSteps))
	}
	if c.MaxRetries < 1 {
		errs = append(errs, fmt.Errorf("AGENT_MAX_RETRIES must be >= 1 (got %d)", c.MaxRetries))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

// parseSeconds accepts "300" (seconds) or a Go duration ("5m", "300s").
func parseSeconds(v string) (time.Duration, error) {
	if n, err := strconv.Atoi(v); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	return time.ParseDuration(v)
}

// Usage returns the CLI help text.
func Usage() string {
	return `Usage: agent-cli [flags] [prompt...]
       agent-cli -serve            (container mode)
       agent-cli -session-server -port 0 -workdir <dir> [-allow-path <dir>]...  (local session server)
       agent-cli -validate <file|-> (check a workflow YAML; prints {"ok","errors"} as JSON)
       agent-cli -analyze-tokens <file|-> (token report of an AGENT_TOKEN_LOG JSONL file)

Flags:
  -serve               server mode: WebSocket at / (OpenVelo agent protocol), SSE at /events
  -port int            server mode listen port (default 3001; -session-server: 0 = any free port)
  -session-server      local HTTP session server on 127.0.0.1 (web-ui planning/verify)
  -allow-path dir      session server: extra directory the file tools may access (repeatable)
  -p, -prompt string   run a single prompt non-interactively and exit
  -model string        model name (overrides AGENT_MODEL)
  -api-base string     API base URL (overrides AGENT_API_BASE)
  -workdir string      working directory / repository (default /repo)
  -max-steps int       maximum tool-call iterations per prompt (default 50)
  -session string      session for the first request: new|last|<id> (default new)
  -resume              same as -session last
  -vision              send tool images to the model (default false)
  -v, -verbose         verbose output

Environment:
  AGENT_API_BASE (required unless per-phase endpoints are set), AGENT_API_KEY,
  AGENT_MODEL (required unless the handshake names one), AGENT_API_TYPE (auto|chat|responses, default auto),
  AGENT_PROVIDER (prefix stripped from handshake models, e.g. "openai"),
  AGENT_LLM_<PHASE>_{PROVIDER,MODEL,KIND,DIALECT,BASE_URL,API_VERSION,AUTH,API_KEY,API_KEY_NAME,
    ENTRA_TENANT_ID,ENTRA_CLIENT_ID,ENTRA_CLIENT_SECRET,ENTRA_SCOPE,CONTEXT_TOKENS,MAX_OUTPUT_TOKENS,REASONING_EFFORT}
    (PHASE = BLUEPRINT|EXECUTION|REVIEW|DOCUMENTATION; set when KIND or BASE_URL is; overrides the global endpoint per role;
    KIND openai_compat|anthropic|azure_openai|azure_foundry|anthropic_foundry|github_copilot,
    DIALECT openai_chat|openai_responses|anthropic, AUTH api_key|none|entra, REASONING_EFFORT none|minimal|low|medium|high),
  AGENT_MAX_CONTEXT_TOKENS (128000; a phase's CONTEXT_TOKENS wins), AGENT_COMPACT_THRESHOLD (0.75), AGENT_MAX_STEPS (50),
  AGENT_PERSONALITY_PATH (/etc/agent/PERSONALITY.md), AGENT_WORKDIR / REPO_PATH (/repo),
  AGENT_STATE_DIR (/root/.agent_state), AGENT_DATA_DIR (/data), AGENT_VISION (false), AGENT_SESSION (new),
  AGENT_SHOW_REASONING (true; print the models reasoning text in the job log),
  AGENT_SERVE (false), AGENT_PORT (3001), JOB_ID (0), AGENT_MAX_RETRIES (3),
  AGENT_MAX_TIMEOUT (seconds without LLM output before a request is retried/abandoned; 0 = none),
  AGENT_CMD_TIMEOUT (300; bound of setup.sh/build/test, seconds or a duration),
  AGENT_REPO_MODE (gbfs|clone; default gbfs when SHARED_REPO_PATH exists), SHARED_REPO_PATH (/shared_repo),
  REPO_API_BASE (repository host API root, e.g. https://ghe.example.com/api/v3),
  AGENT_MAX_SUBAGENTS (1; subagents that may run at the same time, 0 = unlimited), AGENT_SUBAGENT_MAX_STEPS (150), AGENT_COORDINATOR_MAX_STEPS (200),
  AGENT_CLEAR_TOOL_KEEP (8, -1 = off), AGENT_CLEAR_TOOL_MIN_TOKENS (1000), AGENT_CLEAR_TOOL_TRIGGER (15000),
  AGENT_COORDINATOR_STAGE_RESET (true), AGENT_TOKEN_LOG (server: $AGENT_STATE_DIR/tokens-<JOB_ID>.jsonl; off = none),
  AGENT_MCP_CONFIG (path list; default /etc/agent/mcp_servers.json:$AGENT_STATE_DIR/mcp_servers.json:$AGENT_WORKDIR/mcp.json)

REPL commands: /help /sessions /new /switch /tools /context /compact /exit`
}

// PhaseNames are the orchestrator's LLM phases (AGENT_LLM_<PHASE>_*).
var PhaseNames = []string{"BLUEPRINT", "EXECUTION", "REVIEW", "DOCUMENTATION"}

// PhaseLLM is one per-phase endpoint set by the orchestrator
// (AGENT_LLM_<PHASE>_*), in the shared endpoint shape. ContextTokens is 0
// when unknown or below ctxengine.MinMaxTokens (AGENT_MAX_CONTEXT_TOKENS
// applies then).
type PhaseLLM = llm.Endpoint

// LoadPhases reads AGENT_LLM_<PHASE>_* through getenv. A phase counts as
// configured when it sets KIND or BASE_URL. The endpoints are normalized
// (defaults filled) but not validated (see ValidatePhases).
func LoadPhases(getenv func(string) string) map[string]PhaseLLM {
	out := map[string]PhaseLLM{}
	for _, ph := range PhaseNames {
		get := func(k string) string { return strings.TrimSpace(getenv("AGENT_LLM_" + ph + "_" + k)) }
		if get("KIND") == "" && get("BASE_URL") == "" {
			continue
		}
		p := llm.Endpoint{
			Provider:          get("PROVIDER"),
			Model:             get("MODEL"),
			Kind:              get("KIND"),
			Dialect:           get("DIALECT"),
			BaseURL:           get("BASE_URL"),
			APIVersion:        get("API_VERSION"),
			Auth:              get("AUTH"),
			APIKey:            get("API_KEY"),
			APIKeyName:        get("API_KEY_NAME"),
			EntraTenantID:     get("ENTRA_TENANT_ID"),
			EntraClientID:     get("ENTRA_CLIENT_ID"),
			EntraClientSecret: get("ENTRA_CLIENT_SECRET"),
			EntraScope:        get("ENTRA_SCOPE"),
			ReasoningEffort:   get("REASONING_EFFORT"),
		}
		if n, err := strconv.Atoi(get("CONTEXT_TOKENS")); err == nil && n >= ctxengine.MinMaxTokens {
			p.ContextTokens = n
		}
		if n, err := strconv.Atoi(get("MAX_OUTPUT_TOKENS")); err == nil && n > 0 {
			p.MaxOutputTokens = n
		}
		out[ph] = p.Normalized()
	}
	return out
}

// PhaseFor maps an agent role to its orchestrator phase when no workflow
// is known (a job's roles take theirs from its workflow: job.RolePhase).
func PhaseFor(role string) string {
	switch role {
	case "coordinator", "planner":
		return "BLUEPRINT"
	case "reviewer", "verdict":
		return "REVIEW"
	case "documenter":
		return "DOCUMENTATION"
	default: // implementer, testprep, setup, general, tester
		return "EXECUTION"
	}
}

// RoleLLM is the resolved endpoint of an agent role. Endpoint.Model is the
// phase model; "" means the handshake model (or AGENT_MODEL) applies, with
// Provider + "/" stripped from it.
type RoleLLM struct {
	Phase    string // "" when the global AGENT_API_* fallback is used
	Provider string
	llm.Endpoint
}

// LLMFor resolves the endpoint of a role: its phase's AGENT_LLM_<PHASE>_*
// endpoint, else the global AGENT_API_BASE / AGENT_API_KEY / AGENT_API_TYPE.
func (c *Config) LLMFor(role string) (RoleLLM, error) { return c.LLMForPhase(PhaseFor(role), role) }

// LLMForPhase resolves the endpoint of a role whose phase (BLUEPRINT,
// EXECUTION, REVIEW, DOCUMENTATION) is known, e.g. from the job's
// workflow: the phase's AGENT_LLM_<PHASE>_* endpoint, else the global
// AGENT_API_* one.
func (c *Config) LLMForPhase(ph, role string) (RoleLLM, error) {
	if p, ok := c.Phases[ph]; ok {
		return RoleLLM{Phase: ph, Provider: p.Provider, Endpoint: p}, nil
	}
	if c.APIBase == "" {
		return RoleLLM{}, fmt.Errorf("no LLM endpoint for role %s: set AGENT_LLM_%s_KIND / _BASE_URL or AGENT_API_BASE", role, ph)
	}
	return RoleLLM{Provider: c.Provider, Endpoint: GlobalEndpoint(c.APIBase, c.APIKey, c.APIType)}, nil
}

// GlobalEndpoint maps the legacy AGENT_API_BASE / AGENT_API_KEY /
// AGENT_API_TYPE to an openai_compat endpoint: type responses (or, with
// type auto, a base ending in "/responses") selects the Responses dialect.
func GlobalEndpoint(base, key, apiType string) llm.Endpoint {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	dialect := llm.DialectOpenAIChat
	if root, ok := strings.CutSuffix(base, "/responses"); ok {
		base = root
		if apiType == "" || apiType == llm.APIAuto {
			dialect = llm.DialectOpenAIResponses
		}
	}
	if apiType == llm.APIResponses {
		dialect = llm.DialectOpenAIResponses
	}
	ep := llm.Endpoint{Kind: llm.KindOpenAICompat, Dialect: dialect, BaseURL: base, APIKey: key}
	return ep.Normalized()
}

// ContextTokensFor returns the context window of a role: its phase's
// AGENT_LLM_<PHASE>_CONTEXT_TOKENS, else AGENT_MAX_CONTEXT_TOKENS, else
// ctxengine.DefaultMaxTokens.
func (c *Config) ContextTokensFor(role string) int { return c.ContextTokensForPhase(PhaseFor(role)) }

// ContextTokensForPhase returns the context window of a phase:
// AGENT_LLM_<PHASE>_CONTEXT_TOKENS, else AGENT_MAX_CONTEXT_TOKENS, else
// ctxengine.DefaultMaxTokens.
func (c *Config) ContextTokensForPhase(ph string) int {
	if p, ok := c.Phases[ph]; ok && p.ContextTokens > 0 {
		return p.ContextTokens
	}
	if c.MaxContextTokens > 0 {
		return c.MaxContextTokens
	}
	return ctxengine.DefaultMaxTokens
}

// TesterStepLimit returns the operator's MaxSteps override
// (AGENT_TESTER_*_MAX_STEPS) for a tester workflow role (planner / tester
// entry / verdict); 0 = none: the role's max_steps applies. The job
// consults it only for tester workflows.
func (c *Config) TesterStepLimit(role string) int {
	switch role {
	case "planner":
		if c.TesterPlannerMaxSteps > 0 {
			return c.TesterPlannerMaxSteps
		}
	case "tester":
		if c.TesterEntryMaxSteps > 0 {
			return c.TesterEntryMaxSteps
		}
	case "verdict":
		if c.TesterVerdictMaxSteps > 0 {
			return c.TesterVerdictMaxSteps
		}
	}
	return 0
}

// stringList is a repeatable string flag.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

func validAPIType(t string) bool {
	switch t {
	case "", llm.APIAuto, llm.APIChat, llm.APIResponses:
		return true
	}
	return false
}

func envBool(key string, def bool) bool {
	switch strings.ToLower(os.Getenv(key)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// ParseMCPDeny parses AGENT_MCP_DENY: comma-separated regular expressions
// matched (unanchored) against namespaced MCP tool names (mcp__server__tool).
// "none" disables the denylist (returns an empty, non-nil list).
func ParseMCPDeny(spec string) ([]*regexp.Regexp, error) {
	out := []*regexp.Regexp{}
	if strings.EqualFold(strings.TrimSpace(spec), "none") {
		return out, nil
	}
	for _, p := range strings.Split(spec, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, err
		}
		out = append(out, re)
	}
	return out, nil
}
