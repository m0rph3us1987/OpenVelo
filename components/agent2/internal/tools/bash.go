package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const cwdMarker = "__AGENT_CWD_7f3a__"

// Shell holds state shared by the native tools: the persistent working
// directory that `cd` in bash_execute updates, and the background
// processes it started.
type Shell struct {
	Workdir string
	mu      sync.Mutex
	cwd     string
	stuck   int // consecutive commands that could not be killed
	bg      *backgroundRegistry
}

func NewShell(workdir string) *Shell {
	_ = os.MkdirAll(workdir, 0o755)
	return &Shell{Workdir: workdir, cwd: workdir, bg: newBackgroundRegistry()}
}

// maxStuckCommands is how many commands in a row may hang in
// uninterruptible I/O before the shell gives up on the workspace.
const maxStuckCommands = 3

// stuckMessage is returned when the workspace does not answer anymore.
const stuckMessage = "[the workspace does not respond: the last commands are stuck in uninterruptible I/O, " +
	"so the filesystem this job works on is probably hung. Further commands will not run until it recovers.]"

// Cwd returns the current working directory.
func (s *Shell) Cwd() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cwd
}

func (s *Shell) setCwd(d string) {
	s.mu.Lock()
	s.cwd = d
	s.mu.Unlock()
}

// Resolve makes p absolute relative to the current working directory.
func (s *Shell) Resolve(p string) string {
	if p == "" {
		return s.Cwd()
	}
	if strings.HasPrefix(p, "~/") || p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.Cwd(), p)
	}
	return filepath.Clean(p)
}

var backgroundPatterns = []*regexp.Regexp{
	// Server / daemon / watch processes
	regexp.MustCompile(`(?:^|\s|&&|;)(?:npm|npx|yarn|pnpm)\s+(?:run\s+)?(?:dev|start|serve|preview)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)(?:node|tsx|ts-node)\s+\S*(?:server|app|main)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)(?:python3?|pypy3?)\s+.*\b(?:runserver|serve)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)(?:python3?|pypy3?)\s+-m\s+(?:http\.server|flask\s+run)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)(?:uvicorn|gunicorn|flask\s+run|django-admin\s+runserver)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)(?:cargo\s+run|dotnet\s+run)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)(?:rails|ruby)\s+.*\bserver\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)(?:nginx|apache2?|httpd|caddy|redis-server|mongod)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)(?:nc|socat|ncat)\s+.*-l`),
	regexp.MustCompile(`(?:^|\s)(?:--watchAll|--watch|-w)(?:\s|$)`),
	// Build / packaging / compilation commands
	regexp.MustCompile(`(?:^|\s|&&|;)(?:npm|pnpm|yarn)\s+.*?\b(?:ci|install|run\s+build|build)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)cargo\s+(?:build|check|test|clippy)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)dotnet\s+(?:build|test|publish)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)(?:mvn|gradle|gradlew)\s+(?:compile|package|build|test)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)go\s+(?:build|test)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)(?:make|ninja)\b`),
	regexp.MustCompile(`(?:^|\s|&&|;)cmake\s+--build\b`),
}

func isBackgroundTarget(cmd string) bool {
	for _, p := range backgroundPatterns {
		if p.MatchString(cmd) {
			return true
		}
	}
	return false
}

func alreadyBackgrounded(cmd string) bool {
	return backgroundedRe.MatchString(cmd)
}

// backgroundedRe matches a command that already launches its process
// detached (run.sh / start.sh, absolute or relative).
var backgroundedRe = regexp.MustCompile(`(?:^|[\s;&|])(?:/app/mcp/|/usr/local/bin/)?(?:run|start)\.sh\b`)

// backgroundLauncher returns the script that starts cmd detached and the
// log file it writes to (empty when the launcher picks the name itself).
func backgroundLauncher(cmd string) (script, logPath string) {
	for _, launcher := range []string{"run.sh", "/app/mcp/run.sh", "/usr/local/bin/run.sh"} {
		if launcher == "run.sh" {
			if _, err := exec.LookPath("run.sh"); err != nil {
				continue
			}
		} else if _, err := os.Stat(launcher); err != nil {
			continue
		}
		return launcher + " " + shellQuote(cmd), ""
	}
	// Fallback detachment for environments without run.sh (e.g. host or
	// test runner).
	logPath = newBackgroundLogPath(cmd)
	return fallbackLauncher(cmd, logPath), logPath
}

