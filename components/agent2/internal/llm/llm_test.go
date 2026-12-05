package llm

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const fragmentedStream = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"<thi"}}]}

data: {"choices":[{"index":0,"delta":{"content":"nk>plan</think>Let me "}}]}

data: {"choices":[{"index":0,"delta":{"content":"check."}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash_execute","arguments":""}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"comm"}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"and\":\"ls\"}"}}]}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}

data: [DONE]

`

func TestParseStream(t *testing.T) {
	var shown strings.Builder
	f := &ThinkFilter{Out: func(s string) { shown.WriteString(s) }}
	resp, err := ParseStream(strings.NewReader(fragmentedStream), Sinks{Text: f.Write})
	f.Flush()
	if err != nil {
		t.Fatal(err)
	}
	if shown.String() != "Let me check." {
		t.Fatalf("think filter output %q", shown.String())
	}
	if StripThink(resp.Message.Content) != "Let me check." {
		t.Fatalf("content %q", resp.Message.Content)
	}
	tc := resp.Message.ToolCalls
	if len(tc) != 2 || tc[0].ID != "call_1" || tc[0].Function.Arguments != `{"command":"ls"}` || tc[1].Function.Name != "read_file" {
		t.Fatalf("tool calls %+v", tc)
	}
	if resp.FinishReason != "tool_calls" || resp.Usage == nil || resp.Usage.TotalTokens != 15 {
		t.Fatalf("finish/usage %+v %+v", resp.FinishReason, resp.Usage)
	}
}

func TestParseStreamNoIndex(t *testing.T) {
	s := `data: {"choices":[{"delta":{"tool_calls":[{"id":"x","function":{"name":"a","arguments":"{"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"}"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"id":"y","function":{"name":"b","arguments":"{}"}}]}}]}

data: [DONE]
`
	resp, err := ParseStream(strings.NewReader(s), Sinks{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Message.ToolCalls) != 2 || resp.Message.ToolCalls[0].Function.Arguments != "{}" {
		t.Fatalf("%+v", resp.Message.ToolCalls)
	}
}

func TestStripThink(t *testing.T) {
	cases := map[string]string{
		"<think>a\nb</think>\n\nhello": "hello",
		"hi <think>x</think> there":    "hi  there",
		"answer<think>unterminated":    "answer",
		"plain":                        "plain",
	}
	for in, want := range cases {
		if got := StripThink(in); got != want {
			t.Errorf("StripThink(%q)=%q want %q", in, got, want)
		}
	}
}

func TestThinkFilterSplitTags(t *testing.T) {
	var out, thought strings.Builder
	f := &ThinkFilter{Out: func(s string) { out.WriteString(s) }, Thought: func(s string) { thought.WriteString(s) }}
	for _, ch := range "a<think>secret</think>b<thin" {
		f.Write(string(ch))
	}
	f.Flush()
	if out.String() != "ab<thin" || thought.String() != "secret" {
		t.Fatalf("out=%q thought=%q", out.String(), thought.String())
	}
}

func TestClientRetryAndFallback(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("missing auth header")
		}
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		switch calls {
		case 1:
			http.Error(w, "overloaded", 503)
		case 2:
			http.Error(w, `{"error":"stream not supported"}`, 400)
		default:
			if req["stream"] != false {
				t.Errorf("expected non-stream fallback")
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "k", "m")
	resp, err := c.Chat(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, Sinks{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "done" || calls != 3 {
		t.Fatalf("content=%q calls=%d", resp.Message.Content, calls)
	}
}

// TestBlockingFallbackEmitsTextAndReasoning: a server that ignores
// stream=true still delivers the answer and the reasoning to the sinks, once.
func TestBlockingFallbackEmitsTextAndReasoning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"done","reasoning_content":"I thought"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "k", "m")
	var text, reason strings.Builder
	resp, err := c.Chat(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}},
		Sinks{Text: func(s string) { text.WriteString(s) }, Reasoning: func(s string) { reason.WriteString(s) }})
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "done" || reason.String() != "I thought" || resp.Reasoning != "I thought" {
		t.Fatalf("text=%q reason=%q resp=%q", text.String(), reason.String(), resp.Reasoning)
	}
}

const responsesStream = `event: response.created
data: {"type":"response.created","response":{"status":"in_progress","output":[]}}

event: response.reasoning_summary_text.delta
data: {"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"plan"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","output_index":1,"delta":"Let me "}

event: response.output_text.delta
data: {"type":"response.output_text.delta","output_index":1,"delta":"check."}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"bash_execute","arguments":""}}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","output_index":2,"delta":"{\"comm"}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":3,"item":{"type":"function_call","id":"fc_2","call_id":"call_2","name":"read_file","arguments":""}}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","output_index":2,"delta":"and\":\"ls\"}"}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":3,"item":{"type":"function_call","id":"fc_2","call_id":"call_2","name":"read_file","arguments":"{\"path\":\"a.go\"}"}}

