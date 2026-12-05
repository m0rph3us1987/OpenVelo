package config

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/joho/godotenv"
)

type ProjectConfig struct {
	ID                      int64   `json:"id"`
	Port                    int     `json:"port"`
	RepoURL                 string  `json:"repo_url"`
	RepoHost                string  `json:"repo_host"`
	RepoPAT                 *string `json:"repo_pat"`
	DockerImage             string  `json:"docker_image"`
	Backend                 string  `json:"backend"`
	ExecutionModel          *string `json:"execution_model"`
	BlueprintModel          *string `json:"blueprint_model"`
	ReviewModel             *string `json:"review_model"`
	DocumentationModel      *string `json:"documentation_model"`
	BuildCmd                *string `json:"build_cmd"`
	TestCmd                 *string `json:"test_cmd"`
	TestPlan                *string `json:"test_plan"`
	StagingBranch           string  `json:"staging_branch"`
	PollInterval            int     `json:"poll_interval"`
	AgentMaxTimeout         int     `json:"agent_max_timeout"`
	AgentCmdTimeout         int     `json:"agent_cmd_timeout"` // bound for setup.sh / build / test (0 = the agent's default)
	MaxParallelJobs         int     `json:"max_parallel_jobs"`
	MaxRetries              *int    `json:"max_retries"`
	AgentMaxRetries         *int    `json:"agent_max_retries"`
	RemoveDeletedContainers *bool   `json:"remove_deleted_containers"`
	AllowDocker             *bool   `json:"allow_docker"`
	// LLMPhases holds the optional per-phase LLM endpoint for agent2
	// images, keyed by phase name (blueprint, execution, review,
	// documentation). Missing/null phases are absent from the map.
	LLMPhases map[string]LLMEndpoint `json:"llm_phases,omitempty"`
}

// LLMPhaseNames lists the agent phases that can carry their own LLM
// endpoint, in the order they are emitted as container env vars.
var LLMPhaseNames = []string{"blueprint", "execution", "review", "documentation"}

// LLMEndpoint describes one phase's LLM endpoint as sent by the web-ui
// in configure.config.llm_phases.<phase>. Kind is the endpoint kind
// (openai_compat, anthropic, azure_openai, azure_foundry, anthropic_foundry,
// github_copilot), Dialect the wire API (openai_chat, openai_responses,
// anthropic), Auth api_key/none/entra. APIKey and EntraClientSecret are
// secrets: never log them. ContextTokens is the model's context window in
// tokens (0 = unknown; the agent falls back to its default).
type LLMEndpoint struct {
	Provider          string `json:"provider"`
	Model             string `json:"model"`
	Kind              string `json:"kind"`
	Dialect           string `json:"dialect"`
	BaseURL           string `json:"base_url"`
	APIVersion        string `json:"api_version"`
	Auth              string `json:"auth"`
	APIKey            string `json:"api_key"`
	APIKeyName        string `json:"api_key_name"`
	EntraTenantID     string `json:"entra_tenant_id"`
	EntraClientID     string `json:"entra_client_id"`
	EntraClientSecret string `json:"entra_client_secret"`
	EntraScope        string `json:"entra_scope"`
	ContextTokens     int    `json:"context_tokens,omitempty"`
	MaxOutputTokens   int    `json:"max_output_tokens,omitempty"`
	ReasoningEffort   string `json:"reasoning_effort"`
}

// configMu guards GlobalConfig mutation/snapshots. It lives outside the
// struct so GetSnapshot can return a plain value copy (go vet copylocks).
var configMu sync.RWMutex

