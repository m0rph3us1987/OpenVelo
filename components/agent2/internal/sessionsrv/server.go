// Package sessionsrv is agent2's local session server (-session-server): a
// small JSON HTTP API on 127.0.0.1 that the web-ui uses for planning and
// verification chats. Each session keeps its own conversation and runs the
// normal agent tool loop with the native tools, the file tools confined to
// the workdir, the -allow-path directories and the temp dir.
package sessionsrv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/events"
	"agent-cli/internal/llm"
	"agent-cli/internal/orchestrator"
	"agent-cli/internal/tools"
)

// DefaultMaxSteps bounds the tool-call iterations of one message unless the
// request sets max_steps.
const DefaultMaxSteps = 200

// maxBody bounds a request body (messages may carry long prompts).
const maxBody = 32 << 20

// Server holds the sessions. Configure the exported fields before Handler.
type Server struct {
	Workdir    string
	AllowPaths []string
	// System is the default system prompt (a message's "system" overrides it).
	System string
	// Threshold is the compaction threshold (fraction of the context window).
	Threshold float64
	// IdleTimeout aborts (and retries) a stalled LLM stream; 0 = none.
	IdleTimeout time.Duration
	// NewClient builds an LLM client for an endpoint (nil = the default,
	// llm.NewClientForEndpoint).
	NewClient func(ep llm.Endpoint, idle time.Duration) (orchestrator.Chatter, error)

	mu       sync.Mutex
	sessions map[string]*session
	clients  map[llm.Endpoint]orchestrator.Chatter
	counter  *ctxengine.Counter
}

type session struct {
	id    string
	title string

	reg   *tools.Registry
	comp  *ctxengine.Compactor
	ui    *orchestrator.UI
	rec   *transcript
	agent *orchestrator.Agent
	sys   string

	mu     sync.Mutex
	busy   bool
	cancel context.CancelFunc
	abort  bool
}

// Handler returns the HTTP API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /session", s.create)
	mux.HandleFunc("POST /session/{id}/message", s.message)
	mux.HandleFunc("GET /session/{id}/message", s.messages)
	mux.HandleFunc("POST /session/{id}/abort", s.abortSession)
	mux.HandleFunc("DELETE /session/{id}", s.deleteSession)
	return mux
}

// Close aborts every in-flight message.
func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ss := range s.sessions {
		ss.stop()
	}
}

// Roots returns the directories the file tools may access.
func (s *Server) Roots() []string {
	roots := append([]string{s.Workdir}, s.AllowPaths...)
	return append(roots, os.TempDir())
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
	}
	if err := decode(r, &body, true); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	id, err := newID()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	shell := tools.NewShell(s.Workdir)
	reg := tools.NewRegistry()
	for _, t := range tools.NativeConfined(shell, tools.Within(s.Roots()...)) {
		reg.Register(t)
	}
	reg.Register(tools.TodoTool(func([]tools.Todo) {}))
	bus := events.NewBus(16)
	_, ch, _ := bus.Subscribe(0)
	ss := &session{
		id: id, title: body.Title, reg: reg,
		ui:  &orchestrator.UI{Out: io.Discard, Events: bus, Agent: "session"},
		rec: &transcript{events: ch, ok: map[string]bool{}},
	}
	s.mu.Lock()
	if s.sessions == nil {
		s.sessions = map[string]*session{}
	}
	if s.counter == nil {
		s.counter = ctxengine.NewCounter()
	}
	ss.comp = &ctxengine.Compactor{Counter: s.counter, MaxTokens: ctxengine.DefaultMaxTokens, Threshold: s.threshold(), KeepUnits: 4}
	s.sessions[id] = ss
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

func (s *Server) threshold() float64 {
	if s.Threshold > 0 && s.Threshold < 1 {
		return s.Threshold
	}
	return 0.8
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) *session {
	s.mu.Lock()
	ss := s.sessions[r.PathValue("id")]
	s.mu.Unlock()
	if ss == nil {
		writeErr(w, http.StatusNotFound, "unknown session")
	}
	return ss
}

type messageRequest struct {
	Text     string       `json:"text"`
	Endpoint llm.Endpoint `json:"endpoint"`
	System   string       `json:"system"`
	MaxSteps int          `json:"max_steps"`
}

type usage struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	CachedTokens    int `json:"cached_tokens"`
	ReasoningTokens int `json:"reasoning_tokens"`
}