event: response.completed
data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}

`

func TestParseResponsesStream(t *testing.T) {
	var shown strings.Builder
	resp, err := ParseResponsesStream(strings.NewReader(responsesStream), Sinks{Text: func(s string) { shown.WriteString(s) }})
	if err != nil {
		t.Fatal(err)
	}
	if shown.String() != "Let me check." || resp.Message.Content != "Let me check." || resp.Reasoning != "plan" {
		t.Fatalf("content=%q shown=%q reasoning=%q", resp.Message.Content, shown.String(), resp.Reasoning)
	}
	tc := resp.Message.ToolCalls
	if len(tc) != 2 || tc[0].ID != "call_1" || tc[0].Function.Arguments != `{"command":"ls"}` || tc[1].Function.Arguments != `{"path":"a.go"}` {
		t.Fatalf("tool calls %+v", tc)
	}
	if resp.FinishReason != "tool_calls" || resp.Usage == nil || resp.Usage.TotalTokens != 15 {
		t.Fatalf("finish/usage %+v %+v", resp.FinishReason, resp.Usage)
	}
}

// TestReasoningIsStreamed: the reasoning of a model that answers with a tool
// call is streamed to the reasoning sink of every dialect.
func TestReasoningIsStreamed(t *testing.T) {
	t.Run("chat", func(t *testing.T) {
		stream := `data: {"choices":[{"index":0,"delta":{"reasoning_content":"I should "}}]}

data: {"choices":[{"index":0,"delta":{"reasoning_content":"look first."}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"noop","arguments":""}}]},"finish_reason":"tool_calls"}]}

data: [DONE]

`
		var reason strings.Builder
		resp, err := ParseStream(strings.NewReader(stream), Sinks{Reasoning: func(s string) { reason.WriteString(s) }})
		if err != nil {
			t.Fatal(err)
		}
		if reason.String() != "I should look first." || resp.Reasoning != "I should look first." {
			t.Fatalf("streamed %q response %q", reason.String(), resp.Reasoning)
		}
	})

	t.Run("responses", func(t *testing.T) {
		stream := `event: response.reasoning_summary_text.delta
data: {"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"I should "}

event: response.reasoning_summary_text.delta
data: {"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"look first."}

event: response.completed
data: {"type":"response.completed","response":{"status":"completed"}}

`
		var reason strings.Builder
		resp, err := ParseResponsesStream(strings.NewReader(stream), Sinks{Reasoning: func(s string) { reason.WriteString(s) }})
		if err != nil {
			t.Fatal(err)
		}
		if reason.String() != "I should look first." || resp.Reasoning != "I should look first." {
			t.Fatalf("streamed %q response %q", reason.String(), resp.Reasoning)
		}
	})

	t.Run("anthropic", func(t *testing.T) {
		stream := `event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"I should "}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"look first."}}

event: message_stop
data: {"type":"message_stop"}

`
		var reason strings.Builder
		resp, err := ParseAnthropicStream(strings.NewReader(stream), Sinks{Reasoning: func(s string) { reason.WriteString(s) }})
		if err != nil {
			t.Fatal(err)
		}
		if reason.String() != "I should look first." || resp.Reasoning != "I should look first." {
			t.Fatalf("streamed %q response %q", reason.String(), resp.Reasoning)
		}
	})
}

func TestParseResponsesStreamError(t *testing.T) {
	s := `data: {"type":"response.failed","response":{"status":"failed","error":{"code":"rate_limit_exceeded","message":"slow down"}}}

`
	_, err := ParseResponsesStream(strings.NewReader(s), Sinks{})
	if err == nil || !retryable(err) {
		t.Fatalf("want retryable error, got %v", err)
	}
}

func TestParseResponsesStreamFailedRaw(t *testing.T) {
	s := `data: {"type":"response.failed","response":{"status":"failed","incomplete_details":{"reason":"weird"}}}

