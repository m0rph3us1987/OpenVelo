package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"agent-cli/internal/events"
	"agent-cli/internal/job"
)

func readJSON(t *testing.T, ctx context.Context, c *websocket.Conn) map[string]any {
	t.Helper()
	_, b, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("bad json %s: %v", b, err)
	}
	return m
}

func TestWebSocketProtocol(t *testing.T) {
	bus := events.NewBus(0)
	got := make(chan job.Config, 1)
	msgs := make(chan string, 1)
	gone := make(chan struct{})
	srv := &Server{Bus: bus, JobID: "42"}
	srv.Handlers = Handlers{
		Handshake:    func(c job.Config) error { got <- c; return nil },
		Checkpoint:   func() { bus.Publish(events.CheckpointDone, nil) },
		Message:      func(s string) { msgs <- s },
		Disconnected: func() { close(gone) },
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Only one client at a time.
	if _, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http"), nil); err == nil || resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("second client should get 409, got %v %v", resp, err)
	}

	hs := `{"type":"handshake","job_id":42,"config":{"repo_url":"https://x/y.git","backend":"opencode","build_cmd":"make","test_cmd":"make test","staging_branch":"staging","story":"do it","execution_model":"p/m"}}`
	if err := c.Write(ctx, websocket.MessageText, []byte(hs)); err != nil {
		t.Fatal(err)
	}
	cfg := <-got
	if cfg.RepoURL != "https://x/y.git" || cfg.Story != "do it" || cfg.StagingBranch != "staging" || cfg.ExecutionModel != "p/m" || cfg.TestCmd != "make test" {
		t.Fatalf("config %+v", cfg)
	}

	w := &events.Writer{Bus: bus, Type: events.Stdout, Delay: time.Millisecond}
	w.Write([]byte("hello "))
	w.Write([]byte("world\n"))
	w.Flush()
	bus.Publish(events.Delta, map[string]any{"text": "not forwarded"})
	bus.Publish(events.Stage, map[string]any{"stage": "testing", "attempt": 1, "max_retries": 3})

	m := readJSON(t, ctx, c)
	if m["type"] != "stdout" || m["message"] != "hello world\n" || m["job_id"] != "42" || m["timestamp"] == nil {
		t.Fatalf("stdout message %v", m)
	}
	m = readJSON(t, ctx, c)
	if m["type"] != "stage" || m["stage"] != "testing" || m["attempt"] != float64(1) || m["max_retries"] != float64(3) {
		t.Fatalf("stage message %v", m)
	}

	c.Write(ctx, websocket.MessageText, []byte(`{"type":"checkpoint"}`))
	m = readJSON(t, ctx, c)
	if len(m) != 2 || m["type"] != "checkpoint_done" || m["job_id"] != "42" {
		t.Fatalf("checkpoint_done %v", m)
	}

	c.Write(ctx, websocket.MessageText, []byte(`{"type":"message","text":"also add docs"}`))
	if s := <-msgs; s != "also add docs" {
		t.Fatalf("message %q", s)
	}

	c.Write(ctx, websocket.MessageText, []byte(hs)) // a second handshake is rejected
	m = readJSON(t, ctx, c)
	if m["type"] != "error" || !strings.Contains(m["message"].(string), "already running") {
		t.Fatalf("second handshake %v", m)
	}

	bus.Publish(events.Finish, map[string]any{"status": "success", "branch": "feature-42-x"})
	m = readJSON(t, ctx, c)
	if m["type"] != "finish" || m["status"] != "success" || m["branch"] != "feature-42-x" || m["timestamp"] != nil {
		t.Fatalf("finish %v", m)
	}

	c.Close(websocket.StatusNormalClosure, "")
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("Disconnected not called after the handshake client closed")
	}
}

func TestNoExitWithoutHandshake(t *testing.T) {
	var called atomic.Bool
	srv := &Server{Bus: events.NewBus(0), JobID: "1", Handlers: Handlers{Disconnected: func() { called.Store(true) }}}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ctx := context.Background()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	c.Close(websocket.StatusNormalClosure, "")
	time.Sleep(200 * time.Millisecond)
	if called.Load() {
		t.Fatal("a probe connection must not shut the agent down")
	}
	// The slot is free again.
	c, _, err = websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	c.Close(websocket.StatusNormalClosure, "")
}

type sse struct{ id, event, data string }

func readSSE(t *testing.T, r *bufio.Reader, n int) []sse {
	t.Helper()
	var out []sse
	var cur sse
	for len(out) < n {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("sse read: %v (got %v)", err, out)
		}
		line = strings.TrimRight(line, "\n")
		switch {
		case line == "":
			if cur.event != "" {
				out = append(out, cur)
			}
			cur = sse{}
		case strings.HasPrefix(line, "id: "):
			cur.id = line[4:]
		case strings.HasPrefix(line, "event: "):
			cur.event = line[7:]
		case strings.HasPrefix(line, "data: "):
			cur.data = line[6:]
		}
	}
	return out
}

func TestSSEReplayAndLive(t *testing.T) {
	bus := events.NewBus(0)
	srv := &Server{Bus: bus, JobID: "7"}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	bus.Publish(events.Stage, map[string]any{"stage": "setup"})                     // id 1
	bus.Publish(events.Delta, map[string]any{"agent": "coordinator", "text": "Hi"}) // id 2

	req, _ := http.NewRequest("GET", ts.URL+"/events", nil)
	req.Header.Set("Last-Event-ID", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	r := bufio.NewReader(resp.Body)
	got := readSSE(t, r, 1)
	if got[0].id != "2" || got[0].event != "delta" || !strings.Contains(got[0].data, `"text":"Hi"`) || !strings.Contains(got[0].data, `"job_id":"7"`) {
		t.Fatalf("replay %v", got)
	}
	bus.Publish(events.ToolCall, map[string]any{"agent": "w1", "call_id": "c1", "name": "bash_execute", "args": "{}"})
	got = readSSE(t, r, 1)
	if got[0].id != "3" || got[0].event != "tool_call" || !strings.Contains(got[0].data, `"agent":"w1"`) {
		t.Fatalf("live %v", got)
	}

	// Type filter.
	resp2, err := http.Get(ts.URL + "/events?types=stage")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if got := readSSE(t, bufio.NewReader(resp2.Body), 1); got[0].event != "stage" {
		t.Fatalf("filtered %v", got)
	}
}

func TestHealthz(t *testing.T) {
	ts := httptest.NewServer((&Server{Bus: events.NewBus(0), JobID: "3"}).Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	if m["ok"] != true || m["job_id"] != "3" || m["started"] != false {
		t.Fatalf("healthz %v", m)
	}
}
