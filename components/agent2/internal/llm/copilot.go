package llm

// GitHub Copilot (kind github_copilot) protocol.
//
// Findings (verified October 2026):
//
//   - A fine-grained PAT with the "Copilot Requests" permission is sent AS IS
//     as "Authorization: Bearer <PAT>" to the Copilot API. It is NOT exchanged
//     at https://api.github.com/copilot_internal/v2/token: that exchange only
//     serves the OAuth tokens of the editor plugins and refuses CLI/PAT tokens
//     (403/404). The Copilot CLI and SDK accept such PATs via
//     COPILOT_GITHUB_TOKEN / GH_TOKEN / GITHUB_TOKEN and send them directly.
//     Sources:
//     https://docs.github.com/en/copilot/how-tos/copilot-cli/set-up-copilot-cli/troubleshoot-copilot-cli-auth
//     https://github.com/docker/docker-agent/blob/main/docs/providers/github-copilot/index.md
//     https://github.com/yetone/magpie/blob/main/internal/provider/copilot_cli.go
//   - The API rejects requests without a Copilot-Integration-Id header (400).
//     "copilot-developer-cli" is the integration id accepted for both OAuth
//     tokens and PATs (and the documented default of the Copilot SDK
//     runtime; "vscode-chat" is rejected for PATs). Sources: docker-agent doc
//     above; https://github.com/github/docs/blob/main/content/copilot/how-tos/copilot-sdk/setup/multi-tenancy.md
//   - Paths: OpenAI-compatible POST <api>/chat/completions and
//     <api>/responses (newer OpenAI models are only served on /responses).
//   - The CLI additionally sends Editor-Version, User-Agent and
//     X-GitHub-Api-Version; agents send Openai-Intent: conversation-agent and
//     X-Initiator: user|agent ("agent" for tool-result follow-ups, which are
//     not billed as premium requests).
//   - Copilot Business/Enterprise accounts may be served from another API
//     host (e.g. api.business.githubcopilot.com), announced by
//     GET https://api.github.com/copilot_internal/user ("endpoints.api").
//
// Approach: Bearer PAT + the headers above; when the base URL is the
// default https://api.githubcopilot.com, the account's API host is looked
// up once (cached) and used instead, falling back to the default when the
// lookup fails. No token exchange.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Copilot request headers.
const (
	CopilotIntegrationID = "copilot-developer-cli"
	copilotEditorVersion = "OpenVelo-agent2/1.0"
	copilotAPIVersion    = "2025-05-01"
)

// CopilotUserURL announces an account's Copilot API host (tests override it).
var CopilotUserURL = "https://api.github.com/copilot_internal/user"

const (
	copilotHostTTL     = 30 * time.Minute
	copilotHostFailTTL = 5 * time.Minute
)

type copilotHost struct {
	api string // "" = default
	at  time.Time
	ttl time.Duration
}

var (
	copilotHostMu    sync.Mutex
	copilotHostCache = map[string]copilotHost{}
)

type copilotAuth struct {
	token    string
	discover bool // look up the account's API host (default base URL only)
	http     *http.Client
}

func newCopilotAuth(token string, discover bool, hc *http.Client) *copilotAuth {
	return &copilotAuth{token: token, discover: discover, http: hc}
}

func (a *copilotAuth) Authorize(r *http.Request, req *Request) error {
	if a.discover {
		if api := a.apiHost(r.Context()); api != "" {
			if u, err := url.Parse(api); err == nil && u.Scheme == "https" && u.Host != "" {
				r.URL.Scheme, r.URL.Host, r.Host = u.Scheme, u.Host, u.Host
			}
		}
	}
	r.Header.Set("Authorization", "Bearer "+a.token)
	r.Header.Set("Copilot-Integration-Id", CopilotIntegrationID)
	r.Header.Set("Editor-Version", copilotEditorVersion)
	r.Header.Set("User-Agent", copilotEditorVersion)
	r.Header.Set("X-GitHub-Api-Version", copilotAPIVersion)
	r.Header.Set("Openai-Intent", "conversation-agent")
	r.Header.Set("X-Initiator", copilotInitiator(req))
	if req != nil && hasImages(req.Messages) {
		r.Header.Set("Copilot-Vision-Request", "true")
	}
	return nil
}

// copilotInitiator is "user" when the last message is a user turn (billed
// as a premium request), "agent" for tool follow-ups.
func copilotInitiator(req *Request) string {
	if req == nil || len(req.Messages) == 0 {
		return "user"
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role == "user" && !strings.HasPrefix(last.Content, "[Attached: image(s) returned by the tool calls") {
		return "user"
	}
	return "agent"
}

func hasImages(msgs []Message) bool {
	for _, m := range msgs {
		if len(m.Images) > 0 {
			return true
		}
	}
	return false
}

// apiHost returns the account's Copilot API root ("" = default), cached
// per token.
func (a *copilotAuth) apiHost(ctx context.Context) string {
	copilotHostMu.Lock()
	h, ok := copilotHostCache[a.token]
	copilotHostMu.Unlock()
	if ok && time.Since(h.at) < h.ttl {
		return h.api
	}
	api := a.lookupHost(ctx)
	ttl := copilotHostTTL
	if api == "" {
		ttl = copilotHostFailTTL
	}
	if ctx.Err() == nil {
		copilotHostMu.Lock()
		copilotHostCache[a.token] = copilotHost{api: api, at: time.Now(), ttl: ttl}
		copilotHostMu.Unlock()
	}
	return api
}

func (a *copilotAuth) lookupHost(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, CopilotUserURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", copilotEditorVersion)
	hc := a.http
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return ""
	}
	var u struct {
		Endpoints struct {
			API string `json:"api"`
		} `json:"endpoints"`
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if json.Unmarshal(b, &u) != nil {
		return ""
	}
	api := strings.TrimRight(strings.TrimSpace(u.Endpoints.API), "/")
	if pu, err := url.Parse(api); err != nil || pu.Scheme != "https" || !strings.HasSuffix(pu.Hostname(), ".githubcopilot.com") {
		return "" // only ever redirect the PAT to a Copilot host
	}
	return api
}
