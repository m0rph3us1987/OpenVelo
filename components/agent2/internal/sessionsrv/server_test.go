package sessionsrv

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeChat is an OpenAI Chat Completions endpoint: a user turn gets two
// read_file calls (one inside the workdir, one outside), the tool results a
// final answer. A user turn containing BLOCK hangs until the client leaves.
type fakeChat struct {
	t       *testing.T
	blocked chan struct{}
}

func (f *fakeChat) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer k" {
		f.t.Errorf("request %s auth %q", r.URL.Path, r.Header.Get("Authorization"))
	}
	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &body)
	last := body.Messages[len(body.Messages)-1]
	text, _ := last.Content.(string)
	if strings.Contains(text, "BLOCK") {
		f.blocked <- struct{}{}
		<-r.Context().Done()
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	var ev []string
	if last.Role == "tool" {
		ev = append(ev, `{"choices":[{"index":0,"delta":{"content":"All done."},"finish_reason":"stop"}]}`)
	} else {
		ev = append(ev, `{"choices":[{"index":0,"delta":{"tool_calls":[`+
			`{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"note.txt\"}"}},`+
			`{"index":1,"id":"c2","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"/etc/passwd\"}"}}]},"finish_reason":"tool_calls"}]}`)
	}
	ev = append(ev, `{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"prompt_tokens_details":{"cached_tokens":80}}}`, "[DONE]")
	for _, e := range ev {
		fmt.Fprintf(w, "data: %s\n\n", e)
	}
}

func call(t *testing.T, method, url string, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, url, rd)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestSessionServer(t *testing.T) {
	fake := &fakeChat{t: t, blocked: make(chan struct{}, 4)}
	llmSrv := httptest.NewServer(fake)
	defer llmSrv.Close()

	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "note.txt"), []byte("hello note"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{Workdir: workdir, System: "SYSTEM"}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	defer s.Close()

	if code, out := call(t, "GET", srv.URL+"/healthz", nil); code != 200 || out["ok"] != true {
		t.Fatalf("healthz %d %v", code, out)
	}
	code, out := call(t, "POST", srv.URL+"/session", map[string]any{"title": "plan"})
	id, _ := out["id"].(string)
	if code != 200 || id == "" {
		t.Fatalf("create %d %v", code, out)
	}
	ep := map[string]any{"kind": "openai_compat", "base_url": llmSrv.URL, "api_key": "k", "model": "m", "context_tokens": 64000}

	code, out = call(t, "POST", srv.URL+"/session/"+id+"/message", map[string]any{"text": "hello", "endpoint": ep})
	if code != 200 || out["text"] != "All done." {
		t.Fatalf("message %d %v", code, out)
	}
	u, _ := out["usage"].(map[string]any)
	if u["input_tokens"] != 200.0 || u["output_tokens"] != 20.0 || u["cached_tokens"] != 160.0 || u["reasoning_tokens"] != 0.0 {
		t.Fatalf("usage %v", u)
	}

	code, out = call(t, "GET", srv.URL+"/session/"+id+"/message", nil)
	msgs, _ := out["messages"].([]any)
	if code != 200 || out["busy"] != false || len(msgs) != 5 {
		t.Fatalf("messages %d %v", code, out)
	}
	m := func(i int) map[string]any { return msgs[i].(map[string]any) }
	if m(0)["role"] != "user" || m(0)["text"] != "hello" {
		t.Errorf("user %v", m(0))
	}
	tcs, _ := m(1)["tool_calls"].([]any)
	if m(1)["role"] != "assistant" || len(tcs) != 2 || tcs[0].(map[string]any)["name"] != "read_file" || tcs[0].(map[string]any)["arguments"] != `{"path":"note.txt"}` {
		t.Errorf("assistant %v", m(1))
	}
	if m(2)["role"] != "tool" || m(2)["tool_call_id"] != "c1" || m(2)["is_error"] != false || !strings.Contains(m(2)["text"].(string), "hello note") {
		t.Errorf("tool ok %v", m(2))
	}
	if m(3)["tool_call_id"] != "c2" || m(3)["is_error"] != true || !strings.Contains(m(3)["text"].(string), "outside the allowed directories") {
		t.Errorf("tool denied %v", m(3))
	}
	if m(4)["role"] != "assistant" || m(4)["text"] != "All done." {
		t.Errorf("final %v", m(4))
	}

	// A blocked message: a second message on the session is refused, other
	// sessions keep working, abort ends it with 409 aborted.
	done := make(chan [2]any, 1)
	go func() {
		code, out := call(t, "POST", srv.URL+"/session/"+id+"/message", map[string]any{"text": "BLOCK", "endpoint": ep})
		done <- [2]any{code, out}
	}()
	select {
	case <-fake.blocked:
	case <-time.After(10 * time.Second):
		t.Fatal("blocked request never arrived")
	}
	if code, out := call(t, "POST", srv.URL+"/session/"+id+"/message", map[string]any{"text": "again", "endpoint": ep}); code != 409 {
		t.Fatalf("concurrent message %d %v", code, out)
	}
	if _, out := call(t, "GET", srv.URL+"/session/"+id+"/message", nil); out["busy"] != true {
		t.Fatalf("busy %v", out["busy"])
	}
	_, out2 := call(t, "POST", srv.URL+"/session", nil)
	id2, _ := out2["id"].(string)
	if code, out := call(t, "POST", srv.URL+"/session/"+id2+"/message", map[string]any{"text": "hi", "endpoint": ep}); code != 200 || out["text"] != "All done." {
		t.Fatalf("parallel session %d %v", code, out)
	}
	if code, out := call(t, "POST", srv.URL+"/session/"+id+"/abort", nil); code != 200 || out["ok"] != true {
		t.Fatalf("abort %d %v", code, out)
	}
	select {
	case r := <-done:
		if r[0] != 409 || r[1].(map[string]any)["error"] != "aborted" {
			t.Fatalf("aborted message %v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("abort did not end the message")
	}

	// Bad requests.
	if code, _ := call(t, "POST", srv.URL+"/session/"+id+"/message", map[string]any{"text": "x", "endpoint": map[string]any{"kind": "nope", "model": "m"}}); code != 400 {
		t.Errorf("bad kind %d", code)
	}
	if code, _ := call(t, "POST", srv.URL+"/session/"+id+"/message", map[string]any{"text": "x", "endpoint": map[string]any{"base_url": llmSrv.URL}}); code != 400 {
		t.Errorf("no model %d", code)
	}

	if code, out := call(t, "DELETE", srv.URL+"/session/"+id, nil); code != 200 || out["ok"] != true {
		t.Fatalf("delete %d %v", code, out)
	}
	if code, _ := call(t, "GET", srv.URL+"/session/"+id+"/message", nil); code != 404 {
		t.Fatalf("deleted session %d", code)
	}
}
