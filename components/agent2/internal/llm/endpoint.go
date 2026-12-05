package llm

// Endpoint configuration shared by the web-ui, the orchestrator and agent2:
// one LLM endpoint (kind + wire dialect + auth), as carried in
// configure.config.llm_phases.<phase>, in AGENT_LLM_<PHASE>_* and in the
// session server's "endpoint" object.

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Endpoint kinds.
const (
	KindOpenAICompat     = "openai_compat"
	KindAnthropic        = "anthropic"
	KindAzureOpenAI      = "azure_openai"
	KindAzureFoundry     = "azure_foundry"
	KindAnthropicFoundry = "anthropic_foundry"
	KindGitHubCopilot    = "github_copilot"
)

// Wire dialects.
const (
	DialectOpenAIChat      = "openai_chat"
	DialectOpenAIResponses = "openai_responses"
	DialectAnthropic       = "anthropic"
)

// Auth modes.
const (
	AuthAPIKey = "api_key"
	AuthNone   = "none"
	AuthEntra  = "entra"
)

// Reasoning efforts ("" = not set).
const (
	EffortNone    = "none"
	EffortMinimal = "minimal"
	EffortLow     = "low"
	EffortMedium  = "medium"
	EffortHigh    = "high"
)

// Default base URLs of the kinds that have one.
const (
	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	DefaultCopilotBaseURL   = "https://api.githubcopilot.com"
)

// AnthropicVersion is the anthropic-version header value.
const AnthropicVersion = "2023-06-01"

// DefaultAnthropicMaxTokens is max_tokens when the endpoint sets none.
const DefaultAnthropicMaxTokens = 8192

// Endpoint is one LLM endpoint. The JSON shape is the shared contract.
type Endpoint struct {
	Provider          string `json:"provider,omitempty"`
	Model             string `json:"model,omitempty"`
	Kind              string `json:"kind,omitempty"`
	Dialect           string `json:"dialect,omitempty"`
	BaseURL           string `json:"base_url,omitempty"`
	APIVersion        string `json:"api_version,omitempty"`
	Auth              string `json:"auth,omitempty"`
	APIKey            string `json:"api_key,omitempty"`
	APIKeyName        string `json:"api_key_name,omitempty"`
	EntraTenantID     string `json:"entra_tenant_id,omitempty"`
	EntraClientID     string `json:"entra_client_id,omitempty"`
	EntraClientSecret string `json:"entra_client_secret,omitempty"`
	EntraScope        string `json:"entra_scope,omitempty"`
	ContextTokens     int    `json:"context_tokens,omitempty"`
	MaxOutputTokens   int    `json:"max_output_tokens,omitempty"`
	ReasoningEffort   string `json:"reasoning_effort,omitempty"`
}

// String describes the endpoint without its secrets.
func (e Endpoint) String() string {
	return fmt.Sprintf("%s/%s %s %s (%s)", e.Kind, e.Dialect, e.BaseURL, e.Model, e.Auth)
}

// LogValue keeps secrets out of slog output.
func (e Endpoint) LogValue() slog.Value { return slog.StringValue(e.String()) }

// Normalized trims the fields, lower-cases the enums and fills the
// defaults: kind openai_compat, the kind's dialect, auth api_key (none
// without a key), the kind's default base URL.
func (e Endpoint) Normalized() Endpoint {
	trim := func(s string) string { return strings.TrimSpace(s) }
	lower := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	e.Provider, e.Model = trim(e.Provider), trim(e.Model)
	e.Kind, e.Dialect, e.Auth, e.ReasoningEffort = lower(e.Kind), lower(e.Dialect), lower(e.Auth), lower(e.ReasoningEffort)
	e.BaseURL = strings.TrimRight(trim(e.BaseURL), "/")
	e.APIVersion, e.APIKey, e.APIKeyName = trim(e.APIVersion), trim(e.APIKey), trim(e.APIKeyName)
	e.EntraTenantID, e.EntraClientID, e.EntraClientSecret, e.EntraScope = trim(e.EntraTenantID), trim(e.EntraClientID), trim(e.EntraClientSecret), trim(e.EntraScope)
	if e.Kind == "" {
		e.Kind = KindOpenAICompat
	}
	if e.Dialect == "" {
		if e.anthropicKind() {
			e.Dialect = DialectAnthropic
		} else {
			e.Dialect = DialectOpenAIChat
		}
	}
	if e.Kind == KindGitHubCopilot {
		e.Auth = AuthAPIKey
	}
	if e.Auth == "" {
		if e.APIKey != "" {
			e.Auth = AuthAPIKey
		} else {
			e.Auth = AuthNone
		}
	}
	if e.BaseURL == "" {
		switch e.Kind {
		case KindAnthropic:
			e.BaseURL = DefaultAnthropicBaseURL
		case KindGitHubCopilot:
			e.BaseURL = DefaultCopilotBaseURL
		}
	}
	return e
}