// fallbackLauncher is the script that starts cmd detached when run.sh is
// not available. The command is passed as an argument and evaluated by the
// detached shell, so quotes and expansions survive.
func fallbackLauncher(cmd, logPath string) string {
	inner := `trap 'echo "[exit code: $?]"' EXIT; eval "$1"`
	return fmt.Sprintf(`if [ -f /etc/profile.d/openvelo-tester.sh ]; then . /etc/profile.d/openvelo-tester.sh; fi
_log=%s
setsid bash -c %s _ %s </dev/null >"$_log" 2>&1 &
_pid=$!
disown "$_pid" 2>/dev/null || true
printf 'launched: %%s (pid=%%s, log=%%s)\n' %s "$_pid" "$_log"
`, shellQuote(logPath), shellQuote(inner), shellQuote(cmd), shellQuote(cmd))
}

// launch starts cmd in the background and tracks it, so it cannot outlive
// its deadline.
func (s *Shell) launch(ctx context.Context, cmd string) (out string, pid int, log string, err error) {
	script, logPath := backgroundLauncher(cmd)
	out, err = s.Run(ctx, script, backgroundLaunchTimeout)
	if err != nil {
		return out, 0, "", err
	}
	pid, log = parseLaunch(out)
	if log == "" {
		log = logPath
	}
	s.track(pid, log, cmd)
	return out, pid, log, nil
}

// track registers a launched process so the janitor can stop it when it
// outlives its deadline.
func (s *Shell) track(pid int, log, cmd string) {
	if pid <= 0 {
		return
	}
	s.bg.register(&backgroundProc{pid: pid, log: log, cmd: cmd, started: time.Now()})
}

