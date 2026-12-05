package mcp

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-cli/internal/llm"
	"agent-cli/internal/tools"
)

// ServerConfig is one entry of the "mcpServers" map. Either Command (stdio)
// or URL (Streamable HTTP / SSE) must be set.
type ServerConfig struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	Cwd     string            `json:"cwd"`

	URL                string            `json:"url"`
	Transport          string            `json:"transport"` // "stdio", "http" (streamable-http), "sse"
	Type               string            `json:"type"`      // alias used by Claude Code configs
	Headers            map[string]string `json:"headers"`
	InsecureSkipVerify bool              `json:"insecure_skip_verify"`

	Disabled   bool `json:"disabled"`
	TimeoutSec int  `json:"timeout"` // per tool call (default 600)
}

func (s ServerConfig) transport() string {
	t := strings.ToLower(s.Transport)
	if t == "" {
		t = strings.ToLower(s.Type)
	}
	switch t {
	case "streamable-http", "streamable_http", "streamablehttp", "https":
		t = "http"
	}
	if t == "" {
		if s.Command != "" {
			return "stdio"
		}
		return "auto" // url without explicit transport
	}
	return t
}

type configFile struct {
	MCPServers map[string]ServerConfig `json:"mcpServers"`
}

// LoadConfig merges the mcpServers maps from paths; later files override
// earlier ones. Missing files are skipped.
func LoadConfig(paths []string) (map[string]ServerConfig, error) {
	out := map[string]ServerConfig{}
	var errs []error
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			if !os.IsNotExist(err) {
				errs = append(errs, err)
			}
			continue
		}
		var f configFile
		if err := json.Unmarshal(b, &f); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p, err))
			continue
		}
		for name, sc := range f.MCPServers {
			out[name] = expandConfig(sc)
		}
		slog.Debug("loaded MCP config", "path", p, "servers", len(f.MCPServers))
	}
	return out, errors.Join(errs...)
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// ExpandEnv replaces ${VAR} and ${VAR:-default} with environment values.
func ExpandEnv(s string) string {
	return envRef.ReplaceAllStringFunc(s, func(m string) string {
		sub := envRef.FindStringSubmatch(m)
		if v, ok := os.LookupEnv(sub[1]); ok && v != "" {
			return v
		}
		return sub[2]
	})
}

func expandConfig(sc ServerConfig) ServerConfig {
	sc.Command = ExpandEnv(sc.Command)
	sc.URL = ExpandEnv(sc.URL)
	sc.Cwd = ExpandEnv(sc.Cwd)
	args := make([]string, len(sc.Args))
	for i, a := range sc.Args {
		args[i] = ExpandEnv(a)
	}
	sc.Args = args
	env := map[string]string{}
	for k, v := range sc.Env {
		env[k] = ExpandEnv(v)
	}
	sc.Env = env
	headers := map[string]string{}
	for k, v := range sc.Headers {
		headers[k] = ExpandEnv(v)
	}
	sc.Headers = headers
	return sc
}

// Manager owns all MCP client sessions.
type Manager struct {
	mu      sync.Mutex
	clients map[string]*Client
	tools   map[string][]ToolInfo
	errors  map[string]error
}

func NewManager() *Manager {
	return &Manager{clients: map[string]*Client{}, tools: map[string][]ToolInfo{}, errors: map[string]error{}}
}

// Start connects to every enabled server concurrently. Servers that fail are
// logged and skipped; Start never fails as a whole.
func (m *Manager) Start(ctx context.Context, cfgs map[string]ServerConfig, workdir string) {
	var wg sync.WaitGroup
	for name, sc := range cfgs {
		if sc.Disabled {
			continue
		}
		wg.Add(1)
		go func(name string, sc ServerConfig) {
			defer wg.Done()
			start := time.Now()
			c, ts, err := connect(ctx, name, sc, workdir)
			m.mu.Lock()
			defer m.mu.Unlock()
			if err != nil {
				slog.Debug("MCP server failed to start", "server", name, "err", err)
				m.errors[name] = err
				return
			}
			m.clients[name] = c
			m.tools[name] = ts
			slog.Info("MCP server connected", "server", name, "transport", sc.transport(), "tools", len(ts), "took", time.Since(start).Round(time.Millisecond))
		}(name, sc)
	}
	wg.Wait()
}

