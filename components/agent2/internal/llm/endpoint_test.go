package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// captured is one request seen by a capture server.
type captured struct {
	path, query string
	header      http.Header
	body        map[string]any
}

// captureServer records requests and answers with a minimal reply in the
// dialect's wire format (streamed).
func captureServer(t *testing.T, dialect string) (*httptest.Server, func() captured) {
	t.Helper()
	var mu sync.Mutex
	var last captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		last = captured{path: r.URL.Path, query: r.URL.RawQuery, header: r.Header.Clone(), body: body}
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		switch dialect {
		case DialectAnthropic:
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n\n")
		case DialectOpenAIResponses:
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"ok\"}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
		default:
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() captured {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
}

func chatOnce(t *testing.T, ep Endpoint, req Request) {
	t.Helper()
	c, err := NewClientForEndpoint(ep, 0)
	if err != nil {
		t.Fatal(err)
	}
	c.MaxRetries = 0
	resp, err := c.Chat(context.Background(), req, Sinks{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "ok" {
		t.Fatalf("content %q", resp.Message.Content)
	}
}

var hello = Request{Messages: []Message{{Role: "system", Content: "SYS"}, {Role: "user", Content: "hi"}}}

func TestEndpointURLStripsPastedRequestPath(t *testing.T) {
	cases := []struct {
		ep   Endpoint
		want string
	}{
		{Endpoint{Kind: "azure_foundry", Dialect: "openai_responses", BaseURL: "https://x.services.ai.azure.com/openai/v1/responses"}, "https://x.services.ai.azure.com/openai/v1/responses"},
		{Endpoint{Kind: "azure_openai", BaseURL: "https://x.openai.azure.com/openai/v1/chat/completions?api-version=old", APIVersion: "preview"}, "https://x.openai.azure.com/openai/v1/chat/completions?api-version=preview"},
		{Endpoint{Kind: "openai_compat", BaseURL: "https://api.example.com/v1/chat/completions/"}, "https://api.example.com/v1/chat/completions"},
		{Endpoint{Kind: "anthropic", BaseURL: "https://api.anthropic.com/v1/messages"}, "https://api.anthropic.com/v1/messages"},
	}
	for _, c := range cases {
		if got := c.ep.URL(); got != c.want {
			t.Errorf("%s %q: got %q, want %q", c.ep.Kind, c.ep.BaseURL, got, c.want)
		}
	}
}

func TestEndpointURLAndAuth(t *testing.T) {
	cases := []struct {
		name     string
		ep       Endpoint
		path     string
		query    string
		headers  map[string]string
		noHeader []string
	}{
		{"openai chat bearer", Endpoint{Kind: "openai_compat", APIKey: "k"}, "/v1/chat/completions", "",
			map[string]string{"Authorization": "Bearer k"}, nil},
		{"openai responses custom header", Endpoint{Kind: "openai_compat", Dialect: "openai_responses", APIKey: "k", APIKeyName: "X-Key"}, "/v1/responses", "",
			map[string]string{"X-Key": "k"}, []string{"Authorization"}},
		{"openai none", Endpoint{Kind: "openai_compat", Auth: "none", APIKey: "k"}, "/v1/chat/completions", "",
			nil, []string{"Authorization", "Api-Key"}},
		{"anthropic", Endpoint{Kind: "anthropic", APIKey: "k"}, "/v1/v1/messages", "",
			map[string]string{"X-Api-Key": "k", "Anthropic-Version": "2023-06-01"}, []string{"Authorization"}},
		{"azure openai", Endpoint{Kind: "azure_openai", APIKey: "k", APIVersion: "preview"}, "/v1/openai/v1/chat/completions", "api-version=preview",
			map[string]string{"Api-Key": "k"}, []string{"Authorization"}},
		{"azure openai responses", Endpoint{Kind: "azure_openai", Dialect: "openai_responses", APIKey: "k"}, "/v1/openai/v1/responses", "",
			map[string]string{"Api-Key": "k"}, nil},
		{"azure foundry key name", Endpoint{Kind: "azure_foundry", APIKey: "k", APIKeyName: "Authorization", APIVersion: "2024-05-01-preview"}, "/v1/chat/completions", "api-version=2024-05-01-preview",
			map[string]string{"Authorization": "k"}, []string{"Api-Key"}},
		{"anthropic foundry", Endpoint{Kind: "anthropic_foundry", APIKey: "k", APIVersion: "v9"}, "/v1/v1/messages", "api-version=v9",
			map[string]string{"X-Api-Key": "k", "Anthropic-Version": "2023-06-01"}, nil},
		{"copilot", Endpoint{Kind: "github_copilot", Auth: "none", APIKey: "github_pat_x"}, "/v1/chat/completions", "",
			map[string]string{"Authorization": "Bearer github_pat_x", "Copilot-Integration-Id": "copilot-developer-cli", "Openai-Intent": "conversation-agent", "X-Initiator": "user"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ep := tc.ep.Normalized()
			srv, last := captureServer(t, ep.Dialect)
			ep.BaseURL = srv.URL + "/v1/"
			ep.Model = "m"
			chatOnce(t, ep, hello)
			got := last()
			if got.path != tc.path || got.query != tc.query {
				t.Errorf("url %s?%s, want %s?%s", got.path, got.query, tc.path, tc.query)
			}
			for k, v := range tc.headers {
				if got.header.Get(k) != v {
					t.Errorf("header %s=%q, want %q", k, got.header.Get(k), v)
				}
			}
			for _, k := range tc.noHeader {
				if got.header.Get(k) != "" {
					t.Errorf("unexpected header %s=%q", k, got.header.Get(k))
				}
			}
		})
	}
}

func TestEndpointNormalizeValidate(t *testing.T) {
	ep := Endpoint{Kind: " Anthropic ", APIKey: "k"}.Normalized()
	if ep.Kind != KindAnthropic || ep.Dialect != DialectAnthropic || ep.BaseURL != DefaultAnthropicBaseURL || ep.Auth != AuthAPIKey {
		t.Fatalf("%+v", ep)
	}
	if ep := (Endpoint{Kind: "github_copilot", APIKey: "p"}).Normalized(); ep.BaseURL != DefaultCopilotBaseURL || ep.URL() != DefaultCopilotBaseURL+"/chat/completions" {
		t.Fatalf("copilot %+v", ep)
	}
	bad := []Endpoint{
		{Kind: "x", BaseURL: "https://h"},
		{Kind: "anthropic", Dialect: "openai_chat", APIKey: "k"},
		{Kind: "openai_compat", Dialect: "anthropic", BaseURL: "https://h"},
		{Kind: "openai_compat", BaseURL: "https://h", Auth: "api_key"},
		{Kind: "openai_compat", BaseURL: "https://h", Auth: "entra", EntraTenantID: "t", EntraClientID: "c", EntraClientSecret: "s"},
		{Kind: "azure_openai", BaseURL: "https://h", Auth: "entra"},
		{Kind: "openai_compat", BaseURL: "ftp://h"},
		{Kind: "openai_compat"},
		{Kind: "openai_compat", BaseURL: "https://h", ReasoningEffort: "max"},
	}
	for _, e := range bad {
		if err := e.Normalized().Validate(); err == nil {
			t.Errorf("%+v: want error", e)
		}
	}
	if s := fmt.Sprint(Endpoint{APIKey: "sekret", EntraClientSecret: "sekret2"}); strings.Contains(s, "sekret") {
		t.Errorf("String leaks a secret: %s", s)
	}
}

func TestEntraAuth(t *testing.T) {
	var tokenCalls atomic.Int32
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		_ = r.ParseForm()
		if r.URL.Path != "/tenant1/oauth2/v2.0/token" || r.Form.Get("grant_type") != "client_credentials" ||
			r.Form.Get("client_id") != "cid" || r.Form.Get("client_secret") != "csecret" || r.Form.Get("scope") != "https://ai.azure.com/.default" {
			http.Error(w, "bad request "+r.URL.Path+" "+r.Form.Encode(), 400)
			return
		}
		fmt.Fprint(w, `{"access_token":"tok123","token_type":"Bearer","expires_in":3600}`)
	}))
	defer idp.Close()
	old := EntraAuthority
	EntraAuthority = idp.URL
	defer func() { EntraAuthority = old }()

	srv, last := captureServer(t, DialectAnthropic)
	ep := Endpoint{Kind: "anthropic_foundry", BaseURL: srv.URL, Auth: "entra", EntraTenantID: "tenant1", EntraClientID: "cid", EntraClientSecret: "csecret", Model: "m"}
	chatOnce(t, ep, hello)
	chatOnce(t, ep, hello)
	got := last()
	if got.header.Get("Authorization") != "Bearer tok123" || got.header.Get("Anthropic-Version") != AnthropicVersion || got.header.Get("X-Api-Key") != "" {
		t.Fatalf("headers %v", got.header)
	}
	if n := tokenCalls.Load(); n != 1 {
		t.Fatalf("token fetched %d times, want 1 (cached)", n)
	}

	// A failing token request is an error that never carries the secret.
	ep.EntraClientSecret = "wrong-secret"
	c, _ := NewClientForEndpoint(ep, 0)
	c.MaxRetries = 0
	_, err := c.Chat(context.Background(), hello, Sinks{})
	if err == nil || strings.Contains(err.Error(), "wrong-secret") {
		t.Fatalf("err %v", err)
	}
}

func TestCopilotInitiatorAndDiscovery(t *testing.T) {
	srv, last := captureServer(t, DialectOpenAIChat)
	ep := Endpoint{Kind: "github_copilot", BaseURL: srv.URL, APIKey: "pat", Model: "m"}
	chatOnce(t, ep, Request{Messages: []Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Type: "function", Function: FunctionCall{Name: "f"}}}},
		{Role: "tool", ToolCallID: "1", Content: "r"},
	}})
	if got := last(); got.header.Get("X-Initiator") != "agent" {
		t.Errorf("tool follow-up initiator %q", got.header.Get("X-Initiator"))
	}

	// Host discovery: only for the default base URL, only to a
	// *.githubcopilot.com https host; the default host is kept otherwise.
	user := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pat-disc" {
			http.Error(w, "no", 401)
			return
		}
		fmt.Fprint(w, `{"endpoints":{"api":"https://api.business.githubcopilot.com"}}`)
	}))
	defer user.Close()
	old := CopilotUserURL
	CopilotUserURL = user.URL
	defer func() { CopilotUserURL = old }()
	a := newCopilotAuth("pat-disc", true, user.Client())
	r, _ := http.NewRequest("POST", DefaultCopilotBaseURL+"/chat/completions", nil)
	if err := a.Authorize(r, &hello); err != nil {
		t.Fatal(err)
	}
	if r.URL.String() != "https://api.business.githubcopilot.com/chat/completions" {
		t.Errorf("discovered url %s", r.URL)
	}
	a = newCopilotAuth("pat-other", true, user.Client())
	r, _ = http.NewRequest("POST", DefaultCopilotBaseURL+"/responses", nil)
	_ = a.Authorize(r, &hello)
	if r.URL.String() != DefaultCopilotBaseURL+"/responses" {
		t.Errorf("failed lookup must keep the default host: %s", r.URL)
	}
}

