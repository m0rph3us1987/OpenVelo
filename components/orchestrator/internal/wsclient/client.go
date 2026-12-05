package wsclient

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"openvelo/orchestrator/internal/config"
)

type MessageHandler func(data []byte)

type Client struct {
	mu                 sync.Mutex
	ws                 *websocket.Conn
	connectedProjectID int64
	workerToken        string
	webUIURL           string
	handlers           []MessageHandler
	sendChan           chan []byte
	stopChan           chan struct{}
	reconnectAttempts  int
}

var DefaultClient *Client
var once sync.Once

func GetClient() *Client {
	once.Do(func() {
		DefaultClient = NewClient()
	})
	return DefaultClient
}

func NewClient() *Client {
	return &Client{
		handlers: make([]MessageHandler, 0),
		sendChan: make(chan []byte, 256),
		stopChan: make(chan struct{}),
	}
}

func (c *Client) OnMessage(handler MessageHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handlers = append(c.handlers, handler)
}

func (c *Client) Send(msg interface{}) bool {
	c.mu.Lock()
	conn := c.ws
	sendChan := c.sendChan
	c.mu.Unlock()

	if conn == nil {
		return false
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return false
	}

	select {
	case sendChan <- data:
		return true
	default:
		fmt.Println("[WS] Warning: send channel full, dropping message")
		return false
	}
}

func (c *Client) GetNextJobs(count int) bool {
	if count <= 0 {
		return false
	}
	// Admission limits each request, not the project's overall concurrency.
	if count > 100 {
		count = 100
	}
	c.mu.Lock()
	pid := c.connectedProjectID
	c.mu.Unlock()
	if pid == 0 {
		return false
	}
	return c.Send(map[string]interface{}{
		"type":      "get_next_jobs",
		"count":     count,
		"projectId": pid,
	})
}

func (c *Client) Connect(projectID int64) {
	c.mu.Lock()
	if c.connectedProjectID != 0 {
		c.mu.Unlock()
		return
	}
	cfg := config.Instance.GetSnapshot()
	if projectID <= 0 || cfg.WorkerToken == "" {
		c.mu.Unlock()
		fmt.Println("[WS] Project identity and OPENVELO_WORKER_TOKEN are required.")
		return
	}
	c.connectedProjectID = projectID
	c.workerToken = cfg.WorkerToken
	c.webUIURL = cfg.WebUIURL
	c.mu.Unlock()
	go c.connectLoop()
}

func (c *Client) connectLoop() {
	for {
		select {
		case <-c.stopChan:
			return
		default:
		}

		c.mu.Lock()
		pid := c.connectedProjectID
		baseURL := c.webUIURL
		token := c.workerToken
		c.mu.Unlock()

		url := fmt.Sprintf("%s/api/orchestrator/ws?projectId=%d", baseURL, pid)
		fmt.Printf("[WS] Connecting to web-ui for project %d...\n", pid)

		dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
		conn, response, err := dialer.Dial(url, http.Header{"Authorization": {"Bearer " + token}})
		if err != nil {
			if response != nil {
				response.Body.Close()
			}
			c.reconnectAttempts++
			delay := time.Duration(math.Min(float64(1000*math.Pow(2, float64(c.reconnectAttempts))), 30000)) * time.Millisecond
			fmt.Printf("[WS] Connection failed. Reconnecting in %v (attempt %d)...\n", delay, c.reconnectAttempts)
			time.Sleep(delay)
			continue
		}

		// Hello must precede all queued job messages on every replacement socket.
		conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err := conn.WriteJSON(map[string]interface{}{
			"type":      "hello",
			"projectId": pid,
		}); err != nil {
			conn.Close()
			continue
		}
		sendChan := make(chan []byte, 256)
		c.mu.Lock()
		c.sendChan = sendChan
		c.ws = conn
		c.reconnectAttempts = 0
		c.mu.Unlock()
		fmt.Println("[WS] Connected to web-ui.")

		connDone := make(chan struct{})
		go c.writeLoop(conn, connDone, sendChan)
		c.readLoop(conn)

		close(connDone)
		conn.Close()
		c.mu.Lock()
		c.ws = nil
		c.mu.Unlock()

		fmt.Println("[WS] Connection to web-ui closed.")
		time.Sleep(1 * time.Second)
	}
}

func (c *Client) readLoop(conn *websocket.Conn) {
	conn.SetPingHandler(func(appData string) error {
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(5*time.Second))
	})

	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			break
		}
		c.mu.Lock()
		handlers := make([]MessageHandler, len(c.handlers))
		copy(handlers, c.handlers)
		c.mu.Unlock()

		for _, handler := range handlers {
			handler(message)
		}
	}
}

func (c *Client) writeLoop(conn *websocket.Conn, connDone chan struct{}, sendChan chan []byte) {
	for {
		select {
		case <-connDone:
			return
		case data := <-sendChan:
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
				return
			}
		}
	}
}
