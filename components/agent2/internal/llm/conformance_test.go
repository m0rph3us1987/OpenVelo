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
	"testing"
	"time"
)

// apiFixture produces the wire format of one API for the conformance suite.
type apiFixture struct {
	api  string // APIChat or APIResponses
	path string
	// text streams parts, then finishes with finish ("" = normal) and usage
	// (input 10, output 5, total 15, cached 7, reasoning 3).
	text func(finish string, parts ...string) []string
	// tools streams two interleaved (parallel) tool calls.
	tools func() []string
	// errEvent is a mid-stream error event.
	errEvent func(code, msg string) string
	// blocking is a non-streamed reply with the given text.
	blocking func(text string) string
}

var fixtures = []apiFixture{
	{
		api:  APIChat,
		path: "/v1/chat/completions",
		text: func(finish string, parts ...string) []string {
			var ev []string
			for _, p := range parts {
				ev = append(ev, fmt.Sprintf(`{"choices":[{"index":0,"delta":{"content":%q}}]}`, p))
			}
			if finish == "" {
				finish = "stop"
			}
			ev = append(ev, fmt.Sprintf(`{"choices":[{"index":0,"delta":{},"finish_reason":%q}]}`, finish),
				`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":7},"completion_tokens_details":{"reasoning_tokens":3}}}`,
				"[DONE]")
			return ev
		},
		tools: func() []string {
			return []string{
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash_execute","arguments":""}}]}}]}`,
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`,
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"command\":\"ls\"}"}}]}}]}`,
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"a.go\"}"}}]}}]}`,
				`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
				"[DONE]",
			}
		},
		errEvent: func(code, msg string) string {
			return fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, code, msg)
		},
		blocking: func(text string) string {
			return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, text)
		},
	},
	{
		api:  APIResponses,
		path: "/v1/responses",
		text: func(finish string, parts ...string) []string {
			var ev []string
			for _, p := range parts {
				ev = append(ev, fmt.Sprintf(`{"type":"response.output_text.delta","output_index":0,"delta":%q}`, p))
			}
			usage := `"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"input_tokens_details":{"cached_tokens":7},"output_tokens_details":{"reasoning_tokens":3}}`
			if finish == "" {
				ev = append(ev, `{"type":"response.completed","response":{"status":"completed",`+usage+`}}`)
			} else {
				ev = append(ev, fmt.Sprintf(`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":%q},%s}}`, finish, usage))
			}
			return ev
		},
		tools: func() []string {
			return []string{
				`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"bash_execute","arguments":""}}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"call_2","name":"read_file","arguments":""}}`,
				`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"path\":"}`,
				`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"command\":\"ls\"}"}`,
				`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"\"a.go\"}"}`,
				`{"type":"response.completed","response":{"status":"completed"}}`,
			}
		},
		errEvent: func(code, msg string) string {
			return fmt.Sprintf(`{"type":"error","code":%q,"message":%q}`, code, msg)
		},
		blocking: func(text string) string {
			return fmt.Sprintf(`{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":%q}]}]}`, text)
		},
	},
}

// fixtureServer records requests and answers request n (1-based) with handle.
type fixtureServer struct {
	mu      sync.Mutex
	bodies  []map[string]any
	headers []http.Header
}

func (s *fixtureServer) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

func (s *fixtureServer) body(i int) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[i]
}

func startFixture(t *testing.T, fx apiFixture, opts Options, handle func(n int, w http.ResponseWriter, r *http.Request)) (*Client, *fixtureServer) {
	t.Helper()
	rec := &fixtureServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != fx.path {
			t.Errorf("%s: request to %s, want %s", fx.api, r.URL.Path, fx.path)
		}
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		rec.mu.Lock()
		rec.bodies = append(rec.bodies, body)
		rec.headers = append(rec.headers, r.Header.Clone())
		n := len(rec.bodies)
		rec.mu.Unlock()
		handle(n, w, r)
	}))
	t.Cleanup(srv.Close)
	opts.ChatURL = srv.URL + "/v1/chat/completions"
	opts.ResponsesURL = srv.URL + "/v1/responses"
	opts.APIType = fx.api
	if opts.Model == "" {
		opts.Model = "m"
	}
	c, err := NewClientWith(opts)
	if err != nil {
		t.Fatal(err)
	}
	c.backoff = func(int) time.Duration { return time.Millisecond }
	return c, rec
}