// BashTool returns the bash_execute tool.
func BashTool(sh *Shell) Tool {
	return &Func{
		Name: "bash_execute",
		Description: "Execute a bash command as root inside the container. The working directory persists between calls " +
			"(a `cd` carries over). Returns combined stdout/stderr (long output is truncated to the first 30 and last 70 lines) " +
			"and the exit code. Commands are non-interactive (stdin is /dev/null): use -y/--yes flags. " +
			"Building stuff (npm run build, npm ci, cargo build, etc.) and server processes (npm run dev, cargo run, servers, etc.) " +
			"are automatically executed in the background via run.sh so your session does not block, or pass background: true. " +
			"The result then carries the pid and the log path: wait for the process with `process_wait` (pid), which returns as soon " +
			"as it exits with its exit code and the end of its log. Never poll with `sleep N; tail <log>` and never `cat <log>` (it " +
			"blocks until the process exits). Terminate background processes with `stop.sh <pattern|pid>`. A background process " +
			"that is still running after 30 minutes is killed automatically. A command with a fixed `sleep` longer than 30s is not " +
			"executed: wait for a condition (a service is healthy, a run/record exists) with `wait_until`, which returns as soon as " +
			"its check succeeds.",
		Schema: `{"type":"object","properties":{
"command":{"type":"string","description":"The bash command(s) to execute."},
"timeout_sec":{"type":"integer","description":"Timeout in seconds (default 60, max 300)."},
"background":{"type":"boolean","description":"Run the command in the background detached via run.sh and return immediately with the PID and log path. Always use this for building stuff (cargo build, npm run build, npm ci) and server processes."}
},"required":["command"]}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct {
				Command    string `json:"command"`
				TimeoutSec int    `json:"timeout_sec"`
				Background *bool  `json:"background"`
			}
			if err := decode(raw, &a); err != nil {
				return "", err
			}
			command := strings.TrimSpace(a.Command)
			if command == "" {
				return "", errors.New("command is empty")
			}
			timeout := time.Duration(clampInt(a.TimeoutSec, 60, 1, 300)) * time.Second

			shouldBackground := false
			if a.Background != nil {
				shouldBackground = *a.Background
			} else {
				shouldBackground = isBackgroundTarget(command)
			}
			if !shouldBackground {
				if rest, secs, ok := sleepThenPoll(command); ok {
					if note := sh.waitInsteadOfSleep(ctx, secs); note != "" {
						if refusal := sleepRefusal(rest); refusal != "" {
							return note + "\n" + refusal, nil
						}
						out, err := sh.Run(ctx, rest, timeout)
						return note + "\n" + out, err
					}
				}
				if refusal := sleepRefusal(command); refusal != "" {
					return refusal, nil
				}
				return sh.Run(ctx, command, timeout)
			}
			if alreadyBackgrounded(command) {
				if refusal := sleepRefusal(command); refusal != "" {
					return refusal, nil
				}
				// The command already detaches itself: run it as it is, but
				// keep track of the process it started.
				out, err := sh.Run(ctx, command, timeout)
				if err != nil {
					return out, err
				}
				pid, log := parseLaunch(out)
				sh.track(pid, log, command)
				return out, nil
			}

			// A compound command (a file write followed by a build) is
			// split: the plain part runs now, so the agent sees its
			// result, and only the build goes to the background.
			// The prefix output is kept for the result. A failing prefix
			// chained with && keeps the build from starting, as in bash.
			prefixOut := ""
			if prefix, bg, needOK, ok := splitBackgroundCommand(command); ok {
				if refusal := sleepRefusal(prefix); refusal != "" {
					return refusal, nil
				}
				out, err := sh.Run(ctx, prefix, timeout)
				if err != nil {
					return out, err
				}
				if needOK && exitCodeOf(out) != 0 {
					return out + "\n[the background command was not started: the command before && failed]", nil
				}
				prefixOut = out + "\n"
				command = bg
			}

			out, pid, log, err := sh.launch(ctx, command)
			if err != nil {
				return prefixOut + out, err
			}
			notice := "[background process started: build/server process detected]\n"
			if a.Background != nil && *a.Background {
				notice = "[background process started via background=true]\n"
			}
			advice := "\nThe process is running in the background so your session does not block.\n"
			if pid > 0 {
				advice += fmt.Sprintf("- Wait for it with process_wait (pid %d): it returns as soon as the process exits, with the exit code and the end of the log. Do not poll with `sleep`.\n", pid)
				advice += fmt.Sprintf("- Stop it with `stop.sh %d`.\n", pid)
			}
			if log != "" {
				advice += fmt.Sprintf("- Peek at its progress with `tail -n 50 %s`. Never `cat %s`: that blocks until the process exits.\n", log, log)
				advice += "- When it finishes, its exit code is the last line of the log ([exit code: N]).\n"
			}
			advice += fmt.Sprintf("- A process that is still running after %s is killed automatically.\n", sh.bg.lifetime)
			return prefixOut + notice + strings.TrimSpace(out) + "\n" + advice, nil
		},
	}
}

// runExitCodeRe finds the exit code Run reports.
var runExitCodeRe = regexp.MustCompile(`\[exit code: (-?\d+)\]`)

// exitCodeOf returns the exit code at the end of a Run result (-1 if none).
func exitCodeOf(out string) int {
	m := runExitCodeRe.FindAllStringSubmatch(out, -1)
	if m == nil {
		return -1
	}
	code, err := strconv.Atoi(m[len(m)-1][1])
	if err != nil {
		return -1
	}
	return code
}

// sleepPollRe matches a command that starts with a long sleep (after
// optional `cd`s): the agent waiting for a background build by polling.
var sleepPollRe = regexp.MustCompile(`^\s*((?:cd\s+[^;&|\n]+?\s*(?:;|&&)\s*)*)sleep\s+(\d+)s?\s*(?:;|&&|\n)\s*`)

// minPollSleep is the shortest sleep treated as polling; shorter ones
// (waiting for a server to come up) run as they are.
const minPollSleep = 10

// sleepThenPoll recognises `[cd X;] sleep N; <rest>` and returns the command
// without the sleep.
func sleepThenPoll(cmd string) (rest string, secs int, ok bool) {
	m := sleepPollRe.FindStringSubmatch(cmd)
	if m == nil {
		return "", 0, false
	}
	secs, err := strconv.Atoi(m[2])
	if err != nil || secs < minPollSleep {
		return "", 0, false
	}
	rest = m[1] + cmd[len(m[0]):]
	if strings.TrimSpace(rest) == "" {
		rest = ":"
	}
	return rest, secs, true
}

// waitInsteadOfSleep replaces a polling sleep: when background processes
// are running it waits for them to finish, but no longer than secs, and
// returns a note for the agent. It returns "" when nothing is running (the
// sleep then runs as it is).
func (s *Shell) waitInsteadOfSleep(ctx context.Context, secs int) string {
	procs := s.bg.running()
	if len(procs) == 0 {
		return ""
	}
	start := time.Now()
	all := waitProcs(ctx, procs, time.Duration(secs)*time.Second)
	waited := time.Since(start).Round(time.Second)
	pids := make([]string, len(procs))
	for i, p := range procs {
		pids[i] = strconv.Itoa(p.pid)
	}
	state := "still running"
	if all {
		state = "finished"
	}
	return fmt.Sprintf("[sleep %d replaced: waited %s for background process %s (%s). Use process_wait instead of sleep.]",
		secs, waited, strings.Join(pids, ", "), state)
}

// maxSleepEnv sets the longest fixed sleep bash_execute runs (seconds, 0 =
// no limit).
const maxSleepEnv = "AGENT_MAX_SLEEP_SECONDS"

const defaultMaxSleep = 30

// maxSleep returns the longest fixed sleep allowed (0 = no limit).
func maxSleep() int {
	v := strings.TrimSpace(os.Getenv(maxSleepEnv))
	if v == "" {
		return defaultMaxSleep
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return secs
	}
	return defaultMaxSleep
}

// sleepArgRe matches one argument of sleep: a number with an optional unit.
var sleepArgRe = regexp.MustCompile(`^(\d+(?:\.\d+)?)([smhd]?)$`)

// longSleep finds the longest `sleep` a command runs as a command of its
// own (not quoted, not an argument), outside a loop body: a `sleep 5` in an
// `until <check>; do ...; done` poll loop is fine, a `sleep 290` in front of
// a check is not. It returns the duration in seconds.
func longSleep(cmd string) (secs int) {
	word := func(i int) string {
		j := i
		for j < len(cmd) && !isShellSpace(cmd[j]) && !strings.ContainsRune(";&|()<>'\"`", rune(cmd[j])) {
			j++
		}
		return cmd[i:j]
	}
	// args returns the arguments after the word ending at i, up to the
	// end of the simple command.
	args := func(i int) []string {
		var out []string
		for i < len(cmd) {
			for i < len(cmd) && (cmd[i] == ' ' || cmd[i] == '\t') {
				i++
			}
			w := word(i)
			if w == "" {
				break
			}
			out = append(out, w)
			i += len(w)
		}
		return out
	}
	cmdPos := true // the next word is a command name
	loops := 0     // depth of do ... done
	for i := 0; i < len(cmd); {
		c := cmd[i]
		switch {
		case c == '\\':
			i += 2
			cmdPos = false
			continue
		case c == '\'' || c == '"':
			i = skipQuoted(cmd, i, c)
			cmdPos = false
			continue
		case c == '#' && (i == 0 || isShellSpace(cmd[i-1]) || cmd[i-1] == ';'):
			i = skipToEOL(cmd, i)
			continue
		case c == '<' && strings.HasPrefix(cmd[i:], "<<") && !strings.HasPrefix(cmd[i:], "<<<"):
			i = skipHeredoc(cmd, i)
			cmdPos = true
			continue
		case c == ' ' || c == '\t' || c == '\r':
			i++
			continue
		case c == '\n' || c == ';' || c == '&' || c == '|' || c == '(' || c == ')' || c == '`':
			cmdPos = true
			i++
			continue
		}
		w := word(i)
		if w == "" {
			i++
			cmdPos = false
			continue
		}
		if cmdPos {
			switch w {
			case "do":
				loops++
			case "done":
				if loops > 0 {
					loops--
				}
			case "sleep":
				if loops == 0 {
					if n := sleepSeconds(args(i + len(w))); n > secs {
						secs = n
					}
				}
			}
		}
		i += len(w)
		switch w {
		case "then", "do", "else", "elif", "if", "while", "until", "!", "{", "time":
			cmdPos = true
		default:
			cmdPos = false
		}
	}
	return secs
}

