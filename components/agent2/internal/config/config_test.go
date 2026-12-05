package config

import (
	"os"
	"strings"
	"testing"
	"time"

	"agent-cli/internal/llm"
)

// clearLLMEnv unsets every LLM variable so the host env can't leak in.
func clearLLMEnv(t *testing.T) {
	t.Helper()
	keys := []string{"AGENT_API_BASE", "AGENT_API_KEY", "AGENT_MODEL", "AGENT_PROVIDER", "AGENT_API_TYPE", "AGENT_SERVE", "AGENT_MAX_TIMEOUT", "AGENT_MAX_CONTEXT_TOKENS"}
	for _, ph := range PhaseNames {
		for _, k := range []string{"PROVIDER", "MODEL", "KIND", "DIALECT", "BASE_URL", "API_VERSION", "AUTH", "API_KEY", "API_KEY_NAME",
			"ENTRA_TENANT_ID", "ENTRA_CLIENT_ID", "ENTRA_CLIENT_SECRET", "ENTRA_SCOPE", "CONTEXT_TOKENS", "MAX_OUTPUT_TOKENS", "REASONING_EFFORT"} {
			keys = append(keys, "AGENT_LLM_"+ph+"_"+k)
		}
	}
	for _, k := range keys {
		t.Setenv(k, "") // registers restore
		os.Unsetenv(k)
	}
}

func TestPhaseFor(t *testing.T) {
	want := map[string]string{
		"coordinator": "BLUEPRINT", "planner": "BLUEPRINT",
		"implementer": "EXECUTION", "testprep": "EXECUTION", "setup": "EXECUTION", "general": "EXECUTION", "": "EXECUTION",
		"reviewer": "REVIEW", "documenter": "DOCUMENTATION",
	}
	for role, ph := range want {
		if got := PhaseFor(role); got != ph {
			t.Errorf("%q: %s want %s", role, got, ph)
		}
	}
}

func TestLLMForMatrix(t *testing.T) {
	clearLLMEnv(t)
	t.Setenv("AGENT_SERVE", "true")
	t.Setenv("AGENT_API_BASE", "https://global/v1/")
	t.Setenv("AGENT_API_KEY", "gk")
	t.Setenv("AGENT_PROVIDER", "openai")
	t.Setenv("AGENT_LLM_BLUEPRINT_MODEL", "plan-model")
	t.Setenv("AGENT_LLM_BLUEPRINT_PROVIDER", "azure")
	t.Setenv("AGENT_LLM_BLUEPRINT_API_KEY", "bk")
	t.Setenv("AGENT_LLM_BLUEPRINT_KIND", "Azure_OpenAI")
	t.Setenv("AGENT_LLM_BLUEPRINT_DIALECT", "openai_responses")
	t.Setenv("AGENT_LLM_BLUEPRINT_BASE_URL", "https://az.openai.azure.com/")
	t.Setenv("AGENT_LLM_BLUEPRINT_MAX_OUTPUT_TOKENS", "4096")
	t.Setenv("AGENT_LLM_BLUEPRINT_REASONING_EFFORT", "high")
	t.Setenv("AGENT_LLM_REVIEW_BASE_URL", "https://rev/v1")
	t.Setenv("AGENT_LLM_REVIEW_API_KEY", "rk")
	t.Setenv("AGENT_LLM_DOCUMENTATION_MODEL", "doc-model") // no KIND/BASE_URL: not configured
	cfg, err := Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Phases) != 2 {
		t.Fatalf("phases %+v", cfg.Phases)
	}
	azure := llm.Endpoint{Provider: "azure", Model: "plan-model", Kind: "azure_openai", Dialect: "openai_responses", BaseURL: "https://az.openai.azure.com",
		Auth: "api_key", APIKey: "bk", MaxOutputTokens: 4096, ReasoningEffort: "high"}
	global := llm.Endpoint{Kind: "openai_compat", Dialect: "openai_chat", BaseURL: "https://global/v1", Auth: "api_key", APIKey: "gk"}
	cases := []struct {
		role  string
		phase string
		ep    llm.Endpoint
		prov  string
	}{
		{"coordinator", "BLUEPRINT", azure, "azure"},
		{"planner", "BLUEPRINT", azure, "azure"},
		{"reviewer", "REVIEW", llm.Endpoint{Kind: "openai_compat", Dialect: "openai_chat", BaseURL: "https://rev/v1", Auth: "api_key", APIKey: "rk"}, ""},
		// EXECUTION and DOCUMENTATION fall back to the global endpoint
		{"implementer", "", global, "openai"},
		{"setup", "", global, "openai"},
		{"documenter", "", global, "openai"},
	}
	for _, tc := range cases {
		r, err := cfg.LLMFor(tc.role)
		if err != nil {
			t.Fatalf("%s: %v", tc.role, err)
		}
		if r.Phase != tc.phase || r.Endpoint != tc.ep || r.Provider != tc.prov {
			t.Errorf("%s: %+v\nwant phase=%q %+v provider=%q", tc.role, r, tc.phase, tc.ep, tc.prov)
		}
	}
	if u := cfg.Phases["BLUEPRINT"].URL(); u != "https://az.openai.azure.com/openai/v1/responses" {
		t.Errorf("azure url %s", u)
	}
}

