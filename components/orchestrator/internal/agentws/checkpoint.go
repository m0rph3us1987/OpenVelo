package agentws

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type Manager struct {
	mu                sync.RWMutex
	activeAgents      map[int64]*websocket.Conn
	stoppedJobs       map[int64]bool
	wssShuttingDown   bool
	checkpointWaiters map[int64]chan struct{}
	checkpointTimeout time.Duration
	// writeMu serialises checkpoint writes (gorilla allows one writer).
	writeMu sync.Mutex
}

var DefaultManager = NewManager()

func NewManager() *Manager {
	return &Manager{
		activeAgents:      make(map[int64]*websocket.Conn),
		stoppedJobs:       make(map[int64]bool),
		checkpointWaiters: make(map[int64]chan struct{}),
		checkpointTimeout: 60 * time.Second,
	}
}

func (m *Manager) SetShuttingDown(value bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.wssShuttingDown = value
}

func (m *Manager) IsShuttingDown() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.wssShuttingDown
}

func (m *Manager) MarkJobAsStoppedByUser(jobID int64) {
	m.mu.Lock()
	m.stoppedJobs[jobID] = true
	ws, exists := m.activeAgents[jobID]
	m.mu.Unlock()

	if exists && ws != nil {
		ws.Close()
	}
}

func (m *Manager) IsJobStopped(jobID int64) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.stoppedJobs[jobID]
}

func (m *Manager) ClearStoppedJob(jobID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.stoppedJobs, jobID)
}

func (m *Manager) RegisterAgent(jobID int64, conn *websocket.Conn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activeAgents[jobID] = conn
}

func (m *Manager) UnregisterAgent(jobID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.activeAgents, jobID)
}

func (m *Manager) CheckpointAllAgents() {
	m.mu.RLock()
	agents := make(map[int64]*websocket.Conn)
	for k, v := range m.activeAgents {
		agents[k] = v
	}
	m.mu.RUnlock()

	var wg sync.WaitGroup
	for jobID, conn := range agents {
		wg.Add(1)
		go func(jID int64, c *websocket.Conn) {
			defer wg.Done()
			m.CheckpointAgent(jID, c)
		}(jobID, conn)
	}
	wg.Wait()
}

// CheckpointAgent asks the agent to checkpoint and waits (up to the grace
// period) for its checkpoint_done reply. It never reads from conn itself:
// gorilla/websocket allows only one concurrent reader, and the job's main
// read loop in runJobWebSocket owns the connection. That loop forwards
// checkpoint_done (and connection loss) via NotifyCheckpointDone.
func (m *Manager) CheckpointAgent(jobID int64, conn *websocket.Conn) {
	if conn == nil {
		return
	}
	done := m.registerCheckpointWaiter(jobID)
	defer m.unregisterCheckpointWaiter(jobID, done)

	timer := time.NewTimer(m.checkpointTimeout)
	defer timer.Stop()

	msg := map[string]string{"type": "checkpoint"}
	data, _ := json.Marshal(msg)
	m.writeMu.Lock()
	err := conn.WriteMessage(websocket.TextMessage, data)
	m.writeMu.Unlock()
	if err != nil {
		return
	}

	select {
	case <-done:
	case <-timer.C:
		fmt.Printf("[JOB %d] Checkpoint grace period elapsed.\n", jobID)
	}
}

// NotifyCheckpointDone releases any CheckpointAgent call waiting on jobID.
// Called by the job's read loop on checkpoint_done and when the loop exits.
func (m *Manager) NotifyCheckpointDone(jobID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ch, ok := m.checkpointWaiters[jobID]; ok {
		close(ch)
		delete(m.checkpointWaiters, jobID)
	}
}

func (m *Manager) registerCheckpointWaiter(jobID int64) chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ch, ok := m.checkpointWaiters[jobID]; ok {
		return ch
	}
	ch := make(chan struct{})
	m.checkpointWaiters[jobID] = ch
	return ch
}

func (m *Manager) unregisterCheckpointWaiter(jobID int64, ch chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.checkpointWaiters[jobID]; ok && cur == ch {
		delete(m.checkpointWaiters, jobID)
	}
}
