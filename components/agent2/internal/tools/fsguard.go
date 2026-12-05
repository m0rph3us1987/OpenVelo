package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// fsToolTimeout bounds the native tools that touch the workspace from inside
// the agent process (read_file, write_file, list_directory, ...). A plain
// os.Stat on a hung FUSE mount never returns and cannot be interrupted, so
// the call runs in a goroutine and is given up after this long. It is longer
// than the 60s the grep and git subprocesses get on their own.
var fsToolTimeout = 90 * time.Second

// bounded makes a native file tool give up when the workspace does not
// answer, instead of blocking the agent for good. The goroutine of a call
// that hangs is leaked: it is stuck in the kernel and cannot be stopped.
func (s *Shell) bounded(f *Func) *Func {
	c := *f
	inner := f.Fn
	c.Fn = func(ctx context.Context, raw json.RawMessage) (string, error) {
		if s.workspaceIsStuck() {
			return stuckMessage, nil
		}
		type result struct {
			out string
			err error
		}
		done := make(chan result, 1)
		go func() {
			out, err := inner(ctx, raw)
			done <- result{out, err}
		}()
		t := time.NewTimer(fsToolTimeout)
		defer t.Stop()
		select {
		case r := <-done:
			return r.out, r.err
		case <-ctx.Done():
			return "", ctx.Err()
		case <-t.C:
			s.noteStuck()
			return "", fmt.Errorf("%s did not answer within %s: the workspace filesystem is probably not responding", f.Name, fsToolTimeout)
		}
	}
	return &c
}

// boundedAll applies bounded to every *Func of the list.
func (s *Shell) boundedAll(list []Tool) []Tool {
	for i, t := range list {
		if f, ok := t.(*Func); ok {
			list[i] = s.bounded(f)
		}
	}
	return list
}
