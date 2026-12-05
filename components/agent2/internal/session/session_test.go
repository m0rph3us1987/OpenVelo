package session

import (
	"os"
	"testing"
	"time"

	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/llm"
)

func TestStoreLifecycle(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := st.Create("alpha")
	a.Snapshot([]llm.Message{{Role: "system", Content: "S"}}, "start")
	a.Append(llm.Message{Role: "user", Content: "build a calculator"})
	a.Append(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "1", Function: llm.FunctionCall{Name: "x"}}}})
	a.Append(llm.Message{Role: "tool", ToolCallID: "1", Content: "ok"})
	a.Append(llm.Message{Role: "user", Content: "[Attached: image(s)]", Images: []string{"data:image/png;base64,AA"}})
	a.Append(llm.Message{Role: "assistant", Content: "Calculator built."})
	a.Close()

	time.Sleep(10 * time.Millisecond)
	b, _ := st.Create("beta")
	b.Append(llm.Message{Role: "user", Content: "weather?"})
	b.Close()

	// torn last line must be tolerated
	f, _ := os.OpenFile(st.transcriptPath(a.Meta().ID), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"type":"message","message":{"role":"user","con`)
	f.Close()

	// a fresh store (process restart) sees both sessions, newest first
	st2, _ := NewStore(dir)
	list, err := st2.List()
	if err != nil || len(list) != 2 || list[0].Title != "beta" {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	m, _ := st2.Get(a.Meta().ID)
	if m.Requests != 1 || m.FirstRequest != "build a calculator" || m.LastAnswer != "Calculator built." {
		t.Fatalf("meta wrong (synthetic messages must not count): %+v", m)
	}

	sess, msgs, err := st2.Open(a.Meta().ID)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if len(msgs) != 6 || len(msgs[4].Images) != 1 || msgs[5].Content != "Calculator built." {
		t.Fatalf("replayed %d msgs: %+v", len(msgs), msgs)
	}
}

func TestSnapshotSummary(t *testing.T) {
	st, _ := NewStore(t.TempDir())
	s, _ := st.Create("x")
	defer s.Close()
	s.Snapshot([]llm.Message{{Role: "system"}, {Role: "user", Content: ctxengine.SummaryHeader + "Did the thing."}}, "compaction")
	if m, _ := st.Get(s.Meta().ID); m.Summary != "Did the thing." {
		t.Fatalf("summary not captured: %+v", m)
	}
}
