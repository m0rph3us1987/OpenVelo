package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"agent-cli/internal/sse"
)

// Client talks to an OpenAI-compatible /chat/completions endpoint, or to the
// Responses API when Responses is set. URL is the full endpoint URL.
type Client struct {
	URL         string
	APIKey      string
	APIKeyName  string // header carrying the key; "" = "Authorization: Bearer <key>"
	Model       string
	HTTP        *http.Client
	MaxRetries  int
	Responses   bool          // URL is a Responses API endpoint
	Anthropic   bool          // URL is an Anthropic Messages API endpoint
	IdleTimeout time.Duration // max wait for the next chunk (0 = none)
	// Auth, if set, adds the credentials to every request (endpoint
	// clients); otherwise APIKey / APIKeyName are used.
	Auth Authorizer
	// ReasoningEffort ("" / none / minimal / low / medium / high) is sent as
	// the dialect's reasoning parameter; "" and "none" omit it.
	ReasoningEffort string
	// MaxOutputTokens bounds the reply when a request sets no MaxTokens
	// (Responses: max_output_tokens; Anthropic: max_tokens, default 8192;
	// not sent on Chat Completions).
	MaxOutputTokens int

	backoff         func(attempt int) time.Duration // retry delay (tests)
	noStream        atomic.Bool                     // set when the server rejects streaming requests
	noStreamOptions atomic.Bool                     // set when the server rejects stream_options
	noCacheKey      atomic.Bool                     // set when the server rejects prompt_cache_key
}

// maxCacheKey is the longest prompt_cache_key sent (OpenAI's limit is 64).
const maxCacheKey = 64

// cacheKey adds req.CacheKey as prompt_cache_key (OpenAI dialects).
func (c *Client) cacheKey(body map[string]any, req Request) {
	k := req.CacheKey
	if k == "" || c.noCacheKey.Load() {
		return
	}
	if len(k) > maxCacheKey {
		k = k[:maxCacheKey]
	}
	body["prompt_cache_key"] = k
}

// API types accepted by Options.APIType.
const (
	APIAuto      = "auto"
	APIChat      = "chat"
	APIResponses = "responses"
)

// Options configure NewClientWith. ChatURL and ResponsesURL are full
// endpoint URLs (".../chat/completions", ".../responses").
type Options struct {
	ChatURL      string
	ResponsesURL string
	APIType      string // auto (default), chat or responses
	APIKey       string
	APIKeyName   string // "" = "Authorization: Bearer <key>", else "<APIKeyName>: <key>"
	Model        string
	IdleTimeout  time.Duration
}

// NewClientWith builds a client from explicit endpoints. With APIType auto
// a ChatURL ending in "/responses" selects the Responses API (legacy), a
// ChatURL otherwise selects Chat Completions, and a lone ResponsesURL the
// Responses API.
func NewClientWith(o Options) (*Client, error) {
	chat := strings.TrimRight(strings.TrimSpace(o.ChatURL), "/")
	resp := strings.TrimRight(strings.TrimSpace(o.ResponsesURL), "/")
	c := &Client{
		APIKey:      o.APIKey,
		APIKeyName:  strings.TrimSpace(o.APIKeyName),
		Model:       o.Model,
		HTTP:        &http.Client{Timeout: 0}, // per-request deadlines come from ctx
		MaxRetries:  4,
		IdleTimeout: o.IdleTimeout,
	}
	switch t := strings.ToLower(strings.TrimSpace(o.APIType)); t {
	case APIChat:
		if chat == "" {
			return nil, errors.New("api type chat needs a chat completions URL")
		}
		c.URL = chat
	case APIResponses:
		if resp == "" {
			return nil, errors.New("api type responses needs a responses URL")
		}
		c.URL, c.Responses = resp, true
	case "", APIAuto:
		switch {
		case strings.HasSuffix(chat, "/responses"):
			c.URL, c.Responses = chat, true
		case chat != "":
			c.URL = chat
		case resp != "":
			c.URL, c.Responses = resp, true
		default:
			return nil, errors.New("no LLM endpoint URL configured")
		}
	default:
		return nil, fmt.Errorf("unknown api type %q (want auto, chat or responses)", o.APIType)
	}
	return c, nil
}

// EndpointsFromBase derives full endpoint URLs from a legacy base URL
// (AGENT_API_BASE) and the API type auto-detection implies: a base ending in
// "/responses" is the Responses endpoint itself (type responses), anything
// else is a root that both paths are appended to (type chat).
func EndpointsFromBase(base string) (chatURL, responsesURL, autoType string) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return "", "", APIChat
	}
	if root, ok := strings.CutSuffix(base, "/responses"); ok {
		return root + "/chat/completions", base, APIResponses
	}
	return base + "/chat/completions", base + "/responses", APIChat
}

