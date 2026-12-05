package job

import (
	"sync"

	"agent-cli/internal/events"
	"agent-cli/internal/llm"
	"agent-cli/internal/tools"
)

// planEntry is status.PlanEntry of the orchestrator (legacy ACP PlanEntry).
type planEntry struct {
	Content  string `json:"content"`
	Status   string `json:"status"`   // pending, in_progress, completed
	Priority string `json:"priority"` // high, medium, low
}

// usageSnapshot is the cumulative token usage of the job, with the field
// names of the orchestrator's status.UsageSnapshot / legacy ACP Usage.
// Zero counters are omitted, as the legacy agent does; totalTokens is
// always sent. inputTokens already includes the cache read/write tokens,
// so totalTokens is input + output (the cache counters are a breakdown of
// the input, not extra tokens).
type usageSnapshot struct {
	TotalTokens       int64 `json:"totalTokens"`
	InputTokens       int64 `json:"inputTokens,omitempty"`
	OutputTokens      int64 `json:"outputTokens,omitempty"`
	CachedReadTokens  int64 `json:"cachedReadTokens,omitempty"`
	CachedWriteTokens int64 `json:"cachedWriteTokens,omitempty"`
}

// telemetry turns the job's agents' usage, todo lists and the coordinator's
// context size into the plan / usage / context events the orchestrator
// relays to the web UI. Every event is published only when its payload
// changed. Safe for concurrent use (subagents run in parallel); events are
// published under the lock so cumulative snapshots never arrive out of order.
type telemetry struct {
	bus *events.Bus

	mu      sync.Mutex
	usage   usageSnapshot
	ctxUsed int
	ctxSize int
	ctxSent bool

	coordTodos []planEntry
	subTodos   map[string][]planEntry
	subOrder   []string // first todo_write order of the subagents
	lastPlan   []planEntry
	planSent   bool
}

func newTelemetry(bus *events.Bus) *telemetry {
	return &telemetry{bus: bus, subTodos: map[string][]planEntry{}}
}

// legacyUsage converts one completion's usage to the legacy agent's deltas
// (agent-status.ts setUsage): input = uncached + cache read + cache write,
// output = output + reasoning. OpenAI-style servers count cached prompt
// tokens inside prompt_tokens and reasoning inside completion_tokens, so
// those are used as is; counters reported on top of a smaller prompt /
// completion (Anthropic-style cache fields, separate reasoning) are added.
func legacyUsage(u *llm.Usage) (in, out, read, write int64) {
	read, write = int64(u.CachedTokens), int64(u.CacheWriteTokens)
	in = int64(u.PromptTokens)
	if in < read+write {
		in += read + write
	}
	out = int64(u.CompletionTokens)
	if r := int64(u.ReasoningTokens); out < r {
		out += r
	}
	return in, out, read, write
}

// addUsage accumulates a completion of any agent of the job.
func (t *telemetry) addUsage(u *llm.Usage) {
	if t == nil || u == nil {
		return
	}
	in, out, read, write := legacyUsage(u)
	if in == 0 && out == 0 && read == 0 && write == 0 {
		return
	}
	t.mu.Lock()
	s := &t.usage
	s.InputTokens += in
	s.OutputTokens += out
	s.CachedReadTokens += read
	s.CachedWriteTokens += write
	// The legacy agent (agent-status.ts) added the cache counters a second
	// time, although they are already part of the input; that inflated the
	// total by up to ~2× on well-cached jobs.
	s.TotalTokens = s.InputTokens + s.OutputTokens
	snap := *s
	t.bus.Publish(events.Usage, map[string]any{"usage": snap}) // under mu: snapshots go out in order
	t.mu.Unlock()
}

// setContext reports the coordinator's context window (tokens in use and
// the hard limit).
func (t *telemetry) setContext(used, size int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.ctxSent && t.ctxUsed == used && t.ctxSize == size {
		t.mu.Unlock()
		return
	}
	t.ctxSent, t.ctxUsed, t.ctxSize = true, used, size
	t.bus.Publish(events.Context, map[string]any{"used": used, "size": size})
	t.mu.Unlock()
}

// toEntries maps todo_write items to plan entries; cancelled shows as
// completed (legacy normalizePlanStatus).
func toEntries(todos []tools.Todo, prefix string) []planEntry {
	out := make([]planEntry, 0, len(todos))
	for _, td := range todos {
		st := td.Status
		if st == "cancelled" {
			st = "completed"
		}
		out = append(out, planEntry{Content: prefix + td.Content, Status: st, Priority: td.Priority})
	}
	return out
}

// setTodos replaces the todo list of owner ("" = the coordinator, else a
// subagent id).
func (t *telemetry) setTodos(owner string, todos []tools.Todo) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if owner == "" {
		t.coordTodos = toEntries(todos, "")
	} else {
		if _, ok := t.subTodos[owner]; !ok {
			t.subOrder = append(t.subOrder, owner)
		}
		t.subTodos[owner] = toEntries(todos, "["+owner+"] ")
	}
	t.publishPlanLocked()
}

// removeTodos drops a finished subagent's entries from the plan.
func (t *telemetry) removeTodos(owner string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if _, ok := t.subTodos[owner]; !ok {
		t.mu.Unlock()
		return
	}
	delete(t.subTodos, owner)
	for i, id := range t.subOrder {
		if id == owner {
			t.subOrder = append(t.subOrder[:i:i], t.subOrder[i+1:]...)
			break
		}
	}
	t.publishPlanLocked()
}

// publishPlanLocked publishes the merged plan if it changed and unlocks.
func (t *telemetry) publishPlanLocked() {
	merged := append([]planEntry{}, t.coordTodos...)
	for _, id := range t.subOrder {
		merged = append(merged, t.subTodos[id]...)
	}
	if t.planSent && equalPlans(merged, t.lastPlan) {
		t.mu.Unlock()
		return
	}
	t.planSent, t.lastPlan = true, merged
	t.bus.Publish(events.Plan, map[string]any{"entries": merged})
	t.mu.Unlock()
}

func equalPlans(a, b []planEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
