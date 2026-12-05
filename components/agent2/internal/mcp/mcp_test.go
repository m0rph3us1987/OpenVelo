package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-cli/internal/mcp/mcptest"
	"agent-cli/internal/tools"
)

// The test binary doubles as a stdio MCP server when this env var is set.
func TestMain(m *testing.M) {
	if os.Getenv("MCP_ECHO_STDIO") == "1" {
		_ = mcptest.ServeStdio(os.Stdin, os.Stdout)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func echoServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcptest.StreamableHandler(false))
	mux.Handle("/mcp-sse", mcptest.StreamableHandler(true))
	legacy := mcptest.LegacySSEHandler()
	mux.Handle("/sse", legacy)
	mux.Handle("/messages", legacy)
	srv := httptest.NewTLSServer(mux) // HTTPS
	t.Cleanup(srv.Close)
	return srv
}

// exercise starts a manager with one server config and checks discovery + calls.
func exercise(t *testing.T, sc ServerConfig) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	m := NewManager()
	defer m.Close()
	m.Start(ctx, map[string]ServerConfig{"echo srv": sc}, t.TempDir())
	_, failed := m.Status()
	if err := failed["echo srv"]; err != nil {
		t.Fatalf("server failed: %v", err)
	}

	reg := tools.NewRegistry()
	for _, tl := range m.Tools() {
		reg.Register(tl)
	}
	names := strings.Join(reg.Names(), ",")
	if names != "mcp__echo_srv__add,mcp__echo_srv__echo,mcp__echo_srv__screenshot" {
		t.Fatalf("unexpected tools: %s", names)
	}
	for _, d := range reg.Defs() {
		if strings.Contains(string(d.Function.Parameters), "$schema") {
			t.Fatalf("$schema not stripped: %s", d.Function.Parameters)
		}
	}
	res := reg.Dispatch(ctx, "mcp__echo_srv__echo", `{"text":"hi there"}`)
	out, ok := res.Text, res.OK
	if !ok || out != "echo: hi there" {
		t.Fatalf("echo call: %q ok=%v", out, ok)
	}
	res = reg.Dispatch(ctx, "mcp__echo_srv__add", `{"a":2,"b":40}`)
	out, ok = res.Text, res.OK
	if !ok || out != "42" {
		t.Fatalf("add call: %q", out)
	}
	res = reg.Dispatch(ctx, "mcp__echo_srv__screenshot", `{}`)
	if !res.OK || len(res.Images) != 1 || res.Images[0] != "data:image/png;base64,iVBORw0KGgo=" || !strings.Contains(res.Text, "here it is") {
		t.Fatalf("image result: %+v", res)
	}
}

func TestStdio(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exercise(t, ServerConfig{Command: exe, Env: map[string]string{"MCP_ECHO_STDIO": "1"}})
}

func TestStreamableHTTPSJSON(t *testing.T) {
	srv := echoServer(t)
	exercise(t, ServerConfig{URL: srv.URL + "/mcp", Transport: "http", InsecureSkipVerify: true})
}

func TestStreamableHTTPSSSEReplies(t *testing.T) {
	srv := echoServer(t)
	exercise(t, ServerConfig{URL: srv.URL + "/mcp-sse", Type: "http", InsecureSkipVerify: true})
}

func TestLegacySSE(t *testing.T) {
	srv := echoServer(t)
	exercise(t, ServerConfig{URL: srv.URL + "/sse", Transport: "sse", InsecureSkipVerify: true})
}

func TestAutoFallbackToSSE(t *testing.T) {
	srv := echoServer(t)
	// no transport given: streamable POST to /sse gets 405 → legacy SSE
	exercise(t, ServerConfig{URL: srv.URL + "/sse", InsecureSkipVerify: true})
}

func TestTLSVerificationEnforced(t *testing.T) {
	srv := echoServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m := NewManager()
	defer m.Close()
	m.Start(ctx, map[string]ServerConfig{"x": {URL: srv.URL + "/mcp"}}, "")
	if _, failed := m.Status(); failed["x"] == nil {
		t.Fatal("self-signed cert should be rejected without insecure_skip_verify")
	}
}

func TestHeadersAndEnvExpansion(t *testing.T) {
	t.Setenv("MCP_TEST_TOKEN", "s3cret")
	inner := mcptest.StreamableHandler(false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "mcp.json")
	cfg := map[string]any{"mcpServers": map[string]any{
		"echo srv": map[string]any{"url": "${MCP_TEST_URL:-" + srv.URL + "/mcp}", "headers": map[string]string{"Authorization": "Bearer ${MCP_TEST_TOKEN}"}},
	}}
	b, _ := json.Marshal(cfg)
	_ = os.WriteFile(cfgPath, b, 0o644)

	servers, err := LoadConfig([]string{filepath.Join(dir, "missing.json"), cfgPath})
	if err != nil {
		t.Fatal(err)
	}
	exercise(t, servers["echo srv"])
}

func TestToolName(t *testing.T) {
	if n := ToolName("my.server", "do thing"); n != "mcp__my_server__do_thing" {
		t.Fatal(n)
	}
	long := ToolName(strings.Repeat("s", 40), strings.Repeat("t", 40))
	if len(long) != 64 || long == ToolName(strings.Repeat("s", 40), strings.Repeat("t", 41)) {
		t.Fatalf("long names must be capped and unique: %s", long)
	}
}

func TestNormalizeSchema(t *testing.T) {
	if s := string(NormalizeSchema(nil)); s != `{"type":"object","properties":{}}` {
		t.Fatal(s)
	}
	if s := string(NormalizeSchema(json.RawMessage(`{"$schema":"x","type":"object"}`))); s != `{"properties":{},"type":"object"}` {
		t.Fatal(s)
	}
}