// NewClient builds a client from a legacy base URL. A base URL ending in
// "/responses" selects the Responses API.
func NewClient(baseURL, apiKey, model string) *Client {
	chat, resp, typ := EndpointsFromBase(baseURL)
	c, err := NewClientWith(Options{ChatURL: chat, ResponsesURL: resp, APIType: typ, APIKey: apiKey, Model: model})
	if err != nil {
		// No base URL: keep a client that fails on use, like before.
		c = &Client{APIKey: apiKey, Model: model, HTTP: &http.Client{}, MaxRetries: 4, URL: "/chat/completions"}
	}
	return c
}

// IdleTimeoutError reports that the server sent nothing for IdleTimeout.
// It is retried only when no output has been streamed yet.
type IdleTimeoutError struct{ After time.Duration }

func (e *IdleTimeoutError) Error() string {
	return fmt.Sprintf("LLM API sent nothing for %s", e.After)
}

var errIdle = errors.New("llm idle timeout")

// StatusError is a non-2xx response from the API.
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("LLM API returned HTTP %d: %s", e.Code, truncate(e.Body, 1000))
}

// PolicyError is a rejection by the provider's content policy (e.g. Azure's
// cyber_policy gate). It is permanent for the given content, so it is never
// retried: callers should give up on the task and tell the user, rather than
// looping. The reason is in Detail.
type PolicyError struct {
	Code   int
	Detail string // short policy reason, e.g. "cyber_policy"
	Body   string // raw body, for logs
}

func (e *PolicyError) Error() string {
	d := e.Detail
	if d == "" {
		d = "content policy"
	}
	return "model content policy rejected the request (" + d + ")"
}

// policyMarkers identify a content-policy rejection in an error body/code.
// Kept specific so routine content_filter "safe" results are not matched.
var policyMarkers = []string{
	"cyber_policy", "content_policy", "content_management_policy",
	"flagged for possible cybersecurity", "responsible ai",
	"jailbreak_detected", "content was blocked", "contentpolicyviolation",
}

// classifyStatus turns a non-2xx body into a typed error: a PolicyError when
// the body names a content policy, otherwise a StatusError.
func classifyStatus(code int, body string) error {
	low := strings.ToLower(body)
	for _, m := range policyMarkers {
		if strings.Contains(low, m) {
			return &PolicyError{Code: code, Detail: policyDetail(low), Body: body}
		}
	}
	return &StatusError{Code: code, Body: body}
}

func policyDetail(low string) string {
	for _, m := range []string{"cyber_policy", "content_policy", "jailbreak_detected"} {
		if strings.Contains(low, m) {
			return m
		}
	}
	return "content policy"
}

