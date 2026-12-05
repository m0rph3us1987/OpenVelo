package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const listMaxEntries = 500

var listSkipDirs = map[string]bool{
	".git": true, "node_modules": true, "__pycache__": true, ".venv": true, "venv": true,
	".mypy_cache": true, ".pytest_cache": true, ".cache": true,
}

// ListDirTool returns the list_directory tool.
func ListDirTool(sh *Shell) Tool {
	return &Func{
		Name: "list_directory",
		Description: "List a directory tree up to max_depth levels (default 2). Directories end with '/', files show their size. " +
			"Large dependency/VCS directories (.git, node_modules, .venv, ...) are not expanded.",
		Schema: `{"type":"object","properties":{
"path":{"type":"string","description":"Directory to list (default: current directory)."},
"max_depth":{"type":"integer","description":"How many levels deep to recurse (default 2, max 6)."}
}}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct {
				Path     string `json:"path"`
				MaxDepth int    `json:"max_depth"`
			}
			if err := decode(raw, &a); err != nil {
				return "", err
			}
			return ListDir(sh.Resolve(a.Path), clampInt(a.MaxDepth, 2, 1, 6))
		},
	}
}

// ListDir renders a directory tree.
func ListDir(root string, maxDepth int) (string, error) {
	st, err := os.Stat(root)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return fmt.Sprintf("%s (file, %s)", root, humanSize(st.Size())), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s/\n", strings.TrimRight(root, "/"))
	count := 0
	truncated := false

	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			fmt.Fprintf(&b, "%s[error: %v]\n", strings.Repeat("  ", depth), err)
			return
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].IsDir() != entries[j].IsDir() {
				return entries[i].IsDir()
			}
			return entries[i].Name() < entries[j].Name()
		})
		for _, e := range entries {
			if count >= listMaxEntries {
				truncated = true
				return
			}
			count++
			indent := strings.Repeat("  ", depth)
			name := e.Name()
			switch {
			case e.IsDir():
				if listSkipDirs[name] {
					fmt.Fprintf(&b, "%s%s/ (not expanded)\n", indent, name)
					continue
				}
				fmt.Fprintf(&b, "%s%s/\n", indent, name)
				if depth < maxDepth {
					walk(filepath.Join(dir, name), depth+1)
				}
			case e.Type()&os.ModeSymlink != 0:
				target, _ := os.Readlink(filepath.Join(dir, name))
				fmt.Fprintf(&b, "%s%s -> %s\n", indent, name, target)
			default:
				size := int64(0)
				if info, err := e.Info(); err == nil {
					size = info.Size()
				}
				fmt.Fprintf(&b, "%s%s (%s)\n", indent, name, humanSize(size))
			}
		}
	}
	walk(root, 1)
	if truncated {
		fmt.Fprintf(&b, "... [listing truncated at %d entries; list a subdirectory or reduce max_depth]\n", listMaxEntries)
	}
	if count == 0 {
		b.WriteString("(empty directory)\n")
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1fG", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1fM", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fK", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%dB", n)
}

// Native returns all built-in tools bound to sh.
func Native(sh *Shell) []Tool { return NativeWith(sh, nil) }

// NativeWith returns all built-in tools bound to sh, with guard (optional)
// on write_file and replace_file_content. bash_execute is not guarded.
// The file tools are bounded (see fsToolTimeout); bash_execute,
// process_wait and wait_until have their own deadlines.
func NativeWith(sh *Shell, guard Guard) []Tool {
	files := sh.boundedAll([]Tool{ReadFileTool(sh), WriteFileToolWith(sh, guard), ReplaceToolWith(sh, guard), ListDirTool(sh), GrepTool(sh), GitInspectTool(sh)})
	return append([]Tool{BashTool(sh), ProcessWaitTool(sh), WaitUntilTool(sh)}, files...)
}

// ReadOnly returns the built-in tools that cannot change files or run
// arbitrary commands: read_file, list_directory, grep_search, git_inspect.
func ReadOnly(sh *Shell) []Tool {
	return sh.boundedAll([]Tool{ReadFileTool(sh), ListDirTool(sh), GrepTool(sh), GitInspectTool(sh)})
}

// GuardedWrites returns write_file and replace_file_content confined by
// guard (add them to ReadOnly for roles that may write a few files).
func GuardedWrites(sh *Shell, guard Guard) []Tool {
	return sh.boundedAll([]Tool{WriteFileToolWith(sh, guard), ReplaceToolWith(sh, guard)})
}
