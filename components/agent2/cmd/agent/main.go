// agent-cli is an autonomous coding agent for OpenAI-compatible LLM endpoints.
// With -serve it runs as the OpenVelo agent container (WebSocket + SSE);
// otherwise it is an interactive or one-shot coding CLI.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"agent-cli/internal/config"
	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/llm"
	"agent-cli/internal/mcp"
	"agent-cli/internal/orchestrator"
	"agent-cli/internal/session"
	"agent-cli/internal/tools"
)

func main() {
	os.Exit(run())
}

func run() int {
	if path, ok := validateArg(os.Args[1:]); ok {
		return validateWorkflow(path, os.Stdin, os.Stdout)
	}
	if path, ok := flagArg(os.Args[1:], "analyze-tokens"); ok {
		return analyzeTokens(path, os.Stdin, os.Stdout, os.Stderr)
	}
	cfg, err := config.Load(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Println(config.Usage())
			return 0
		}
		fmt.Fprintln(os.Stderr, "configuration error:", err)
		return 2
	}

	level := slog.LevelWarn
	if cfg.Verbose {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
	_ = os.MkdirAll(cfg.StateDir, 0o700)

	if cfg.SessionServer {
		return sessionServer(cfg)
	}
	if cfg.Serve {
		return serve(cfg)
	}
	return cli(cfg)
}

// startMCP starts the configured MCP servers and returns the manager; its
// tools are mgr.Tools(). Progress goes to ui.
func startMCP(cfg *config.Config, ui *orchestrator.UI) *mcp.Manager {
	mgr := mcp.NewManager()
	servers, err := mcp.LoadConfig(cfg.MCPConfigPaths)
	if err != nil {
		ui.Warn("MCP config error: %v", err)
		return mgr
	}
	if len(servers) == 0 {
		return mgr
	}
	ui.Info("Starting %d MCP server(s)…", len(servers))
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	mgr.Start(ctx, servers, cfg.Workdir)
	cancel()
	connected, failed := mgr.Status()
	for name, n := range connected {
		ui.Info("  ✓ %s (%d tools)", name, n)
	}
	for name, err := range failed {
		ui.Warn("  ✗ %s: %v", name, err)
	}
	return mgr
}

// newCompactor builds the compactor of an agent role, sized to the role's
// context window (Config.ContextTokensFor).
func newCompactor(cfg *config.Config, role string) *ctxengine.Compactor {
	return newCompactorFor(cfg, config.PhaseFor(role))
}

// newCompactorFor builds a compactor sized to a phase's context window
// (Config.ContextTokensForPhase).
func newCompactorFor(cfg *config.Config, phase string) *ctxengine.Compactor {
	c := &ctxengine.Compactor{Counter: ctxengine.NewCounter(), MaxTokens: cfg.ContextTokensForPhase(phase), Threshold: cfg.CompactThreshold, KeepUnits: 4}
	if cfg.ClearKeep >= 0 {
		c.Clear = ctxengine.NewClearer(cfg.ClearKeep, cfg.ClearMinTokens, cfg.ClearTrigger)
	}
	return c
}

// cli runs the interactive REPL or a one-shot prompt.
func cli(cfg *config.Config) int {
	ui := orchestrator.NewUI(cfg.Verbose)
	_ = os.MkdirAll(cfg.Workdir, 0o755)

	shell := tools.NewShell(cfg.Workdir)
	reg := tools.NewRegistry()
	for _, t := range tools.Native(shell) {
		reg.Register(t)
	}
	mgr := startMCP(cfg, ui)
	defer mgr.Close()
	for _, t := range mgr.Tools() {
		reg.Register(t)
	}

	store, err := session.NewStore(cfg.StateDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot open session store:", err)
		return 1
	}
	opts := orchestrator.PromptOptions{Workdir: cfg.Workdir, Docker: os.Getenv("OPENVELO_DOCKER") == "1"}
	if st, err := os.Stat(cfg.DataDir); err == nil && st.IsDir() {
		opts.DataDir = cfg.DataDir
	}
	// The CLI agent uses the EXECUTION phase endpoint, else AGENT_API_*.
	rl, err := cfg.LLMFor("general")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if rl.Model != "" {
		cfg.Model = rl.Model
	}
	rl.Endpoint.Model = cfg.Model
	client, err := llm.NewClientForEndpoint(rl.Endpoint, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "LLM client:", err)
		return 1
	}
	system := orchestrator.BuildSystemPrompt(orchestrator.LoadPersona(cfg.PersonalityPath), opts)
	agent := orchestrator.NewAgent(client, reg, newCompactor(cfg, "general"), ui, nil, system, cfg.MaxSteps)
	agent.Vision = cfg.Vision

	a := &app{cfg: cfg, ui: ui, agent: agent, reg: reg, mgr: mgr, store: store, dataDir: opts.DataDir}
	defer a.closeCurrent()
	if err := a.selectInitial(cfg.Session); err != nil {
		ui.Warn("session: %v", err)
	}

	sig := newInterrupts()
	defer sig.stop()

	// One-shot mode: -p, positional args, or piped stdin.
	prompt := cfg.Prompt
	if prompt == "" && !isTerminal(os.Stdin) {
		b, _ := io.ReadAll(os.Stdin)
		prompt = strings.TrimSpace(string(b))
		if prompt == "" {
			fmt.Fprintln(os.Stderr, "no prompt given (use -p, pipe a prompt on stdin, or run with a TTY)")
			return 2
		}
	}
	if prompt != "" {
		ctx := sig.turn()
		err := a.handle(ctx, prompt)
		sig.endTurn()
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			if errors.Is(err, context.Canceled) {
				return 130
			}
			return 1
		}
		return 0
	}
	return a.repl(sig)
}

