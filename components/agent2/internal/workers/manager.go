// Package workers runs background LLM subagents for a coordinator agent:
// each job is an independent orchestrator.Agent with its own conversation,
// shell and session, running in its own goroutine.
package workers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"agent-cli/internal/llm"
	"agent-cli/internal/orchestrator"
)

// Job states.
const (
	Queued      = "queued" // waiting for a slot (the queue is FIFO)
	Running     = "running"
	Done        = "done"
	Failed      = "failed"
	Cancelled   = "cancelled"
	Interrupted = "interrupted" // the process stopped while the job ran
)

// Event kinds delivered to the coordinator.
const (
	EventDone     = "done"
	EventFailed   = "failed"
	EventProgress = "progress"
	EventQuestion = "question"
)

// Job is one unit of delegated work. Exported fields are persisted.
type Job struct {
	ID      string    `json:"id"`
	Role    string    `json:"role,omitempty"`
	Title   string    `json:"title"`
	Brief   string    `json:"brief"`
	State   string    `json:"state"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	Steps   int       `json:"steps"`
	Last    string    `json:"last,omitempty"` // latest activity (thought / tool calls)
	Reports []string  `json:"reports,omitempty"`
	Result  string    `json:"result,omitempty"`
	Error   string    `json:"error,omitempty"`
	Session string    `json:"session,omitempty"`
	Dir     string    `json:"dir,omitempty"`
	inbox   []string
	cancel  context.CancelFunc
	byUser  bool // cancelled through Cancel
	rt      *Runtime
	ctx     context.Context
}

// Event is something the coordinator should know about a job.
type Event struct {
	JobID string
	Title string
	Kind  string
	Text  string
	Steps int
	Took  time.Duration
}

// Runtime is what a factory returns for a job: the agent and a cleanup that
// runs when the job ends (close the session, release the browser, ...).
type Runtime struct {
	Agent    *orchestrator.Agent
	Session  string
	Dir      string
	Intro    string // prepended to the brief (e.g. role instructions)
	Preamble string // appended to the brief (e.g. the memory index)
	Close    func()
}

// Factory builds the worker agent for a job.
type Factory func(job *Job, m *Manager) (*Runtime, error)

// Manager owns all jobs of one agent process.
type Manager struct {
	Max  int    // jobs that may run at the same time (<= 0: unlimited)
	Path string // jobs.json ("" = not persisted)
	New  Factory

	// OnUpdate, if set, is called with a copy of a job when it starts and
	// when it ends.
	OnUpdate func(Job)

	root   context.Context
	mu     sync.Mutex
	jobs   map[string]*Job
	queue  []*Job // jobs waiting for a slot, oldest first
	seq    int
	events []Event
	notify chan struct{}
	saveMu sync.Mutex
}

// NewManager loads persisted jobs; jobs that were still running when the
// process stopped are marked interrupted and reported as events.
func NewManager(root context.Context, max int, path string, f Factory) *Manager {
	m := &Manager{Max: max, Path: path, New: f, root: root, jobs: map[string]*Job{}, notify: make(chan struct{}, 1)}
	m.load()
	return m
}

func (m *Manager) load() {
	if m.Path == "" {
		return
	}
	b, err := os.ReadFile(m.Path)
	if err != nil {
		return
	}
	var list []*Job
	if json.Unmarshal(b, &list) != nil {
		return
	}
	changed := false
	for _, j := range list {
		m.jobs[j.ID] = j
		if n, err := strconv.Atoi(strings.TrimPrefix(j.ID, "w")); err == nil && n > m.seq {
			m.seq = n
		}
		if j.State == Running || j.State == Queued {
			j.State, j.Ended, changed = Interrupted, time.Now(), true
			m.push(Event{JobID: j.ID, Title: j.Title, Kind: EventFailed, Steps: j.Steps,
				Text: "interrupted: the agent restarted while this job was running. Partial work may be in " + j.Dir + ". Respawn it (with the original brief and what is already done) if it is still needed."})
		}
	}
	if changed {
		m.save()
	}
}

// save writes jobs.json atomically (newest 200 jobs).
func (m *Manager) save() {
	if m.Path == "" {
		return
	}
	m.mu.Lock()
	list := m.sortedLocked()
	if len(list) > 200 {
		list = list[len(list)-200:]
	}
	b, err := json.MarshalIndent(list, "", "  ")
	m.mu.Unlock()
	if err != nil {
		return
	}
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	_ = os.MkdirAll(filepath.Dir(m.Path), 0o700)
	tmp := m.Path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, m.Path)
	}
}

func (m *Manager) sortedLocked() []*Job {
	list := make([]*Job, 0, len(m.jobs))
	for _, j := range m.jobs {
		list = append(list, j)
	}
	sort.Slice(list, func(a, b int) bool { return jobNum(list[a].ID) < jobNum(list[b].ID) })
	return list
}

func jobNum(id string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(id, "w"))
	return n
}

// Running returns the number of running jobs.
func (m *Manager) Running() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runningLocked()
}

func (m *Manager) runningLocked() int {
	n := 0
	for _, j := range m.jobs {
		if j.State == Running {
			n++
		}
	}
	return n
}

// Active returns the number of jobs that are running or queued.
func (m *Manager) Active() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, j := range m.jobs {
		if j.State == Running || j.State == Queued {
			n++
		}
	}
	return n
}

// Queued returns the number of jobs waiting for a slot.
func (m *Manager) Queued() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.queue)
}

// Spawn starts a job without a role and returns it.
func (m *Manager) Spawn(title, brief string) (*Job, error) { return m.SpawnRole("", title, brief) }

// SpawnRole starts a job for the given role (passed to the factory). The job
// is queued when another one is still running: the queue is FIFO, so with the
// default limit (one job at a time) the subagents run one after another.
func (m *Manager) SpawnRole(role, title, brief string) (*Job, error) {
	title, brief = strings.TrimSpace(title), strings.TrimSpace(brief)
	if brief == "" {
		return nil, errors.New("brief is required")
	}
	if title == "" {
		title = clip(oneLine(brief), 60)
	}
	m.mu.Lock()
	m.seq++
	j := &Job{ID: fmt.Sprintf("w%d", m.seq), Role: role, Title: title, Brief: brief, State: Queued}
	m.mu.Unlock()

	// The runtime is built before the job joins the queue, so a job in the
	// queue is always ready to start.
	rt, err := m.New(j, m)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(m.root)
	m.mu.Lock()
	j.cancel, j.Session, j.Dir = cancel, rt.Session, rt.Dir
	j.rt, j.ctx = rt, ctx
	m.jobs[j.ID] = j
	m.queue = append(m.queue, j)
	m.mu.Unlock()
	rt.Agent.Inbox = func() []string { return m.takeInbox(j.ID) }
	rt.Agent.OnStep = func(step int, msg llm.Message) { m.step(j.ID, step, msg) }
	m.save()
	m.startNext()
	return j, nil
}

// startNext starts the queued jobs while a slot is free (Max <= 0: all of
// them). The queue is FIFO: with one slot the subagents run one after
// another, in the order they were spawned.
func (m *Manager) startNext() {
	for {
		m.mu.Lock()
		if len(m.queue) == 0 || (m.Max > 0 && m.runningLocked() >= m.Max) || m.root.Err() != nil {
			m.mu.Unlock()
			return
		}
		j := m.queue[0]
		m.queue = m.queue[1:]
		if j.rt == nil || j.ctx == nil { // cancelled or never built
			m.mu.Unlock()
			continue
		}
		j.State, j.Started = Running, time.Now()
		m.mu.Unlock()
		m.save()
		m.update(j.ID)
		go m.run(j.ctx, j, j.rt)
	}
}

// dropQueuedLocked removes a job from the queue (the caller holds the lock).
func (m *Manager) dropQueuedLocked(id string) {
	for i, j := range m.queue {
		if j.ID == id {
			m.queue = append(m.queue[:i], m.queue[i+1:]...)
			return
		}
	}
}

func (m *Manager) run(ctx context.Context, j *Job, rt *Runtime) {
	defer func() {
		if r := recover(); r != nil {
			m.finish(j, "", fmt.Errorf("worker crashed: %v", r))
		}
		if rt.Close != nil {
			rt.Close()
		}
	}()
	brief := fmt.Sprintf("[Job %s: %s]\n\n%s", j.ID, j.Title, j.Brief)
	if rt.Intro != "" {
		brief = fmt.Sprintf("[Job %s: %s]\n\n%s\n\n---\n## Your brief from the coordinator\n%s", j.ID, j.Title, rt.Intro, j.Brief)
	}
	if rt.Preamble != "" {
		brief += "\n\n---\n" + rt.Preamble
	}
	out, err := rt.Agent.Run(ctx, brief)
	m.finish(j, out, err)
}

func (m *Manager) finish(j *Job, out string, err error) {
	m.mu.Lock()
	if j.State != Running {
		m.mu.Unlock()
		return
	}
	j.cancel()
	j.Ended = time.Now()
	ev := Event{JobID: j.ID, Title: j.Title, Steps: j.Steps, Took: j.Ended.Sub(j.Started)}
	switch {
	case err == nil:
		j.State, j.Result = Done, strings.TrimSpace(out)
		ev.Kind, ev.Text = EventDone, j.Result
		if ev.Text == "" {
			ev.Text = "(the subagent finished without a final report)"
		}
	case j.byUser:
		j.State = Cancelled
	case m.root.Err() != nil:
		// shutting down: stays interrupted for the next start
		j.State = Running
	default:
		j.State, j.Error = Failed, err.Error()
		ev.Kind, ev.Text = EventFailed, err.Error()
	}
	if len(j.inbox) > 0 && j.State != Running {
		ev.Text += "\n\n(The job ended before it read these messages from you: " + strings.Join(j.inbox, " | ") + ")"
		j.inbox = nil
	}
	notify := ev.Kind != ""
	if notify {
		// Queued under the same lock as the state change, so a waiter never
		// sees "nothing running" without the final event.
		m.events = append(m.events, ev)
	}
	m.mu.Unlock()
	m.save()
	m.update(j.ID)
	if notify {
		m.signal()
	}
	m.startNext() // the next queued job starts now
}

// update reports a job's current state to OnUpdate.
func (m *Manager) update(id string) {
	if m.OnUpdate == nil {
		return
	}
	if j, ok := m.Get(id); ok {
		m.OnUpdate(j)
	}
}

func (m *Manager) step(id string, step int, msg llm.Message) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil {
		return
	}
	j.Steps = step + 1
	var parts []string
	if t := oneLine(llm.StripThink(msg.Content)); t != "" {
		parts = append(parts, clip(t, 300))
	}
	for _, tc := range msg.ToolCalls {
		parts = append(parts, tc.Function.Name+"("+clip(oneLine(tc.Function.Arguments), 120)+")")
	}
	if len(parts) > 0 {
		j.Last = strings.Join(parts, " · ")
	}
}

func (m *Manager) takeInbox(id string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil {
		return nil
	}
	in := j.inbox
	j.inbox = nil
	return in
}

// Report records a subagent's progress note or question for the coordinator.
func (m *Manager) Report(id, kind, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("text is required")
	}
	if kind != EventQuestion {
		kind = EventProgress
	}
	m.mu.Lock()
	j := m.jobs[id]
	if j == nil || j.State != Running {
		m.mu.Unlock()
		return fmt.Errorf("job %s is not running", id)
	}
	j.Reports = append(j.Reports, time.Now().UTC().Format("15:04")+" "+kind+": "+text)
	if len(j.Reports) > 30 {
		j.Reports = j.Reports[len(j.Reports)-30:]
	}
	ev := Event{JobID: j.ID, Title: j.Title, Kind: kind, Text: text, Steps: j.Steps, Took: time.Since(j.Started)}
	m.mu.Unlock()
	m.save()
	m.push(ev)
	return nil
}

// Send queues a message for a running job; it sees it at its next step.
func (m *Manager) Send(id, msg string) error {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return errors.New("message is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil {
		return fmt.Errorf("no job %s", id)
	}
	if j.State != Running {
		return fmt.Errorf("job %s is %s; spawn a new job instead", id, j.State)
	}
	j.inbox = append(j.inbox, msg)
	return nil
}

// Cancel stops a running job or removes a queued one.
func (m *Manager) Cancel(id string) error {
	m.mu.Lock()
	j := m.jobs[id]
	if j == nil {
		m.mu.Unlock()
		return fmt.Errorf("no job %s", id)
	}
	if j.State != Running && j.State != Queued {
		m.mu.Unlock()
		return fmt.Errorf("job %s is %s; spawn a new job instead", id, j.State)
	}
	j.byUser = true
	if j.State == Queued {
		j.State, j.Ended = Cancelled, time.Now()
		m.dropQueuedLocked(id)
		m.mu.Unlock()
		m.save()
		m.update(id)
		return nil
	}
	if j.cancel != nil {
		j.cancel()
	}
	m.mu.Unlock()
	return nil
}

// Get returns a copy of a job.
func (m *Manager) Get(id string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil {
		return Job{}, false
	}
	c := *j
	c.Reports = append([]string(nil), j.Reports...)
	c.inbox = append([]string(nil), j.inbox...)
	return c, true
}

// List returns copies of all jobs, oldest first.
func (m *Manager) List() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Job
	for _, j := range m.sortedLocked() {
		out = append(out, *j)
	}
	return out
}

// Wait returns a channel that is signalled when events are pending.
func (m *Manager) Wait() <-chan struct{} { return m.notify }

func (m *Manager) push(evs ...Event) {
	m.mu.Lock()
	m.events = append(m.events, evs...)
	m.mu.Unlock()
	m.signal()
}

func (m *Manager) signal() {
	select {
	case m.notify <- struct{}{}:
	default:
	}
}

// Drain removes and returns all pending events.
func (m *Manager) Drain() []Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	evs := m.events
	m.events = nil
	return evs
}

// Requeue puts events back in front (the coordinator failed to handle them).
func (m *Manager) Requeue(evs []Event) {
	if len(evs) == 0 {
		return
	}
	m.mu.Lock()
	m.events = append(append([]Event(nil), evs...), m.events...)
	m.mu.Unlock()
	select {
	case m.notify <- struct{}{}:
	default:
	}
}

// FormatEvents renders events for the coordinator's prompt.
func FormatEvents(evs []Event) string {
	if len(evs) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Subagent updates (%d):\n", len(evs))
	for _, e := range evs {
		took := e.Took.Round(time.Second)
		switch e.Kind {
		case EventDone:
			fmt.Fprintf(&sb, "\n--- %s %q FINISHED (%d steps, %s). Final report:\n%s\n", e.JobID, e.Title, e.Steps, took, clip(e.Text, 8000))
		case EventFailed:
			fmt.Fprintf(&sb, "\n--- %s %q FAILED after %d steps: %s\n", e.JobID, e.Title, e.Steps, clip(e.Text, 2000))
		case EventQuestion:
			fmt.Fprintf(&sb, "\n--- %s %q ASKS (still working; answer with subagent_send):\n%s\n", e.JobID, e.Title, clip(e.Text, 3000))
		default:
			fmt.Fprintf(&sb, "\n--- %s %q progress (%d steps, %s): %s\n", e.JobID, e.Title, e.Steps, took, clip(e.Text, 2000))
		}
	}
	return sb.String()
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
