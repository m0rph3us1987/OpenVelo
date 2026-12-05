package orchestrator

import (
	"bytes"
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

	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/llm"
	"agent-cli/internal/tools"
)

// apiServer is a scripted LLM endpoint speaking Chat Completions or the
// Responses API: summaries get a summary, the first toolSteps requests get a
// tool call, then a final answer. policy makes every request a policy error.
type apiServer struct {
	api       string
	toolSteps int
	policy    bool

	mu        sync.Mutex
	steps     int
	summaries int
}

func (s *apiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.policy {
		http.Error(w, `{"error":{"code":"cyber_policy","message":"flagged"}}`, 400)
		return
	}
	var body struct {
		Messages []struct {
			Content any `json:"content"`
		} `json:"messages"`
		Input []struct {
			Content any `json:"content"`
		} `json:"input"`
	}
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &body)
	first := ""
	if len(body.Messages) > 0 {
		first, _ = body.Messages[0].Content.(string)
	}
	if len(body.Input) > 0 {
		first, _ = body.Input[0].Content.(string)
	}
	s.mu.Lock()
	var text, tool string
	switch {
	case strings.HasPrefix(first, "You are summarizing"):
		s.summaries++
		text = "Goal: big task. Did many steps."
	case s.steps < s.toolSteps:
		s.steps++
		tool = fmt.Sprintf("call_%d", s.steps)
	default:
		text = "All done."
	}
	s.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	var ev []string
	if s.api == llm.APIChat {
		if tool != "" {
			ev = append(ev, fmt.Sprintf(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":"fake","arguments":"{\"n\":1}"}}]},"finish_reason":"tool_calls"}]}`, tool))
		} else {
			ev = append(ev, fmt.Sprintf(`{"choices":[{"index":0,"delta":{"content":%q},"finish_reason":"stop"}]}`, text))
		}
		ev = append(ev, `{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"prompt_tokens_details":{"cached_tokens":80}}}`, "[DONE]")
	} else {
		if tool != "" {
			ev = append(ev, fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":%q,"name":"fake","arguments":"{\"n\":1}"}}`, tool))
		} else {
			ev = append(ev, fmt.Sprintf(`{"type":"response.output_text.delta","output_index":0,"delta":%q}`, text))
		}
		ev = append(ev, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110,"input_tokens_details":{"cached_tokens":80}}}}`)
	}
	for _, e := range ev {
		fmt.Fprintf(w, "data: %s\n\n", e)
	}
}

func apiAgent(t *testing.T, s *apiServer, maxTokens int) *Agent {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	c, err := llm.NewClientWith(llm.Options{ChatURL: srv.URL + "/chat/completions", ResponsesURL: srv.URL + "/responses", APIType: s.api, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	reg.Register(&tools.Func{
		Name: "fake", Description: "fake", Schema: `{"type":"object","properties":{"n":{"type":"integer"}}}`,
		Fn: func(ctx context.Context, args json.RawMessage) (string, error) {
			return strings.Repeat("some fairly long tool output line\n", 60), nil
		},
	})
	comp := &ctxengine.Compactor{Counter: ctxengine.NewCounter(), MaxTokens: maxTokens, Threshold: 0.75, KeepUnits: 4}
	return NewAgent(c, reg, comp, &UI{Out: &bytes.Buffer{}}, &memRecorder{}, "SYSTEM", 100)
}

func TestLoopAgainstAPIs(t *testing.T) {
	for _, api := range []string{llm.APIChat, llm.APIResponses} {
		t.Run(api, func(t *testing.T) {
			t.Run("tools, usage and compaction", func(t *testing.T) {
				s := &apiServer{api: api, toolSteps: 30}
				a := apiAgent(t, s, 8000)
				var usages []llm.Usage
				a.OnUsage = func(u *llm.Usage) { usages = append(usages, *u) }
				ans, err := a.Run(context.Background(), "big refactor")
				if err != nil {
					t.Fatal(err)
				}
				if ans != "All done." || s.steps != 30 {
					t.Fatalf("answer %q steps %d", ans, s.steps)
				}
				if s.summaries < 2 {
					t.Fatalf("expected repeated compactions, got %d", s.summaries)
				}
				// 31 steps plus the compaction summaries (which cost tokens too).
				if len(usages) != 31+s.summaries || usages[0].CachedTokens != 80 || usages[0].TotalTokens != 110 {
					t.Fatalf("usage callbacks %d %+v", len(usages), usages)
				}
				checkPairs(t, a.History())
			})
			t.Run("policy rollback", func(t *testing.T) {
				a := apiAgent(t, &apiServer{api: api, policy: true}, 128000)
				before := len(a.History())
				_, err := a.Run(context.Background(), "do CTF exploit")
				var pe *llm.PolicyError
				if !errors.As(err, &pe) {
					t.Fatalf("expected PolicyError, got %v", err)
				}
				if len(a.History()) != before {
					t.Fatalf("rejected turn not rolled back")
				}
			})
		})
	}
}