// app ties the CLI agent to the session store.
type app struct {
	cfg     *config.Config
	ui      *orchestrator.UI
	agent   *orchestrator.Agent
	reg     *tools.Registry
	mgr     *mcp.Manager
	store   *session.Store
	dataDir string // persistent memory dir ("" = none)

	cur *session.Session // nil: the next request starts a new session
}

func (a *app) closeCurrent() {
	if a.cur != nil {
		a.cur.Close()
		a.cur = nil
	}
}

// selectInitial applies -session: new, last or an id.
func (a *app) selectInitial(spec string) error {
	switch spec {
	case "", "new":
		return nil
	case "last":
		list, err := a.store.List()
		if err != nil || len(list) == 0 {
			return errors.New("no previous session to resume")
		}
		spec = list[0].ID
	}
	return a.open(spec)
}

func (a *app) open(id string) error {
	sess, msgs, err := a.store.Open(id)
	if err != nil {
		return err
	}
	a.closeCurrent()
	a.cur = sess
	a.agent.SwitchTo(msgs, sess)
	return nil
}

func (a *app) create(title string) error {
	sess, err := a.store.Create(title)
	if err != nil {
		return err
	}
	a.closeCurrent()
	a.cur = sess
	a.agent.SwitchTo(nil, sess)
	return nil
}

// handle runs a request in the current session (starting one if needed).
func (a *app) handle(ctx context.Context, input string) error {
	if a.cur == nil {
		if err := a.create(titleFrom(input)); err != nil {
			return err
		}
		a.ui.Info("✚ new session %q", a.cur.Meta().Title)
	}
	// Fresh sessions start with the agent's persistent memory index.
	if a.cur.Meta().Requests == 0 {
		if pre := orchestrator.MemoryPreamble(a.dataDir); pre != "" {
			input += "\n\n---\n" + pre
		}
	}
	_, err := a.agent.Run(ctx, input)
	return err
}

// titleFrom derives a session title from the first request.
func titleFrom(request string) string {
	s := strings.Join(strings.Fields(request), " ")
	if r := []rune(s); len(r) > 60 {
		s = strings.TrimSpace(string(r[:60])) + "…"
	}
	if s == "" {
		s = "session"
	}
	return s
}

func (a *app) repl(sig *interrupts) int {
	used, _, max := a.agent.Usage()
	a.ui.Info("agent-cli · model %s · %d tools · context %d/%d tokens · workdir %s", a.cfg.Model, len(a.reg.Names()), used, max, a.cfg.Workdir)
	a.ui.Info("Type /help for commands. Ctrl-C interrupts the current task; Ctrl-C twice or /exit quits.")

	lines := make(chan string)
	go func() {
		r := bufio.NewReaderSize(os.Stdin, 1024*1024)
		for {
			line, err := r.ReadString('\n')
			if line != "" || err == nil {
				lines <- strings.TrimRight(line, "\r\n")
			}
			if err != nil {
				close(lines)
				return
			}
		}
	}()

	for {
		fmt.Print("\n" + a.ui.Prompt())
		var input string
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					fmt.Println()
					return 0
				}
				// A trailing backslash continues the input on the next line.
				if strings.HasSuffix(line, "\\") {
					input += strings.TrimSuffix(line, "\\") + "\n"
					fmt.Print("  ")
					continue
				}
				input += line
			case <-sig.idle:
				fmt.Println()
				return 130
			}
			break
		}
		input = strings.TrimSpace(input)
		if input == "" {
			continue
		}

		if strings.HasPrefix(input, "/") {
			if quit := a.command(input, sig); quit {
				return 0
			}
			continue
		}

		ctx := sig.turn()
		err := a.handle(ctx, input)
		sig.endTurn()
		if err != nil {
			if errors.Is(err, context.Canceled) {
				a.ui.Warn("⏹ interrupted")
			} else {
				a.ui.Warn("error: %v", err)
			}
		}
	}
}

