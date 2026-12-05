package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// EntraAuthority is the Microsoft identity platform root (tests override it).
var EntraAuthority = "https://login.microsoftonline.com"

// entraRefreshMargin renews a token this long before it expires.
const entraRefreshMargin = 60 * time.Second

// entraTokenSource fetches and caches a client-credentials access token.
// It is safe for concurrent use; secrets are never logged or put in errors.
type entraTokenSource struct {
	tenant, clientID, secret, scope string
	http                            *http.Client

	mu  sync.Mutex
	tok string
	exp time.Time
}

type entraKey struct{ tenant, clientID, secret, scope string }

var (
	entraMu      sync.Mutex
	entraSources = map[entraKey]*entraTokenSource{}
)

// entraSource returns the shared token source of a credential set, so all
// clients of one app registration share one cached token.
func entraSource(tenant, clientID, secret, scope string, hc *http.Client) *entraTokenSource {
	k := entraKey{tenant, clientID, secret, scope}
	entraMu.Lock()
	defer entraMu.Unlock()
	if s := entraSources[k]; s != nil {
		return s
	}
	s := &entraTokenSource{tenant: tenant, clientID: clientID, secret: secret, scope: scope, http: hc}
	entraSources[k] = s
	return s
}

// Token returns a cached token, fetching a new one when it is missing or
// expires within entraRefreshMargin.
func (s *entraTokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tok != "" && time.Now().Before(s.exp.Add(-entraRefreshMargin)) {
		return s.tok, nil
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {s.clientID},
		"client_secret": {s.secret},
		"scope":         {s.scope},
	}
	u := strings.TrimRight(EntraAuthority, "/") + "/" + url.PathEscape(s.tenant) + "/oauth2/v2.0/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	hc := s.http
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("entra token request: %w", err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
	var out struct {
		AccessToken string          `json:"access_token"`
		ExpiresIn   json.RawMessage `json:"expires_in"`
		Error       string          `json:"error"`
		Description string          `json:"error_description"`
	}
	_ = json.Unmarshal(b, &out)
	if res.StatusCode/100 != 2 || out.AccessToken == "" {
		msg := strings.TrimSpace(out.Error + ": " + firstLine(out.Description))
		if out.Error == "" {
			msg = truncate(string(b), 300)
		}
		if s.secret != "" {
			msg = strings.ReplaceAll(msg, s.secret, "***")
			msg = strings.ReplaceAll(msg, url.QueryEscape(s.secret), "***")
		}
		code := res.StatusCode
		if code/100 == 2 {
			code = 502
		}
		return "", &StatusError{Code: code, Body: "entra token: " + msg}
	}
	secs, _ := strconv.Atoi(strings.Trim(string(out.ExpiresIn), `"`))
	if secs <= 0 {
		secs = 3600
	}
	s.tok, s.exp = out.AccessToken, time.Now().Add(time.Duration(secs)*time.Second)
	return s.tok, nil
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return s[:i]
	}
	return s
}

// entraAuth sends the Entra token as a bearer token (plus extra headers).
type entraAuth struct {
	src   *entraTokenSource
	extra headerAuth
}

func (a *entraAuth) Authorize(r *http.Request, req *Request) error {
	tok, err := a.src.Token(r.Context())
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", "Bearer "+tok)
	return a.extra.Authorize(r, req)
}