// sleepSeconds adds up sleep's arguments (`sleep 1m 30s`).
func sleepSeconds(args []string) int {
	total := 0.0
	for _, a := range args {
		m := sleepArgRe.FindStringSubmatch(a)
		if m == nil {
			break
		}
		n, _ := strconv.ParseFloat(m[1], 64)
		switch m[2] {
		case "m":
			n *= 60
		case "h":
			n *= 3600
		case "d":
			n *= 86400
		}
		total += n
	}
	return int(total)
}

// sleepRefusal returns why a command with a long fixed sleep is not run,
// or "" when the command may run.
func sleepRefusal(cmd string) string {
	limit := maxSleep()
	if limit <= 0 {
		return ""
	}
	secs := longSleep(cmd)
	if secs <= limit {
		return ""
	}
	return fmt.Sprintf("[not executed: sleep %d is longer than the %ds limit. Fixed sleeps waste time: the thing you wait for is usually "+
		"ready long before the sleep ends. Wait for a condition with wait_until (command: a check that succeeds once it is ready, "+
		"e.g. `curl -sf $URL/healthz`, or a query that finds the expected run/record), or for a background process with "+
		"process_wait (pid). For a time-triggered feature (a schedule, an interval, a cron), set the shortest interval in its "+
		"configuration or trigger the action directly instead of waiting for the clock.]", secs, limit)
}

