package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Within allows any path below (or at) these directories, for reads and
// writes alike.
func Within(dirs ...string) Guard {
	g := AllowUnder(dirs...)
	return func(abs string) error {
		if g.Check(abs) != nil {
			return fmt.Errorf("permission denied: %s is outside the allowed directories (%s)", abs, strings.Join(dirs, ", "))
		}
		return nil
	}
}

// NativeConfined is NativeWith(sh, guard) with the file-reading tools
// (read_file, list_directory, grep_search, git_inspect) confined by the
// same guard. bash_execute is not confined.
func NativeConfined(sh *Shell, guard Guard) []Tool {
	out := NativeWith(sh, guard)
	for i, t := range out {
		f, ok := t.(*Func)
		if !ok {
			continue
		}
		switch f.Name {
		case "read_file", "list_directory", "grep_search":
			out[i] = sh.bounded(confineArg(sh, guard, f)) // the guard resolves symlinks on disk
		case "git_inspect":
			out[i] = sh.bounded(confineCwd(sh, guard, f))
		}
	}
	return out
}

// confineArg checks the tool's "path" argument (default: the cwd).
func confineArg(sh *Shell, guard Guard, f *Func) *Func {
	c := *f
	inner := f.Fn
	c.Fn = func(ctx context.Context, raw json.RawMessage) (string, error) {
		var a struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(raw, &a) // malformed args: the tool reports them
		if err := guard.Check(sh.Resolve(a.Path)); err != nil {
			return "", err
		}
		return inner(ctx, raw)
	}
	return &c
}

// confineCwd checks the shell's working directory.
func confineCwd(sh *Shell, guard Guard, f *Func) *Func {
	c := *f
	inner := f.Fn
	c.Fn = func(ctx context.Context, raw json.RawMessage) (string, error) {
		if err := guard.Check(sh.Cwd()); err != nil {
			return "", err
		}
		return inner(ctx, raw)
	}
	return &c
}