func (e Endpoint) anthropicKind() bool {
	return e.Kind == KindAnthropic || e.Kind == KindAnthropicFoundry
}

func (e Endpoint) azureKind() bool {
	return e.Kind == KindAzureOpenAI || e.Kind == KindAzureFoundry
}

// Validate checks a normalized endpoint: known enums, a dialect and auth
// the kind supports, a base URL and the credentials the auth mode needs.
// The model is not checked (it may come from elsewhere).
func (e Endpoint) Validate() error {
	var errs []error
	switch e.Kind {
	case KindOpenAICompat, KindAzureOpenAI, KindAzureFoundry, KindGitHubCopilot:
		if e.Dialect != DialectOpenAIChat && e.Dialect != DialectOpenAIResponses {
			errs = append(errs, fmt.Errorf("dialect %q is not supported by kind %s (want openai_chat or openai_responses)", e.Dialect, e.Kind))
		}
	case KindAnthropic, KindAnthropicFoundry:
		if e.Dialect != DialectAnthropic {
			errs = append(errs, fmt.Errorf("dialect %q is not supported by kind %s (want anthropic)", e.Dialect, e.Kind))
		}
	default:
		errs = append(errs, fmt.Errorf("unknown kind %q (want openai_compat, anthropic, azure_openai, azure_foundry, anthropic_foundry or github_copilot)", e.Kind))
	}
	switch e.Auth {
	case AuthAPIKey:
		if e.APIKey == "" {
			errs = append(errs, errors.New("auth api_key needs an api_key"))
		}
	case AuthNone:
	case AuthEntra:
		if !e.azureKind() && e.Kind != KindAnthropicFoundry {
			errs = append(errs, fmt.Errorf("auth entra is only supported by azure_openai, azure_foundry and anthropic_foundry (kind %s)", e.Kind))
		}
		if e.EntraTenantID == "" || e.EntraClientID == "" || e.EntraClientSecret == "" {
			errs = append(errs, errors.New("auth entra needs entra_tenant_id, entra_client_id and entra_client_secret"))
		}
	default:
		errs = append(errs, fmt.Errorf("unknown auth %q (want api_key, none or entra)", e.Auth))
	}
	if e.BaseURL == "" {
		errs = append(errs, fmt.Errorf("kind %s needs a base_url", e.Kind))
	} else if !strings.HasPrefix(e.BaseURL, "http://") && !strings.HasPrefix(e.BaseURL, "https://") {
		errs = append(errs, fmt.Errorf("base_url must be an http(s) URL (got %q)", e.BaseURL))
	}
	if !ValidEffort(e.ReasoningEffort) {
		errs = append(errs, fmt.Errorf("unknown reasoning_effort %q (want none, minimal, low, medium or high)", e.ReasoningEffort))
	}
	if e.ContextTokens < 0 || e.MaxOutputTokens < 0 {
		errs = append(errs, errors.New("context_tokens and max_output_tokens must not be negative"))
	}
	return errors.Join(errs...)
}

// ValidEffort reports whether s is a known reasoning effort ("" included).
func ValidEffort(s string) bool {
	switch s {
	case "", EffortNone, EffortMinimal, EffortLow, EffortMedium, EffortHigh:
		return true
	}
	return false
}

