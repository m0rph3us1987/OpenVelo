package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func newShell(t *testing.T) *Shell {
	t.Helper()
	return NewShell(t.TempDir())
}

func needBash(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("bash tool targets Linux")
	}
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("no /bin/bash")
	}
}

func call(t *testing.T, tool Tool, args any) (string, error) {
	t.Helper()
	b, _ := json.Marshal(args)
	return tool.Run(context.Background(), b)
}

func TestBashExitCodeAndStderr(t *testing.T) {
	needBash(t)
	sh := newShell(t)
	out, err := call(t, BashTool(sh), map[string]any{"command": "echo out; echo err >&2; exit 3"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "out") || !strings.Contains(out, "err") || !strings.Contains(out, "[exit code: 3]") {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestBashPersistentCwd(t *testing.T) {
	needBash(t)
	sh := newShell(t)
	_ = os.Mkdir(filepath.Join(sh.Workdir, "sub"), 0o755)
	if _, err := call(t, BashTool(sh), map[string]any{"command": "cd sub"}); err != nil {
		t.Fatal(err)
	}
	out, _ := call(t, BashTool(sh), map[string]any{"command": "pwd"})
	if !strings.Contains(out, filepath.Join(sh.Workdir, "sub")) {
		t.Fatalf("cwd not persisted: %q", out)
	}
	// relative file paths follow the shell cwd
	if _, err := call(t, WriteFileTool(sh), map[string]any{"path": "f.txt", "content": "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sh.Workdir, "sub", "f.txt")); err != nil {
		t.Fatal("relative write did not use the shell cwd")
	}
}

func TestBashTimeoutKillsGroup(t *testing.T) {
	needBash(t)
	sh := newShell(t)
	start := time.Now()
	out, err := call(t, BashTool(sh), map[string]any{"command": "sleep 30 & sleep 30", "timeout_sec": 1})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("timeout not enforced (%s)", time.Since(start))
	}
	if !strings.Contains(out, "timed out") {
		t.Fatalf("expected timeout notice: %q", out)
	}
}

func TestBashAutoBackgroundBuilds(t *testing.T) {
	needBash(t)
	t.Setenv("OPENVELO_LOG_DIR", t.TempDir())
	sh := newShell(t)
	out, err := call(t, BashTool(sh), map[string]any{"command": "cargo build --release"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "[background process started: build/server process detected]") {
		t.Fatalf("expected build auto-background notice, got: %q", out)
	}
	if !strings.Contains(out, "launched:") || !strings.Contains(out, "cargo.log") {
		t.Fatalf("expected launch info with cargo.log, got: %q", out)
	}
}

func TestBashAutoBackgroundServers(t *testing.T) {
	needBash(t)
	t.Setenv("OPENVELO_LOG_DIR", t.TempDir())
	sh := newShell(t)
	out, err := call(t, BashTool(sh), map[string]any{"command": "npm run dev"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "[background process started: build/server process detected]") {
		t.Fatalf("expected server auto-background notice, got: %q", out)
	}
	if !strings.Contains(out, "launched:") || !strings.Contains(out, "npm.log") {
		t.Fatalf("expected launch info with npm.log, got: %q", out)
	}
}

func TestBashExplicitBackgroundParam(t *testing.T) {
	needBash(t)
	sh := newShell(t)
	// background=true on a normal command
	out, err := call(t, BashTool(sh), map[string]any{"command": "echo custom_bg", "background": true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "[background process started via background=true]") {
		t.Fatalf("expected explicit background notice, got: %q", out)
	}

	// background=false on a build command runs synchronously
	out, err = call(t, BashTool(sh), map[string]any{"command": "echo cargo build fake", "background": false})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "[background process started") {
		t.Fatalf("background=false should prevent backgrounding, got: %q", out)
	}
	if !strings.Contains(out, "cargo build fake") {
		t.Fatalf("expected synchronous command output, got: %q", out)
	}
}

func TestBashAlreadyBackgrounded(t *testing.T) {
	needBash(t)
	sh := newShell(t)
	out, err := call(t, BashTool(sh), map[string]any{"command": "run.sh npm run dev"})
	if err != nil {
		t.Fatal(err)
	}
	// should not double-wrap with our notice
	if strings.Contains(out, "[background process started") {
		t.Fatalf("already-backgrounded command should not be re-wrapped, got: %q", out)
	}
}

func TestBashNormalCommandsForeground(t *testing.T) {
	needBash(t)
	sh := newShell(t)
	out, err := call(t, BashTool(sh), map[string]any{"command": "echo foreground_test"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "[background process started") {
		t.Fatalf("normal command should not be backgrounded, got: %q", out)
	}
	if !strings.Contains(out, "foreground_test") || !strings.Contains(out, "[exit code: 0]") {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestRegistryClampsBash(t *testing.T) {
	needBash(t)
	r := NewRegistry()
	r.Register(BashTool(newShell(t)))
	res := r.Dispatch(context.Background(), "bash_execute", `{"command":"seq 1 500"}`)
	out, ok := res.Text, res.OK
	if !ok || !strings.Contains(out, "[Truncated") || !strings.Contains(out, "\n500\n") {
		t.Fatalf("expected clamped output with tail kept: %q", out)
	}
}

func TestReadFileWindow(t *testing.T) {
	sh := newShell(t)
	var b strings.Builder
	for i := 1; i <= 600; i++ {
		fmt.Fprintf(&b, "row %d\n", i)
	}
	p := filepath.Join(sh.Workdir, "big.txt")
	_ = os.WriteFile(p, []byte(b.String()), 0o644)

	out, err := call(t, ReadFileTool(sh), map[string]any{"path": "big.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "   250\trow 250") || strings.Contains(out, "row 251\n") || !strings.Contains(out, "Use offset=251") {
		t.Fatalf("default window wrong:\n%s", out[len(out)-200:])
	}
	out, _ = call(t, ReadFileTool(sh), map[string]any{"path": p, "offset": 590, "limit": 5})
	if !strings.HasPrefix(out, "   590\trow 590") || !strings.Contains(out, "row 594") || strings.Contains(out, "row 595") {
		t.Fatalf("offset/limit wrong:\n%s", out)
	}
	out, _ = call(t, ReadFileTool(sh), map[string]any{"path": p, "offset": 1, "limit": 1000})
	if strings.Contains(out, "row 251\n") {
		t.Fatal("limit not capped at 250")
	}
	if _, err := call(t, ReadFileTool(sh), map[string]any{"path": p, "offset": 700}); err == nil {
		t.Fatal("expected error past EOF")
	}
}

func TestWriteAndReplace(t *testing.T) {
	sh := newShell(t)
	p := "deep/dir/code.go"
	if _, err := call(t, WriteFileTool(sh), map[string]any{"path": p, "content": "a := 1\nb := 2\nb := 2\n"}); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(sh.Workdir, p)

	// ambiguous
	_, err := call(t, ReplaceTool(sh), map[string]any{"path": p, "target_block": "b := 2", "replacement": "x"})
	if err == nil || !strings.Contains(err.Error(), "matches 2 times") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}
	// missing
	_, err = call(t, ReplaceTool(sh), map[string]any{"path": p, "target_block": "zzz", "replacement": "x"})
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not-found error, got %v", err)
	}
	// unique
	out, err := call(t, ReplaceTool(sh), map[string]any{"path": p, "target_block": "a := 1\nb := 2", "replacement": "a := 10\nb := 20"})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(abs)
	if string(got) != "a := 10\nb := 20\nb := 2\n" || !strings.Contains(out, "lines 1-2") {
		t.Fatalf("replace result %q / %q", got, out)
	}
}

func TestReplaceCRLF(t *testing.T) {
	sh := newShell(t)
	p := filepath.Join(sh.Workdir, "w.txt")
	_ = os.WriteFile(p, []byte("one\r\ntwo\r\nthree\r\n"), 0o644)
	if _, err := ReplaceInFile(p, "one\ntwo", "1\n2"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "1\r\n2\r\nthree\r\n" {
		t.Fatalf("got %q", got)
	}
}

func TestListDir(t *testing.T) {
	sh := newShell(t)
	_ = os.MkdirAll(filepath.Join(sh.Workdir, "a", "b", "c"), 0o755)
	_ = os.MkdirAll(filepath.Join(sh.Workdir, "node_modules", "x"), 0o755)
	_ = os.WriteFile(filepath.Join(sh.Workdir, "a", "f.txt"), []byte("hello"), 0o644)
	out, err := call(t, ListDirTool(sh), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "  a/") || !strings.Contains(out, "    b/") || strings.Contains(out, "c/") ||
		!strings.Contains(out, "f.txt (5B)") || !strings.Contains(out, "node_modules/ (not expanded)") {
		t.Fatalf("unexpected listing:\n%s", out)
	}
}

func TestGrep(t *testing.T) {
	if _, err := exec.LookPath("rg"); err != nil {
		if _, err := exec.LookPath("grep"); err != nil || runtime.GOOS == "windows" {
			t.Skip("no rg/grep")
		}
	}
	sh := newShell(t)
	_ = os.WriteFile(filepath.Join(sh.Workdir, "a.go"), []byte("package main\nfunc Foo() {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(sh.Workdir, "b.txt"), []byte("Foo here too\n"), 0o644)
	out, err := call(t, GrepTool(sh), map[string]any{"query": "Foo", "file_pattern": "*.go"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "a.go:2:func Foo") || strings.Contains(out, "b.txt") {
		t.Fatalf("unexpected grep output: %q", out)
	}
	out, _ = call(t, GrepTool(sh), map[string]any{"query": "nomatch_xyz"})
	if out != "No matches found." {
		t.Fatalf("got %q", out)
	}
}

func TestDispatchErrors(t *testing.T) {
	r := NewRegistry()
	r.Register(ReadFileTool(newShell(t)))
	if res := r.Dispatch(context.Background(), "nope", "{}"); res.OK || !strings.Contains(res.Text, "unknown tool") {
		t.Fatalf("got %q", res.Text)
	}
	if res := r.Dispatch(context.Background(), "read_file", `{"path":`); res.OK || !strings.Contains(res.Text, "not valid JSON") {
		t.Fatalf("got %q", res.Text)
	}
	if res := r.Dispatch(context.Background(), "read_file", `{"path":"missing.txt"}`); res.OK || !strings.HasPrefix(res.Text, "Error:") {
		t.Fatalf("got %q", res.Text)
	}
}
