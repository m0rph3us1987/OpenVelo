package job

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"agent-cli/internal/events"
	"agent-cli/internal/llm"
	"agent-cli/internal/tokenlog"
	"agent-cli/internal/tools"
)

// Copies of the orchestrator's wire types (components/orchestrator/internal/
// agentws/protocol.go AgentIncomingMessage and internal/status/types.go):
// the plan / usage / context events must decode into them.
type statusPlanEntry struct {
	Content  string `json:"content"`
	Status   string `json:"status"`
	Priority string `json:"priority"`
}

type statusCost struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
}

type statusUsageSnapshot struct {
	Used              *float64    `json:"used,omitempty"`
	Size              *float64    `json:"size,omitempty"`
	TotalTokens       *int64      `json:"totalTokens,omitempty"`
	InputTokens       *int64      `json:"inputTokens,omitempty"`
	OutputTokens      *int64      `json:"outputTokens,omitempty"`
	CachedReadTokens  *int64      `json:"cachedReadTokens,omitempty"`
	CachedWriteTokens *int64      `json:"cachedWriteTokens,omitempty"`
	Cost              *statusCost `json:"cost,omitempty"`
}

type agentIncomingMessage struct {
	Type              string               `json:"type"`
	Message           string               `json:"message,omitempty"`
	Entries           []statusPlanEntry    `json:"entries,omitempty"`
	Usage             *statusUsageSnapshot `json:"usage,omitempty"`
	Used              *float64             `json:"used,omitempty"`
	Size              *float64             `json:"size,omitempty"`
	Cost              *statusCost          `json:"cost,omitempty"`
	Stage             string               `json:"stage,omitempty"`
	Attempt           *int                 `json:"attempt,omitempty"`
	MaxRetries        *int                 `json:"max_retries,omitempty"`
	Status            string               `json:"status,omitempty"`
	Branch            string               `json:"branch,omitempty"`
	Error             string               `json:"error,omitempty"`
	MaxRetriesReached *bool                `json:"maxRetriesReached,omitempty"`
}

