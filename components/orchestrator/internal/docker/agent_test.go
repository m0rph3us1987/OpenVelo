package docker

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	containerTypes "github.com/docker/docker/api/types/container"
	"openvelo/orchestrator/internal/config"
)

func TestSharedRepoHostPath(t *testing.T) {
	cases := []struct {
		name     string
		tempDir  string
		projID   int64
		expected string
	}{
		{"absolute path", "/var/openvelo/temp_data", 42, filepath.Join("/var/openvelo/temp_data", "shared_repos", "42", "repository")},
		{"relative path resolves through filepath.Join", "./temp_data", 7, filepath.Join("temp_data", "shared_repos", "7", "repository")},
		{"large project id", "/tmp/data", 9223372036854775807, filepath.Join("/tmp/data", "shared_repos", "9223372036854775807", "repository")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sharedRepoHostPath(tc.tempDir, tc.projID)
			if got != tc.expected {
				t.Fatalf("got %q, want %q", got, tc.expected)
			}
		})
	}
}

func TestSharedRepoContainerTarget(t *testing.T) {
	if got := sharedRepoContainerTarget(false); got != "/shared_repo" {
		t.Errorf("Linux target = %q, want /shared_repo", got)
	}
	if got := sharedRepoContainerTarget(true); got != "C:/shared_repo" {
		t.Errorf("Windows target = %q, want C:/shared_repo", got)
	}
}

func TestFuseProvisioning_LinuxContainer(t *testing.T) {
	devices, capAdd, securityOpt := fuseProvisioning(false)

	wantDevices := []containerTypes.DeviceMapping{
		{PathOnHost: "/dev/fuse", PathInContainer: "/dev/fuse", CgroupPermissions: "rwm"},
	}
	if !reflect.DeepEqual(devices, wantDevices) {
		t.Errorf("devices mismatch: got %+v want %+v", devices, wantDevices)
	}
	wantCapAdd := []string{"SYS_ADMIN"}
	if !reflect.DeepEqual(capAdd, wantCapAdd) {
		t.Errorf("capAdd mismatch: got %+v want %+v", capAdd, wantCapAdd)
	}
	wantSecurityOpt := []string{"apparmor:unconfined"}
	if !reflect.DeepEqual(securityOpt, wantSecurityOpt) {
		t.Errorf("securityOpt mismatch: got %+v want %+v", securityOpt, wantSecurityOpt)
	}
}

func TestFuseProvisioning_WindowsContainer(t *testing.T) {
	// Windows containers have no /dev/fuse — provisioning must be empty
	// so we don't pass nonsensical flags to the Windows Docker engine.
	devices, capAdd, securityOpt := fuseProvisioning(true)
	if len(devices) != 0 || len(capAdd) != 0 || len(securityOpt) != 0 {
		t.Errorf("expected no-op for Windows container, got devices=%v capAdd=%v securityOpt=%v", devices, capAdd, securityOpt)
	}
}

func TestAgentEnv_NoPhasesUnchanged(t *testing.T) {
	got := agentEnv("agent", "AGENT_PORT", 3001, 42, 0, 3, 300, 0, nil)
	want := []string{
		"AGENT_PORT=3001",
		"JOB_ID=42",
		"JOB_KIND=agent",
		"AGENT_MAX_RETRIES=3",
		"AGENT_MAX_TIMEOUT=300",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("env = %#v, want %#v", got, want)
	}
}

func TestAgentEnv_TesterVncPort(t *testing.T) {
	got := agentEnv("tester", "TESTER_PORT", 40001, 7, 40002, 2, 120, 0, nil)
	want := []string{
		"TESTER_PORT=40001",
		"JOB_ID=7",
		"JOB_KIND=tester",
		"AGENT_MAX_RETRIES=2",
		"AGENT_MAX_TIMEOUT=120",
		"PORT_VNC=40002",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("env = %#v, want %#v", got, want)
	}
}