func writeSSE(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	f, _ := w.(http.Flusher)
	for _, e := range events {
		fmt.Fprintf(w, "data: %s\n\n", e)
		if f != nil {
			f.Flush()
		}
	}
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, body)
}

var hi = Request{Messages: []Message{{Role: "user", Content: "hi"}}}

func isPolicy(err error) bool {
	var pe *PolicyError
	return errors.As(err, &pe)
}

func TestConformance(t *testing.T) {
	for _, fx := range fixtures {
		fx := fx
		t.Run(fx.api, func(t *testing.T) {
			t.Run("stream text and usage", func(t *testing.T) {
				c, rec := startFixture(t, fx, Options{APIKey: "k"}, func(n int, w http.ResponseWriter, r *http.Request) {
					writeSSE(w, fx.text("", "Hel", "lo")...)
				})
				var shown []string
				resp, err := c.Chat(context.Background(), hi, Sinks{Text: func(s string) { shown = append(shown, s) }})
				if err != nil {
					t.Fatal(err)
				}
				if resp.Message.Content != "Hello" || strings.Join(shown, "|") != "Hel|lo" || resp.FinishReason != "stop" {
					t.Fatalf("content=%q shown=%v finish=%q", resp.Message.Content, shown, resp.FinishReason)
				}
				want := Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, CachedTokens: 7, ReasoningTokens: 3}
				if resp.Usage == nil || *resp.Usage != want {
					t.Fatalf("usage %+v want %+v", resp.Usage, want)
				}
				if got := rec.headers[0].Get("Authorization"); got != "Bearer k" {
					t.Fatalf("auth header %q", got)
				}
				b := rec.body(0)
				so, _ := b["stream_options"].(map[string]any)
				if fx.api == APIChat && (so == nil || so["include_usage"] != true) {
					t.Fatalf("chat body lacks stream_options.include_usage: %v", b)
				}
				if fx.api == APIResponses && b["stream_options"] != nil {
					t.Fatalf("responses body has stream_options: %v", b)
				}
				if b["stream"] != true || b["model"] != "m" {
					t.Fatalf("body %v", b)
				}
			})

			t.Run("parallel tool calls", func(t *testing.T) {
				c, _ := startFixture(t, fx, Options{}, func(n int, w http.ResponseWriter, r *http.Request) {
					writeSSE(w, fx.tools()...)
				})
				resp, err := c.Chat(context.Background(), hi, Sinks{})
				if err != nil {
					t.Fatal(err)
				}
				tc := resp.Message.ToolCalls
				if len(tc) != 2 || tc[0].ID != "call_1" || tc[0].Function.Name != "bash_execute" || tc[0].Function.Arguments != `{"command":"ls"}` ||
					tc[1].ID != "call_2" || tc[1].Function.Name != "read_file" || tc[1].Function.Arguments != `{"path":"a.go"}` {
					t.Fatalf("tool calls %+v", tc)
				}
				if resp.FinishReason != "tool_calls" {
					t.Fatalf("finish %q", resp.FinishReason)
				}
			})

			t.Run("blocking fallback", func(t *testing.T) {
				c, rec := startFixture(t, fx, Options{}, func(n int, w http.ResponseWriter, r *http.Request) {
					if n == 1 {
						http.Error(w, `{"error":"stream not supported"}`, 400)
						return
					}
					writeJSON(w, fx.blocking("done"))
				})
				var shown strings.Builder
				resp, err := c.Chat(context.Background(), hi, Sinks{Text: func(s string) { shown.WriteString(s) }})
				if err != nil {
					t.Fatal(err)
				}
				if resp.Message.Content != "done" || shown.String() != "done" || rec.calls() != 2 || rec.body(1)["stream"] != false {
					t.Fatalf("content=%q shown=%q calls=%d body=%v", resp.Message.Content, shown.String(), rec.calls(), rec.body(1))
				}
				if rec.body(1)["stream_options"] != nil {
					t.Fatalf("blocking request carries stream_options")
				}
				// remembered: the next request is blocking right away
				if _, err := c.Chat(context.Background(), hi, Sinks{}); err != nil || rec.calls() != 3 || rec.body(2)["stream"] != false {
					t.Fatalf("second request: err=%v calls=%d", err, rec.calls())
				}
			})

			t.Run("retry 429 and 503", func(t *testing.T) {
				c, rec := startFixture(t, fx, Options{}, func(n int, w http.ResponseWriter, r *http.Request) {
					switch n {
					case 1:
						http.Error(w, "rate limited", 429)
					case 2:
						http.Error(w, "overloaded", 503)
					default:
						writeSSE(w, fx.text("", "ok")...)
					}
				})
				resp, err := c.Chat(context.Background(), hi, Sinks{})
				if err != nil || resp.Message.Content != "ok" || rec.calls() != 3 {
					t.Fatalf("err=%v resp=%+v calls=%d", err, resp, rec.calls())
				}
			})

			t.Run("no retry after partial output", func(t *testing.T) {
				c, rec := startFixture(t, fx, Options{}, func(n int, w http.ResponseWriter, r *http.Request) {
					ev := fx.text("", "partial")
					writeSSE(w, ev[0], fx.errEvent("server_error", "upstream died"))
				})
				_, err := c.Chat(context.Background(), hi, Sinks{Text: func(string) {}})
				if err == nil || !retryable(err) || rec.calls() != 1 {
					t.Fatalf("want one attempt with a retryable error, got err=%v calls=%d", err, rec.calls())
				}
			})

			t.Run("retry mid-stream error before output", func(t *testing.T) {
				c, rec := startFixture(t, fx, Options{}, func(n int, w http.ResponseWriter, r *http.Request) {
					if n == 1 {
						writeSSE(w, fx.errEvent("server_error", "upstream died"))
						return
					}
					writeSSE(w, fx.text("", "ok")...)
				})
				resp, err := c.Chat(context.Background(), hi, Sinks{Text: func(string) {}})
				if err != nil || resp.Message.Content != "ok" || rec.calls() != 2 {
					t.Fatalf("err=%v calls=%d", err, rec.calls())
				}
			})

			t.Run("policy error from HTTP body", func(t *testing.T) {
				c, rec := startFixture(t, fx, Options{}, func(n int, w http.ResponseWriter, r *http.Request) {
					http.Error(w, `{"error":{"code":"cyber_policy","message":"flagged for possible cybersecurity risk"}}`, 400)
				})
				_, err := c.Chat(context.Background(), hi, Sinks{})
				if !isPolicy(err) || rec.calls() != 1 {
					t.Fatalf("err=%v calls=%d", err, rec.calls())
				}
			})

			t.Run("policy error from mid-stream event", func(t *testing.T) {
				c, rec := startFixture(t, fx, Options{}, func(n int, w http.ResponseWriter, r *http.Request) {
					writeSSE(w, fx.errEvent("cyber_policy", "flagged for possible cybersecurity risk"))
				})
				_, err := c.Chat(context.Background(), hi, Sinks{})
				if !isPolicy(err) || rec.calls() != 1 {
					t.Fatalf("err=%v calls=%d", err, rec.calls())
				}
			})

			t.Run("content_filter is a policy error", func(t *testing.T) {
				c, rec := startFixture(t, fx, Options{}, func(n int, w http.ResponseWriter, r *http.Request) {
					writeSSE(w, fx.text("content_filter", "I can")...)
				})
				_, err := c.Chat(context.Background(), hi, Sinks{})
				var pe *PolicyError
				if !errors.As(err, &pe) || pe.Detail != "content_filter" || rec.calls() != 1 {
					t.Fatalf("err=%v calls=%d", err, rec.calls())
				}
			})

			t.Run("idle timeout before output is retried", func(t *testing.T) {
				c, rec := startFixture(t, fx, Options{IdleTimeout: 150 * time.Millisecond}, func(n int, w http.ResponseWriter, r *http.Request) {
					if n == 1 {
						<-r.Context().Done() // never answers
						return
					}
					writeSSE(w, fx.text("", "ok")...)
				})
				resp, err := c.Chat(context.Background(), hi, Sinks{Text: func(string) {}})
				if err != nil || resp.Message.Content != "ok" || rec.calls() != 2 {
					t.Fatalf("err=%v calls=%d", err, rec.calls())
				}
			})

			t.Run("idle timeout after output is not retried", func(t *testing.T) {
				c, rec := startFixture(t, fx, Options{IdleTimeout: 150 * time.Millisecond}, func(n int, w http.ResponseWriter, r *http.Request) {
					writeSSE(w, fx.text("", "par")[0])
					<-r.Context().Done() // stalls mid-stream
				})
				_, err := c.Chat(context.Background(), hi, Sinks{Text: func(string) {}})
				var ie *IdleTimeoutError
				if !errors.As(err, &ie) || rec.calls() != 1 {
					t.Fatalf("err=%v calls=%d", err, rec.calls())
				}
			})

			t.Run("slow but steady stream is not idle", func(t *testing.T) {
				c, _ := startFixture(t, fx, Options{IdleTimeout: 200 * time.Millisecond}, func(n int, w http.ResponseWriter, r *http.Request) {
					ev := fx.text("", "a", "b", "c")
					w.Header().Set("Content-Type", "text/event-stream")
					for _, e := range ev {
						time.Sleep(80 * time.Millisecond)
						writeSSE(w, e)
					}
				})
				resp, err := c.Chat(context.Background(), hi, Sinks{})
				if err != nil || resp.Message.Content != "abc" {
					t.Fatalf("err=%v resp=%+v", err, resp)
				}
			})

			t.Run("custom key header", func(t *testing.T) {
				c, rec := startFixture(t, fx, Options{APIKey: "secret", APIKeyName: "api-key"}, func(n int, w http.ResponseWriter, r *http.Request) {
					writeSSE(w, fx.text("", "ok")...)
				})
				if _, err := c.Chat(context.Background(), hi, Sinks{}); err != nil {
					t.Fatal(err)
				}
				h := rec.headers[0]
				if h.Get("api-key") != "secret" || h.Get("Authorization") != "" {
					t.Fatalf("headers %v", h)
				}
			})
		})
	}
}

