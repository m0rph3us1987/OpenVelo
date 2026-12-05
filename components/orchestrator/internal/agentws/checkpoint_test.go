package agentws

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeAgent answers a "checkpoint" frame with "checkpoint_done".
func fakeAgent(t *testing.T, reply bool) *httptest.Server {
	upgrader := websocket.Upgrader{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			_, msg, err := c.ReadMessage()
			if err != nil {
				return
			}
			var p struct{ Type string }
			_ = json.Unmarshal(msg, &p)
			if p.Type == "checkpoint" && reply {
				_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"status","message":"x"}`))
				_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"checkpoint_done"}`))
			}
		}
	}))
}

func dial(t *testing.T, srv *httptest.Server) *websocket.Conn {
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// The main read loop (sole reader) routes checkpoint_done to the waiter;
// CheckpointAgent must not read the connection itself.
func TestCheckpointDoneRoutedThroughReadLoop(t *testing.T) {
	srv := fakeAgent(t, true)
	defer srv.Close()
	conn := dial(t, srv)
	defer conn.Close()

	m := NewManager()
	m.checkpointTimeout = 5 * time.Second
	const jobID = 1

	var seen []string
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		defer m.NotifyCheckpointDone(jobID)
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var p struct{ Type string }
			_ = json.Unmarshal(msg, &p)
			seen = append(seen, p.Type)
			if p.Type == "checkpoint_done" {
				m.NotifyCheckpointDone(jobID)
			}
		}
	}()

	start := time.Now()
	m.CheckpointAgent(jobID, conn)
	if time.Since(start) > 3*time.Second {
		t.Fatal("CheckpointAgent did not return on checkpoint_done")
	}
	conn.Close()
	<-loopDone
	if len(seen) != 2 || seen[0] != "status" || seen[1] != "checkpoint_done" {
		t.Fatalf("read loop saw %v; other frames must not be swallowed", seen)
	}
	if len(m.checkpointWaiters) != 0 {
		t.Fatal("checkpoint waiter leaked")
	}
}

func TestCheckpointTimesOutWithoutReply(t *testing.T) {
	srv := fakeAgent(t, false)
	defer srv.Close()
	conn := dial(t, srv)
	defer conn.Close()

	m := NewManager()
	m.checkpointTimeout = 100 * time.Millisecond
	start := time.Now()
	m.CheckpointAgent(2, conn)
	if d := time.Since(start); d < 100*time.Millisecond || d > 2*time.Second {
		t.Fatalf("unexpected wait %v", d)
	}
}

func TestCheckpointReleasedWhenReadLoopExits(t *testing.T) {
	srv := fakeAgent(t, false)
	defer srv.Close()
	conn := dial(t, srv)
	defer conn.Close()

	m := NewManager()
	m.checkpointTimeout = 5 * time.Second
	go func() {
		time.Sleep(100 * time.Millisecond)
		m.NotifyCheckpointDone(3) // what the read loop's defer does
	}()
	start := time.Now()
	m.CheckpointAgent(3, conn)
	if time.Since(start) > 3*time.Second {
		t.Fatal("CheckpointAgent not released on read loop exit")
	}
}