func testPhases() map[string]config.LLMEndpoint {
	return map[string]config.LLMEndpoint{
		"execution": {
			Provider:        "openai",
			Model:           "gpt-x",
			Kind:            "openai_compat",
			Dialect:         "openai_responses",
			BaseURL:         "https://api.example/v1",
			Auth:            "api_key",
			APIKey:          "sk-exec-secret",
			APIKeyName:      "OPENAI_API_KEY",
			ReasoningEffort: "high",
			ContextTokens:   1000000,
			MaxOutputTokens: 32000,
		},
		"review": {
			Model:             "local-model",
			Kind:              "azure_openai",
			Dialect:           "openai_chat",
			BaseURL:           "https://res.openai.azure.com",
			APIVersion:        "2025-01-01",
			Auth:              "entra",
			EntraTenantID:     "tenant",
			EntraClientID:     "client",
			EntraClientSecret: "entra-secret",
		},
	}
}

func TestAgentEnv_WithPhases(t *testing.T) {
	got := agentEnv("agent", "AGENT_PORT", 3001, 42, 0, 3, 300, 0, testPhases())
	want := []string{
		"AGENT_PORT=3001",
		"JOB_ID=42",
		"JOB_KIND=agent",
		"AGENT_MAX_RETRIES=3",
		"AGENT_MAX_TIMEOUT=300",
		"AGENT_LLM_EXECUTION_MODEL=gpt-x",
		"AGENT_LLM_EXECUTION_PROVIDER=openai",
		"AGENT_LLM_EXECUTION_KIND=openai_compat",
		"AGENT_LLM_EXECUTION_DIALECT=openai_responses",
		"AGENT_LLM_EXECUTION_BASE_URL=https://api.example/v1",
		"AGENT_LLM_EXECUTION_AUTH=api_key",
		"AGENT_LLM_EXECUTION_API_KEY=sk-exec-secret",
		"AGENT_LLM_EXECUTION_API_KEY_NAME=OPENAI_API_KEY",
		"AGENT_LLM_EXECUTION_REASONING_EFFORT=high",
		"AGENT_LLM_EXECUTION_CONTEXT_TOKENS=1000000",
		"AGENT_LLM_EXECUTION_MAX_OUTPUT_TOKENS=32000",
		"AGENT_LLM_REVIEW_MODEL=local-model",
		"AGENT_LLM_REVIEW_KIND=azure_openai",
		"AGENT_LLM_REVIEW_DIALECT=openai_chat",
		"AGENT_LLM_REVIEW_BASE_URL=https://res.openai.azure.com",
		"AGENT_LLM_REVIEW_API_VERSION=2025-01-01",
		"AGENT_LLM_REVIEW_AUTH=entra",
		"AGENT_LLM_REVIEW_ENTRA_TENANT_ID=tenant",
		"AGENT_LLM_REVIEW_ENTRA_CLIENT_ID=client",
		"AGENT_LLM_REVIEW_ENTRA_CLIENT_SECRET=entra-secret",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("env = %#v\nwant %#v", got, want)
	}
}

func TestAgentEnv_CmdTimeoutForwarded(t *testing.T) {
	// A project with a slow build raises the bound for setup.sh / build /
	// test; 0 leaves the agent's own default in place.
	got := agentEnv("agent", "AGENT_PORT", 3001, 42, 0, 3, 300, 1800, nil)
	if !slices.Contains(got, "AGENT_CMD_TIMEOUT=1800") {
		t.Fatalf("env missing AGENT_CMD_TIMEOUT, got: %#v", got)
	}
	got = agentEnv("agent", "AGENT_PORT", 3001, 42, 0, 3, 300, 0, nil)
	if slices.Contains(got, "AGENT_CMD_TIMEOUT=0") {
		t.Fatalf("env should not carry an unset command timeout, got: %#v", got)
	}
}

