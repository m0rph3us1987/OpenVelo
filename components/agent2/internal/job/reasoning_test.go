package job

import (
	"context"
	"strings"
	"testing"

	"agent-cli/internal/llm"
	"agent-cli/internal/orchestrator"
)

// reasoningFake answers like a model that thinks: it streams a reasoning text
// and an answer.
type reasoningFake struct{ reasoning string }

func (f reasoningFake) Chat(ctx context.Context, req llm.Request, s llm.Sinks) (*llm.Response, error) {
	s.Reasoning(f.reasoning)
	s.Text("Looking.")
	return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Looking."}, Reasoning: f.reasoning}, nil
}

// TestJobLogShowsReasoning: the models reasoning reaches the job log (the
// orchestrator forwards the log as the job's stdout) next to its answers.
func TestJobLogShowsReasoning(t *testing.T) {
	var log strings.Builder
	fake := reasoningFake{reasoning: "I should look first.\n"}
	j := New(Config{}, Options{
		RepoPath:      t.TempDir(),
		DefaultModel:  "m",
		LLM:           func(string, string) orchestrator.Chatter { return fake },
		Out:           &log,
		ShowReasoning: true,
	})
	a := j.newTaskAgent("general")
	if _, err := a.Run(context.Background(), "do it"); err != nil {
		t.Fatal(err)
	}
	out := log.String()
	if !strings.Contains(out, "I should look first.") {
		t.Fatalf("the reasoning is missing from the job log: %q", out)
	}
	if !strings.Contains(out, "Looking.") {
		t.Fatalf("the answer is missing from the job log: %q", out)
	}
	// The reasoning is marked, so it is distinguishable from the answer.
	if !strings.Contains(out, "💭 I should look first.") {
		t.Fatalf("the reasoning is not marked: %q", out)
	}
}