// killGrace is how long a killed command may take to disappear before the
// call gives up waiting for it.
var killGrace = 3 * time.Second

// Run executes command in bash with a timeout, tracking directory changes.
//
// The call always returns within the timeout, even when the command cannot
// be killed: a process that is stuck in uninterruptible I/O (on a hung
// filesystem, for example) ignores SIGKILL, and waiting for it would block
// the agent for good.
func (s *Shell) Run(ctx context.Context, command string, timeout time.Duration) (string, error) {
	if s.workspaceIsStuck() {
		return stuckMessage, nil
	}
	// Nothing here may touch the workspace before the timeout runs: a stat
	// on a hung filesystem blocks the agent process itself, for good. The
	// script changes to the working directory (falling back to Workdir), so
	// that happens under the timeout, and bash starts in the temp dir.
	cwd := s.Cwd()
	script := fmt.Sprintf("cd %s 2>/dev/null || cd %s\n%s\n__agent_ec=$?\nprintf '\\n%s%%s\\n' \"$(pwd)\"\nexit $__agent_ec\n",
		shellQuote(cwd), shellQuote(s.Workdir), command, cwdMarker)

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "/bin/bash", "-c", script)
	cmd.Dir = os.TempDir()
	cmd.Env = append(os.Environ(),
		"DEBIAN_FRONTEND=noninteractive", "PAGER=cat", "GIT_PAGER=cat", "GIT_TERMINAL_PROMPT=0", "TERM=dumb")
	buf := newHeadTail(512*1024, 512*1024)
	cmd.Stdout = buf
	cmd.Stderr = buf
	cmd.Stdin = nil
	setProcessGroup(cmd)
	cmd.WaitDelay = 2 * time.Second // don't hang on background children holding the pipes

	start := time.Now()
	err, stuck := runCommand(runCtx, cmd)
	elapsed := time.Since(start)

	out := buf.String()
	if i := strings.LastIndex(out, cwdMarker); i >= 0 {
		newCwd := strings.TrimSpace(out[i+len(cwdMarker):])
		if nl := strings.IndexByte(newCwd, '\n'); nl >= 0 {
			newCwd = newCwd[:nl]
		}
		if newCwd != "" {
			s.setCwd(newCwd)
		}
		out = strings.TrimRight(out[:i], "\n")
	}

	exitCode := 0
	var status []string
	var ee *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return out + "\n[cancelled by user]", ctx.Err()
	case stuck:
		// The process ignored the kill: it is blocked in uninterruptible
		// I/O, so the workspace it works in does not answer.
		s.noteStuck()
		status = append(status, fmt.Sprintf("[timed out after %s; the process could not be killed: it is stuck in uninterruptible I/O, so the workspace filesystem is probably not responding]", timeout))
		exitCode = -1
	case err != nil && runCtx.Err() == context.DeadlineExceeded:
		status = append(status, fmt.Sprintf("[timed out after %s; process killed]", timeout))
		exitCode = -1
	case errors.As(err, &ee):
		exitCode = ee.ExitCode()
	case errors.Is(err, exec.ErrWaitDelay):
		// command finished; a background child kept stdout open
	case err != nil:
		return out, err
	}
	if !stuck {
		s.noteRunning()
	}
	status = append(status, fmt.Sprintf("[exit code: %d]", exitCode))
	if elapsed > 10*time.Second {
		status = append(status, fmt.Sprintf("[duration: %s]", elapsed.Round(time.Second)))
	}
	if nc := s.Cwd(); nc != cwd {
		status = append(status, "[cwd: "+nc+"]")
	}
	if out != "" {
		out += "\n"
	}
	return out + strings.Join(status, " "), nil
}