func TestReasoningEffortPlacement(t *testing.T) {
	for _, dialect := range []string{DialectOpenAIChat, DialectOpenAIResponses, DialectAnthropic} {
		for _, effort := range []string{"", "none", "low", "high"} {
			kind := KindOpenAICompat
			if dialect == DialectAnthropic {
				kind = KindAnthropic
			}
			srv, last := captureServer(t, dialect)
			chatOnce(t, Endpoint{Kind: kind, Dialect: dialect, BaseURL: srv.URL, Auth: "none", Model: "m", ReasoningEffort: effort, MaxOutputTokens: 4000}, hello)
			b := last().body
			name := dialect + "/" + effort
			on := effort == "low" || effort == "high"
			switch dialect {
			case DialectOpenAIChat:
				if v, ok := b["reasoning_effort"]; ok != on || (on && v != effort) {
					t.Errorf("%s: reasoning_effort %v", name, v)
				}
				if _, ok := b["max_tokens"]; ok {
					t.Errorf("%s: max_tokens must not be sent from the endpoint", name)
				}
			case DialectOpenAIResponses:
				r, ok := b["reasoning"].(map[string]any)
				if ok != on || (on && r["effort"] != effort) {
					t.Errorf("%s: reasoning %v", name, b["reasoning"])
				}
				if b["max_output_tokens"] != 4000.0 {
					t.Errorf("%s: max_output_tokens %v", name, b["max_output_tokens"])
				}
				if _, ok := b["reasoning_effort"]; ok {
					t.Errorf("%s: reasoning_effort on responses", name)
				}
			case DialectAnthropic:
				th, ok := b["thinking"].(map[string]any)
				if ok != on {
					t.Errorf("%s: thinking %v", name, b["thinking"])
				}
				// high (24576) is clamped to max_tokens 4000 - 1024
				want := map[string]float64{"low": 2048, "high": 2976}[effort]
				if on {
					if th["type"] != "enabled" || th["budget_tokens"] != want || b["max_tokens"] != 4000.0 {
						t.Errorf("%s: thinking %v max_tokens %v", name, th, b["max_tokens"])
					}
				} else if b["max_tokens"] != 4000.0 {
					t.Errorf("%s: max_tokens %v", name, b["max_tokens"])
				}
			}
		}
	}
}