func connect(ctx context.Context, name string, sc ServerConfig, workdir string) (*Client, []ToolInfo, error) {
	var c *Client
	switch tr := sc.transport(); tr {
	case "stdio":
		if sc.Command == "" {
			return nil, nil, errors.New("stdio server needs a command")
		}
		dir := sc.Cwd
		if dir == "" {
			dir = workdir
		}
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			dir = ""
		}
		t, err := NewStdio(name, sc.Command, sc.Args, sc.Env, dir)
		if err != nil {
			return nil, nil, err
		}
		c = NewClient(name, t)
		if err := c.Initialize(ctx); err != nil {
			t.Close()
			return nil, nil, err
		}
	case "http", "auto":
		if sc.URL == "" {
			return nil, nil, errors.New("http server needs a url")
		}
		hc := newHTTPClient(sc.InsecureSkipVerify)
		c = NewClient(name, NewStreamableHTTP(sc.URL, sc.Headers, hc))
		err := c.Initialize(ctx)
		if err != nil && tr == "auto" && isFallbackStatus(err) {
			slog.Debug("streamable HTTP failed, trying legacy SSE", "server", name, "err", err)
			c.Close()
			c, err = connectSSE(ctx, name, sc)
		}
		if err != nil {
			if c != nil {
				c.Close()
			}
			return nil, nil, err
		}
	case "sse":
		var err error
		if c, err = connectSSE(ctx, name, sc); err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, fmt.Errorf("unknown transport %q", tr)
	}
	if sc.TimeoutSec > 0 {
		c.CallTimeout = time.Duration(sc.TimeoutSec) * time.Second
	}
	ts, err := c.ListTools(ctx)
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	return c, ts, nil
}

func connectSSE(ctx context.Context, name string, sc ServerConfig) (*Client, error) {
	if sc.URL == "" {
		return nil, errors.New("sse server needs a url")
	}
	t, err := NewSSE(ctx, sc.URL, sc.Headers, newHTTPClient(sc.InsecureSkipVerify))
	if err != nil {
		return nil, err
	}
	c := NewClient(name, t)
	if err := c.Initialize(ctx); err != nil {
		t.Close()
		return nil, err
	}
	return c, nil
}

// Status returns connected servers (with tool counts) and failed servers.
func (m *Manager) Status() (connected map[string]int, failed map[string]error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	connected = map[string]int{}
	for n, ts := range m.tools {
		connected[n] = len(ts)
	}
	failed = map[string]error{}
	for n, e := range m.errors {
		failed[n] = e
	}
	return connected, failed
}

// Tools returns registry adapters for every discovered MCP tool, namespaced
// as mcp__{server}__{tool}.
func (m *Manager) Tools() []tools.Tool {
	m.mu.Lock()
	defer m.mu.Unlock()
	servers := make([]string, 0, len(m.tools))
	for s := range m.tools {
		servers = append(servers, s)
	}
	sort.Strings(servers)
	var out []tools.Tool
	seen := map[string]bool{}
	for _, s := range servers {
		for _, ti := range m.tools[s] {
			name := ToolName(s, ti.Name)
			if seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, &mcpTool{name: name, remote: ti.Name, info: ti, client: m.clients[s]})
		}
	}
	return out
}

// Close shuts down all sessions concurrently.
func (m *Manager) Close() {
	m.mu.Lock()
	clients := m.clients
	m.clients = map[string]*Client{}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range clients {
		wg.Add(1)
		go func(c *Client) { defer wg.Done(); c.Close() }(c)
	}
	wg.Wait()
}

var invalidName = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// ToolName builds the namespaced, API-safe tool name (max 64 chars).
func ToolName(server, tool string) string {
	name := "mcp__" + invalidName.ReplaceAllString(server, "_") + "__" + invalidName.ReplaceAllString(tool, "_")
	if len(name) <= 64 {
		return name
	}
	sum := sha1.Sum([]byte(server + "/" + tool))
	return name[:55] + "_" + hex.EncodeToString(sum[:])[:8]
}

// mcpTool adapts a remote MCP tool to tools.Tool.
type mcpTool struct {
	name   string
	remote string
	info   ToolInfo
	client *Client
}

func (t *mcpTool) Def() llm.ToolDef {
	return llm.ToolDef{Type: "function", Function: llm.FunctionDef{
		Name:        t.name,
		Description: t.info.Description,
		Parameters:  NormalizeSchema(t.info.InputSchema),
	}}
}

func (t *mcpTool) Run(ctx context.Context, args json.RawMessage) (string, error) {
	text, _, err := t.RunWithImages(ctx, args)
	return text, err
}

// RunWithImages returns image content (e.g. Playwright screenshots) too.
// Tool-level errors (isError) are already flagged in the rendered text.
func (t *mcpTool) RunWithImages(ctx context.Context, args json.RawMessage) (string, []string, error) {
	out, err := t.client.CallTool(ctx, t.remote, args)
	return out.Text, out.Images, err
}

// NormalizeSchema makes an MCP inputSchema acceptable as OpenAI function
// parameters: it must be an object schema, and $schema is dropped.
func NormalizeSchema(raw json.RawMessage) json.RawMessage {
	var m map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil || m == nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	delete(m, "$schema")
	if _, ok := m["type"]; !ok {
		m["type"] = "object"
	}
	if _, ok := m["properties"]; !ok && m["type"] == "object" {
		m["properties"] = map[string]any{}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return b
}
