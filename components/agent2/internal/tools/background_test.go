package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogBaseName(t *testing.T) {
	cases := []struct {
		cmd  string
		want string
	}{
		{"cargo build -p datawiz-server", "cargo"},
		{"npm run dev", "npm"},
		{"cd /repo/crates/datawiz-server && cat > src/domains/grants.rs", "cat"},
		{"cd /repo; timeout 290 cargo build -p datawiz-server 2>&1 | head -100", "cargo"},
		{"cd /repo && ./my-app --flag", "my-app"},
		{"cd /repo/crates/datawiz-server\ncat > a.rs <<'EOF'\n//! doc\nEOF\ncargo build", "cat"},
		{"", "app"},
	}
	for _, c := range cases {
		if got := logBaseName(c.cmd); got != c.want {
			t.Errorf("logBaseName(%q) = %q, want %q", c.cmd, got, c.want)
		}
	}
}

func TestCommandProgramSkipsWrappers(t *testing.T) {
	cases := []struct {
		line string
		want string
	}{
		{"cargo build", "cargo"},
		{"timeout 290 cargo build", "cargo"},
		{"timeout 5m cargo build", "cargo"},
		{"env FOO=bar cargo build", "cargo"},
		{"nice -n 10 cargo build", "cargo"},
		{"FOO=bar npm run dev", "npm"},
	}
	for _, c := range cases {
		if got := commandProgram(c.line); got != c.want {
			t.Errorf("commandProgram(%q) = %q, want %q", c.line, got, c.want)
		}
	}
}

func TestSplitBackgroundCommand(t *testing.T) {
	// A file write followed by a build: the write runs now, the build is
	// backgrounded.
	prefix, bg, needOK, ok := splitBackgroundCommand("cd /repo && cat > a.rs <<'EOF'\n//! doc\nEOF\ncargo build --release")
	if !ok {
		t.Fatal("expected the command to be split")
	}
	if !strings.Contains(prefix, "cat > a.rs") || !strings.Contains(prefix, "//! doc") {
		t.Fatalf("prefix lost the write: %q", prefix)
	}
	if bg != "cargo build --release" || needOK {
		t.Fatalf("background part = %q (needOK %v)", bg, needOK)
	}

	// A single statement is never split.
	if _, _, _, ok := splitBackgroundCommand("cargo build --release"); ok {
		t.Fatal("a one line command must not be split")
	}
	// The last statement is not a build: nothing is backgrounded.
	if _, _, _, ok := splitBackgroundCommand("cargo build\nls -la"); ok {
		t.Fatal("only the last statement may be backgrounded")
	}
	// The prefix contains a build of its own: it would block again.
	if _, _, _, ok := splitBackgroundCommand("npm ci\nnpm run build"); ok {
		t.Fatal("a build in the prefix must not be split off")
	}
	if _, _, _, ok := splitBackgroundCommand("npm ci; npm run build"); ok {
		t.Fatal("a build in the prefix must not be split off")
	}
	// A dangling pipe means the prefix is not a complete statement.
	if _, _, _, ok := splitBackgroundCommand("cat x |\ncargo build"); ok {
		t.Fatal("a dangling pipe must not be split")
	}
	// A pipe or || chain is one statement.
	if _, _, _, ok := splitBackgroundCommand("ls || cargo build"); ok {
		t.Fatal("an || chain must not be split")
	}
}