func TestAnthropicThinkingBudget(t *testing.T) {
	cases := []struct {
		effort             string
		max, wantMax, want int
	}{
		{"minimal", 8192, 8192, 1024},
		{"low", 8192, 8192, 2048},
		{"medium", 8192, 8192, 7168}, // clamped to max_tokens-1024
		{"medium", 32000, 32000, 8192},
		{"high", 32000, 32000, 24576},
		{"high", 16000, 16000, 14976},
		{"low", 1500, 2048, 1024}, // minimum budget; max_tokens raised to fit it
	}
	for _, tc := range cases {
		gotMax, got := anthropicThinking(tc.effort, tc.max)
		if got != tc.want || gotMax != tc.wantMax {
			t.Errorf("%s/%d: budget %d max %d, want %d %d", tc.effort, tc.max, got, gotMax, tc.want, tc.wantMax)
		}
	}
}

func TestAnthropicRequestBody(t *testing.T) {
	c := &Client{Model: "claude", Anthropic: true, ReasoningEffort: "low"}
	req := Request{
		Messages: []Message{
			{Role: "system", Content: "SYS"},
			{Role: "user", Content: "look", Images: []string{"data:image/png;base64,AAAA"}},
			{Role: "assistant", Content: "checking", Thinking: []ThinkingBlock{{Type: "thinking", Thinking: "hmm", Signature: "sig1"}},
				ToolCalls: []ToolCall{
					{ID: "t1", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"a"}`}},
					{ID: "t2", Type: "function", Function: FunctionCall{Name: "ls", Arguments: ``}},
				}},
			{Role: "tool", ToolCallID: "t1", Content: "content a"},
			{Role: "tool", ToolCallID: "t2", Content: ""},
		},
		Tools: []ToolDef{{Type: "function", Function: FunctionDef{Name: "read_file", Description: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}},
	}
	raw, _ := json.Marshal(c.anthropicBody(req, true))
	var b struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Max      int    `json:"max_tokens"`
		System   []map[string]any
		Thinking map[string]any
		Messages []struct {
			Role    string
			Content []map[string]any
		}
		Tools []map[string]any
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	if b.Model != "claude" || !b.Stream || b.Max != DefaultAnthropicMaxTokens || b.System[0]["text"] != "SYS" {
		t.Fatalf("body %s", raw)
	}
	if b.Thinking["budget_tokens"] != 2048.0 {
		t.Errorf("thinking %v", b.Thinking)
	}
	if len(b.Messages) != 3 || b.Messages[0].Role != "user" || b.Messages[1].Role != "assistant" || b.Messages[2].Role != "user" {
		t.Fatalf("messages %s", raw)
	}
	u := b.Messages[0].Content
	if u[0]["type"] != "image" || u[0]["source"].(map[string]any)["data"] != "AAAA" || u[1]["text"] != "look" {
		t.Errorf("user %v", u)
	}
	a := b.Messages[1].Content
	if len(a) != 4 || a[0]["type"] != "thinking" || a[0]["signature"] != "sig1" || a[0]["thinking"] != "hmm" ||
		a[1]["text"] != "checking" || a[2]["type"] != "tool_use" || a[2]["id"] != "t1" || a[2]["input"].(map[string]any)["path"] != "a" ||
		a[3]["name"] != "ls" || len(a[3]["input"].(map[string]any)) != 0 {
		t.Errorf("assistant %v", a)
	}
	tr := b.Messages[2].Content
	if len(tr) != 2 || tr[0]["type"] != "tool_result" || tr[0]["tool_use_id"] != "t1" || tr[0]["content"] != "content a" || tr[1]["content"] != "(no output)" {
		t.Errorf("tool results %v", tr)
	}
	if tr[1]["cache_control"] == nil || b.Tools[0]["cache_control"] == nil || b.Tools[0]["input_schema"] == nil {
		t.Errorf("cache_control / tools %s", raw)
	}
	// The end of the turn before the last assistant turn (where the previous
	// request wrote its cache) is a breakpoint too; 4 at most.
	if u[1]["cache_control"] == nil || strings.Count(string(raw), "cache_control") != 4 {
		t.Errorf("message breakpoints %s", raw)
	}

	// Without the signed thinking of the pending tool turn, thinking is off.
	req.Messages[2].Thinking = nil
	if _, ok := c.anthropicBody(req, true)["thinking"]; ok {
		t.Error("thinking enabled without the tool turn's thinking blocks")
	}
}

func TestAnthropicStream(t *testing.T) {
	stream := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"m","usage":{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":20,"output_tokens":1}}}`,
		``,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"let me "}}`,
		``,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think"}}`,
		``,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"SIG"}}`,
		``,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: ping`,
		`data: {"type":"ping"}`,
		``,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		``,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Reading "}}`,
		``,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"it."}}`,
		``,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file","input":{}}}`,
		``,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
		``,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"a.go\"}"}}`,
		``,
		`data: {"type":"content_block_stop","index":2}`,
		``,
		`data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_2","name":"ls","input":{}}}`,
		``,
		`data: {"type":"content_block_stop","index":3}`,
		``,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":42}}`,
		``,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	var deltas strings.Builder
	resp, err := ParseAnthropicStream(strings.NewReader(stream), Sinks{Text: func(s string) { deltas.WriteString(s) }})
	if err != nil {
		t.Fatal(err)
	}
	m := resp.Message
	if m.Content != "Reading it." || deltas.String() != "Reading it." || resp.Reasoning != "let me think" || resp.FinishReason != "tool_calls" {
		t.Fatalf("resp %+v deltas %q", resp, deltas.String())
	}
	if len(m.Thinking) != 1 || m.Thinking[0].Signature != "SIG" || m.Thinking[0].Thinking != "let me think" {
		t.Errorf("thinking %+v", m.Thinking)
	}
	if len(m.ToolCalls) != 2 || m.ToolCalls[0].ID != "toolu_1" || m.ToolCalls[0].Function.Name != "read_file" || m.ToolCalls[0].Function.Arguments != `{"path":"a.go"}` ||
		m.ToolCalls[1].Function.Arguments != "{}" {
		t.Errorf("tool calls %+v", m.ToolCalls)
	}
	u := resp.Usage
	if u == nil || u.PromptTokens != 130 || u.CachedTokens != 100 || u.CacheWriteTokens != 20 || u.CompletionTokens != 42 || u.TotalTokens != 172 {
		t.Errorf("usage %+v", u)
	}

	// Errors in the stream are classified like HTTP errors.
	_, err = ParseAnthropicStream(strings.NewReader(`data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`+"\n\n"), Sinks{})
	var se *StatusError
	if err == nil || !errors.As(err, &se) {
		t.Fatalf("overloaded err %v", err)
	}
}