// workspaceIsStuck reports whether too many commands in a row hung in
// uninterruptible I/O: the workspace does not answer anymore.
func (s *Shell) workspaceIsStuck() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stuck >= maxStuckCommands
}

// noteStuck records a command that could not be killed.
func (s *Shell) noteStuck() {
	s.mu.Lock()
	s.stuck++
	s.mu.Unlock()
}

// noteRunning resets the stuck counter after a command that worked.
func (s *Shell) noteRunning() {
	s.mu.Lock()
	s.stuck = 0
	s.mu.Unlock()
}

// runCommand runs cmd and waits for it, but never longer than the context
// allows. When the context ends the process is killed; if it still does not
// die (uninterruptible I/O) the wait is given up after a short grace
// period, so a stuck command cannot block the agent forever. The second
// return value reports that case.
func runCommand(runCtx context.Context, cmd *exec.Cmd) (error, bool) {
	done := make(chan error, 1)
	go func() { done <- cmd.Run() }()

	select {
	case err := <-done:
		return err, false
	case <-runCtx.Done():
	}
	// The context is done: the process has been asked to die. Wait a
	// moment for it, then stop waiting.
	select {
	case err := <-done:
		return err, false
	case <-time.After(killGrace):
		return nil, true
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func clampInt(v, def, lo, hi int) int {
	if v == 0 {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// headTail is a bounded writer keeping the first head bytes and the last
// tail bytes of a stream, so runaway output can't exhaust memory.
type headTail struct {
	mu      sync.Mutex
	head    []byte
	tail    []byte
	headCap int
	tailCap int
	dropped int
}

func newHeadTail(h, t int) *headTail { return &headTail{headCap: h, tailCap: t} }

func (b *headTail) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if room := b.headCap - len(b.head); room > 0 {
		k := min(room, len(p))
		b.head = append(b.head, p[:k]...)
		p = p[k:]
	}
	if len(p) == 0 {
		return n, nil
	}
	b.tail = append(b.tail, p...)
	if over := len(b.tail) - b.tailCap; over > 0 {
		b.dropped += over
		b.tail = append(b.tail[:0], b.tail[over:]...)
	}
	return n, nil
}

func (b *headTail) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dropped == 0 {
		return string(b.head) + string(b.tail)
	}
	var sb bytes.Buffer
	sb.Write(b.head)
	fmt.Fprintf(&sb, "\n... [%d bytes of output dropped] ...\n", b.dropped)
	sb.Write(b.tail)
	return sb.String()
}