func TestSplitBackgroundCommandInline(t *testing.T) {
	cases := []struct {
		cmd, prefix, bg string
		needOK, ok      bool
	}{
		// The command that made an agent sleep 200s to see a one-line edit:
		// the ";" inside the quotes must not split it.
		{
			cmd:    `cd /repo/crates/server; perl -pi -e 's/a\(\)/b(); c()/' src/x.rs; timeout 280 cargo test -p server --no-run`,
			prefix: `cd /repo/crates/server; perl -pi -e 's/a\(\)/b(); c()/' src/x.rs`,
			bg:     `timeout 280 cargo test -p server --no-run`,
			ok:     true,
		},
		{cmd: "cd /repo && cargo build --workspace 2>&1 | tail -5", prefix: "cd /repo ", bg: "cargo build --workspace 2>&1 | tail -5", needOK: true, ok: true},
		{cmd: "cd /repo &&\ncargo build", prefix: "cd /repo ", bg: "cargo build", needOK: true, ok: true},
		{cmd: "echo 'a && b; c' > f; npm run build", prefix: "echo 'a && b; c' > f", bg: "npm run build", ok: true},
		// Compound constructs are only split at newlines.
		{cmd: "if true; then echo x; fi; cargo build", ok: false},
		{cmd: "for f in *.rs; do touch $f; done && cargo build", ok: false},
		{cmd: "x=$(ls; pwd); cargo build", ok: false},
		{cmd: "if true; then echo x; fi\ncargo build", prefix: "if true; then echo x; fi", bg: "cargo build", ok: true},
	}
	for _, c := range cases {
		prefix, bg, needOK, ok := splitBackgroundCommand(c.cmd)
		if ok != c.ok {
			t.Errorf("%q: ok = %v, want %v", c.cmd, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		if prefix != c.prefix || bg != c.bg || needOK != c.needOK {
			t.Errorf("%q:\n got prefix=%q bg=%q needOK=%v\nwant prefix=%q bg=%q needOK=%v", c.cmd, prefix, bg, needOK, c.prefix, c.bg, c.needOK)
		}
	}
}

func TestBashAndChainSkipsBuildWhenPrefixFails(t *testing.T) {
	needBash(t)
	t.Setenv("OPENVELO_LOG_DIR", t.TempDir())
	sh := newShell(t)
	out, err := call(t, BashTool(sh), map[string]any{"command": "echo before && false && cargo build"})
	if err != nil {
		t.Fatal(err)
	}
	// "echo before && false" is the prefix; it fails, so nothing starts.
	if strings.Contains(out, "background process started") || !strings.Contains(out, "was not started") {
		t.Fatalf("the build must not start after a failed prefix: %q", out)
	}
}

func TestSleepThenPoll(t *testing.T) {
	cases := []struct {
		cmd, rest string
		secs      int
		ok        bool
	}{
		{"sleep 120; tail -n 120 /work/scratch/logs/cargo.log", "tail -n 120 /work/scratch/logs/cargo.log", 120, true},
		{"cd /repo; sleep 120; git status --short", "cd /repo; git status --short", 120, true},
		{"cd /repo && sleep 30s && tail x.log", "cd /repo && tail x.log", 30, true},
		{"sleep 3; curl localhost:3000", "", 0, false},
		{"echo hi; sleep 60; ls", "", 0, false},
		{"sleep 60", "", 0, false},
	}
	for _, c := range cases {
		rest, secs, ok := sleepThenPoll(c.cmd)
		if ok != c.ok || (ok && (rest != c.rest || secs != c.secs)) {
			t.Errorf("sleepThenPoll(%q) = %q, %d, %v; want %q, %d, %v", c.cmd, rest, secs, ok, c.rest, c.secs, c.ok)
		}
	}
}

func TestProcessWaitReturnsWhenTheProcessExits(t *testing.T) {
	needBash(t)
	t.Setenv("OPENVELO_LOG_DIR", t.TempDir())
	sh := newShell(t)
	out, err := call(t, BashTool(sh), map[string]any{"command": "sleep 1; echo built; exit 3", "background": true})
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := parseLaunch(out)
	if pid <= 0 {
		t.Fatalf("no pid in %q", out)
	}
	start := time.Now()
	out, err = call(t, ProcessWaitTool(sh), map[string]any{"pid": pid, "timeout_sec": 60})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("process_wait took %s for a 1s process", d)
	}
	if !strings.Contains(out, "exit code: 3") || !strings.Contains(out, "built") {
		t.Fatalf("expected the exit code and the log tail, got: %q", out)
	}
}

func TestProcessWaitTimesOut(t *testing.T) {
	needBash(t)
	t.Setenv("OPENVELO_LOG_DIR", t.TempDir())
	sh := newShell(t)
	out, err := call(t, BashTool(sh), map[string]any{"command": "sleep 30", "background": true})
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := parseLaunch(out)
	defer killProcessTree(pid, 0)
	out, err = call(t, ProcessWaitTool(sh), map[string]any{"pid": pid, "timeout_sec": 1})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "still running") {
		t.Fatalf("expected a timeout, got: %q", out)
	}
	if _, err := call(t, ProcessWaitTool(sh), map[string]any{"pid": 999999}); err == nil {
		t.Fatal("expected an error for an unknown pid")
	}
}

func TestBashSleepWaitsForTheBuildInstead(t *testing.T) {
	needBash(t)
	t.Setenv("OPENVELO_LOG_DIR", t.TempDir())
	sh := newShell(t)
	out, err := call(t, BashTool(sh), map[string]any{"command": "sleep 1; echo done", "background": true})
	if err != nil {
		t.Fatal(err)
	}
	_, log := parseLaunch(out)
	start := time.Now()
	out, err = call(t, BashTool(sh), map[string]any{"command": "sleep 120; tail -n 5 " + log, "timeout_sec": 150})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("the sleep was not replaced: took %s", d)
	}
	if !strings.Contains(out, "sleep 120 replaced") || !strings.Contains(out, "done") {
		t.Fatalf("expected the replacement note and the log, got: %q", out)
	}
}