`
	_, err := ParseResponsesStream(strings.NewReader(s), Sinks{})
	if err == nil || !retryable(err) || !strings.Contains(err.Error(), `"reason":"weird"`) {
		t.Fatalf("want raw retryable error, got %v", err)
	}
}

func TestClientResponses(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("path %s", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"reasoning","summary":[]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`)
	}))
	defer srv.Close()
	c := NewClient(srv.URL+"/v1/responses/", "k", "m")
	c.noStream.Store(true)
	resp, err := c.Chat(context.Background(), Request{
		Messages: []Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "look", Images: []string{"data:image/png;base64,AA"}},
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "call_1", Type: "function", Function: FunctionCall{Name: "f", Arguments: `{"a":1}`}}}},
			{Role: "tool", ToolCallID: "call_1", Content: "ok"},
		},
		Tools:     []ToolDef{{Type: "function", Function: FunctionDef{Name: "f", Parameters: json.RawMessage(`{"type":"object"}`)}}},
		MaxTokens: 100,
	}, Sinks{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "done" || resp.FinishReason != "length" {
		t.Fatalf("resp %+v", resp)
	}
	in, _ := json.Marshal(got["input"])
	want := `[{"content":"sys","role":"system"},{"content":[{"text":"look","type":"input_text"},{"image_url":"data:image/png;base64,AA","type":"input_image"}],"role":"user"},{"arguments":"{\"a\":1}","call_id":"call_1","name":"f","type":"function_call"},{"call_id":"call_1","output":"ok","type":"function_call_output"}]`
	if string(in) != want {
		t.Fatalf("input:\n%s\nwant\n%s", in, want)
	}
	tools, _ := json.Marshal(got["tools"])
	if string(tools) != `[{"name":"f","parameters":{"type":"object"},"type":"function"}]` || got["max_output_tokens"] != float64(100) || got["store"] != false {
		t.Fatalf("tools=%s body=%v", tools, got)
	}
}

func TestMessageJSON(t *testing.T) {
	plain, _ := json.Marshal(Message{Role: "user", Content: "hi"})
	if string(plain) != `{"role":"user","content":"hi"}` {
		t.Fatalf("plain: %s", plain)
	}
	withImg := Message{Role: "user", Content: "look", Images: []string{"data:image/jpeg;base64,AAA"}}
	b, _ := json.Marshal(withImg)
	want := `{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,AAA"}}]}`
	if string(b) != want {
		t.Fatalf("parts:\n%s\nwant\n%s", b, want)
	}
	var back Message
	if err := json.Unmarshal(b, &back); err != nil || back.Content != "look" || len(back.Images) != 1 {
		t.Fatalf("round trip: %+v %v", back, err)
	}
	var null Message
	if err := json.Unmarshal([]byte(`{"role":"assistant","content":null,"tool_calls":[{"id":"x","type":"function","function":{"name":"f","arguments":"{}"}}]}`), &null); err != nil || len(null.ToolCalls) != 1 {
		t.Fatalf("null content: %+v %v", null, err)
	}
}

func TestClassifyPolicy(t *testing.T) {
	cases := []struct {
		body   string
		policy bool
	}{
		{`{"error":{"code":"cyber_policy","message":"flagged for possible cybersecurity risk"}}`, true},
		{"cyber_policy flagged for possible cybersecurity", true},
		{`{"error":{"code":"content_policy"}}`, true},
		{`{"content_filter_results":{"hate":{"filtered":false,"severity":"safe"}}}`, false},
		{`{"error":{"code":"server_error","message":"upstream"}}`, false},
	}
	for _, c := range cases {
		err := classifyStatus(400, c.body)
		var pe *PolicyError
		if got := errorsAs(err, &pe); got != c.policy {
			t.Errorf("classifyStatus(%q): policy=%v want %v", c.body, got, c.policy)
		}
		if c.policy && retryable(err) {
			t.Errorf("policy error must not be retryable: %q", c.body)
		}
		if !c.policy && !retryable(err) && !errorsAs(err, &pe) {
			// server_error (500) should stay retryable
			if se := (*StatusError)(nil); errorsAs(err, &se) && se.Code >= 500 && !retryable(err) {
				t.Errorf("5xx should be retryable: %q", c.body)
			}
		}
	}
}

func TestUnknownStreamFailure(t *testing.T) {
	if !(&StatusError{Code: 500, Body: "response failed: {...}"}).unknownStreamFailure() {
		t.Error("expected unknownStreamFailure for bare response failed")
	}
	if (&StatusError{Code: 500, Body: "cyber_policy"}).unknownStreamFailure() {
		t.Error("structured body should not be an unknown stream failure")
	}
	if (&PolicyError{}).Error() == "" {
		t.Error("PolicyError.Error should be non-empty")
	}
}

func errorsAs(err error, target any) bool { return stderrors.As(err, target) }
