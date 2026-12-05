package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Background processes (builds, dev servers) are started detached so the
// agent's tool call returns immediately. This file keeps track of them:
// every launch gets a log file, a pid and a deadline. A process that
// outlives its deadline is killed and its log says so, so the agent waits
// for a build that can finish instead of waiting forever.

const (
	// backgroundLifetimeEnv overrides how long a background process may run.
	backgroundLifetimeEnv = "AGENT_BG_MAX_SECONDS"
	// defaultBackgroundLifetime is the deadline of a background process.
	// Long enough for a real build, short enough to break a stuck one.
	defaultBackgroundLifetime = 30 * time.Minute
	// backgroundCheckInterval is how often the janitor looks at the running
	// background processes.
	backgroundCheckInterval = 15 * time.Second
	// backgroundKillGrace is the delay between SIGTERM and SIGKILL.
	backgroundKillGrace = 3 * time.Second
	// defaultBackgroundLogDir is where the log files are written.
	defaultBackgroundLogDir = "/work/scratch/logs"
	// fallbackBackgroundLogDir is used when the log dir cannot be created.
	fallbackBackgroundLogDir = "/tmp/openvelo-logs"
	// backgroundLaunchTimeout bounds the launcher itself (it returns at once).
	backgroundLaunchTimeout = 15 * time.Second
)

// backgroundProc is one launched background process.
type backgroundProc struct {
	pid     int
	log     string
	cmd     string
	started time.Time
}

// backgroundRegistry tracks the background processes of one agent.
type backgroundRegistry struct {
	mu       sync.Mutex
	procs    map[int]*backgroundProc
	finished map[int]*backgroundProc // exited processes, so process_wait still finds their log
	lifetime time.Duration
	stop     chan struct{}
	stopOnce sync.Once
}

func newBackgroundRegistry() *backgroundRegistry {
	r := &backgroundRegistry{
		procs:    map[int]*backgroundProc{},
		finished: map[int]*backgroundProc{},
		lifetime: backgroundLifetime(),
		stop:     make(chan struct{}),
	}
	go r.janitor()
	return r
}

// backgroundLifetime is the deadline of a background process: the agent
// never waits longer than that for a build that does not finish.
func backgroundLifetime() time.Duration {
	v := strings.TrimSpace(os.Getenv(backgroundLifetimeEnv))
	if v == "" {
		return defaultBackgroundLifetime
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	return defaultBackgroundLifetime
}

// register starts tracking a launched process.
func (r *backgroundRegistry) register(p *backgroundProc) {
	if p == nil || p.pid <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.procs[p.pid] = p
}

// janitor kills the processes that outlived their deadline and forgets the
// ones that already exited.
func (r *backgroundRegistry) janitor() {
	t := time.NewTicker(backgroundCheckInterval)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-t.C:
			r.reap()
		}
	}
}

// reap kills the overdue processes and drops the finished ones.
func (r *backgroundRegistry) reap() {
	r.mu.Lock()
	var overdue []*backgroundProc
	for pid, p := range r.procs {
		switch {
		case !processAlive(pid):
			r.retire(p)
		case time.Since(p.started) > r.lifetime:
			overdue = append(overdue, p)
			r.retire(p)
		}
	}
	r.mu.Unlock()

	for _, p := range overdue {
		killProcessTree(p.pid, backgroundKillGrace)
		// Wait for the process to be gone before writing the marker: the
		// exit trap of the process writes to the same log and would
		// overwrite it.
		waitExit(p.pid, backgroundKillGrace)
		markLog(p.log, fmt.Sprintf("[openvelo] killed the background process after %s: it did not finish in time",
			r.lifetime.Round(time.Second)))
	}
}

// maxFinished bounds how many exited processes the registry remembers.
const maxFinished = 100

// retire moves a process to the finished set. The caller holds r.mu.
func (r *backgroundRegistry) retire(p *backgroundProc) {
	delete(r.procs, p.pid)
	if len(r.finished) >= maxFinished {
		r.finished = map[int]*backgroundProc{}
	}
	r.finished[p.pid] = p
}

// lookup returns the tracked process with this pid, running or finished.
func (r *backgroundRegistry) lookup(pid int) *backgroundProc {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.procs[pid]; p != nil {
		return p
	}
	return r.finished[pid]
}

