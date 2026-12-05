package job

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// result of a command: exit code (-1 = could not start / killed) and the
// combined stdout+stderr.
type result struct {
	Code   int
	Output string
}

func (r result) ok() bool { return r.Code == 0 }

// run executes name with args in dir, streaming its output to the job log.
func (j *Job) run(ctx context.Context, dir, name string, args ...string) result {
	j.logf("Running: %s", redactCmd(name, args))
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TERM=dumb", "PYTHONUNBUFFERED=1", "GIT_TERMINAL_PROMPT=0", "CI=true")
	var buf bytes.Buffer
	w := io.MultiWriter(&buf, j.out)
	cmd.Stdout, cmd.Stderr = w, w
	setProcessGroup(cmd)
	cmd.WaitDelay = 10 * time.Second // don't hang on background children holding the pipes
	err := cmd.Run()
	code := 0
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil:
		code = cmd.ProcessState.ExitCode() // exited; a background child kept the pipes open
	case errors.As(err, &ee) && ee.ExitCode() > 0:
		code = ee.ExitCode()
	default: // could not start, or killed by a signal
		code = -1
		fmt.Fprintf(j.out, "%v\n", err)
	}
	return result{Code: code, Output: buf.String()}
}

// git runs a git command in the repository.
func (j *Job) git(ctx context.Context, args ...string) result {
	return j.run(ctx, j.opts.RepoPath, "git", args...)
}

// shell runs a shell command line in the repository (unbounded; prefer
// runBounded for build/test/setup commands).
func (j *Job) shell(ctx context.Context, line string) result {
	return j.run(ctx, j.opts.RepoPath, "bash", "-c", line)
}

// defaultCmdTimeout bounds setup.sh, the build and the tests
// (AGENT_CMD_TIMEOUT overrides it).
const defaultCmdTimeout = 300 * time.Second

// timedOutNote is appended to the output of a command killed at its timeout.
const timedOutNote = "Command timed out."

// runBounded runs a shell command line in dir with the job's command
// timeout. At the timeout the whole process group is killed (setProcessGroup
// sets cmd.Cancel), the result code is -1 and "Command timed out." is
// appended to the output. A heartbeat keeps the orchestrator's inactivity
// watchdog alive while the command runs.
func (j *Job) runBounded(ctx context.Context, dir, line string) result {
	timeout := j.opts.CmdTimeout
	bctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stop := j.heartbeat(redact(clip(line, 120)))
	r := j.run(bctx, dir, "bash", "-c", line)
	stop()
	if errors.Is(bctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		r.Code = -1
		if r.Output != "" && !strings.HasSuffix(r.Output, "\n") {
			r.Output += "\n"
		}
		r.Output += timedOutNote
		j.logf("%s (after %s: %s)", timedOutNote, timeout, redact(clip(line, 200)))
	}
	return r
}

// buildTest runs a build or test command once, bounded, with watch-mode
// flags stripped (stdin is closed and CI=true is set by run).
func (j *Job) buildTest(ctx context.Context, kind, line string) result {
	line = j.sanitizeRunCommand(line, kind)
	if kind == "build" && dotnetBuildRe.MatchString(line) {
		return j.dotnetBuild(ctx, line)
	}
	return j.runBounded(ctx, j.opts.RepoPath, line)
}

// sanitizeRunCommand strips watch-mode flags so the command terminates and
// logs the command that actually runs.
func (j *Job) sanitizeRunCommand(line, kind string) string {
	if !isWatchMode(line) {
		return line
	}
	stripped := stripWatchFlags(line)
	j.logf("[%s] watch-mode flag detected in command; stripping it so the run terminates.\n  original: %s\n  sanitized: %s", kind, line, stripped)
	return stripped
}

// heartbeat logs a line every heartbeatInterval until stop is called, so
// the orchestrator (whose watchdog only resets on stdout/stderr/status
// events) doesn't kill a job that is blocked on a long command or wait.
func (j *Job) heartbeat(what string) (stop func()) {
	interval := j.heartbeatInterval()
	done := make(chan struct{})
	finished := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(finished)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				j.logf("[heartbeat] still running (%s): %s", time.Since(start).Round(time.Second), what)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(done); <-finished })
	}
}

// heartbeatInterval is min(60s, agent_max_timeout/3), or the
// HeartbeatInterval option when set.
func (j *Job) heartbeatInterval() time.Duration {
	if j.opts.HeartbeatInterval > 0 {
		return j.opts.HeartbeatInterval
	}
	d := 60 * time.Second
	if t := time.Duration(j.cfg.AgentMaxTimeout) * time.Second / 3; t > 0 && t < d {
		d = t
	}
	if d < time.Second {
		d = time.Second
	}
	return d
}

var watchPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(^|\s)--watchAll\b`),
	regexp.MustCompile(`(^|\s)--watch\b`),
	regexp.MustCompile(`(^|\s)-w\b`),
}

// isWatchMode reports whether a command looks like it never terminates.
func isWatchMode(cmd string) bool {
	for _, p := range watchPatterns {
		if p.MatchString(cmd) {
			return true
		}
	}
	return false
}

var (
	stripWatchAllRe = regexp.MustCompile(`\s--watchAll(=\S+)?\b`)
	stripWatchRe    = regexp.MustCompile(`\s--watch(=\S+)?\b`)
	stripWRe        = regexp.MustCompile(`\s-w\b`)
	multiSpaceRe    = regexp.MustCompile(`\s{2,}`)
)

// stripWatchFlags removes --watch, --watchAll (optionally =value) and a
// standalone -w so the command runs once (legacy shell.ts stripWatchFlags).
func stripWatchFlags(cmd string) string {
	s := stripWatchAllRe.ReplaceAllString(cmd, " ")
	s = stripWatchRe.ReplaceAllString(s, " ")
	s = stripWRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(multiSpaceRe.ReplaceAllString(s, " "))
}

// redactURL removes credentials embedded in a URL.
func redactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.User == nil {
		return s
	}
	u.User = url.User("***")
	return u.String()
}

var credRe = regexp.MustCompile(`://[^/@\s]+@`)

// redact removes URL credentials anywhere in a text (command output can
// echo the remote URL).
func redact(s string) string { return credRe.ReplaceAllString(s, "://***@") }

func redactCmd(name string, args []string) string {
	parts := []string{name}
	for i, a := range args {
		if i > 0 && args[i-1] == "--password" {
			a = "***"
		}
		a = redactURL(a)
		if strings.ContainsAny(a, " \t\"'") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		parts = append(parts, a)
	}
	return redact(strings.Join(parts, " "))
}

// redactWriter strips URL credentials and known secrets from everything
// written through it.
type redactWriter struct {
	w       io.Writer
	secrets []string
}

func (r redactWriter) Write(p []byte) (int, error) {
	s := redact(string(p))
	for _, sec := range r.secrets {
		s = strings.ReplaceAll(s, sec, "***")
	}
	if _, err := io.WriteString(r.w, s); err != nil {
		return 0, err
	}
	return len(p), nil
}
