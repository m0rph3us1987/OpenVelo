package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// GrepTool returns the grep_search tool backed by ripgrep.
func GrepTool(sh *Shell) Tool {
	return &Func{
		Name: "grep_search",
		Description: "Search file contents with ripgrep (regex). Returns matching lines as path:line:text (max 100 matches per " +
			"file). Respects .gitignore. Use this to locate code before reading files.",
		Schema: `{"type":"object","properties":{
"query":{"type":"string","description":"Regular expression to search for (ripgrep syntax)."},
"path":{"type":"string","description":"File or directory to search (default: current directory)."},
"file_pattern":{"type":"string","description":"Optional glob to filter files, e.g. \"*.go\" or \"src/**/*.ts\"."},
"case_insensitive":{"type":"boolean","description":"Case-insensitive search (default false)."}
},"required":["query"]}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct {
				Query           string `json:"query"`
				Path            string `json:"path"`
				FilePattern     string `json:"file_pattern"`
				CaseInsensitive bool   `json:"case_insensitive"`
			}
			if err := decode(raw, &a); err != nil {
				return "", err
			}
			if a.Query == "" {
				return "", errors.New("query is required")
			}
			return Grep(ctx, sh.Resolve(a.Path), a.Query, a.FilePattern, a.CaseInsensitive)
		},
	}
}

// Grep runs ripgrep (falling back to grep -r if rg is not installed).
func Grep(ctx context.Context, path, query, pattern string, ci bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	if rg, err := exec.LookPath("rg"); err == nil {
		args := []string{"-n", "--max-count", "100", "--no-heading", "--color", "never", "--max-columns", "400", "--max-columns-preview"}
		if ci {
			args = append(args, "-i")
		}
		if pattern != "" {
			args = append(args, "-g", pattern)
		}
		args = append(args, "-e", query, "--", path)
		cmd = exec.CommandContext(ctx, rg, args...)
	} else {
		args := []string{"-rnE", "-m", "100", "-I"}
		if ci {
			args = append(args, "-i")
		}
		if pattern != "" {
			args = append(args, "--include", pattern)
		}
		args = append(args, "-e", query, "--", path)
		cmd = exec.CommandContext(ctx, "grep", args...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return "No matches found.", nil
	}
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return strings.TrimSpace(stdout.String()) + "\n[search timed out after 60s; narrow the path or pattern]", nil
		}
		return "", fmt.Errorf("search failed: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	out := strings.TrimRight(stdout.String(), "\n")
	n := strings.Count(out, "\n") + 1
	return fmt.Sprintf("%s\n[%d matching lines]", out, n), nil
}