func TestChatStreamOptionsRejected(t *testing.T) {
	c, rec := startFixture(t, fixtures[0], Options{}, func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			http.Error(w, `{"error":{"message":"Unrecognized request argument supplied: stream_options"}}`, 400)
			return
		}
		writeSSE(w, fixtures[0].text("", "ok")...)
	})
	for i := 0; i < 2; i++ {
		if resp, err := c.Chat(context.Background(), hi, Sinks{}); err != nil || resp.Message.Content != "ok" {
			t.Fatalf("err=%v", err)
		}
	}
	if rec.calls() != 3 || rec.body(1)["stream"] != true || rec.body(1)["stream_options"] != nil || rec.body(2)["stream_options"] != nil {
		t.Fatalf("calls=%d bodies=%v %v", rec.calls(), rec.body(1), rec.body(2))
	}
}

// TestPromptCacheKey: Request.CacheKey is sent as prompt_cache_key on both
// OpenAI dialects; a server that rejects it gets it no more.
func TestPromptCacheKey(t *testing.T) {
	for _, fx := range fixtures {
		t.Run(fx.api, func(t *testing.T) {
			c, rec := startFixture(t, fx, Options{}, func(n int, w http.ResponseWriter, r *http.Request) {
				if n == 2 {
					http.Error(w, `{"error":{"message":"Unrecognized request argument supplied: prompt_cache_key"}}`, 400)
					return
				}
				writeSSE(w, fx.text("", "ok")...)
			})
			req := Request{Messages: hi.Messages, CacheKey: "agent2-42-coordinator"}
			for i := 0; i < 3; i++ {
				if _, err := c.Chat(context.Background(), req, Sinks{}); err != nil {
					t.Fatal(err)
				}
			}
			if rec.calls() != 4 || rec.body(0)["prompt_cache_key"] != "agent2-42-coordinator" ||
				rec.body(2)["prompt_cache_key"] != nil || rec.body(3)["prompt_cache_key"] != nil {
				t.Fatalf("calls=%d bodies=%v / %v / %v", rec.calls(), rec.body(0), rec.body(2), rec.body(3))
			}
			if _, err := c.Chat(context.Background(), hi, Sinks{}); err != nil {
				t.Fatal(err)
			}
			if _, ok := rec.body(4)["prompt_cache_key"]; ok {
				t.Fatal("no CacheKey, but prompt_cache_key sent")
			}
		})
	}
}