func retryable(err error) bool {
	var pe *PolicyError
	if errors.As(err, &pe) {
		return false // permanent for this content; never retry
	}
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code == 408 || se.Code == 409 || se.Code == 429 || se.Code >= 500
	}
	// network-level errors are retryable unless the caller cancelled
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// Chat performs a chat completion. The content and the reasoning deltas are
// passed to the sinks as they stream in (the sinks may be empty). Transient
// failures are retried with exponential backoff as long as no output has been
// streamed yet.
func (c *Client) Chat(ctx context.Context, req Request, s Sinks) (*Response, error) {
	var lastErr error
	for attempt := 0; attempt <= c.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := time.Duration(1<<(attempt-1))*time.Second + time.Duration(rand.Intn(500))*time.Millisecond
			if c.backoff != nil {
				delay = c.backoff(attempt)
			}
			slog.Warn("retrying LLM request", "attempt", attempt, "delay", delay, "err", lastErr)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
		streamed := false
		sinks := s
		if s.Text != nil {
			sinks.Text = func(v string) { streamed = true; s.Text(v) }
		}
		if s.Reasoning != nil {
			sinks.Reasoning = func(v string) { streamed = true; s.Reasoning(v) }
		}
		resp, err := c.do(ctx, req, sinks, !c.noStream.Load())
		// A streamed request that failed without a structured reason hides why
		// (e.g. a content-policy block arrives as a bare response.failed). Probe
		// once without streaming to get the real error before deciding to retry.
		if se := (*StatusError)(nil); !streamed && errors.As(err, &se) && se.unknownStreamFailure() {
			if probe, perr := c.do(ctx, req, Sinks{}, false); perr != nil {
				err = perr
			} else {
				resp, err = probe, nil
			}
		}
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if ctx.Err() != nil || streamed || !retryable(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

// unknownStreamFailure reports a streamed failure with no structured cause.
func (e *StatusError) unknownStreamFailure() bool {
	return e != nil && e.Code == 500 &&
		(strings.HasPrefix(e.Body, "response failed:") || strings.HasPrefix(e.Body, "stream error:"))
}

func (c *Client) do(ctx context.Context, req Request, s Sinks, stream bool) (*Response, error) {
	parseSSE, parseJSON := ParseStream, parseBlocking
	var body map[string]any
	if c.Anthropic {
		parseSSE, parseJSON = ParseAnthropicStream, parseAnthropicBlocking
		body = c.anthropicBody(req, stream)
	} else if c.Responses {
		parseSSE, parseJSON = ParseResponsesStream, parseResponsesBlocking
		body = c.responsesBody(req, stream)
	} else {
		body = map[string]any{
			"model":    c.Model,
			"messages": req.Messages,
			"stream":   stream,
		}
		if stream && !c.noStreamOptions.Load() {
			body["stream_options"] = map[string]any{"include_usage": true}
		}
		if len(req.Tools) > 0 {
			body["tools"] = req.Tools
			if req.ToolChoice != "" {
				body["tool_choice"] = req.ToolChoice
			}
		}
		if req.MaxTokens > 0 {
			body["max_tokens"] = req.MaxTokens
		}
		if e := c.effort(); e != "" {
			body["reasoning_effort"] = e
		}
		c.cacheKey(body, req)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	// The idle timer cancels the request when the server sends nothing (no
	// headers, no chunk) for IdleTimeout; every chunk read resets it.
	reqCtx := ctx
	var idle *time.Timer
	if c.IdleTimeout > 0 {
		var cancel context.CancelCauseFunc
		reqCtx, cancel = context.WithCancelCause(ctx)
		defer cancel(nil)
		idle = time.AfterFunc(c.IdleTimeout, func() { cancel(errIdle) })
		defer idle.Stop()
	}
	idleErr := func(err error) error {
		if err != nil && idle != nil && ctx.Err() == nil && errors.Is(context.Cause(reqCtx), errIdle) {
			return &IdleTimeoutError{After: c.IdleTimeout}
		}
		return err
	}

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.URL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	if c.Auth != nil {
		if err := c.Auth.Authorize(httpReq, &req); err != nil {
			return nil, idleErr(err)
		}
	} else if c.APIKey != "" {
		if c.APIKeyName != "" {
			httpReq.Header.Set(c.APIKeyName, c.APIKey)
		} else {
			httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
		}
	}

	res, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, idleErr(err)
	}
	defer res.Body.Close()
	var bodyReader io.Reader = res.Body
	if idle != nil {
		bodyReader = &idleReader{r: res.Body, t: idle, d: c.IdleTimeout}
	}

	if res.StatusCode/100 != 2 {
		b, rerr := io.ReadAll(io.LimitReader(bodyReader, 64*1024))
		if rerr != nil && len(b) == 0 {
			if e := idleErr(rerr); e != rerr {
				return nil, e
			}
		}
		low := strings.ToLower(string(b))
		// Some servers refuse stream_options; retry once without and remember.
		if stream && res.StatusCode == 400 && !c.Responses && !c.Anthropic && strings.Contains(low, "stream_options") && !c.noStreamOptions.Load() {
			slog.Warn("server rejected stream_options; retrying without usage in the stream")
			c.noStreamOptions.Store(true)
			return c.do(ctx, req, s, stream)
		}
		// Some servers refuse unknown fields such as prompt_cache_key; retry
		// once without and remember.
		if res.StatusCode == 400 && !c.Anthropic && strings.Contains(low, "prompt_cache_key") && !c.noCacheKey.Load() {
			slog.Warn("server rejected prompt_cache_key; retrying without it")
			c.noCacheKey.Store(true)
			return c.do(ctx, req, s, stream)
		}
		// Some servers refuse stream=true; fall back to blocking requests.
		if stream && res.StatusCode == 400 && strings.Contains(low, "stream") {
			slog.Warn("server rejected streaming; falling back to non-streaming requests")
			c.noStream.Store(true)
			return c.do(ctx, req, s, false)
		}
		return nil, classifyStatus(res.StatusCode, string(b))
	}

	var resp *Response
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		resp, err = parseSSE(bodyReader, s)
	} else {
		// Server ignored stream=true (or we asked for a blocking response).
		resp, err = parseJSON(bodyReader)
		if err == nil && resp.FinishReason != "content_filter" {
			s.text(resp.Message.Content)
			s.reasoning(resp.Reasoning)
		}
	}
	if err != nil {
		return nil, idleErr(err)
	}
	if resp.FinishReason == "content_filter" {
		return nil, &PolicyError{Code: res.StatusCode, Detail: "content_filter", Body: truncate(resp.Message.Content, 1000)}
	}
	return resp, nil
}

// idleReader resets the idle timer whenever data arrives.
type idleReader struct {
	r io.Reader
	t *time.Timer
	d time.Duration
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.t.Reset(r.d)
	}
	return n, err
}