func TestContextTokensFor(t *testing.T) {
	clearLLMEnv(t)
	t.Setenv("AGENT_SERVE", "true")
	t.Setenv("AGENT_API_BASE", "https://global/v1")
	t.Setenv("AGENT_LLM_BLUEPRINT_BASE_URL", "https://plan/v1")
	t.Setenv("AGENT_LLM_BLUEPRINT_CONTEXT_TOKENS", "1000000")
	t.Setenv("AGENT_LLM_REVIEW_KIND", "anthropic")               // no context: global
	t.Setenv("AGENT_LLM_DOCUMENTATION_CONTEXT_TOKENS", "500000") // phase without KIND/BASE_URL: ignored

	cfg, err := Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Phases["BLUEPRINT"].ContextTokens != 1000000 {
		t.Fatalf("phases %+v", cfg.Phases)
	}
	want := map[string]int{"coordinator": 1000000, "planner": 1000000, "reviewer": 128000, "implementer": 128000, "documenter": 128000, "general": 128000}
	for role, n := range want {
		if got := cfg.ContextTokensFor(role); got != n {
			t.Errorf("default %s: %d, want %d", role, got, n)
		}
	}

	t.Setenv("AGENT_MAX_CONTEXT_TOKENS", "200000")
	if cfg, err = Load(nil); err != nil {
		t.Fatal(err)
	}
	want = map[string]int{"coordinator": 1000000, "reviewer": 200000, "setup": 200000, "documenter": 200000}
	for role, n := range want {
		if got := cfg.ContextTokensFor(role); got != n {
			t.Errorf("global %s: %d, want %d", role, got, n)
		}
	}

	// A zero-valued Config still yields the built-in default.
	if got := (&Config{}).ContextTokensFor("coordinator"); got != 128000 {
		t.Errorf("empty config: %d", got)
	}

	// Integers below the minimum usable window are ignored (global applies).
	for _, small := range []string{"-5", "0", "1000"} {
		t.Setenv("AGENT_LLM_BLUEPRINT_CONTEXT_TOKENS", small)
		if cfg, err = Load(nil); err != nil {
			t.Fatalf("%q: %v", small, err)
		}
		if got := cfg.ContextTokensFor("coordinator"); got != 200000 {
			t.Errorf("%q: coordinator %d, want global 200000", small, got)
		}
	}

	t.Setenv("AGENT_LLM_BLUEPRINT_CONTEXT_TOKENS", "abc")
	if _, err := Load(nil); err == nil || !strings.Contains(err.Error(), "AGENT_LLM_BLUEPRINT_CONTEXT_TOKENS") {
		t.Errorf("abc: err %v", err)
	}
}

