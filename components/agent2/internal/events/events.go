// Package events is the agent's in-process event bus. Everything the agent
// reports to the outside (terminal text, tool calls, stages, the job result)
// is published here; the WebSocket and SSE endpoints subscribe to it.
package events

import (
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// Event types. The first group is also forwarded to the OpenVelo
// orchestrator over the WebSocket (see Forwarded); the rest are SSE only.
const (
	Stdout         = "stdout" // terminal text (assistant output, tool lines, command output)
	Stderr         = "stderr"
	Info           = "info"
	Warn           = "warn"
	Error          = "error"
	Status         = "status"
	Stage          = "stage"
	CheckpointDone = "checkpoint_done"
	Finish         = "finish"
	Plan           = "plan"    // {entries:[{content,status,priority}]}: the merged todo list
	Usage          = "usage"   // {usage:{totalTokens,inputTokens?,outputTokens?,cachedReadTokens?,cachedWriteTokens?}}: cumulative
	Context        = "context" // {used,size}: the coordinator's context window

	Delta      = "delta"       // streamed assistant text
	Thinking   = "thinking"    // streamed reasoning text
	ToolCall   = "tool_call"   // a tool invocation
	ToolResult = "tool_result" // its (clamped) output
	Subagent   = "subagent"    // a subagent was started or ended
	Notice     = "notice"      // an info/warning line of an agent loop
	Result     = "result"      // final answer of a coordinator turn
	LLMRequest = "llm_request" // one LLM request's size, cache hits and usage (tokenlog.Record)
)

// Forwarded reports whether events of type t go to the orchestrator socket.
func Forwarded(t string) bool {
	switch t {
	case Stdout, Stderr, Info, Warn, Error, Status, Stage, CheckpointDone, Finish, Plan, Usage, Context:
		return true
	}
	return false
}

// Event is one published event. Data holds the type-specific fields; they
// are merged into the top level of the JSON encoding.
type Event struct {
	ID   int64
	Type string
	Time time.Time
	Data map[string]any
}

// JSON encodes the event as {job_id, type, timestamp, ...data}.
func (e Event) JSON(jobID string) []byte {
	m := make(map[string]any, len(e.Data)+3)
	for k, v := range e.Data {
		m[k] = v
	}
	m["job_id"] = jobID
	m["type"] = e.Type
	if e.Type != CheckpointDone && e.Type != Finish { // OpenVelo sends these without a timestamp
		m["timestamp"] = e.Time.UTC().Format(time.RFC3339Nano)
	}
	b, _ := json.Marshal(m)
	return b
}

// Bus fans events out to subscribers and keeps the most recent ones for
// replay (SSE Last-Event-ID).
type Bus struct {
	mu       sync.Mutex
	seq      int64
	ring     []Event
	max      int
	subs     map[chan Event]struct{}
	secrets  []string
	flushers []interface{ Flush() }
}

// AddFlusher registers a buffering writer (see Writer) that is flushed
// before any other event is published, so buffered log text never arrives
// after the stage or result that followed it.
func (b *Bus) AddFlusher(f interface{ Flush() }) {
	b.mu.Lock()
	b.flushers = append(b.flushers, f)
	b.mu.Unlock()
}

// AddSecret makes Publish replace s with "***" in all string fields of
// later events (e.g. the repository token).
func (b *Bus) AddSecret(s string) {
	if b == nil || len(s) < 6 {
		return
	}
	b.mu.Lock()
	b.secrets = append(b.secrets, s)
	b.mu.Unlock()
}

// NewBus keeps the last max events for replay (<= 0: 5000).
func NewBus(max int) *Bus {
	if max <= 0 {
		max = 5000
	}
	return &Bus{max: max, subs: map[chan Event]struct{}{}}
}

// Publish assigns the next id and delivers the event. A nil Bus is a no-op.
// Slow subscribers lose events rather than block the agent.
func (b *Bus) Publish(typ string, data map[string]any) {
	if b == nil {
		return
	}
	if Forwarded(typ) && typ != Stdout && typ != Stderr { // keeps the socket log in order
		b.mu.Lock()
		fl := append([]interface{ Flush() }(nil), b.flushers...)
		b.mu.Unlock()
		for _, f := range fl {
			f.Flush() // publishes Stdout/Stderr: no recursion
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if data == nil {
		data = map[string]any{}
	}
	for _, sec := range b.secrets {
		for k, v := range data {
			if s, ok := v.(string); ok && strings.Contains(s, sec) {
				data[k] = strings.ReplaceAll(s, sec, "***")
			}
		}
	}
	b.seq++
	ev := Event{ID: b.seq, Type: typ, Time: time.Now(), Data: data}
	b.ring = append(b.ring, ev)
	if len(b.ring) > b.max {
		b.ring = append([]Event(nil), b.ring[len(b.ring)-b.max:]...)
	}
	for ch := range b.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// Subscribe returns the buffered events with an id greater than after, and a
// channel with every later event. Call the returned cancel func when done.
func (b *Bus) Subscribe(after int64) ([]Event, <-chan Event, func()) {
	ch := make(chan Event, 4096)
	b.mu.Lock()
	var past []Event
	for _, ev := range b.ring {
		if ev.ID > after {
			past = append(past, ev)
		}
	}
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	var once sync.Once
	return past, ch, func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, ch)
			b.mu.Unlock()
		})
	}
}

// LastID returns the id of the newest event (0 = none yet).
func (b *Bus) LastID() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seq
}
