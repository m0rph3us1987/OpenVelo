package events

import (
	"io"
	"sync"
	"time"
)

// Writer publishes everything written to it as events of one type
// ({"message": text}), also copying it to Tee when set. Writes are coalesced
// for up to Delay so streamed tokens don't become one event each.
type Writer struct {
	Bus   *Bus
	Type  string        // Stdout or Stderr
	Tee   io.Writer     // optional local copy (the container log)
	Delay time.Duration // coalescing window (default 100ms)

	mu    sync.Mutex
	buf   []byte
	timer *time.Timer
}

const flushSize = 8192

func (w *Writer) Write(p []byte) (int, error) {
	if w.Tee != nil {
		_, _ = w.Tee.Write(p)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if len(w.buf) >= flushSize {
		w.flushLocked()
		return len(p), nil
	}
	if w.timer == nil {
		d := w.Delay
		if d <= 0 {
			d = 100 * time.Millisecond
		}
		w.timer = time.AfterFunc(d, w.Flush)
	}
	return len(p), nil
}

// Flush publishes any buffered text now.
func (w *Writer) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushLocked()
}

func (w *Writer) flushLocked() {
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if len(w.buf) == 0 {
		return
	}
	msg := string(w.buf)
	w.buf = nil
	w.Bus.Publish(w.Type, map[string]any{"message": msg})
}