func (s *Server) message(w http.ResponseWriter, r *http.Request) {
	ss := s.get(w, r)
	if ss == nil {
		return
	}
	var req messageRequest
	if err := decode(r, &req, false); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Text == "" {
		writeErr(w, http.StatusBadRequest, "text is required")
		return
	}
	ep := req.Endpoint.Normalized()
	if err := ep.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, "endpoint: "+err.Error())
		return
	}
	if ep.Model == "" {
		writeErr(w, http.StatusBadRequest, "endpoint: model is required")
		return
	}
	if req.MaxSteps < 0 {
		writeErr(w, http.StatusBadRequest, "max_steps must not be negative")
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	ss.mu.Lock()
	if ss.busy {
		ss.mu.Unlock()
		writeErr(w, http.StatusConflict, "session is busy")
		return
	}
	ss.busy, ss.cancel, ss.abort = true, cancel, false
	ss.rec.setBusy(true)
	ss.mu.Unlock()
	defer func() {
		ss.mu.Lock()
		ss.busy, ss.cancel = false, nil
		ss.rec.setBusy(false)
		ss.mu.Unlock()
	}()

	chat, err := s.client(ep)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "endpoint: "+err.Error())
		return
	}
	system := req.System
	if system == "" {
		system = s.System
	}
	maxSteps := req.MaxSteps
	if maxSteps == 0 {
		maxSteps = DefaultMaxSteps
	}
	ss.comp.MaxTokens = ctxengine.DefaultMaxTokens
	if ep.ContextTokens >= ctxengine.MinMaxTokens {
		ss.comp.MaxTokens = ep.ContextTokens
	}
	a := ss.agentFor(chat, system, maxSteps)
	var u usage
	a.OnUsage = func(x *llm.Usage) {
		u.InputTokens += x.PromptTokens
		u.OutputTokens += x.CompletionTokens
		u.CachedTokens += x.CachedTokens
		u.ReasoningTokens += x.ReasoningTokens
	}

	text, err := a.Run(ctx, req.Text)
	if err != nil {
		ss.mu.Lock()
		aborted := ss.abort
		ss.mu.Unlock()
		if aborted || r.Context().Err() != nil {
			writeErr(w, http.StatusConflict, "aborted")
			return
		}
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": text, "usage": u})
}

// agentFor returns the session's agent wired to chat, rebuilding it (with
// the conversation kept) when the system prompt changes.
func (ss *session) agentFor(chat orchestrator.Chatter, system string, maxSteps int) *orchestrator.Agent {
	switch {
	case ss.agent == nil:
		ss.agent = orchestrator.NewAgent(chat, ss.reg, ss.comp, ss.ui, ss.rec, system, maxSteps)
	case ss.sys != system:
		old := ss.agent.History()
		ss.comp.Summarize = nil
		ss.agent = orchestrator.NewAgent(chat, ss.reg, ss.comp, ss.ui, ss.rec, system, maxSteps)
		ss.agent.SwitchTo(old, ss.rec)
	}
	ss.sys = system
	ss.agent.LLM = chat
	ss.agent.MaxSteps = maxSteps
	return ss.agent
}

// client returns the cached client of an endpoint (keyed by its content).
func (s *Server) client(ep llm.Endpoint) (orchestrator.Chatter, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.clients[ep]; c != nil {
		return c, nil
	}
	newClient := s.NewClient
	if newClient == nil {
		newClient = func(ep llm.Endpoint, idle time.Duration) (orchestrator.Chatter, error) {
			return llm.NewClientForEndpoint(ep, idle)
		}
	}
	c, err := newClient(ep, s.IdleTimeout)
	if err != nil {
		return nil, err
	}
	if s.clients == nil {
		s.clients = map[llm.Endpoint]orchestrator.Chatter{}
	}
	s.clients[ep] = c
	return c, nil
}

func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	ss := s.get(w, r)
	if ss == nil {
		return
	}
	msgs, busy := ss.rec.list()
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs, "busy": busy})
}

func (s *Server) abortSession(w http.ResponseWriter, r *http.Request) {
	ss := s.get(w, r)
	if ss == nil {
		return
	}
	ss.stop()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	ss := s.get(w, r)
	if ss == nil {
		return
	}
	s.mu.Lock()
	delete(s.sessions, ss.id)
	s.mu.Unlock()
	ss.stop()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// stop cancels the in-flight message, if any.
func (ss *session) stop() {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.busy && ss.cancel != nil {
		ss.abort = true
		ss.cancel()
	}
}

// transcriptMessage is one entry of GET /session/{id}/message.
type transcriptMessage struct {
	Role       string     `json:"role"`
	Text       string     `json:"text"`
	ToolCalls  []toolCall `json:"tool_calls"`
	ToolCallID string     `json:"tool_call_id"`
	IsError    bool       `json:"is_error"`
}

type toolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// transcript is the session's append-only log (an orchestrator.Recorder).
// Compaction does not rewrite it: it shows everything that was said.
// Tool failures are learned from the UI's tool_result events, which are
// published before the tool message is appended.
type transcript struct {
	events <-chan events.Event

	mu   sync.Mutex
	msgs []transcriptMessage
	ok   map[string]bool
	busy bool
}

func (t *transcript) setBusy(b bool) {
	t.mu.Lock()
	t.busy = b
	t.mu.Unlock()
}

func (t *transcript) list() ([]transcriptMessage, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]transcriptMessage{}, t.msgs...), t.busy
}

func (t *transcript) Append(m llm.Message) {
	if m.Role == "system" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for drained := false; !drained; {
		select {
		case ev := <-t.events:
			if ev.Type == events.ToolResult {
				id, _ := ev.Data["call_id"].(string)
				ok, _ := ev.Data["ok"].(bool)
				t.ok[id] = ok
			}
		default:
			drained = true
		}
	}
	e := transcriptMessage{Role: m.Role, Text: m.Content, ToolCalls: []toolCall{}, ToolCallID: m.ToolCallID}
	for _, tc := range m.ToolCalls {
		e.ToolCalls = append(e.ToolCalls, toolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments})
	}
	if m.Role == "tool" {
		if ok, known := t.ok[m.ToolCallID]; known {
			e.IsError = !ok
			delete(t.ok, m.ToolCallID)
		}
	}
	t.msgs = append(t.msgs, e)
}

func (t *transcript) Snapshot([]llm.Message, string) {}

func newID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "ses_" + hex.EncodeToString(b), nil
}

func decode(r *http.Request, v any, allowEmpty bool) error {
	err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(v)
	if allowEmpty && errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return errors.New("invalid JSON body: " + err.Error())
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
