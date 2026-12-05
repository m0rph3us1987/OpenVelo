// Package session persists independent chat sessions and decides, with the
// help of the LLM, which session a new request belongs to.
package session

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/llm"
)

// Meta describes a session for listing and routing.
type Meta struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	Created      time.Time `json:"created"`
	Updated      time.Time `json:"updated"`
	Requests     int       `json:"requests"`
	FirstRequest string    `json:"first_request,omitempty"`
	LastRequest  string    `json:"last_request,omitempty"`
	LastAnswer   string    `json:"last_answer,omitempty"`
	Summary      string    `json:"summary,omitempty"` // latest compaction summary
}

// Store keeps sessions under <stateDir>/sessions: one JSONL transcript per
// session plus index.json with the metadata of all sessions.
type Store struct {
	dir string
	mu  sync.Mutex
}

// NewStore opens (and creates) the session directory.
func NewStore(stateDir string) (*Store, error) {
	dir := filepath.Join(stateDir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

func (s *Store) indexPath() string { return filepath.Join(s.dir, "index.json") }

func (s *Store) loadIndex() (map[string]Meta, error) {
	idx := map[string]Meta{}
	b, err := os.ReadFile(s.indexPath())
	if errors.Is(err, os.ErrNotExist) {
		return idx, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &idx); err != nil {
		return nil, fmt.Errorf("corrupt session index %s: %w", s.indexPath(), err)
	}
	return idx, nil
}

func (s *Store) saveMeta(m Meta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := s.loadIndex()
	if err != nil {
		idx = map[string]Meta{} // rebuild rather than wedge on a corrupt index
	}
	idx[m.ID] = m
	b, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.indexPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.indexPath())
}

// List returns all sessions, most recently updated first.
func (s *Store) List() ([]Meta, error) {
	s.mu.Lock()
	idx, err := s.loadIndex()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := make([]Meta, 0, len(idx))
	for _, m := range idx {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	return out, nil
}

// Get returns one session's metadata.
func (s *Store) Get(id string) (Meta, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := s.loadIndex()
	if err != nil {
		return Meta{}, false
	}
	m, ok := idx[id]
	return m, ok
}

func newID() string {
	b := make([]byte, 2)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("060102-150405") + "-" + hex.EncodeToString(b)
}

// Create starts a new, empty session.
func (s *Store) Create(title string) (*Session, error) {
	now := time.Now().UTC()
	m := Meta{ID: newID(), Title: strings.TrimSpace(title), Created: now, Updated: now}
	if m.Title == "" {
		m.Title = "untitled"
	}
	sess, err := s.open(m)
	if err != nil {
		return nil, err
	}
	return sess, s.saveMeta(m)
}

// Open reopens a session and replays its history.
func (s *Store) Open(id string) (*Session, []llm.Message, error) {
	m, ok := s.Get(id)
	if !ok {
		return nil, nil, fmt.Errorf("unknown session %q", id)
	}
	msgs, err := replay(s.transcriptPath(id))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	sess, err := s.open(m)
	if err != nil {
		return nil, nil, err
	}
	if len(msgs) > 0 {
		msgs = ctxengine.Sanitize(msgs)
	}
	return sess, msgs, nil
}

func (s *Store) transcriptPath(id string) string { return filepath.Join(s.dir, id+".jsonl") }

func (s *Store) open(m Meta) (*Session, error) {
	f, err := os.OpenFile(s.transcriptPath(m.ID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &Session{store: s, f: f, meta: m}, nil
}

// Session is an open session: it records messages to its transcript and
// keeps the index metadata current.
type Session struct {
	store *Store
	mu    sync.Mutex
	f     *os.File
	meta  Meta
}

// Meta returns the current metadata.
func (s *Session) Meta() Meta {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta
}

type record struct {
	Time     time.Time     `json:"ts"`
	Type     string        `json:"type"`
	Message  *llm.Message  `json:"message,omitempty"`
	Messages []llm.Message `json:"messages,omitempty"`
	Note     string        `json:"note,omitempty"`
}

func (s *Session) write(r record) {
	r.Time = time.Now().UTC()
	b, err := json.Marshal(r)
	if err != nil {
		return
	}
	_, _ = s.f.Write(append(b, '\n'))
}

// Append records one message. User requests and final answers update the
// routing metadata.
func (s *Session) Append(m llm.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.write(record{Type: "message", Message: &m})
	changed := false
	switch {
	case m.Role == "user" && !isSynthetic(m.Content):
		s.meta.Requests++
		if s.meta.FirstRequest == "" {
			s.meta.FirstRequest = clip(m.Content, 600)
		}
		s.meta.LastRequest = clip(m.Content, 600)
		changed = true
	case m.Role == "assistant" && len(m.ToolCalls) == 0 && m.Content != "":
		s.meta.LastAnswer = clip(m.Content, 600)
		changed = true
	}
	if changed {
		s.meta.Updated = time.Now().UTC()
		_ = s.store.saveMeta(s.meta)
	}
}

// Snapshot records a full history replacement (compaction, reset).
func (s *Session) Snapshot(msgs []llm.Message, note string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.write(record{Type: "snapshot", Messages: msgs, Note: note})
	for _, m := range msgs {
		if m.Role == "user" && strings.HasPrefix(m.Content, ctxengine.SummaryHeader) {
			s.meta.Summary = clip(strings.TrimPrefix(m.Content, ctxengine.SummaryHeader), 1500)
			s.meta.Updated = time.Now().UTC()
			_ = s.store.saveMeta(s.meta)
			break
		}
	}
}

// SetTitle renames the session.
func (s *Session) SetTitle(t string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t = strings.TrimSpace(t); t != "" {
		s.meta.Title = t
		_ = s.store.saveMeta(s.meta)
	}
}

// Close closes the transcript file.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	return s.f.Close()
}

// isSynthetic reports agent-generated user messages (summaries, notices,
// screenshot attachments), which all start with "[".
func isSynthetic(s string) bool { return strings.HasPrefix(s, "[") }

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n] + "…"
}

func replay(path string) ([]llm.Message, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var msgs []llm.Message
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 256*1024*1024)
	for sc.Scan() {
		var r record
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue // tolerate a torn last line
		}
		switch r.Type {
		case "message":
			if r.Message != nil {
				msgs = append(msgs, *r.Message)
			}
		case "snapshot":
			msgs = append([]llm.Message(nil), r.Messages...)
		}
	}
	return msgs, sc.Err()
}