// URL returns the request URL of a normalized endpoint.
func (e Endpoint) URL() string {
	base := trimRequestPath(e.Kind, e.BaseURL)
	q := ""
	if e.APIVersion != "" {
		q = "?api-version=" + e.APIVersion
	}
	path := "/chat/completions"
	if e.Dialect == DialectOpenAIResponses {
		path = "/responses"
	}
	switch e.Kind {
	case KindAnthropic:
		return base + "/v1/messages"
	case KindAnthropicFoundry:
		return base + "/v1/messages" + q
	case KindAzureOpenAI:
		return base + "/openai/v1" + path + q
	case KindAzureFoundry:
		return base + path + q
	default: // openai_compat, github_copilot
		return base + path
	}
}

// trimRequestPath strips a query string and a trailing request path from
// a base URL so a pasted full endpoint URL (e.g. ".../openai/v1/responses")
// does not get the path appended twice.
func trimRequestPath(kind, raw string) string {
	base := strings.TrimSpace(raw)
	if i := strings.IndexByte(base, '?'); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimRight(base, "/")
	for _, suffix := range []string{"/chat/completions", "/responses", "/v1/messages", "/messages"} {
		if strings.HasSuffix(strings.ToLower(base), suffix) {
			base = base[:len(base)-len(suffix)]
			break
		}
	}
	if kind == KindAzureOpenAI && strings.HasSuffix(strings.ToLower(base), "/openai/v1") {
		base = base[:len(base)-len("/openai/v1")]
	}
	return strings.TrimRight(base, "/")
}

// Authorizer adds the credentials (and any provider headers) to a request.
// req is the LLM request being sent (some providers look at it).
type Authorizer interface {
	Authorize(r *http.Request, req *Request) error
}

// authorizer builds the Authorizer of a normalized endpoint (nil = none).
func (e Endpoint) authorizer(hc *http.Client) Authorizer {
	switch {
	case e.Kind == KindGitHubCopilot:
		return newCopilotAuth(e.APIKey, e.BaseURL == DefaultCopilotBaseURL, hc)
	case e.Auth == AuthNone:
		return nil
	case e.Auth == AuthEntra:
		scope := e.EntraScope
		if scope == "" {
			scope = "https://cognitiveservices.azure.com/.default"
			if e.Kind == KindAnthropicFoundry {
				scope = "https://ai.azure.com/.default"
			}
		}
		h := headerAuth{}
		if e.anthropicKind() {
			h["anthropic-version"] = AnthropicVersion
		}
		return &entraAuth{src: entraSource(e.EntraTenantID, e.EntraClientID, e.EntraClientSecret, scope, hc), extra: h}
	case e.APIKeyName != "":
		h := headerAuth{e.APIKeyName: e.APIKey}
		if e.anthropicKind() {
			h["anthropic-version"] = AnthropicVersion
		}
		return h
	case e.anthropicKind():
		return headerAuth{"x-api-key": e.APIKey, "anthropic-version": AnthropicVersion}
	case e.azureKind():
		return headerAuth{"api-key": e.APIKey}
	default:
		return headerAuth{"Authorization": "Bearer " + e.APIKey}
	}
}

// headerAuth sets fixed headers.
type headerAuth map[string]string

func (h headerAuth) Authorize(r *http.Request, _ *Request) error {
	for k, v := range h {
		r.Header.Set(k, v)
	}
	return nil
}

// NewClientForEndpoint builds the client of an endpoint (any kind and
// dialect). The endpoint is normalized and validated; a model is required.
func NewClientForEndpoint(ep Endpoint, idle time.Duration) (*Client, error) {
	ep = ep.Normalized()
	if err := ep.Validate(); err != nil {
		return nil, err
	}
	if ep.Model == "" {
		return nil, errors.New("endpoint has no model")
	}
	c := &Client{
		URL:             ep.URL(),
		Model:           ep.Model,
		HTTP:            &http.Client{Timeout: 0},
		MaxRetries:      4,
		IdleTimeout:     idle,
		Responses:       ep.Dialect == DialectOpenAIResponses,
		Anthropic:       ep.Dialect == DialectAnthropic,
		ReasoningEffort: ep.ReasoningEffort,
		MaxOutputTokens: ep.MaxOutputTokens,
	}
	c.Auth = ep.authorizer(c.HTTP)
	return c, nil
}