// running returns the tracked processes that are still running.
func (r *backgroundRegistry) running() []*backgroundProc {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*backgroundProc
	for pid, p := range r.procs {
		if processAlive(pid) {
			out = append(out, p)
		}
	}
	return out
}

// waitExit waits up to d for a process to disappear.
func waitExit(pid int, d time.Duration) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// backgroundLogDir is the directory the log files are written to.
func backgroundLogDir() string {
	dir := strings.TrimSpace(os.Getenv("OPENVELO_LOG_DIR"))
	if dir == "" {
		dir = defaultBackgroundLogDir
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		dir = fallbackBackgroundLogDir
		_ = os.MkdirAll(dir, 0o755)
	}
	return dir
}

// newBackgroundLogPath returns the log file path of a background command.
// Every launch gets its own file: two runs of the same command must not
// overwrite each other's output.
func newBackgroundLogPath(cmd string) string {
	base := logBaseName(cmd)
	dir := backgroundLogDir()
	path := filepath.Join(dir, base+".log")
	if _, err := os.Stat(path); err != nil {
		return path
	}
	for n := 2; n < 1000; n++ {
		p := filepath.Join(dir, fmt.Sprintf("%s.%d.log", base, n))
		if _, err := os.Stat(p); err != nil {
			return p
		}
	}
	return path
}

// logBaseName derives the log file name from a command: the program it
// runs, without a directory and without characters that are awkward in a
// file name. Only the first lines that carry a program count: a multi-line
// command (a heredoc, for example) must not produce a name built from the
// first word of every line.
func logBaseName(cmd string) string {
	line := firstProgramLine(cmd)
	rest, dir := stripLeadingCD(line)
	prog := commandProgram(rest)
	if prog == "" && dir != "" {
		prog = dir
	}
	base := sanitizeFileName(filepath.Base(prog))
	if base == "" {
		return "app"
	}
	return base
}

// bareCDRe matches a line that only changes the directory.
var bareCDRe = regexp.MustCompile(`^\s*cd\s+(\S+)\s*$`)

// firstProgramLine returns the first line of a command that runs something.
// The lines that only change the directory are skipped.
func firstProgramLine(cmd string) string {
	for _, line := range strings.Split(cmd, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if bareCDRe.MatchString(line) {
			continue
		}
		return line
	}
	return ""
}

// wrapperRe matches the commands that only prefix the real program.
var wrapperRe = regexp.MustCompile(`^(timeout|env|nice|nohup|stdbuf|command|exec|setsid|time)$`)

// durationRe matches the duration argument of `timeout`.
var durationRe = regexp.MustCompile(`^[0-9]+[smhd]?$`)

// commandProgram returns the program a command line runs: its first word,
// skipping the wrappers that only prefix it ("timeout 290 cargo build" runs
// cargo) and their arguments.
func commandProgram(line string) string {
	fields := strings.Fields(line)
	for i := 0; i < len(fields); i++ {
		w := fields[i]
		if wrapperRe.MatchString(w) {
			if w == "timeout" && i+1 < len(fields) && durationRe.MatchString(fields[i+1]) {
				i++
				continue
			}
			// the options of the wrapper ("nice -n 10")
			for i+1 < len(fields) && strings.HasPrefix(fields[i+1], "-") {
				i++
				if (fields[i] == "-n" || fields[i] == "--adjustment") && i+1 < len(fields) {
					i++
				}
			}
			continue
		}
		if strings.Contains(w, "=") && !strings.Contains(w, "/") {
			continue // an assignment, not the program
		}
		return w
	}
	return ""
}

// firstLine returns the first line of a command.
func firstLine(cmd string) string {
	if i := strings.IndexByte(cmd, '\n'); i >= 0 {
		return cmd[:i]
	}
	return cmd
}

var leadingCDRe = regexp.MustCompile(`^\s*cd\s+(\S+)\s*(?:&&|;)\s*`)

// stripLeadingCD removes a leading `cd <dir> &&` (or `;`) from a command
// and returns the rest plus the directory the command changed to.
func stripLeadingCD(line string) (rest, dir string) {
	m := leadingCDRe.FindStringSubmatch(line)
	if m == nil {
		return line, ""
	}
	return strings.TrimSpace(line[len(m[0]):]), m[1]
}

// firstWord returns the first whitespace separated word of a string.
func firstWord(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i]
	}
	return s
}

// sanitizeFileName keeps the characters that are safe in a log file name.
func sanitizeFileName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '.' || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := strings.TrimLeft(b.String(), ".")
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}