type wireToolCall struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireMessage struct {
	Role             string         `json:"role"`
	Content          *string        `json:"content"`
	ReasoningContent *string        `json:"reasoning_content"`
	ToolCalls        []wireToolCall `json:"tool_calls"`
}

type wireChoice struct {
	Index        int          `json:"index"`
	Delta        *wireMessage `json:"delta"`
	Message      *wireMessage `json:"message"`
	FinishReason *string      `json:"finish_reason"`
}

// wireUsage is chat-completions usage, including the OpenAI detail objects
// and Anthropic-style cache counters.
type wireUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	PromptDetails    *struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	ReasoningTokens          int `json:"reasoning_tokens"`
}

func (w *wireUsage) usage() *Usage {
	if w == nil {
		return nil
	}
	u := &Usage{
		PromptTokens: w.PromptTokens, CompletionTokens: w.CompletionTokens, TotalTokens: w.TotalTokens,
		CachedTokens: w.CacheReadInputTokens, CacheWriteTokens: w.CacheCreationInputTokens, ReasoningTokens: w.ReasoningTokens,
	}
	if d := w.PromptDetails; d != nil {
		if d.CachedTokens > 0 {
			u.CachedTokens = d.CachedTokens
		}
		if d.CacheWriteTokens > 0 {
			u.CacheWriteTokens = d.CacheWriteTokens
		}
	}
	if d := w.CompletionDetails; d != nil && d.ReasoningTokens > 0 {
		u.ReasoningTokens = d.ReasoningTokens
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return u
}

// wireError is an error object in a 200 body or stream chunk. Some servers
// send a bare string instead of an object.
type wireError struct {
	Message string          `json:"message"`
	Type    string          `json:"type"`
	Code    json.RawMessage `json:"code"`
}

func (e *wireError) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		e.Message = s
		return nil
	}
	type plain wireError
	return json.Unmarshal(b, (*plain)(e))
}

func (e *wireError) code() string {
	c := strings.TrimSpace(string(e.Code))
	if c == "null" {
		return ""
	}
	return strings.Trim(c, `"`)
}

func (e *wireError) empty() bool {
	return e == nil || (e.Message == "" && e.Type == "" && e.code() == "")
}

// status maps the error to an HTTP-like status for classifyStatus/retryable:
// a numeric code is used as is, otherwise unknown errors stay retryable (500).
func (e *wireError) status() int {
	code := e.code()
	if n, err := strconv.Atoi(code); err == nil && n >= 400 && n <= 599 {
		return n
	}
	low := strings.ToLower(e.Type + " " + code + " " + e.Message)
	switch {
	case strings.Contains(low, "rate_limit") || strings.Contains(low, "rate limit"):
		return 429
	case strings.Contains(low, "invalid_request"), strings.Contains(low, "context_length"):
		return 400
	case strings.Contains(low, "overloaded"):
		return 503
	}
	return 500
}

type wireResponse struct {
	Choices []wireChoice `json:"choices"`
	Usage   *wireUsage   `json:"usage"`
	Error   *wireError   `json:"error"`
	// MiniMax reports errors in base_resp with HTTP 200.
	BaseResp *struct {
		StatusCode int    `json:"status_code"`
		StatusMsg  string `json:"status_msg"`
	} `json:"base_resp"`
}

func (w *wireResponse) err() error {
	if !w.Error.empty() {
		return classifyStatus(w.Error.status(), strings.TrimSpace(strings.Join([]string{w.Error.Type, w.Error.code(), w.Error.Message}, " ")))
	}
	if w.BaseResp != nil && w.BaseResp.StatusCode != 0 {
		code := 400
		if w.BaseResp.StatusCode == 1002 || w.BaseResp.StatusCode == 1000 || w.BaseResp.StatusCode == 1013 {
			code = 503 // rate limit / internal: retryable
		}
		return &StatusError{Code: code, Body: fmt.Sprintf("%d %s", w.BaseResp.StatusCode, w.BaseResp.StatusMsg)}
	}
	return nil
}