func TestGlobalAPIType(t *testing.T) {
	cases := []struct{ base, typ, want string }{
		{"https://h/v1", "", "chat"},
		{"https://h/v1", "auto", "chat"},
		{"https://h/v1/responses", "auto", "responses"}, // legacy suffix detection
		{"https://h/v1", "responses", "responses"},
		{"https://h/v1/responses", "chat", "chat"},
	}
	for _, tc := range cases {
		clearLLMEnv(t)
		t.Setenv("AGENT_API_BASE", tc.base)
		t.Setenv("AGENT_MODEL", "m")
		if tc.typ != "" {
			t.Setenv("AGENT_API_TYPE", tc.typ)
		}
		cfg, err := Load(nil)
		if err != nil {
			t.Fatal(err)
		}
		r, _ := cfg.LLMFor("general")
		r.Endpoint.Model = cfg.Model
		c, err := llm.NewClientForEndpoint(r.Endpoint, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := map[bool]string{true: "responses", false: "chat"}[c.Responses]; got != tc.want {
			t.Errorf("%s type=%q: %s want %s (url %s)", tc.base, tc.typ, got, tc.want, c.URL)
		}
	}
}

func TestLoadValidation(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		err  string // "" = valid
	}{
		{"nothing", map[string]string{"AGENT_SERVE": "true"}, "AGENT_API_BASE"},
		{"phase only (serve)", map[string]string{"AGENT_SERVE": "true", "AGENT_LLM_EXECUTION_BASE_URL": "https://x/v1"}, ""},
		{"phase only (cli) with phase model", map[string]string{"AGENT_LLM_EXECUTION_BASE_URL": "https://x/v1", "AGENT_LLM_EXECUTION_MODEL": "m"}, ""},
		{"phase only (cli) without model", map[string]string{"AGENT_LLM_EXECUTION_BASE_URL": "https://x/v1"}, "AGENT_MODEL is required"},
		{"cli without execution endpoint", map[string]string{"AGENT_LLM_REVIEW_BASE_URL": "https://x/v1", "AGENT_MODEL": "m"}, "no LLM endpoint for role general"},
		{"bad global type", map[string]string{"AGENT_SERVE": "true", "AGENT_API_BASE": "https://x", "AGENT_API_TYPE": "grpc"}, "AGENT_API_TYPE"},
		{"bad phase kind", map[string]string{"AGENT_SERVE": "true", "AGENT_LLM_REVIEW_KIND": "soap"}, "AGENT_LLM_REVIEW_"},
		{"bad phase dialect", map[string]string{"AGENT_SERVE": "true", "AGENT_LLM_REVIEW_KIND": "anthropic", "AGENT_LLM_REVIEW_DIALECT": "openai_chat"}, "AGENT_LLM_REVIEW_"},
		{"bad phase auth", map[string]string{"AGENT_SERVE": "true", "AGENT_LLM_REVIEW_BASE_URL": "https://x", "AGENT_LLM_REVIEW_AUTH": "magic"}, "AGENT_LLM_REVIEW_"},
		{"bad phase effort", map[string]string{"AGENT_SERVE": "true", "AGENT_LLM_REVIEW_BASE_URL": "https://x", "AGENT_LLM_REVIEW_REASONING_EFFORT": "max"}, "AGENT_LLM_REVIEW_"},
		{"entra without secret", map[string]string{"AGENT_SERVE": "true", "AGENT_LLM_REVIEW_KIND": "azure_openai", "AGENT_LLM_REVIEW_BASE_URL": "https://x", "AGENT_LLM_REVIEW_AUTH": "entra"}, "AGENT_LLM_REVIEW_"},
		{"bad max output", map[string]string{"AGENT_SERVE": "true", "AGENT_LLM_REVIEW_BASE_URL": "https://x", "AGENT_LLM_REVIEW_MAX_OUTPUT_TOKENS": "lots"}, "AGENT_LLM_REVIEW_MAX_OUTPUT_TOKENS"},
		{"legacy", map[string]string{"AGENT_API_BASE": "https://x", "AGENT_MODEL": "m"}, ""},
	}
	for _, tc := range cases {
		clearLLMEnv(t)
		for k, v := range tc.env {
			t.Setenv(k, v)
		}
		_, err := Load(nil)
		switch {
		case tc.err == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tc.name, err)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%s: error %v, want %q", tc.name, err, tc.err)
		}
	}
}

