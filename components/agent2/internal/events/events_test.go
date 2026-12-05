package events

import (
	"encoding/json"
	"testing"
	"time"
)

func TestBusReplayAndFanOut(t *testing.T) {
	b := NewBus(3)
	for i := 0; i < 5; i++ {
		b.Publish(Stdout, map[string]any{"message": i})
	}
	past, live, cancel := b.Subscribe(3)
	defer cancel()
	if len(past) != 2 || past[0].ID != 4 || past[1].ID != 5 {
		t.Fatalf("replay %+v", past)
	}
	all, _, c2 := b.Subscribe(0)
	c2()
	if len(all) != 3 || all[0].ID != 3 {
		t.Fatalf("ring should keep the last 3: %+v", all)
	}
	b.Publish(Stage, map[string]any{"stage": "setup"})
	select {
	case ev := <-live:
		if ev.ID != 6 || ev.Type != Stage {
			t.Fatalf("live %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no live event")
	}
	if b.LastID() != 6 {
		t.Fatal(b.LastID())
	}
	var nilBus *Bus
	nilBus.Publish(Stdout, nil) // must not panic
}

func TestJSONAndSecrets(t *testing.T) {
	b := NewBus(0)
	b.AddSecret("tok-123456")
	b.Publish(Stdout, map[string]any{"message": "clone https://tok-123456@host"})
	b.Publish(Finish, map[string]any{"status": "success"})
	past, _, cancel := b.Subscribe(0)
	cancel()
	var m map[string]any
	_ = json.Unmarshal(past[0].JSON("9"), &m)
	if m["message"] != "clone https://***@host" || m["job_id"] != "9" || m["type"] != "stdout" || m["timestamp"] == nil {
		t.Fatalf("stdout json %v", m)
	}
	m = nil
	_ = json.Unmarshal(past[1].JSON("9"), &m)
	if _, ok := m["timestamp"]; ok || m["status"] != "success" {
		t.Fatalf("finish json %v", m)
	}
	if !Forwarded(Stage) || !Forwarded(Plan) || !Forwarded(Usage) || !Forwarded(Context) || Forwarded(Delta) || Forwarded(ToolCall) {
		t.Fatal("forwarding rules")
	}
}

func TestFlushBeforeOtherEvents(t *testing.T) {
	b := NewBus(0)
	w := &Writer{Bus: b, Type: Stdout, Delay: time.Hour}
	b.AddFlusher(w)
	w.Write([]byte("cloning...\n"))
	b.Publish(Stage, map[string]any{"stage": "setup"})
	past, _, cancel := b.Subscribe(0)
	cancel()
	if len(past) != 2 || past[0].Type != Stdout || past[1].Type != Stage {
		t.Fatalf("order %+v", past)
	}
}

func TestWriterCoalesces(t *testing.T) {
	b := NewBus(0)
	w := &Writer{Bus: b, Type: Stdout, Delay: 50 * time.Millisecond}
	for _, s := range []string{"a", "b", "c"} {
		w.Write([]byte(s))
	}
	time.Sleep(200 * time.Millisecond)
	past, _, cancel := b.Subscribe(0)
	cancel()
	if len(past) != 1 || past[0].Data["message"] != "abc" {
		t.Fatalf("coalesced %+v", past)
	}
}