func TestRunFallsBackWhenTheCwdIsGone(t *testing.T) {
	needBash(t)
	sh := newShell(t)
	sh.setCwd(filepath.Join(sh.Workdir, "gone"))
	out, err := sh.Run(context.Background(), "pwd", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, sh.Workdir) || sh.Cwd() != sh.Workdir {
		t.Fatalf("expected the command to run in the workdir, got %q (cwd %q)", out, sh.Cwd())
	}
}

func TestBoundedGivesUpOnAHungTool(t *testing.T) {
	old := fsToolTimeout
	fsToolTimeout = 100 * time.Millisecond
	defer func() { fsToolTimeout = old }()
	sh := newShell(t)
	block := make(chan struct{})
	defer close(block)
	f := sh.bounded(&Func{Name: "read_file", Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
		<-block // a stat on a hung mount: ignores the context
		return "", nil
	}})
	start := time.Now()
	for i := 0; i < maxStuckCommands; i++ {
		if _, err := f.Run(context.Background(), json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "not responding") {
			t.Fatalf("expected a timeout error, got %v", err)
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("bounded did not give up: %s", d)
	}
	// After maxStuckCommands hangs the workspace counts as stuck.
	if out, _ := f.Run(context.Background(), json.RawMessage(`{}`)); out != stuckMessage {
		t.Fatalf("expected the stuck message, got %q", out)
	}
}

func TestBashBackgroundReportsPidAndLog(t *testing.T) {
	needBash(t)
	logDir := t.TempDir()
	t.Setenv("OPENVELO_LOG_DIR", logDir)
	sh := newShell(t)

	out, err := call(t, BashTool(sh), map[string]any{"command": "sleep 30", "background": true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "background process started via background=true") {
		t.Fatalf("expected the background notice, got: %q", out)
	}
	if !strings.Contains(out, "pid=") || !strings.Contains(out, "log=") {
		t.Fatalf("expected the pid and the log path, got: %q", out)
	}
	if !strings.Contains(out, "tail -n 50") {
		t.Fatalf("expected the tail advice, got: %q", out)
	}
	pid, log := parseLaunch(out)
	if pid <= 0 || log == "" {
		t.Fatalf("could not parse the launch info: %q", out)
	}
	if filepath.Dir(log) != logDir {
		t.Fatalf("log %q is not in %q", log, logDir)
	}
	// The background process is tracked, so it cannot outlive its deadline.
	sh.bg.mu.Lock()
	_, tracked := sh.bg.procs[pid]
	sh.bg.mu.Unlock()
	if !tracked {
		t.Fatalf("the background process %d is not tracked", pid)
	}
	killProcessTree(pid, 0)
}

func TestBashCompoundCommandRunsWriteInForeground(t *testing.T) {
	needBash(t)
	logDir := t.TempDir()
	t.Setenv("OPENVELO_LOG_DIR", logDir)
	sh := newShell(t)

	cmd := "cat > out.txt <<'EOF'\nhello\nEOF\ncargo build --release"
	out, err := call(t, BashTool(sh), map[string]any{"command": cmd})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "background process started") {
		t.Fatalf("expected the build to be backgrounded, got: %q", out)
	}
	// The write ran before the tool returned.
	got, err := os.ReadFile(filepath.Join(sh.Workdir, "out.txt"))
	if err != nil {
		t.Fatalf("the file write did not run in the foreground: %v", err)
	}
	if strings.TrimSpace(string(got)) != "hello" {
		t.Fatalf("unexpected file content: %q", got)
	}
}

func TestBackgroundDeadlineKillsTheProcess(t *testing.T) {
	needBash(t)
	logDir := t.TempDir()
	t.Setenv("OPENVELO_LOG_DIR", logDir)
	sh := newShell(t)

	out, err := call(t, BashTool(sh), map[string]any{"command": "sleep 300", "background": true})
	if err != nil {
		t.Fatal(err)
	}
	pid, log := parseLaunch(out)
	if pid <= 0 {
		t.Fatalf("could not parse the launch info: %q", out)
	}

	// Pretend the process started long ago: the janitor must stop it and
	// say so in the log.
	sh.bg.mu.Lock()
	sh.bg.procs[pid].started = time.Now().Add(-2 * sh.bg.lifetime)
	sh.bg.mu.Unlock()
	sh.bg.reap()

	deadline := time.Now().Add(5 * time.Second)
	for processAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if processAlive(pid) {
		t.Fatalf("the background process %d outlived its deadline", pid)
	}
	markup, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("no log file: %v", err)
	}
	if !strings.Contains(string(markup), "killed the background process") {
		t.Fatalf("the log does not mention the kill: %q", markup)
	}
}

