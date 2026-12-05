// Package server exposes a running agent over HTTP: a WebSocket at "/" that
// speaks the OpenVelo orchestrator protocol (handshake / checkpoint in;
// stdout, stage, checkpoint_done and finish out) and a Server-Sent Events
// stream at /events with every structured event of the agent.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"agent-cli/internal/events"
	"agent-cli/internal/job"
)

// Inbound is a message received on the WebSocket.
type Inbound struct {
	Type   string          `json:"type"`
	JobID  json.RawMessage `json:"job_id,omitempty"`
	Config *job.Config     `json:"config,omitempty"`
	Text   string          `json:"text,omitempty"`
}

// Handlers are the agent's reactions to inbound messages. They are called
// from the connection's read loop and must not block for long.
type Handlers struct {
	Handshake  func(job.Config) error // start the job (called at most once)
	Checkpoint func()                 // commit + push work; must publish checkpoint_done
	Message    func(text string)      // follow-up for the coordinator
	Cancel     func()                 // stop the job
	// Disconnected runs when the WebSocket client that sent the handshake
	// goes away (the OpenVelo agent exits then).
	Disconnected func()
}

// Server serves one agent.
type Server struct {
	Bus      *events.Bus
	JobID    string
	Handlers Handlers

	mu        sync.Mutex
	connected bool // a WebSocket client is attached
	started   bool // the handshake was accepted
}

// Handler returns the HTTP handler: "/" (WebSocket), "/events" (SSE) and
// "/healthz".
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		s.mu.Lock()
		started := s.started
		s.mu.Unlock()
		fmt.Fprintf(w, `{"ok":true,"job_id":%q,"started":%v}`+"\n", s.JobID, started)
	})
	mux.HandleFunc("/events", s.serveSSE)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			s.serveWS(w, r)
			return
		}
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "agent-cli: WebSocket at / (OpenVelo agent protocol), Server-Sent Events at /events, health at /healthz")
	})
	return mux
}

func (s *Server) serveWS(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.connected {
		s.mu.Unlock()
		http.Error(w, "another client is already connected", http.StatusConflict)
		return
	}
	s.connected = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.connected = false
		s.mu.Unlock()
	}()

	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		slog.Warn("websocket accept", "err", err)
		return
	}
	c.SetReadLimit(32 << 20) // stories can be long
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Forward events (from the start, so early log lines aren't lost).
	past, live, unsub := s.Bus.Subscribe(0)
	defer unsub()
	go func() {
		defer cancel()
		send := func(ev events.Event) bool {
			if !events.Forwarded(ev.Type) {
				return true
			}
			wctx, wcancel := context.WithTimeout(ctx, 30*time.Second)
			defer wcancel()
			return c.Write(wctx, websocket.MessageText, ev.JSON(s.JobID)) == nil
		}
		for _, ev := range past {
			if !send(ev) {
				return
			}
		}
		for {
			select {
			case ev := <-live:
				if !send(ev) {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	handshaken := false
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			break
		}
		var in Inbound
		if err := json.Unmarshal(data, &in); err != nil {
			s.Bus.Publish(events.Warn, map[string]any{"message": "ignored a malformed message: " + err.Error()})
			continue
		}
		if in.Type == "handshake" {
			if err := s.handshake(in); err != nil {
				s.Bus.Publish(events.Error, map[string]any{"message": "handshake rejected: " + err.Error()})
				continue
			}
			handshaken = true
			continue
		}
		s.dispatch(in)
	}
	c.Close(websocket.StatusNormalClosure, "")
	if handshaken && s.Handlers.Disconnected != nil {
		s.Handlers.Disconnected()
	}
}

func (s *Server) handshake(in Inbound) error {
	if in.Config == nil {
		return fmt.Errorf("missing config")
	}
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return fmt.Errorf("a job is already running in this agent")
	}
	s.started = true
	s.mu.Unlock()
	if s.Handlers.Handshake == nil {
		return nil
	}
	if err := s.Handlers.Handshake(*in.Config); err != nil {
		s.mu.Lock()
		s.started = false
		s.mu.Unlock()
		return err
	}
	return nil
}

func (s *Server) dispatch(in Inbound) {
	h := s.Handlers
	switch in.Type {
	case "checkpoint":
		if h.Checkpoint != nil {
			go h.Checkpoint()
		} else {
			s.Bus.Publish(events.CheckpointDone, nil)
		}
	case "message":
		if h.Message != nil {
			h.Message(in.Text)
		}
	case "cancel":
		if h.Cancel != nil {
			h.Cancel()
		}
	default:
		s.Bus.Publish(events.Warn, map[string]any{"message": fmt.Sprintf("ignored unknown message type %q", in.Type)})
	}
}

// serveSSE streams all events. Reconnecting clients resume after
// Last-Event-ID (or ?after=<id>); new clients get the buffered history.
func (s *Server) serveSSE(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	var after int64
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		after, _ = strconv.ParseInt(v, 10, 64)
	} else if v := r.URL.Query().Get("after"); v != "" {
		after, _ = strconv.ParseInt(v, 10, 64)
	}
	types := map[string]bool{}
	for _, t := range strings.Split(r.URL.Query().Get("types"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			types[t] = true
		}
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "retry: 2000\n\n")
	fl.Flush()

	past, live, unsub := s.Bus.Subscribe(after)
	defer unsub()
	write := func(ev events.Event) error {
		if len(types) > 0 && !types[ev.Type] {
			return nil
		}
		_, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.Type, ev.JSON(s.JobID))
		return err
	}
	for _, ev := range past {
		if write(ev) != nil {
			return
		}
	}
	fl.Flush()
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case ev := <-live:
			if write(ev) != nil {
				return
			}
			// Drain what's queued before flushing (bursts of deltas).
			for n := len(live); n > 0; n-- {
				if write(<-live) != nil {
					return
				}
			}
			fl.Flush()
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			fl.Flush()
		case <-r.Context().Done():
			return
		}
	}
}