func TestChatUsageVariants(t *testing.T) {
	cases := map[string]Usage{
		// Anthropic-style cache counters
		`{"prompt_tokens":10,"completion_tokens":2,"cache_read_input_tokens":6,"cache_creation_input_tokens":4}`: {PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12, CachedTokens: 6, CacheWriteTokens: 4},
		// OpenAI detail objects
		`{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12,"prompt_tokens_details":{"cached_tokens":8},"completion_tokens_details":{"reasoning_tokens":1}}`: {PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12, CachedTokens: 8, ReasoningTokens: 1},
	}
	for u, want := range cases {
		resp, err := parseBlocking(strings.NewReader(`{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":` + u + `}`))
		if err != nil || resp.Usage == nil || *resp.Usage != want {
			t.Errorf("%s: usage %+v err %v want %+v", u, resp.Usage, err, want)
		}
	}
}

func TestBlockingContentFilter(t *testing.T) {
	for _, fx := range fixtures {
		body := `{"choices":[{"message":{"content":""},"finish_reason":"content_filter"}]}`
		if fx.api == APIResponses {
			body = `{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]}`
		}
		c, _ := startFixture(t, fx, Options{}, func(n int, w http.ResponseWriter, r *http.Request) { writeJSON(w, body) })
		c.noStream.Store(true)
		if _, err := c.Chat(context.Background(), hi, Sinks{}); !isPolicy(err) {
			t.Errorf("%s: want PolicyError, got %v", fx.api, err)
		}
	}
}