func TestRunGivesUpOnAnUnkillableProcess(t *testing.T) {
	needBash(t)
	old := killGrace
	killGrace = 200 * time.Millisecond
	defer func() { killGrace = old }()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	// A process that cannot be killed: the cancel does nothing, like a
	// process stuck in uninterruptible I/O. It exits on its own a moment
	// later, so the test leaves nothing behind.
	cmd := exec.CommandContext(ctx, "/bin/bash", "-c", "sleep 1")
	cmd.Cancel = func() error { return nil }

	start := time.Now()
	err, stuck := runCommand(ctx, cmd)
	if !stuck {
		t.Fatalf("expected the unkillable process to be reported, got err=%v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("the call waited too long: %s", elapsed)
	}
}

func TestBashBackgroundUsesRunSh(t *testing.T) {
	needBash(t)
	logDir := t.TempDir()
	t.Setenv("OPENVELO_LOG_DIR", logDir)

	// The image ships run.sh; the launcher prefers it over the built-in one.
	binDir := t.TempDir()
	runSh := filepath.Join(binDir, "run.sh")
	script := `#!/usr/bin/env bash
LOG_DIR="${OPENVELO_LOG_DIR:-/work/scratch/logs}"
mkdir -p "$LOG_DIR"
setsid bash -c "trap 'echo \"[exit code: \$?]\"' EXIT; $1" </dev/null >"$LOG_DIR/fake.log" 2>&1 &
echo "launched: $* (pid=$!, log=$LOG_DIR/fake.log)"
`
	if err := os.WriteFile(runSh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	sh := newShell(t)
	out, err := call(t, BashTool(sh), map[string]any{"command": "cargo build --release"})
	if err != nil {
		t.Fatal(err)
	}
	pid, log := parseLaunch(out)
	if pid <= 0 {
		t.Fatalf("could not parse the launch info: %q", out)
	}
	if log != filepath.Join(logDir, "fake.log") {
		t.Fatalf("unexpected log path %q", log)
	}
	// The process started by run.sh is tracked too, so it cannot outlive
	// its deadline.
	sh.bg.mu.Lock()
	_, tracked := sh.bg.procs[pid]
	sh.bg.mu.Unlock()
	if !tracked {
		t.Fatalf("the background process %d is not tracked", pid)
	}
	killProcessTree(pid, 0)
}

func TestFallbackLauncherRunsTheCommand(t *testing.T) {
	needBash(t)
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "cmd.log")
	sh := newShell(t)

	// A command with quotes and a pipe: it must run as it is.
	cmd := `echo "hello world" | tr a-z A-Z`
	out, err := sh.Run(context.Background(), fallbackLauncher(cmd, logPath), backgroundLaunchTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "launched:") {
		t.Fatalf("expected the launch info, got: %q", out)
	}

	var log string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(logPath)
		if err == nil && strings.Contains(string(b), "HELLO WORLD") {
			log = string(b)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if log == "" {
		b, _ := os.ReadFile(logPath)
		t.Fatalf("the background command did not run, log: %q", b)
	}
	if !strings.Contains(log, "[exit code: 0]") {
		t.Fatalf("the exit code is missing from the log: %q", log)
	}
}

func TestStuckWorkspaceStopsTheCommands(t *testing.T) {
	needBash(t)
	sh := newShell(t)

	// Three commands in a row that could not be killed: the workspace does
	// not answer anymore, so the shell stops running commands instead of
	// burning a timeout on each of them.
	for i := 0; i < maxStuckCommands; i++ {
		sh.noteStuck()
	}
	if !sh.workspaceIsStuck() {
		t.Fatal("the shell should consider the workspace stuck")
	}
	start := time.Now()
	out, err := sh.Run(context.Background(), "echo hello", 60*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "workspace does not respond") {
		t.Fatalf("expected the stuck notice, got: %q", out)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("the call waited instead of giving up: %s", elapsed)
	}
	// A command that works resets the counter.
	sh.noteRunning()
	if sh.workspaceIsStuck() {
		t.Fatal("the shell should recover after a command that worked")
	}
}

func TestBackgroundLogNamesAreUnique(t *testing.T) {
	logDir := t.TempDir()
	t.Setenv("OPENVELO_LOG_DIR", logDir)

	first := newBackgroundLogPath("cargo build")
	if filepath.Base(first) != "cargo.log" {
		t.Fatalf("unexpected log name: %q", first)
	}
	// A second launch of the same command gets its own log file.
	if err := os.WriteFile(first, []byte("first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	second := newBackgroundLogPath("cargo build")
	if first == second {
		t.Fatalf("two background processes share the log %q", first)
	}
	if filepath.Base(second) != "cargo.2.log" {
		t.Fatalf("unexpected log name: %q", second)
	}
}

func TestLongSleep(t *testing.T) {
	cases := []struct {
		cmd  string
		secs int
	}{
		{"sleep 290; date -u", 290},
		{"sleep 5m", 300},
		{"sleep 1m 30s && ls", 90},
		{"cd /repo; docker compose start x 2>&1|tail -1; sleep 60; curl -sf localhost/healthz", 60},
		{"sleep 250; cd /repo; docker compose start cp; date -u; sleep 60; . ~/api.sh; until curl -sf $B/healthz; do sleep 2; done", 250},
		{"if true; then sleep 100; fi", 100},
		{"x=$(sleep 45; echo hi)", 45},
		{"until curl -sf x; do sleep 5; done", 0},
		{"while true; do sleep 60; curl x && break; done", 0},
		{"sleep 3; curl localhost:3000", 3},
		{`echo "sleep 100"`, 0},
		{"echo sleep 100", 0},
		{"timeout 300 sleep 100", 0},
		{"cat > f <<EOF\nsleep 100\nEOF\nls", 0},
		{"# sleep 100\nls", 0},
	}
	for _, c := range cases {
		if got := longSleep(c.cmd); got != c.secs {
			t.Errorf("longSleep(%q) = %d, want %d", c.cmd, got, c.secs)
		}
	}
}

func TestBashRefusesLongSleep(t *testing.T) {
	needBash(t)
	sh := newShell(t)
	start := time.Now()
	out, err := call(t, BashTool(sh), map[string]any{"command": "sleep 290; echo ran", "timeout_sec": 300})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "not executed") || !strings.Contains(out, "wait_until") || strings.Contains(out, "ran") {
		t.Fatalf("a long sleep must be refused: %q", out)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the refusal took %s", d)
	}
	// short sleeps and poll loops still run
	out, err = call(t, BashTool(sh), map[string]any{"command": "sleep 1; until true; do sleep 5; done; echo ran"})
	if err != nil || !strings.Contains(out, "ran") {
		t.Fatalf("short sleep: %q, %v", out, err)
	}
	// the limit can be raised
	t.Setenv(maxSleepEnv, "0")
	if r := sleepRefusal("sleep 290"); r != "" {
		t.Fatalf("no limit: %q", r)
	}
}

func TestWaitUntilReturnsWhenTheConditionHolds(t *testing.T) {
	needBash(t)
	sh := newShell(t)
	flag := filepath.Join(t.TempDir(), "ready")
	go func() {
		time.Sleep(1500 * time.Millisecond)
		_ = os.WriteFile(flag, []byte("up\n"), 0o644)
	}()
	start := time.Now()
	out, err := call(t, WaitUntilTool(sh), map[string]any{"command": "cat " + flag, "interval_sec": 1, "timeout_sec": 60})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "condition met") || !strings.Contains(out, "up") {
		t.Fatalf("unexpected result: %q", out)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("wait_until took %s for a 1.5s condition", d)
	}
}

func TestWaitUntilTimesOut(t *testing.T) {
	needBash(t)
	sh := newShell(t)
	out, err := call(t, WaitUntilTool(sh), map[string]any{"command": "echo nope; exit 7", "interval_sec": 1, "timeout_sec": 2})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "condition not met") || !strings.Contains(out, "exit code 7") || !strings.Contains(out, "nope") {
		t.Fatalf("unexpected result: %q", out)
	}
}

func TestWaitUntilCancel(t *testing.T) {
	needBash(t)
	sh := newShell(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	_, err := WaitUntilTool(sh).Run(ctx, []byte(`{"command":"false","interval_sec":30,"timeout_sec":300}`))
	if err == nil {
		t.Fatal("want an error after cancellation")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("cancellation took %s", d)
	}
}

func TestWaitUntilRefusesLongSleep(t *testing.T) {
	sh := newShell(t)
	out, err := call(t, WaitUntilTool(sh), map[string]any{"command": "sleep 200; true"})
	if err != nil || !strings.Contains(out, "not executed") {
		t.Fatalf("%q, %v", out, err)
	}
}