// TestAnthropicThinkingReplay runs a tool round against a fake Messages
// API: the second request must replay the signed thinking block.
func TestAnthropicThinkingReplay(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"plan\"}}\n\n"+
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"S1\"}}\n\n"+
				"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu\",\"name\":\"f\",\"input\":{\"x\":1}}}\n\n"+
				"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"done\"}}\n\n"+
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
	}))
	defer srv.Close()
	c, err := NewClientForEndpoint(Endpoint{Kind: "anthropic", BaseURL: srv.URL, APIKey: "k", Model: "claude", ReasoningEffort: "medium", MaxOutputTokens: 16000}, 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs := []Message{{Role: "user", Content: "go"}}
	resp, err := c.Chat(context.Background(), Request{Messages: msgs}, Sinks{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Function.Arguments != `{"x":1}` {
		t.Fatalf("first reply %+v", resp.Message)
	}
	asst := resp.Message
	asst.Role = "assistant"
	msgs = append(msgs, asst, Message{Role: "tool", ToolCallID: "tu", Content: "result"})
	resp, err = c.Chat(context.Background(), Request{Messages: msgs}, Sinks{})
	if err != nil || resp.Message.Content != "done" {
		t.Fatalf("second reply %+v %v", resp, err)
	}
	second := bodies[1]
	if th := second["thinking"].(map[string]any); th["budget_tokens"] != 8192.0 || second["max_tokens"] != 16000.0 {
		t.Errorf("thinking %v max %v", th, second["max_tokens"])
	}
	a := second["messages"].([]any)[1].(map[string]any)["content"].([]any)
	first := a[0].(map[string]any)
	if first["type"] != "thinking" || first["signature"] != "S1" || first["thinking"] != "plan" || a[1].(map[string]any)["type"] != "tool_use" {
		t.Errorf("replayed assistant turn %v", a)
	}
}