func TestAgentEnv_PhasesForwardedToTesterJobs(t *testing.T) {
	// Tester workflows run on agent2 too and need AGENT_LLM_<PHASE>_*.
	got := agentEnv("tester", "TESTER_PORT", 40001, 7, 0, 3, 300, 0, testPhases())
	saw := false
	for _, kv := range got {
		if strings.HasPrefix(kv, "AGENT_LLM_EXECUTION_MODEL=") {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("tester env missing phase var, got: %#v", got)
	}
}

func TestDockerCliEnvArgs_KeepsSecretsOutOfArgv(t *testing.T) {
	env := agentEnv("agent", "AGENT_PORT", 3001, 42, 0, 3, 300, 0, testPhases())
	args, secretEnv := dockerCliEnvArgs(env)
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "sk-exec-secret") || strings.Contains(joined, "entra-secret") {
		t.Fatalf("secret leaked into docker argv: %s", joined)
	}
	if !strings.Contains(joined, "-e AGENT_LLM_EXECUTION_API_KEY ") {
		t.Fatalf("API key var not passed by name: %s", joined)
	}
	if !strings.Contains(joined, "-e AGENT_LLM_EXECUTION_API_KEY_NAME=OPENAI_API_KEY") {
		t.Fatalf("API key name should be passed by value: %s", joined)
	}
	if !reflect.DeepEqual(secretEnv, []string{"AGENT_LLM_EXECUTION_API_KEY=sk-exec-secret", "AGENT_LLM_REVIEW_ENTRA_CLIENT_SECRET=entra-secret"}) {
		t.Fatalf("secretEnv = %#v", secretEnv)
	}
	if len(args) != 2*len(env) {
		t.Fatalf("expected one -e flag per env var, got args %#v", args)
	}
}

func TestRedactEnvArgs(t *testing.T) {
	args := []string{"run", "-d", "-e", "AGENT_LLM_REVIEW_API_KEY=sk-review", "--env", "X_API_KEY=abc",
		"-e", "AGENT_LLM_REVIEW_API_KEY_NAME=OPENAI_API_KEY", "-e", "AGENT_LLM_EXECUTION_API_KEY", "img"}
	got := redactEnvArgs(args)
	logged := strings.Join(got, " ")
	if strings.Contains(logged, "sk-review") || strings.Contains(logged, "abc") {
		t.Fatalf("secret leaked in logged command: %s", logged)
	}
	want := []string{"run", "-d", "-e", "AGENT_LLM_REVIEW_API_KEY=***", "--env", "X_API_KEY=***",
		"-e", "AGENT_LLM_REVIEW_API_KEY_NAME=OPENAI_API_KEY", "-e", "AGENT_LLM_EXECUTION_API_KEY", "img"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	if args[3] != "AGENT_LLM_REVIEW_API_KEY=sk-review" {
		t.Fatal("redactEnvArgs mutated its input")
	}
}

func TestDockerAccessProvisioning(t *testing.T) {
	t.Setenv("OPENVELO_DOCKER_SOCKET_HOST_PATH", "")
	for _, tc := range []struct {
		name           string
		allow, windows bool
	}{
		{"disabled", false, false},
		{"windows container", true, true},
	} {
		binds, env, labels := dockerAccessProvisioning(tc.allow, tc.windows, "openvelo-agent-1-2")
		if binds != nil || env != nil || labels != nil {
			t.Fatalf("%s: expected no provisioning, got %v %v %v", tc.name, binds, env, labels)
		}
	}

	binds, env, labels := dockerAccessProvisioning(true, false, "openvelo-agent-1-2")
	if !reflect.DeepEqual(binds, []string{"/var/run/docker.sock:/var/run/docker.sock:rw"}) {
		t.Fatalf("binds = %v", binds)
	}
	wantEnv := []string{"OPENVELO_DOCKER=1", "OPENVELO_AGENT_NAME=openvelo-agent-1-2", "COMPOSE_PROJECT_NAME=openvelo-agent-1-2"}
	if !reflect.DeepEqual(env, wantEnv) {
		t.Fatalf("env = %v", env)
	}
	if labels[dockerAccessLabel] != "openvelo-agent-1-2" {
		t.Fatalf("labels = %v", labels)
	}

	t.Setenv("OPENVELO_DOCKER_SOCKET_HOST_PATH", "/run/user/1000/docker.sock")
	binds, _, _ = dockerAccessProvisioning(true, false, "x")
	if binds[0] != "/run/user/1000/docker.sock:/var/run/docker.sock:rw" {
		t.Fatalf("socket override ignored: %v", binds)
	}
}
