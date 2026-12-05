package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// gitInspectSubcommands are the read-only git subcommands git_inspect runs.
var gitInspectSubcommands = map[string]bool{
	"diff": true, "log": true, "show": true, "status": true, "ls-files": true,
	"blame": true, "rev-parse": true, "merge-base": true,
}

// gitDeniedOptions can write files, run programs or change configuration.
var gitDeniedOptions = []string{
	"--output", "--ext-diff", "--textconv", "--upload-pack", "--receive-pack", "--exec",
	"--config", "--config-env", "--open-files-in-pager",
}

// ValidateGitInspect checks a git_inspect call (exported for tests).
func ValidateGitInspect(sub string, args []string) error {
	if !gitInspectSubcommands[sub] {
		names := make([]string, 0, len(gitInspectSubcommands))
		for n := range gitInspectSubcommands {
			names = append(names, n)
		}
		sort.Strings(names)
		return fmt.Errorf("subcommand %q is not allowed (use one of %s)", sub, strings.Join(names, ", "))
	}
	for _, a := range args {
		if strings.ContainsAny(a, "\x00\n\r") {
			return fmt.Errorf("argument %q contains a control character", a)
		}
		if strings.HasPrefix(a, "-c") { // -c name=value would be a config override
			return fmt.Errorf("option %q is not allowed", a)
		}
		name := a
		if i := strings.IndexByte(a, '='); i >= 0 {
			name = a[:i]
		}
		for _, d := range gitDeniedOptions {
			if name == d || (strings.HasPrefix(d, name) && len(name) > 3 && strings.HasPrefix(name, "--")) {
				// exact match, or an unambiguous abbreviation git would expand
				return fmt.Errorf("option %q is not allowed", a)
			}
		}
	}
	return nil
}

// GitInspectTool returns git_inspect: read-only git queries, run without a
// shell, for roles that have no bash_execute.
func GitInspectTool(sh *Shell) Tool {
	return &Func{
		Name: "git_inspect",
		Description: "Run a read-only git command in the repository (no shell): diff, log, show, status, ls-files, blame, " +
			"rev-parse or merge-base. Pass the subcommand and its arguments separately, e.g. " +
			`{"subcommand":"diff","args":["origin/main...HEAD","--stat"]}. Options that write files, run programs or change ` +
			"configuration (-c, --output, --ext-diff, --upload-pack, ...) are rejected.",
		Schema: `{"type":"object","properties":{
"subcommand":{"type":"string","enum":["diff","log","show","status","ls-files","blame","rev-parse","merge-base"]},
"args":{"type":"array","items":{"type":"string"},"description":"Arguments after the subcommand."}
},"required":["subcommand"]}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct {
				Subcommand string   `json:"subcommand"`
				Args       []string `json:"args"`
			}
			if err := decode(raw, &a); err != nil {
				return "", err
			}
			sub := strings.TrimSpace(a.Subcommand)
			if err := ValidateGitInspect(sub, a.Args); err != nil {
				return "", err
			}
			argv := []string{"--no-pager", "-c", "core.pager=cat", "-c", "diff.external=", "-c", "core.fsmonitor=false", sub}
			switch sub {
			case "diff", "log", "show":
				argv = append(argv, "--no-ext-diff", "--no-textconv")
			}
			argv = append(argv, a.Args...)
			return runGit(ctx, sh.Cwd(), argv)
		},
	}
}

func runGit(ctx context.Context, dir string, argv []string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", argv...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_PAGER=cat", "PAGER=cat", "GIT_TERMINAL_PROMPT=0", "GIT_EXTERNAL_DIFF=", "GIT_OPTIONAL_LOCKS=0", "TERM=dumb")
	buf := newHeadTail(256*1024, 256*1024)
	cmd.Stdout, cmd.Stderr, cmd.Stdin = buf, buf, nil
	setProcessGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	out := strings.TrimRight(buf.String(), "\n")
	var ee *exec.ExitError
	switch {
	case err == nil:
		return out, nil
	case runCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil:
		return out + "\n[timed out after 60s]", errors.New("git timed out")
	case errors.As(err, &ee):
		return out + fmt.Sprintf("\n[exit code: %d]", ee.ExitCode()), nil
	}
	return out, err
}
