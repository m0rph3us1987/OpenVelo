package wsclient

import (
	"encoding/json"
	"reflect"
	"testing"

	"openvelo/orchestrator/internal/config"
)

func TestParseProjectConfigLLMPhases(t *testing.T) {
	raw := `{"id": 7, "backend": "agent2", "llm_phases": {
		"blueprint": null,
		"execution": {"provider": "openai", "model": "gpt-x", "kind": "openai_compat", "dialect": "openai_responses",
			"base_url": "https://c", "auth": "api_key", "api_key": "sk-1", "api_key_name": "OPENAI_API_KEY",
			"context_tokens": 1000000, "max_output_tokens": 32000, "reasoning_effort": "high"},
		"review": {"model": "m2", "kind": "azure_openai", "dialect": "openai_chat", "base_url": "https://az",
			"api_version": "2025-01-01", "auth": "entra", "entra_tenant_id": "t", "entra_client_id": "c",
			"entra_client_secret": "s", "entra_scope": "sc", "context_tokens": null},
		"bogus": {"model": "ignored"}
	}}`
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	cfg := ParseProjectConfigFromMap(m)
	want := map[string]config.LLMEndpoint{
		"execution": {Provider: "openai", Model: "gpt-x", Kind: "openai_compat", Dialect: "openai_responses",
			BaseURL: "https://c", Auth: "api_key", APIKey: "sk-1", APIKeyName: "OPENAI_API_KEY",
			ContextTokens: 1000000, MaxOutputTokens: 32000, ReasoningEffort: "high"},
		"review": {Model: "m2", Kind: "azure_openai", Dialect: "openai_chat", BaseURL: "https://az",
			APIVersion: "2025-01-01", Auth: "entra", EntraTenantID: "t", EntraClientID: "c",
			EntraClientSecret: "s", EntraScope: "sc"},
	}
	if !reflect.DeepEqual(cfg.LLMPhases, want) {
		t.Fatalf("LLMPhases = %#v, want %#v", cfg.LLMPhases, want)
	}
}

func TestParseProjectConfigWithoutLLMPhases(t *testing.T) {
	for _, raw := range []string{
		`{"id": 7}`,
		`{"id": 7, "llm_phases": null}`,
		`{"id": 7, "llm_phases": {"blueprint": null, "execution": null}}`,
	} {
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		if cfg := ParseProjectConfigFromMap(m); cfg.LLMPhases != nil {
			t.Fatalf("%s: LLMPhases = %#v, want nil", raw, cfg.LLMPhases)
		}
	}
}

func TestParseLLMPhasesContextTokens(t *testing.T) {
	cases := []struct {
		name string
		v    interface{}
		want int
	}{
		{"float64", float64(131072), 131072},
		{"int", 200000, 200000},
		{"int64", int64(64000), 64000},
		{"json.Number", json.Number("1048576"), 1048576},
		{"null", nil, 0},
		{"zero", float64(0), 0},
		{"negative", float64(-5), 0},
		{"string", "128000", 0},
		{"bad json.Number", json.Number("abc"), 0},
		{"bool", true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseLLMPhasesFromMap(map[string]interface{}{
				"execution": map[string]interface{}{"model": "m", "context_tokens": tc.v},
			})
			if got["execution"].ContextTokens != tc.want {
				t.Fatalf("ContextTokens = %d, want %d", got["execution"].ContextTokens, tc.want)
			}
		})
	}
}

func TestParseJobPayloadWorkflowFields(t *testing.T) {
	raw := `{"id": 12, "title": "T", "type": "test", "retry_count": 1,
		"docker_image": "openvelo-agent2:linux", "passed_tests": "a,b",
		"workflow_name": "my-tester", "workflow_kind": "tester",
		"workflow_yaml": "name: my-tester\nsteps:\n  - run: x\n"}`
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	job := ParseJobPayloadFromMap(m)
	if job.WorkflowName != "my-tester" || job.WorkflowKind != "tester" ||
		job.WorkflowYAML != "name: my-tester\nsteps:\n  - run: x\n" {
		t.Fatalf("workflow fields = %q %q %q", job.WorkflowName, job.WorkflowKind, job.WorkflowYAML)
	}
	if job.ID != 12 || *job.Type != "test" || *job.DockerImage != "openvelo-agent2:linux" || *job.PassedTests != "a,b" {
		t.Fatalf("existing fields not parsed: %#v", job)
	}

	legacy := ParseJobPayloadFromMap(map[string]interface{}{"id": float64(3)})
	if legacy.WorkflowName != "" || legacy.WorkflowKind != "" || legacy.WorkflowYAML != "" {
		t.Fatalf("missing workflow fields should be empty: %#v", legacy)
	}
}

func TestParseProjectConfigAllowDocker(t *testing.T) {
	for raw, want := range map[string]*bool{
		`{"id": 1}`:                    nil,
		`{"id": 1, "allow_docker": 0}`: new(bool),
		`{"id": 1, "allow_docker": 1}`: func() *bool { b := true; return &b }(),
	} {
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		got := ParseProjectConfigFromMap(m).AllowDocker
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Fatalf("%s: AllowDocker = %v, want %v", raw, got, want)
		}
	}
}

func TestParseProjectConfigAgentCmdTimeout(t *testing.T) {
	// The bound for setup.sh, the build and the tests travels to the agent
	// container as AGENT_CMD_TIMEOUT. Without it the agent falls back to its
	// own 300 s default, which is too short for a compiled workspace.
	for raw, want := range map[string]int{
		`{"id": 1}`:                            0,
		`{"id": 1, "agent_cmd_timeout": 0}`:    0,
		`{"id": 1, "agent_cmd_timeout": 1800}`: 1800,
		`{"id": 1, "agent_cmd_timeout": 3600}`: 3600,
	} {
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		got := ParseProjectConfigFromMap(m).AgentCmdTimeout
		if got != want {
			t.Fatalf("%s: AgentCmdTimeout = %d, want %d", raw, got, want)
		}
	}
}
