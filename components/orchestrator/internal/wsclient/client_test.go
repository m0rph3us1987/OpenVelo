package wsclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"openvelo/orchestrator/internal/config"
)

func TestJobRequestsRespectAdmissionBatchLimit(t *testing.T) {
	client := NewClient()
	client.connectedProjectID = 7
	client.ws = &websocket.Conn{}
	for _, input := range []int{1, 100, 101, 1000} {
		if !client.GetNextJobs(input) {
			t.Fatal("request was not queued")
		}
		var msg struct {
			Count int `json:"count"`
		}
		if err := json.Unmarshal(<-client.sendChan, &msg); err != nil {
			t.Fatal(err)
		}
		expected := input
		if expected > 100 {
			expected = 100
		}
		if msg.Count != expected {
			t.Fatalf("count=%d, want %d", msg.Count, expected)
		}
	}
	if client.GetNextJobs(0) || client.GetNextJobs(-1) {
		t.Fatal("nonpositive request accepted")
	}
}

func TestBearerOnEveryDialAndHelloFirst(t *testing.T) {
	old := config.Instance
	defer func() { config.Instance = old }()
	headers := make(chan string, 4)
	hellos := make(chan string, 4)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Get("Authorization")
		if r.URL.Query().Get("projectId") != "7" || strings.Contains(r.URL.String(), "secret") {
			t.Error("wrong project identity or token in URL")
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var first map[string]interface{}
		if err := conn.ReadJSON(&first); err != nil {
			return
		}
		hellos <- first["type"].(string)
	}))
	defer server.Close()
	config.Instance = &config.GlobalConfig{WebUIURL: "ws" + strings.TrimPrefix(server.URL, "http"), WorkerToken: "test-secret"}
	client := NewClient()
	client.Connect(7)
	defer close(client.stopChan)
	for i := 0; i < 2; i++ {
		select {
		case header := <-headers:
			if header != "Bearer test-secret" {
				t.Fatalf("missing bearer header on dial %d", i)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("dial timed out")
		}
		select {
		case first := <-hellos:
			if first != "hello" {
				t.Fatalf("first message was %s", first)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("hello timed out")
		}
	}
}

func TestMissingTokenFailsClosed(t *testing.T) {
	old := config.Instance
	defer func() { config.Instance = old }()
	config.Instance = &config.GlobalConfig{}
	client := NewClient()
	client.Connect(7)
	if client.connectedProjectID != 0 {
		t.Fatal("started unauthenticated connection")
	}
}
