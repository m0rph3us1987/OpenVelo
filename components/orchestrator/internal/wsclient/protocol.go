package wsclient

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"openvelo/orchestrator/internal/config"
)

type JobPayload struct {
	ID                 int64   `json:"id"`
	Title              *string `json:"title"`
	Description        *string `json:"description"`
	AcceptanceCriteria *string `json:"acceptance_criteria"`
	RetryCount         *int    `json:"retry_count"`
	Type               *string `json:"type,omitempty"`
	DockerImage        *string `json:"docker_image,omitempty"`
	PassedTests        *string `json:"passed_tests,omitempty"`
	// Workflow selection resolved by the web-ui for this job: the
	// workflow's name, its kind ("coder" | "tester") and the full YAML
	// definition forwarded verbatim to agent2 in the handshake.
	WorkflowName string `json:"workflow_name,omitempty"`
	WorkflowKind string `json:"workflow_kind,omitempty"`
	WorkflowYAML string `json:"workflow_yaml,omitempty"`
}

type GenericIncomingMessage struct {
	Type       string                `json:"type"`
	Config     *config.ProjectConfig `json:"config,omitempty"`
	Jobs       []JobPayload          `json:"jobs,omitempty"`
	JobID      *int64                `json:"jobId,omitempty"`
	Checkpoint *bool                 `json:"checkpoint,omitempty"`
}

type OutgoingMessage map[string]interface{}

func AsString(v interface{}) string {
	if v == nil {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	case fmt.Stringer:
		return val.String()
	default:
		return fmt.Sprintf("%v", val)
	}
}

func AsStringPtr(v interface{}) *string {
	if v == nil {
		return nil
	}
	s := AsString(v)
	return &s
}

func AsInt(v interface{}) int {
	if v == nil {
		return 0
	}
	switch val := v.(type) {
	case float64:
		return int(val)
	case int:
		return val
	case int64:
		return int(val)
	case string:
		i, _ := strconv.Atoi(val)
		return i
	default:
		return 0
	}
}

func AsIntPtr(v interface{}) *int {
	if v == nil {
		return nil
	}
	i := AsInt(v)
	return &i
}

func AsInt64(v interface{}) int64 {
	if v == nil {
		return 0
	}
	switch val := v.(type) {
	case float64:
		return int64(val)
	case int:
		return int64(val)
	case int64:
		return val
	case string:
		i, _ := strconv.ParseInt(val, 10, 64)
		return i
	default:
		return 0
	}
}

func AsBool(v interface{}) bool {
	if v == nil {
		return false
	}
	switch val := v.(type) {
	case bool:
		return val
	case float64:
		return val != 0
	case int:
		return val != 0
	case int64:
		return val != 0
	case string:
		s := strings.ToLower(strings.TrimSpace(val))
		return s == "true" || s == "1" || s == "yes"
	default:
		return false
	}
}

func AsBoolPtr(v interface{}) *bool {
	if v == nil {
		return nil
	}
	b := AsBool(v)
	return &b
}

func ParseProjectConfigFromMap(m map[string]interface{}) config.ProjectConfig {
	var cfg config.ProjectConfig
	cfg.ID = AsInt64(m["id"])
	cfg.Port = AsInt(m["port"])
	cfg.RepoURL = AsString(m["repo_url"])
	cfg.RepoHost = AsString(m["repo_host"])
	if m["repo_pat"] != nil {
		cfg.RepoPAT = AsStringPtr(m["repo_pat"])
	}
	cfg.DockerImage = AsString(m["docker_image"])
	cfg.Backend = AsString(m["backend"])
	if m["execution_model"] != nil {
		cfg.ExecutionModel = AsStringPtr(m["execution_model"])
	}
	if m["blueprint_model"] != nil {
		cfg.BlueprintModel = AsStringPtr(m["blueprint_model"])
	}
	if m["review_model"] != nil {
		cfg.ReviewModel = AsStringPtr(m["review_model"])
	}
	if m["documentation_model"] != nil {
		cfg.DocumentationModel = AsStringPtr(m["documentation_model"])
	}
	if m["build_cmd"] != nil {
		cfg.BuildCmd = AsStringPtr(m["build_cmd"])
	}
	if m["test_cmd"] != nil {
		cfg.TestCmd = AsStringPtr(m["test_cmd"])
	}
	if m["test_plan"] != nil {
		cfg.TestPlan = AsStringPtr(m["test_plan"])
	}
	cfg.StagingBranch = AsString(m["staging_branch"])
	cfg.PollInterval = AsInt(m["poll_interval"])
	cfg.AgentMaxTimeout = AsInt(m["agent_max_timeout"])
	cfg.AgentCmdTimeout = AsInt(m["agent_cmd_timeout"])
	cfg.MaxParallelJobs = AsInt(m["max_parallel_jobs"])
	if m["max_retries"] != nil {
		cfg.MaxRetries = AsIntPtr(m["max_retries"])
	}
	if m["agent_max_retries"] != nil {
		cfg.AgentMaxRetries = AsIntPtr(m["agent_max_retries"])
	}
	if m["remove_deleted_containers"] != nil {
		cfg.RemoveDeletedContainers = AsBoolPtr(m["remove_deleted_containers"])
	}
	if m["allow_docker"] != nil {
		cfg.AllowDocker = AsBoolPtr(m["allow_docker"])
	}
	cfg.LLMPhases = ParseLLMPhasesFromMap(m["llm_phases"])
	return cfg
}