var launchRe = regexp.MustCompile(`\(pid=(\d+),\s*log=([^)]+)\)`)

// parseLaunch extracts the pid and the log path from the output of a
// launcher (run.sh and the built-in launcher both print them).
func parseLaunch(out string) (pid int, log string) {
	m := launchRe.FindStringSubmatch(out)
	if m == nil {
		return 0, ""
	}
	pid, _ = strconv.Atoi(m[1])
	return pid, strings.TrimSpace(m[2])
}

// markLog appends a line to a background log file (best effort).
func markLog(path, line string) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

// waitPoll is how often a wait checks whether a background process is done.
var waitPoll = time.Second

// exitCodeRe matches the line the launchers append when the process exits.
var exitCodeRe = regexp.MustCompile(`\[exit code: (-?\d+)\]`)

// procFinished reports whether a background process is done, and its exit
// code when the log says so (-1 when unknown, e.g. killed by the janitor).
func procFinished(p *backgroundProc) (done bool, code int) {
	tail := readTail(p.log, 4096)
	if m := exitCodeRe.FindAllStringSubmatch(tail, -1); m != nil {
		code, _ = strconv.Atoi(m[len(m)-1][1])
		return true, code
	}
	if strings.Contains(tail, "[openvelo] killed the background process") {
		return true, -1
	}
	if !processAlive(p.pid) {
		// gone without an exit line: give the exit trap a moment to write
		time.Sleep(200 * time.Millisecond)
		if m := exitCodeRe.FindAllStringSubmatch(readTail(p.log, 4096), -1); m != nil {
			code, _ = strconv.Atoi(m[len(m)-1][1])
			return true, code
		}
		return true, -1
	}
	return false, 0
}

// waitProcs waits until every process is done, ctx ends or d passed. It
// returns whether they all finished.
func waitProcs(ctx context.Context, procs []*backgroundProc, d time.Duration) bool {
	deadline := time.NewTimer(d)
	defer deadline.Stop()
	tick := time.NewTicker(waitPoll)
	defer tick.Stop()
	for {
		all := true
		for _, p := range procs {
			if done, _ := procFinished(p); !done {
				all = false
				break
			}
		}
		if all {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return false
		case <-tick.C:
		}
	}
}

// readTail returns the last n bytes of a file (best effort).
func readTail(path string, n int64) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > n {
		_, _ = f.Seek(-n, io.SeekEnd)
	}
	b, _ := io.ReadAll(io.LimitReader(f, n))
	return string(b)
}