type GlobalConfig struct {
	ContainerMode             bool
	WebUIURL                  string
	WorkerToken               string
	TempDataPath              string
	TempDataHostPath          string
	SkillsHostPath            string
	RepoURL                   string
	RepoHost                  string
	RepoPAT                   string
	Backend                   string
	BackendModel              string
	BackendBlueprintModel     string
	BackendReviewModel        string
	BackendDocumentationModel string
	DockerImage               string
	AgentMaxTimeout           int
	AgentCmdTimeout           int // forwarded as AGENT_CMD_TIMEOUT (0 = the agent's default)
	MaxParallelJobs           int
	MaxRetries                int
	AgentMaxRetries           int
	PollInterval              int
	BuildCmd                  string
	TestCmd                   string
	TestPlan                  string
	StagingBranch             string
	RemoveDeletedContainers   bool
	// AllowDocker mounts the host Docker socket into spawned agent/tester
	// containers so they can build and run images (root-equivalent on host).
	AllowDocker bool
	ProjectID   *int64
	// LLMPhases is replaced wholesale (never mutated in place) by
	// ApplyProjectConfig, so sharing it through GetSnapshot is safe.
	LLMPhases map[string]LLMEndpoint
}

var Instance *GlobalConfig

// DefaultDockerImage is the agent2 image every job (coder and tester
// workflows alike) runs on when neither the job nor the project names one.
const DefaultDockerImage = "openvelo-agent2:linux"

func init() {
	_ = godotenv.Load(".env.local")
	_ = godotenv.Load("../.env.local")

	cwd, _ := os.Getwd()
	rawTempData := os.Getenv("OPENVELO_TEMP_DATA_PATH")
	if rawTempData == "" {
		rawTempData = filepath.Join(cwd, "temp_data")
	}

	rawHostPath := os.Getenv("OPENVELO_TEMP_DATA_HOST_PATH")
	if rawHostPath == "" {
		rawHostPath = rawTempData
	}
	resolvedHostPath := rawHostPath
	if !filepath.IsAbs(rawHostPath) {
		resolvedHostPath, _ = filepath.Abs(rawHostPath)
	}

	rawSkillsHostPath := os.Getenv("OPENVELO_SKILLS_HOST_PATH")
	if rawSkillsHostPath == "" {
		cwdSkills := filepath.Join(cwd, "data", "SKILLS")
		parentSkills := filepath.Join(cwd, "..", "..", "data", "SKILLS")
		if _, err := os.Stat(cwdSkills); err == nil {
			rawSkillsHostPath = cwdSkills
		} else if _, err := os.Stat(parentSkills); err == nil {
			rawSkillsHostPath = parentSkills
		} else {
			rawSkillsHostPath = cwdSkills
		}
	}
	resolvedSkillsHostPath := rawSkillsHostPath
	if !filepath.IsAbs(rawSkillsHostPath) {
		resolvedSkillsHostPath, _ = filepath.Abs(rawSkillsHostPath)
	}

	webUI := os.Getenv("WEB_UI_URL")
	if webUI == "" {
		webUI = "ws://localhost:3000"
	}
	webUI = strings.TrimSuffix(webUI, "/")

	dockerImg := os.Getenv("DOCKER_IMAGE")
	if dockerImg == "" {
		dockerImg = DefaultDockerImage
	}

	agentTimeout, _ := strconv.Atoi(getEnvDefault("AGENT_MAX_TIMEOUT", "300"))
	maxParallel, _ := strconv.Atoi(getEnvDefault("MAX_PARALLEL_JOBS", "1"))
	maxRetries, _ := strconv.Atoi(getEnvDefault("MAX_RETRIES", "3"))
	agentMaxRetries, _ := strconv.Atoi(getEnvDefault("AGENT_MAX_RETRIES", "3"))
	pollInterval, _ := strconv.Atoi(getEnvDefault("POLL_INTERVAL", "60000"))

	stagingBranch := os.Getenv("STAGING_BRANCH")
	if stagingBranch == "" {
		stagingBranch = "staging"
	}

	repoHost := os.Getenv("REPO_HOST")
	if repoHost == "" {
		repoHost = "github"
	}

	backend := os.Getenv("BACKEND")
	if backend == "" {
		backend = "kilo"
	}

	removeDeleted := os.Getenv("REMOVE_DELETED_CONTAINERS") != "false"

	Instance = &GlobalConfig{
		ContainerMode:           os.Getenv("OPENVELO_CONTAINER_MODE") == "true",
		WebUIURL:                webUI,
		WorkerToken:             os.Getenv("OPENVELO_WORKER_TOKEN"),
		TempDataPath:            rawTempData,
		TempDataHostPath:        resolvedHostPath,
		SkillsHostPath:          resolvedSkillsHostPath,
		RepoURL:                 os.Getenv("REPO_URL"),
		RepoHost:                repoHost,
		RepoPAT:                 os.Getenv("REPO_PAT"),
		Backend:                 backend,
		BackendModel:            os.Getenv("BACKEND_MODEL"),
		DockerImage:             dockerImg,
		AgentMaxTimeout:         agentTimeout,
		MaxParallelJobs:         maxParallel,
		MaxRetries:              maxRetries,
		AgentMaxRetries:         agentMaxRetries,
		PollInterval:            pollInterval,
		BuildCmd:                os.Getenv("BUILD_CMD"),
		TestCmd:                 os.Getenv("TEST_CMD"),
		TestPlan:                os.Getenv("TEST_PLAN"),
		StagingBranch:           stagingBranch,
		RemoveDeletedContainers: removeDeleted,
	}
}