func parseBlocking(r io.Reader) (*Response, error) {
	var w wireResponse
	if err := json.NewDecoder(r).Decode(&w); err != nil {
		return nil, fmt.Errorf("decode LLM response: %w", err)
	}
	if err := w.err(); err != nil {
		return nil, err
	}
	if len(w.Choices) == 0 || w.Choices[0].Message == nil {
		return nil, errors.New("LLM response contained no choices")
	}
	m := w.Choices[0].Message
	out := &Response{Usage: w.Usage.usage(), Message: Message{Role: "assistant"}}
	if m.Content != nil {
		out.Message.Content = *m.Content
	}
	if m.ReasoningContent != nil {
		out.Reasoning = *m.ReasoningContent
	}
	for _, tc := range m.ToolCalls {
		out.Message.ToolCalls = append(out.Message.ToolCalls, ToolCall{
			ID: tc.ID, Type: "function",
			Function: FunctionCall{Name: tc.Function.Name, Arguments: tc.Function.Arguments},
		})
	}
	if f := w.Choices[0].FinishReason; f != nil {
		out.FinishReason = *f
	}
	return out, nil
}

// ParseStream assembles a streamed chat completion from an SSE body.
// Tool-call fragments are merged by index (or by id for servers that omit
// the index).
func ParseStream(r io.Reader, s Sinks) (*Response, error) {
	out := &Response{Message: Message{Role: "assistant"}}
	var content, reasoning strings.Builder
	var calls []*ToolCall
	byIndex := map[int]*ToolCall{}
	var streamErr error
	gotDone := false

	err := sse.Read(r, func(ev sse.Event) bool {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return true
		}
		if data == "[DONE]" {
			gotDone = true
			return false
		}
		var w wireResponse
		if err := json.Unmarshal([]byte(data), &w); err != nil {
			slog.Debug("skipping unparseable stream chunk", "data", truncate(data, 200))
			return true
		}
		if err := w.err(); err != nil {
			streamErr = err
			return false
		}
		if w.Usage != nil {
			out.Usage = w.Usage.usage()
		}
		for _, ch := range w.Choices {
			if ch.Index != 0 {
				continue
			}
			d := ch.Delta
			if d == nil {
				d = ch.Message // a few servers send full messages in stream chunks
			}
			if d != nil {
				if d.Content != nil && *d.Content != "" {
					content.WriteString(*d.Content)
					s.text(*d.Content)
				}
				if d.ReasoningContent != nil {
					reasoning.WriteString(*d.ReasoningContent)
					s.reasoning(*d.ReasoningContent)
				}
				for _, tc := range d.ToolCalls {
					var cur *ToolCall
					if tc.Index != nil {
						cur = byIndex[*tc.Index]
						if cur == nil {
							cur = &ToolCall{Type: "function"}
							byIndex[*tc.Index] = cur
							calls = append(calls, cur)
						}
					} else {
						// No index: a new id starts a new call, otherwise continue the last one.
						if len(calls) == 0 || (tc.ID != "" && calls[len(calls)-1].ID != "" && tc.ID != calls[len(calls)-1].ID) {
							cur = &ToolCall{Type: "function"}
							calls = append(calls, cur)
						} else {
							cur = calls[len(calls)-1]
						}
					}
					if tc.ID != "" {
						cur.ID = tc.ID
					}
					if tc.Function.Name != "" {
						// Most servers send the name once; some repeat it in every chunk.
						if !strings.HasSuffix(cur.Function.Name, tc.Function.Name) || cur.Function.Name == "" {
							cur.Function.Name += tc.Function.Name
						}
					}
					cur.Function.Arguments += tc.Function.Arguments
				}
			}
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				out.FinishReason = *ch.FinishReason
			}
		}
		return true
	})
	if streamErr != nil {
		return nil, streamErr
	}
	if err != nil && !gotDone {
		return nil, fmt.Errorf("reading LLM stream: %w", err)
	}

	out.Message.Content = content.String()
	out.Reasoning = reasoning.String()
	for _, c := range calls {
		if c.Function.Name == "" {
			continue
		}
		out.Message.ToolCalls = append(out.Message.ToolCalls, *c)
	}
	return out, nil
}

// effort returns the reasoning effort to send ("" = omit).
func (c *Client) effort() string {
	e := strings.ToLower(strings.TrimSpace(c.ReasoningEffort))
	if e == EffortNone {
		return ""
	}
	return e
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