func busEvents(b *events.Bus, typ string) []events.Event {
	past, _, cancel := b.Subscribe(0)
	cancel()
	var out []events.Event
	for _, ev := range past {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func decodeWire(t *testing.T, ev events.Event) (agentIncomingMessage, map[string]any) {
	t.Helper()
	if !events.Forwarded(ev.Type) {
		t.Fatalf("%s is not forwarded to the orchestrator", ev.Type)
	}
	raw := ev.JSON("7")
	var msg agentIncomingMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return msg, m
}

func TestTelemetryWireShapes(t *testing.T) {
	bus := events.NewBus(0)
	tel := newTelemetry(bus)
	tel.addUsage(&llm.Usage{PromptTokens: 1000, CompletionTokens: 200, CachedTokens: 800, ReasoningTokens: 50})
	tel.setContext(1234, 128000)
	tel.setTodos("", []tools.Todo{{Content: "plan", Status: "in_progress", Priority: "high"}, {Content: "drop", Status: "cancelled", Priority: "low"}})

	msg, m := decodeWire(t, busEvents(bus, events.Usage)[0])
	u := msg.Usage
	if msg.Type != "usage" || u == nil || u.TotalTokens == nil || *u.TotalTokens != 1200 || *u.InputTokens != 1000 ||
		*u.OutputTokens != 200 || *u.CachedReadTokens != 800 || u.CachedWriteTokens != nil {
		t.Fatalf("usage wire %s", busEvents(bus, events.Usage)[0].JSON("7"))
	}
	if m["job_id"] != "7" || m["timestamp"] == nil {
		t.Fatalf("usage envelope %v", m)
	}

	msg, _ = decodeWire(t, busEvents(bus, events.Context)[0])
	if msg.Type != "context" || msg.Used == nil || *msg.Used != 1234 || msg.Size == nil || *msg.Size != 128000 {
		t.Fatalf("context wire %+v", msg)
	}

	msg, _ = decodeWire(t, busEvents(bus, events.Plan)[0])
	want := []statusPlanEntry{{"plan", "in_progress", "high"}, {"drop", "completed", "low"}}
	if msg.Type != "plan" || len(msg.Entries) != 2 || msg.Entries[0] != want[0] || msg.Entries[1] != want[1] {
		t.Fatalf("plan wire %+v", msg.Entries)
	}
}

func TestUsageAggregation(t *testing.T) {
	for _, c := range []struct {
		name                string
		u                   llm.Usage
		in, out, read, writ int64
	}{
		{"openai: cached inside prompt, reasoning inside completion", llm.Usage{PromptTokens: 1000, CachedTokens: 800, CompletionTokens: 200, ReasoningTokens: 50}, 1000, 200, 800, 0},
		{"anthropic-style: cache counters on top of the prompt", llm.Usage{PromptTokens: 100, CachedTokens: 800, CacheWriteTokens: 50, CompletionTokens: 10}, 950, 10, 800, 50},
		{"reasoning reported separately", llm.Usage{PromptTokens: 10, CompletionTokens: 5, ReasoningTokens: 40}, 10, 45, 0, 0},
	} {
		in, out, read, write := legacyUsage(&c.u)
		if in != c.in || out != c.out || read != c.read || write != c.writ {
			t.Errorf("%s: got %d/%d/%d/%d", c.name, in, out, read, write)
		}
	}

	bus := events.NewBus(0)
	tel := newTelemetry(bus)
	tel.addUsage(&llm.Usage{PromptTokens: 100, CompletionTokens: 10, CachedTokens: 40})
	tel.addUsage(&llm.Usage{}) // nothing to add: no event
	tel.addUsage(nil)          // no event
	tel.addUsage(&llm.Usage{PromptTokens: 50, CompletionTokens: 5, CacheWriteTokens: 20})
	evs := busEvents(bus, events.Usage)
	if len(evs) != 2 {
		t.Fatalf("%d usage events", len(evs))
	}
	got := evs[1].Data["usage"].(usageSnapshot)
	want := usageSnapshot{InputTokens: 150, OutputTokens: 15, CachedReadTokens: 40, CachedWriteTokens: 20, TotalTokens: 150 + 15}
	if got != want {
		t.Fatalf("cumulative %+v want %+v", got, want)
	}

	tel.setContext(10, 100)
	tel.setContext(10, 100) // unchanged: no event
	tel.setContext(20, 100)
	if n := len(busEvents(bus, events.Context)); n != 2 {
		t.Fatalf("%d context events", n)
	}
}

func planContents(ev events.Event) string {
	var s []string
	for _, e := range ev.Data["entries"].([]planEntry) {
		s = append(s, e.Content+"="+e.Status)
	}
	return strings.Join(s, ",")
}

func TestPlanMerge(t *testing.T) {
	bus := events.NewBus(0)
	tel := newTelemetry(bus)
	tel.setTodos("w2", []tools.Todo{{Content: "b", Status: "pending", Priority: "medium"}})
	tel.setTodos("", []tools.Todo{{Content: "c", Status: "in_progress", Priority: "high"}})
	tel.setTodos("w1", []tools.Todo{{Content: "a", Status: "completed", Priority: "low"}})
	tel.setTodos("w1", []tools.Todo{{Content: "a", Status: "completed", Priority: "low"}}) // unchanged
	tel.removeTodos("w3")                                                                  // unknown: no event
	tel.removeTodos("w2")
	evs := busEvents(bus, events.Plan)
	var got []string
	for _, ev := range evs {
		got = append(got, planContents(ev))
	}
	want := []string{
		"[w2] b=pending",
		"c=in_progress,[w2] b=pending",
		"c=in_progress,[w2] b=pending,[w1] a=completed",
		"c=in_progress,[w1] a=completed",
	}
	if strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Fatalf("plans:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	tel.removeTodos("w1")
	if last := busEvents(bus, events.Plan); planContents(last[len(last)-1]) != "c=in_progress" {
		t.Fatal("finished subagent entries not removed")
	}
}

// TestJobTelemetryEvents: a job publishes plan (coordinator + subagent
// todos, the subagent's removed when it ends), cumulative usage of all
// agents and the coordinator's context size.
func TestJobTelemetryEvents(t *testing.T) {
	p := &pipe{
		coord: func(stage string, attempt, n int, turn string, req llm.Request) (llm.Message, bool) {
			if stage != stageImplementing {
				return llm.Message{}, false
			}
			switch n {
			case 0:
				return call("todo_write", map[string]any{"todos": []map[string]string{{"content": "delegate", "status": "in_progress", "priority": "high"}}}), true
			case 1:
				return call("subagent_spawn", map[string]string{"role": "implementer", "title": "x", "brief": "do x"}), true
			case 2:
				return call("subagent_wait", map[string]int{"timeout_seconds": 30}), true
			case 3:
				return completeStage(stage, "done", "did x"), true
			}
			return answer("done"), true
		},
		sub: func(r string, n int, req llm.Request) (llm.Message, bool) {
			if r == "implementer" && n == 0 {
				return call("todo_write", map[string]any{"todos": []map[string]string{{"content": "write x", "status": "in_progress"}}}), true
			}
			return llm.Message{}, false
		}}
	fake := &scripted{usage: &llm.Usage{PromptTokens: 100, CompletionTokens: 10, CachedTokens: 60}, fn: p.fn}
	h := newHarness(t, fake)
	_ = os.MkdirAll(h.opts.RepoPath, 0o755)
	if o := New(Config{Story: "x"}, h.opts).Run(context.Background()); o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}

	plans := busEvents(h.bus, events.Plan)
	var seq []string
	for _, ev := range plans {
		seq = append(seq, planContents(ev))
	}
	joined := strings.Join(seq, " | ")
	if !strings.Contains(joined, "delegate=in_progress,[w1] write x=in_progress") || seq[len(seq)-1] != "delegate=in_progress" {
		t.Fatalf("plan events: %s", joined)
	}

	usage := busEvents(h.bus, events.Usage)
	fake.mu.Lock()
	calls := int64(len(fake.got))
	fake.mu.Unlock()
	last := usage[len(usage)-1].Data["usage"].(usageSnapshot)
	if int64(len(usage)) != calls || last.InputTokens != 100*calls || last.CachedReadTokens != 60*calls || last.TotalTokens != 110*calls {
		t.Fatalf("%d usage events for %d completions, last %+v", len(usage), calls, last)
	}

	// Every request is in the token log (llm_request events, by agent and
	// coordinator stage) and the job logs the report.
	reqs := busEvents(h.bus, events.LLMRequest)
	if int64(len(reqs)) != calls {
		t.Fatalf("%d llm_request events for %d completions", len(reqs), calls)
	}
	stages := map[string]bool{}
	for _, ev := range reqs {
		if r := ev.Data["request"].(tokenlog.Record); r.Agent == "coordinator" {
			stages[r.Stage] = true
		}
	}
	if !stages[stageImplementing] || !stages[stageBlueprinting] {
		t.Fatalf("coordinator stages in the token log: %v", stages)
	}
	if !strings.Contains(h.log.String(), fmt.Sprintf("Token report: %d LLM requests", calls)) || !strings.Contains(h.log.String(), "w1 (implementer)") {
		t.Fatalf("no token report in the job log:\n%s", h.log)
	}

	ctx := busEvents(h.bus, events.Context)
	if len(ctx) == 0 {
		t.Fatal("no context event")
	}
	if c := ctx[len(ctx)-1].Data; c["size"] != 128000 || c["used"].(int) <= 0 {
		t.Fatalf("context %v", c)
	}
}