func TestWireErrorStatus(t *testing.T) {
	cases := map[string]bool{ // body -> retryable
		`{"error":{"code":"rate_limit_exceeded","message":"slow"}}`:  true,
		`{"error":{"code":429,"message":"slow"}}`:                    true,
		`{"error":{"type":"invalid_request_error","message":"bad"}}`: false,
		`{"error":{"message":"something odd"}}`:                      true,
		`{"error":"plain string error"}`:                             true,
		`{"error":{"code":"content_policy","message":"no"}}`:         false,
	}
	for body, want := range cases {
		var w wireResponse
		if err := json.Unmarshal([]byte(body), &w); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		err := w.err()
		if err == nil || retryable(err) != want {
			t.Errorf("%s: err=%v retryable=%v want %v", body, err, retryable(err), want)
		}
	}
}

func TestNewClientWithSelection(t *testing.T) {
	const chat, resp = "https://h/v1/chat/completions", "https://h/v1/responses"
	cases := []struct {
		o         Options
		url       string
		responses bool
		err       bool
	}{
		{Options{ChatURL: chat, ResponsesURL: resp, APIType: "chat"}, chat, false, false},
		{Options{ChatURL: chat, ResponsesURL: resp, APIType: "responses"}, resp, true, false},
		{Options{ChatURL: chat, ResponsesURL: resp}, chat, false, false},
		{Options{ChatURL: chat, ResponsesURL: resp, APIType: "auto"}, chat, false, false},
		{Options{ResponsesURL: resp}, resp, true, false},
		{Options{ChatURL: "https://h/v1/responses/"}, resp, true, false}, // legacy suffix detection
		{Options{ChatURL: chat, APIType: "responses"}, "", false, true},
		{Options{ResponsesURL: resp, APIType: "chat"}, "", false, true},
		{Options{}, "", false, true},
		{Options{ChatURL: chat, APIType: "grpc"}, "", false, true},
	}
	for i, tc := range cases {
		c, err := NewClientWith(tc.o)
		if tc.err {
			if err == nil {
				t.Errorf("%d: want error", i)
			}
			continue
		}
		if err != nil || c.URL != tc.url || c.Responses != tc.responses {
			t.Errorf("%d: %+v err=%v", i, c, err)
		}
	}
}

func TestEndpointsFromBase(t *testing.T) {
	cases := []struct{ base, chat, resp, typ string }{
		{"https://h/v1/", "https://h/v1/chat/completions", "https://h/v1/responses", APIChat},
		{"https://h/v1/responses", "https://h/v1/chat/completions", "https://h/v1/responses", APIResponses},
		{"", "", "", APIChat},
	}
	for _, tc := range cases {
		chat, resp, typ := EndpointsFromBase(tc.base)
		if chat != tc.chat || resp != tc.resp || typ != tc.typ {
			t.Errorf("%q: %q %q %q", tc.base, chat, resp, typ)
		}
	}
	if c := NewClient("https://h/v1/responses/", "k", "m"); !c.Responses || c.URL != "https://h/v1/responses" {
		t.Errorf("legacy responses client %+v", c)
	}
	if c := NewClient("https://h/v1", "k", "m"); c.Responses || c.URL != "https://h/v1/chat/completions" {
		t.Errorf("legacy chat client %+v", c)
	}
}
