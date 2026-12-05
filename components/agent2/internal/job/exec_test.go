package job

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-cli/internal/tools"
)

func TestStripWatchFlags(t *testing.T) {
	cases := []struct{ in, want string }{
		{"npm test -- --watch", "npm test --"},
		{"npm test -- --watchAll", "npm test --"},
		{"npm test -- --watchAll=true --coverage", "npm test -- --coverage"},
		{"jest --watch=false", "jest"},
		{"tsc -w -p .", "tsc -p ."},
		{"vitest --watch run", "vitest run"},
		{"go test ./...", "go test ./..."},
		{"npm run build -- --workers 2", "npm run build -- --workers 2"},
		{"cargo test -wx", "cargo test -wx"},
	}
	for _, c := range cases {
		if got := stripWatchFlags(c.in); got != c.want {
			t.Errorf("stripWatchFlags(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	for cmd, want := range map[string]bool{
		"npm test -- --watch": true, "jest --watchAll": true, "tsc -w": true,
		"go test ./...": false, "npm test --workers=2": false, "cargo test -wx": false,
	} {
		if got := isWatchMode(cmd); got != want {
			t.Errorf("isWatchMode(%q) = %v", cmd, got)
		}
	}
}

// TestRunBoundedKillsProcessGroup: at the timeout the whole process group
// dies, including a background grandchild, and the output says so.
func TestRunBoundedKillsProcessGroup(t *testing.T) {
	h := newHarness(t, &scripted{})
	h.opts.CmdTimeout = 700 * time.Millisecond
	dir := t.TempDir()
	h.opts.RepoPath = dir
	j := New(Config{}, h.opts)
	pidFile := filepath.Join(dir, "pid")
	start := time.Now()
	r := j.runBounded(context.Background(), dir, "sleep 60 & echo $! > "+pidFile+"; echo started; wait")
	if el := time.Since(start); el > 15*time.Second {
		t.Fatalf("runBounded took %s", el)
	}
	if r.ok() || r.Code != -1 || !strings.HasSuffix(r.Output, timedOutNote) || !strings.Contains(r.Output, "started") {
		t.Fatalf("result %+v", r)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(5 * time.Second)
	for {
		// The killed child is reparented and reaped by init (or is a zombie
		// of a test runner subreaper): treat "no such process" or zombie state as gone.
		if err := syscall.Kill(pid, 0); err != nil || isZombie(pid) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background child %d still alive after the timeout", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// A command that finishes in time is untouched.
	if r := j.runBounded(context.Background(), dir, "echo fine"); !r.ok() || strings.Contains(r.Output, timedOutNote) {
		t.Fatalf("result %+v", r)
	}
}

func isZombie(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i > 0 && len(s) > i+2 && s[i+2] == 'Z'
}

func TestBuildTestEnvAndWatchStrip(t *testing.T) {
	h := newHarness(t, &scripted{})
	dir := t.TempDir()
	h.opts.RepoPath = dir
	j := New(Config{}, h.opts)
	r := j.buildTest(context.Background(), "test", `echo "CI=$CI args:" --watch`)
	if !r.ok() || !strings.Contains(r.Output, "CI=true args:") || strings.Contains(r.Output, "--watch") {
		t.Fatalf("result %+v", r)
	}
	if !strings.Contains(h.log.String(), "watch-mode flag detected") {
		t.Fatalf("log lacks the strip notice:\n%s", h.log)
	}
}

func TestHeartbeat(t *testing.T) {
	h := newHarness(t, &scripted{})
	h.opts.HeartbeatInterval = 50 * time.Millisecond
	h.opts.RepoPath = t.TempDir()
	j := New(Config{}, h.opts)
	if r := j.runBounded(context.Background(), h.opts.RepoPath, "sleep 0.3"); !r.ok() {
		t.Fatalf("result %+v", r)
	}
	if n := strings.Count(h.log.String(), "[heartbeat] still running"); n < 2 {
		t.Fatalf("%d heartbeats:\n%s", n, h.log)
	}

	for _, c := range []struct {
		max  int
		want time.Duration
	}{{0, 60 * time.Second}, {600, 60 * time.Second}, {90, 30 * time.Second}, {1, time.Second}} {
		if got := New(Config{AgentMaxTimeout: c.max}, Options{}).heartbeatInterval(); got != c.want {
			t.Errorf("max %d: interval %s, want %s", c.max, got, c.want)
		}
	}
}

// TestSubagentWaitHeartbeat: the coordinator's subagent_wait logs
// heartbeats while it blocks.
func TestSubagentWaitHeartbeat(t *testing.T) {
	h := newHarness(t, &scripted{})
	h.opts.HeartbeatInterval = 30 * time.Millisecond
	j := New(Config{}, h.opts)
	f := &tools.Func{Name: "subagent_wait", Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
		time.Sleep(200 * time.Millisecond)
		return "updates", nil
	}}
	out, err := j.withHeartbeat(f).Run(context.Background(), nil)
	if err != nil || out != "updates" {
		t.Fatalf("%q %v", out, err)
	}
	if !strings.Contains(h.log.String(), "[heartbeat] still running") || !strings.Contains(h.log.String(), "subagent_wait") {
		t.Fatalf("no heartbeat:\n%s", h.log)
	}
}
