package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// StdioTransport speaks newline-delimited JSON-RPC to a child process.
type StdioTransport struct {
	name  string
	cmd   *exec.Cmd
	stdin io.WriteCloser
	wmu   sync.Mutex
	p     *pending
	done  chan struct{}
	once  sync.Once
}

// NewStdio spawns command and starts reading its stdout.
func NewStdio(name, command string, args []string, env map[string]string, dir string) (*StdioTransport, error) {
	cmd := exec.Command(command, args...)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	setProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", command, err)
	}

	t := &StdioTransport{name: name, cmd: cmd, stdin: stdin, p: newPending(), done: make(chan struct{})}
	go t.readLoop(stdout)
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			slog.Debug("mcp stderr", "server", name, "line", sc.Text())
		}
	}()
	go func() {
		err := cmd.Wait()
		slog.Debug("mcp server exited", "server", name, "err", err)
		t.p.failAll(fmt.Errorf("MCP server %q exited: %v", name, err))
		t.once.Do(func() { close(t.done) })
	}()
	return t, nil
}

func (t *StdioTransport) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 256*1024)
	for {
		line, err := br.ReadBytes('\n')
		if s := strings.TrimSpace(string(line)); s != "" {
			var m rpcMessage
			if jerr := json.Unmarshal([]byte(s), &m); jerr != nil {
				slog.Debug("mcp non-JSON stdout", "server", t.name, "line", truncate(s, 200))
			} else {
				t.handle(&m)
			}
		}
		if err != nil {
			t.p.failAll(fmt.Errorf("MCP server %q closed stdout", t.name))
			return
		}
	}
}

func (t *StdioTransport) handle(m *rpcMessage) {
	switch {
	case m.isResponse():
		t.p.deliver(m)
	case m.isRequest():
		_ = t.write(handleServerRequest(m))
	default:
		slog.Debug("mcp notification", "server", t.name, "method", m.Method)
	}
}

func (t *StdioTransport) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	_, err = t.stdin.Write(append(b, '\n'))
	return err
}

func (t *StdioTransport) Send(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id, ch, err := t.p.add()
	if err != nil {
		return nil, err
	}
	if err := t.write(rpcRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params}); err != nil {
		t.p.remove(id)
		return nil, fmt.Errorf("write to MCP server %q: %w", t.name, err)
	}
	return t.p.wait(ctx, id, ch)
}

func (t *StdioTransport) Notify(ctx context.Context, method string, params any) error {
	return t.write(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
}

// Close closes stdin, giving the server a moment to exit before killing it.
func (t *StdioTransport) Close() error {
	_ = t.stdin.Close()
	select {
	case <-t.done:
	case <-time.After(2 * time.Second):
		killProcessGroup(t.cmd)
		select {
		case <-t.done:
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
