package orchestrator

import (
	"time"

	"agent-cli/internal/llm"
)

// Kinds of LLM requests reported to Agent.OnRequest.
const (
	KindStep    = "step"    // a ReAct step (full history + tool schemas)
	KindSummary = "summary" // an out-of-band compaction summary
)

// RequestStat describes one LLM request of an agent: how big the prompt
// was (estimated with the context engine's counter), what the provider
// reported, and which tool outputs the prompt carried.
type RequestStat struct {
	Kind      string
	Step      int
	Messages  int
	EstPrompt int // estimated prompt tokens (history + tool schemas)
	EstTools  int // of which tool schemas
	// ToolTokens is the estimated tokens of tool results in the prompt, by
	// tool name: summed over all requests it is what each tool's output
	// cost by being resent.
	ToolTokens map[string]int
	Usage      *llm.Usage // nil when the provider reported none (or on error)
	Latency    time.Duration
	Err        error
}

// requestStat measures a step request's prompt.
func (a *Agent) requestStat(msgs []llm.Message) RequestStat {
	c := a.Compactor.Counter
	names := map[string]string{}
	tools := map[string]int{}
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			names[tc.ID] = tc.Function.Name
		}
		if m.Role == "tool" {
			name := names[m.ToolCallID]
			if name == "" {
				name = "?"
			}
			tools[name] += c.CountMessage(m)
		}
	}
	return RequestStat{Messages: len(msgs), EstPrompt: c.CountMessages(msgs) + a.toolToks, EstTools: a.toolToks, ToolTokens: tools}
}