// ParseLLMPhasesFromMap parses configure.config.llm_phases into a map
// keyed by phase name. Unknown phases and null/non-object entries are
// skipped; returns nil when no phase is configured.
func ParseLLMPhasesFromMap(v interface{}) map[string]config.LLMEndpoint {
	raw, ok := v.(map[string]interface{})
	if !ok {
		return nil
	}
	var out map[string]config.LLMEndpoint
	for _, phase := range config.LLMPhaseNames {
		pm, ok := raw[phase].(map[string]interface{})
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string]config.LLMEndpoint)
		}
		out[phase] = config.LLMEndpoint{
			Provider:          AsString(pm["provider"]),
			Model:             AsString(pm["model"]),
			Kind:              AsString(pm["kind"]),
			Dialect:           AsString(pm["dialect"]),
			BaseURL:           AsString(pm["base_url"]),
			APIVersion:        AsString(pm["api_version"]),
			Auth:              AsString(pm["auth"]),
			APIKey:            AsString(pm["api_key"]),
			APIKeyName:        AsString(pm["api_key_name"]),
			EntraTenantID:     AsString(pm["entra_tenant_id"]),
			EntraClientID:     AsString(pm["entra_client_id"]),
			EntraClientSecret: AsString(pm["entra_client_secret"]),
			EntraScope:        AsString(pm["entra_scope"]),
			ContextTokens:     asPositiveTokenCount(pm["context_tokens"]),
			MaxOutputTokens:   asPositiveTokenCount(pm["max_output_tokens"]),
			ReasoningEffort:   AsString(pm["reasoning_effort"]),
		}
	}
	return out
}

// asPositiveTokenCount converts a JSON number (float64 from
// encoding/json, int/int64, or json.Number) to a token count. null,
// non-numeric, non-finite and <= 0 values all yield 0 ("unknown").
func asPositiveTokenCount(v interface{}) int {
	var f float64
	switch val := v.(type) {
	case float64:
		f = val
	case int:
		f = float64(val)
	case int64:
		f = float64(val)
	case json.Number:
		parsed, err := val.Float64()
		if err != nil {
			return 0
		}
		f = parsed
	default:
		return 0
	}
	if math.IsNaN(f) || f < 1 || f > math.MaxInt32 {
		return 0
	}
	return int(f)
}

func ParseJobPayloadFromMap(m map[string]interface{}) JobPayload {
	var job JobPayload
	job.ID = AsInt64(m["id"])
	if m["title"] != nil {
		job.Title = AsStringPtr(m["title"])
	}
	if m["description"] != nil {
		job.Description = AsStringPtr(m["description"])
	}
	if m["acceptance_criteria"] != nil {
		job.AcceptanceCriteria = AsStringPtr(m["acceptance_criteria"])
	}
	if m["retry_count"] != nil {
		job.RetryCount = AsIntPtr(m["retry_count"])
	}
	if m["type"] != nil {
		job.Type = AsStringPtr(m["type"])
	}
	if m["docker_image"] != nil {
		job.DockerImage = AsStringPtr(m["docker_image"])
	}
	if m["passed_tests"] != nil {
		job.PassedTests = AsStringPtr(m["passed_tests"])
	}
	job.WorkflowName = AsString(m["workflow_name"])
	job.WorkflowKind = AsString(m["workflow_kind"])
	job.WorkflowYAML = AsString(m["workflow_yaml"])
	return job
}