func TestSessionServerFlags(t *testing.T) {
	clearLLMEnv(t)
	c, err := Load([]string{"-session-server", "-port", "0", "-workdir", ".", "-allow-path", "/a", "-allow-path", "/b"})
	if err != nil {
		t.Fatal(err)
	}
	if !c.SessionServer || c.Serve || c.Port != 0 || len(c.AllowPaths) != 2 || c.AllowPaths[1] != "/b" {
		t.Fatalf("%+v", c)
	}
}

func TestLLMForNoEndpoint(t *testing.T) {
	c := &Config{Phases: map[string]PhaseLLM{"REVIEW": {BaseURL: "https://r"}}}
	if _, err := c.LLMFor("implementer"); err == nil || !strings.Contains(err.Error(), "AGENT_LLM_EXECUTION_KIND") {
		t.Fatalf("err %v", err)
	}
	if r, err := c.LLMFor("reviewer"); err != nil || r.Phase != "REVIEW" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestCmdTimeoutAndRepoMode(t *testing.T) {
	clearLLMEnv(t)
	t.Setenv("AGENT_SERVE", "true")
	t.Setenv("AGENT_API_BASE", "https://x/v1")
	for _, k := range []string{"AGENT_CMD_TIMEOUT", "AGENT_REPO_MODE", "SHARED_REPO_PATH"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	cfg, err := Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CmdTimeout != 300*time.Second || cfg.RepoMode != "" || cfg.SharedRepoPath != "/shared_repo" {
		t.Fatalf("defaults %v %q %q", cfg.CmdTimeout, cfg.RepoMode, cfg.SharedRepoPath)
	}
	for v, want := range map[string]time.Duration{"120": 120 * time.Second, "5m": 5 * time.Minute} {
		t.Setenv("AGENT_CMD_TIMEOUT", v)
		if cfg, err := Load(nil); err != nil || cfg.CmdTimeout != want {
			t.Errorf("AGENT_CMD_TIMEOUT=%s: %v %v", v, cfg, err)
		}
	}
	t.Setenv("AGENT_CMD_TIMEOUT", "soon")
	if _, err := Load(nil); err == nil || !strings.Contains(err.Error(), "AGENT_CMD_TIMEOUT") {
		t.Errorf("invalid timeout accepted: %v", err)
	}
	t.Setenv("AGENT_CMD_TIMEOUT", "")
	t.Setenv("AGENT_REPO_MODE", "GBFS")
	t.Setenv("SHARED_REPO_PATH", "/s")
	if cfg, err := Load(nil); err != nil || cfg.RepoMode != "gbfs" || cfg.SharedRepoPath != "/s" {
		t.Errorf("repo mode %v %v", cfg, err)
	}
	t.Setenv("AGENT_REPO_MODE", "copy")
	if _, err := Load(nil); err == nil || !strings.Contains(err.Error(), "AGENT_REPO_MODE") {
		t.Errorf("invalid repo mode accepted: %v", err)
	}
}

// TestPipelineEnv: JOB_KIND / AGENT_PIPELINE / AGENT_TESTER_*_MAX_STEPS.
func TestPipelineEnv(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"default", map[string]string{}, "agent"},
		{"JOB_KIND tester", map[string]string{"JOB_KIND": "tester"}, "tester"},
		{"JOB_KIND tester2 (orchestrator alias)", map[string]string{"JOB_KIND": "tester2"}, "tester"},
		{"AGENT_PIPELINE tester", map[string]string{"AGENT_PIPELINE": "tester"}, "tester"},
		{"AGENT_PIPELINE wins over JOB_KIND", map[string]string{"JOB_KIND": "agent", "AGENT_PIPELINE": "tester"}, "tester"},
		{"invalid", map[string]string{"AGENT_PIPELINE": "wat"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			t.Setenv("AGENT_API_BASE", "https://x")
			t.Setenv("AGENT_SERVE", "true")
			cfg, err := Load(nil)
			if c.want == "" {
				if err == nil {
					t.Errorf("expected error, got %+v", cfg)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Pipeline != c.want {
				t.Errorf("pipeline: %q, want %q", cfg.Pipeline, c.want)
			}
		})
	}
}

// TestTesterToolsEnv: the tester pipeline loads the tester MCP config and
// defaults vision on; the agent pipeline does neither; AGENT_MCP_CONFIG and
// AGENT_VISION still win.
func TestTesterToolsEnv(t *testing.T) {
	for _, c := range []struct {
		name       string
		env        map[string]string
		testerMCP  bool
		wantVision bool
	}{
		{"agent", map[string]string{}, false, false},
		{"tester", map[string]string{"JOB_KIND": "tester2"}, true, true},
		{"tester vision off", map[string]string{"JOB_KIND": "tester2", "AGENT_VISION": "false"}, true, false},
		{"tester MCP override", map[string]string{"JOB_KIND": "tester2", "AGENT_MCP_CONFIG": "/x.json"}, false, true},
		{"agent vision on", map[string]string{"AGENT_VISION": "true"}, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			t.Setenv("AGENT_API_BASE", "https://x")
			t.Setenv("AGENT_SERVE", "true")
			cfg, err := Load(nil)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			has := false
			for _, p := range cfg.MCPConfigPaths {
				has = has || p == TesterMCPConfig
			}
			if has != c.testerMCP {
				t.Errorf("MCP config paths %v: tester config %v, want %v", cfg.MCPConfigPaths, has, c.testerMCP)
			}
			if cfg.Vision != c.wantVision {
				t.Errorf("vision: %v, want %v", cfg.Vision, c.wantVision)
			}
		})
	}
}

// TestPortResolution: the orchestrator's SpawnAgent publishes the
// container's WS port as TESTER_PORT for tester jobs and as AGENT_PORT
// for agent jobs. agent2 must respect both names, choosing based on
// the active pipeline.
func TestPortResolution(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		want int
	}{
		{"default", map[string]string{}, 3001},
		{"AGENT_PORT (agent)", map[string]string{"AGENT_PORT": "4321"}, 4321},
		{"TESTER_PORT (tester)", map[string]string{"JOB_KIND": "tester", "TESTER_PORT": "5555"}, 5555},
		{"TESTER_PORT wins over AGENT_PORT (tester)", map[string]string{"JOB_KIND": "tester", "TESTER_PORT": "5555", "AGENT_PORT": "4321"}, 5555},
		{"AGENT_PORT wins over TESTER_PORT (agent)", map[string]string{"TESTER_PORT": "5555", "AGENT_PORT": "4321"}, 4321},
		{"TESTER_PORT via AGENT_PIPELINE tester", map[string]string{"AGENT_PIPELINE": "tester", "TESTER_PORT": "5555"}, 5555},
		{"JOB_KIND tester2 selects TESTER_PORT", map[string]string{"JOB_KIND": "tester2", "TESTER_PORT": "5555"}, 5555},
	} {
		t.Run(c.name, func(t *testing.T) {
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			t.Setenv("AGENT_API_BASE", "https://x")
			t.Setenv("AGENT_SERVE", "true")
			cfg, err := Load(nil)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Port != c.want {
				t.Errorf("port: %d, want %d", cfg.Port, c.want)
			}
		})
	}
}