func (a *app) command(input string, sig *interrupts) bool {
	fields := strings.Fields(input)
	arg := strings.TrimSpace(strings.TrimPrefix(input, fields[0]))
	switch fields[0] {
	case "/exit", "/quit", "/q":
		return true
	case "/new", "/clear", "/reset":
		if arg == "" {
			a.closeCurrent()
			a.agent.SwitchTo(nil, nil)
			a.ui.Info("Your next request starts a new session.")
		} else if err := a.create(arg); err != nil {
			a.ui.Warn("new session: %v", err)
		} else {
			a.ui.Info("✚ new session %q", arg)
		}
	case "/sessions", "/ls":
		a.listSessions()
	case "/switch", "/resume":
		id, err := a.resolveSession(arg)
		if err == nil {
			err = a.open(id)
		}
		if err != nil {
			a.ui.Warn("switch: %v", err)
			break
		}
		m := a.cur.Meta()
		a.ui.Info("⇄ switched to %q (%d requests). Last answer: %s", m.Title, m.Requests, oneLine(m.LastAnswer, 200))
	case "/compact":
		ctx := sig.turn()
		if err := a.agent.Compact(ctx, true); err != nil {
			a.ui.Warn("compaction failed: %v", err)
		}
		sig.endTurn()
	case "/context":
		used, budget, max := a.agent.Usage()
		a.ui.Info("Context: %d tokens used · compaction at %d · limit %d (%.0f%%)", used, budget, max, 100*float64(used)/float64(max))
	case "/tools":
		for _, n := range a.reg.Names() {
			a.ui.Info("  %s", n)
		}
		_, failed := a.mgr.Status()
		for n, err := range failed {
			a.ui.Warn("  MCP %s failed: %v", n, err)
		}
	case "/help":
		a.ui.Info(`/sessions         list sessions (* = current)
/new [title]      start a new session (without a title: with your next request)
/switch <n|id>    switch to a session from /sessions
/tools            list available tools
/context          show token usage
/compact          summarize older turns now
/exit             quit`)
	default:
		a.ui.Warn("unknown command %s (try /help)", fields[0])
	}
	return false
}

func (a *app) listSessions() {
	list, err := a.store.List()
	if err != nil {
		a.ui.Warn("sessions: %v", err)
		return
	}
	if len(list) == 0 {
		a.ui.Info("No sessions yet.")
		return
	}
	curID := ""
	if a.cur != nil {
		curID = a.cur.Meta().ID
	}
	for i, m := range list {
		mark := " "
		if m.ID == curID {
			mark = "*"
		}
		a.ui.Info("%s %2d. %-20s %-40s %3d req · %s", mark, i+1, m.ID, oneLine(m.Title, 40), m.Requests, m.Updated.Local().Format("2006-01-02 15:04"))
	}
}

// resolveSession accepts a /sessions index, a full id or an id prefix.
func (a *app) resolveSession(arg string) (string, error) {
	if arg == "" {
		return "", errors.New("usage: /switch <number|id>")
	}
	list, err := a.store.List()
	if err != nil {
		return "", err
	}
	if n, err := strconv.Atoi(arg); err == nil && n >= 1 && n <= len(list) {
		return list[n-1].ID, nil
	}
	var match []string
	for _, m := range list {
		if m.ID == arg {
			return m.ID, nil
		}
		if strings.HasPrefix(m.ID, arg) {
			match = append(match, m.ID)
		}
	}
	if len(match) == 1 {
		return match[0], nil
	}
	return "", fmt.Errorf("no unique session matches %q", arg)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// interrupts maps Ctrl-C to "cancel the running turn", or "quit" when idle
// or pressed twice within two seconds.
type interrupts struct {
	ch     chan os.Signal
	idle   chan struct{}
	mu     sync.Mutex
	cancel context.CancelFunc
	last   time.Time
}

func newInterrupts() *interrupts {
	s := &interrupts{ch: make(chan os.Signal, 4), idle: make(chan struct{}, 1)}
	signal.Notify(s.ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		for range s.ch {
			s.mu.Lock()
			now := time.Now()
			double := now.Sub(s.last) < 2*time.Second
			s.last = now
			cancel := s.cancel
			s.mu.Unlock()
			switch {
			case cancel != nil && !double:
				cancel()
			case cancel != nil && double:
				cancel()
				os.Exit(130)
			default:
				select {
				case s.idle <- struct{}{}:
				default:
				}
			}
		}
	}()
	return s
}

func (s *interrupts) turn() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.cancel = cancel
	s.mu.Unlock()
	return ctx
}

func (s *interrupts) endTurn() {
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.mu.Unlock()
}

func (s *interrupts) stop() { signal.Stop(s.ch) }

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}