func getEnvDefault(key, def string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return def
}

func (c *GlobalConfig) ApplyProjectConfig(project ProjectConfig) error {
	configMu.Lock()
	defer configMu.Unlock()
	if c.ProjectID == nil || project.ID != *c.ProjectID {
		return errors.New("configuration project does not match launch identity")
	}

	pat := ""
	if project.RepoPAT != nil {
		pat = *project.RepoPAT
	}

	c.RepoURL = GenerateFinalRepoURL(project.RepoURL, pat, project.RepoHost)
	if project.RepoHost != "" {
		c.RepoHost = project.RepoHost
	} else {
		c.RepoHost = "github"
	}
	c.RepoPAT = pat
	c.Backend = project.Backend

	if project.ExecutionModel != nil {
		c.BackendModel = *project.ExecutionModel
	}
	if project.BlueprintModel != nil {
		c.BackendBlueprintModel = *project.BlueprintModel
	}
	if project.ReviewModel != nil {
		c.BackendReviewModel = *project.ReviewModel
	}
	if project.DocumentationModel != nil {
		c.BackendDocumentationModel = *project.DocumentationModel
	}

	c.DockerImage = project.DockerImage
	if project.BuildCmd != nil {
		c.BuildCmd = *project.BuildCmd
	}
	if project.TestCmd != nil {
		c.TestCmd = *project.TestCmd
	}
	if project.TestPlan != nil {
		c.TestPlan = *project.TestPlan
	}
	c.StagingBranch = project.StagingBranch
	c.PollInterval = project.PollInterval
	c.AgentMaxTimeout = project.AgentMaxTimeout
	c.AgentCmdTimeout = project.AgentCmdTimeout
	c.MaxParallelJobs = project.MaxParallelJobs

	if project.MaxRetries != nil {
		c.MaxRetries = *project.MaxRetries
	} else {
		c.MaxRetries = 3
	}
	if project.AgentMaxRetries != nil {
		c.AgentMaxRetries = *project.AgentMaxRetries
	} else {
		c.AgentMaxRetries = 3
	}
	if project.RemoveDeletedContainers != nil {
		c.RemoveDeletedContainers = *project.RemoveDeletedContainers
	} else {
		c.RemoveDeletedContainers = true
	}
	c.AllowDocker = project.AllowDocker != nil && *project.AllowDocker

	var phases map[string]LLMEndpoint
	if len(project.LLMPhases) > 0 {
		phases = make(map[string]LLMEndpoint, len(project.LLMPhases))
		for k, v := range project.LLMPhases {
			phases[k] = v
		}
	}
	c.LLMPhases = phases
	return nil
}

func (c *GlobalConfig) GetSnapshot() GlobalConfig {
	configMu.RLock()
	defer configMu.RUnlock()
	return *c
}