// lastLines returns the last n lines of s.
func lastLines(s string, n int) string {
	s = strings.TrimRight(s, "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// ProcessWaitTool returns the process_wait tool: it blocks until a
// background process started by bash_execute exits (or the timeout ends) and
// returns its exit code and the end of its log, so the agent never has to
// poll with `sleep N; tail <log>`.
func ProcessWaitTool(sh *Shell) Tool {
	return &Func{
		Name: "process_wait",
		Description: "Wait for a background process started by bash_execute (a build, a test run) to finish. Returns as soon as " +
			"it exits, with its exit code and the last lines of its log, or when timeout_sec passes (then it is still running: " +
			"call process_wait again or stop it with `stop.sh <pid>`). Use this instead of `sleep N; tail <log>`.",
		Schema: `{"type":"object","properties":{
"pid":{"type":"integer","description":"The pid bash_execute reported for the background process."},
"timeout_sec":{"type":"integer","description":"How long to wait at most (default 240, max 300)."},
"lines":{"type":"integer","description":"How many lines of the log to return (default 60, max 300)."}
},"required":["pid"]}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct {
				Pid        int `json:"pid"`
				TimeoutSec int `json:"timeout_sec"`
				Lines      int `json:"lines"`
			}
			if err := decode(raw, &a); err != nil {
				return "", err
			}
			if a.Pid <= 0 {
				return "", errors.New("pid is required")
			}
			timeout := time.Duration(clampInt(a.TimeoutSec, 240, 1, 300)) * time.Second
			lines := clampInt(a.Lines, 60, 1, 300)
			p := sh.bg.lookup(a.Pid)
			if p == nil {
				if !processAlive(a.Pid) {
					return "", fmt.Errorf("no background process with pid %d is known and none is running; bash_execute prints the pid when it starts one", a.Pid)
				}
				p = &backgroundProc{pid: a.Pid} // started some other way: no log to read
			}
			start := time.Now()
			finished := waitProcs(ctx, []*backgroundProc{p}, timeout)
			if ctx.Err() != nil {
				return "[cancelled by user]", ctx.Err()
			}
			waited := time.Since(start).Round(time.Second)
			var head string
			if finished {
				_, code := procFinished(p)
				head = fmt.Sprintf("[process %d finished after waiting %s; exit code: %d]", p.pid, waited, code)
				if code == -1 {
					head = fmt.Sprintf("[process %d finished after waiting %s; exit code unknown (killed, or no exit line in the log)]", p.pid, waited)
				}
			} else {
				head = fmt.Sprintf("[process %d is still running after %s; call process_wait again, or stop it with `stop.sh %d`]", p.pid, waited, p.pid)
			}
			if p.log == "" {
				return head, nil
			}
			return fmt.Sprintf("%s\n--- last %d lines of %s ---\n%s", head, lines, p.log, lastLines(readTail(p.log, 256*1024), lines)), nil
		},
	}
}

// WaitUntilTool returns the wait_until tool: it runs a check command
// repeatedly until it succeeds (exit code 0) or the timeout ends, so the
// agent waits exactly as long as the thing it waits for (a service getting
// healthy, a scheduled run showing up) instead of a fixed `sleep N`.
func WaitUntilTool(sh *Shell) Tool {
	return &Func{
		Name: "wait_until",
		Description: "Wait until a condition holds: runs the bash `command` (a check, e.g. `curl -sf localhost:8080/healthz`, " +
			"or a query that finds an expected record) every interval_sec seconds and returns as soon as it exits 0, with its output. " +
			"When timeout_sec passes first, it returns the last check's output (call wait_until again to keep waiting). " +
			"Use this instead of `sleep N` to wait for services, containers, jobs or scheduled runs.",
		Schema: `{"type":"object","properties":{
"command":{"type":"string","description":"The bash check. The condition holds when it exits 0."},
"interval_sec":{"type":"integer","description":"Seconds between checks (default 5, max 60)."},
"timeout_sec":{"type":"integer","description":"How long to wait at most (default 240, max 300)."},
"check_timeout_sec":{"type":"integer","description":"Timeout of a single check (default 30, max 120)."}
},"required":["command"]}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct {
				Command         string `json:"command"`
				IntervalSec     int    `json:"interval_sec"`
				TimeoutSec      int    `json:"timeout_sec"`
				CheckTimeoutSec int    `json:"check_timeout_sec"`
			}
			if err := decode(raw, &a); err != nil {
				return "", err
			}
			command := strings.TrimSpace(a.Command)
			if command == "" {
				return "", errors.New("command is empty")
			}
			if refusal := sleepRefusal(command); refusal != "" {
				return refusal, nil
			}
			interval := time.Duration(clampInt(a.IntervalSec, 5, 1, 60)) * time.Second
			timeout := time.Duration(clampInt(a.TimeoutSec, 240, 1, 300)) * time.Second
			checkTimeout := time.Duration(clampInt(a.CheckTimeoutSec, 30, 1, 120)) * time.Second

			start := time.Now()
			deadline := start.Add(timeout)
			var out string
			checks := 0
			for {
				ct := checkTimeout
				if rem := time.Until(deadline); rem < ct {
					ct = max(rem, time.Second)
				}
				var err error
				out, err = sh.Run(ctx, command, ct)
				checks++
				if ctx.Err() != nil {
					return "[cancelled by user]", ctx.Err()
				}
				if err != nil || out == stuckMessage {
					return out, err
				}
				if exitCodeOf(out) == 0 {
					return fmt.Sprintf("[condition met after %s (%d checks)]\n%s", time.Since(start).Round(time.Second), checks, out), nil
				}
				rem := time.Until(deadline)
				if rem <= 0 {
					break
				}
				t := time.NewTimer(min(interval, rem))
				select {
				case <-ctx.Done():
					t.Stop()
					return "[cancelled by user]", ctx.Err()
				case <-t.C:
				}
			}
			return fmt.Sprintf("[condition not met after %s (%d checks); last check exit code %d. Call wait_until again to keep waiting, "+
				"or make sure the condition can become true (is the service running, is the check right?)]\n%s",
				time.Since(start).Round(time.Second), checks, exitCodeOf(out), out), nil
		},
	}
}
