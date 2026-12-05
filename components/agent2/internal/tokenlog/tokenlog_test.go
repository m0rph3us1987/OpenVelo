package tokenlog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-cli/internal/llm"
)

func TestSetUsageNormalizes(t *testing.T) {
	var r Record
	r.SetUsage(&llm.Usage{PromptTokens: 1000, CachedTokens: 800, CompletionTokens: 50, ReasoningTokens: 20}) // OpenAI: inside
	if r.Prompt != 1000 || r.Output != 50 {
		t.Fatalf("openai %+v", r)
	}
	r = Record{}
	r.SetUsage(&llm.Usage{PromptTokens: 100, CachedTokens: 800, CacheWriteTokens: 50, CompletionTokens: 10, ReasoningTokens: 40}) // Anthropic: on top
	if r.Prompt != 950 || r.Output != 50 {
		t.Fatalf("anthropic %+v", r)
	}
}

func TestLogReportAndRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "tokens.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	add := func(r Record, u *llm.Usage) {
		r.SetUsage(u)
		l.Add(r)
	}
	add(Record{Agent: "coordinator", Role: "coordinator", Stage: "blueprinting", Kind: "step", EstPrompt: 900, ToolTokens: map[string]int{"read_file": 300}},
		&llm.Usage{PromptTokens: 1000, CachedTokens: 600, CompletionTokens: 10})
	add(Record{Agent: "coordinator", Role: "coordinator", Stage: "implementing", Kind: "step", EstPrompt: 1900, ToolTokens: map[string]int{"read_file": 300, "subagent_wait": 500}},
		&llm.Usage{PromptTokens: 2000, CachedTokens: 1000, CompletionTokens: 20})
	add(Record{Agent: "w1", Role: "implementer", Kind: "summary", EstPrompt: 3000}, nil) // no usage: estimated
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	rep := l.Report()
	for _, want := range []string{
		"3 LLM requests, input 6.0k (cached 1.6k = 27%",
		"1 requests without provider usage",
		"compaction summaries: 1 requests, input 3.0k",
		"coordinator  ", "w1 (implementer)",
		"by coordinator stage:", "implementing", "blueprinting",
		"read_file", "subagent_wait",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q:\n%s", want, rep)
		}
	}
	if strings.Index(rep, "implementing") > strings.Index(rep, "blueprinting") {
		t.Errorf("stages not sorted by input:\n%s", rep)
	}

	// The JSONL file, plus an llm_request event line as saved from SSE.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	in := string(b) + `data: {"type":"llm_request","request":{"agent":"w2","kind":"step","prompt":5}}` + "\nnot json\n"
	recs, err := Read(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 4 || recs[0].ToolTokens["read_file"] != 300 || recs[3].Agent != "w2" || recs[3].Prompt != 5 {
		t.Fatalf("read %+v", recs)
	}
}
