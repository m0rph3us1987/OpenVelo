package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuards(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	outside := filepath.Join(root, "outside")
	_ = os.MkdirAll(repo, 0o755)
	_ = os.MkdirAll(outside, 0o755)
	_ = os.Symlink(outside, filepath.Join(repo, "escape")) // a symlink pointing out of the repo
	plan := filepath.Join(root, "plan.md")

	under := AllowUnder(repo)
	files := AllowFiles(plan)
	both := AnyOf(files, under)
	for _, c := range []struct {
		name  string
		g     Guard
		path  string
		allow bool
	}{
		{"nil guard", nil, "/etc/passwd", true},
		{"repo file", under, filepath.Join(repo, "src", "a.go"), true},
		{"repo root", under, repo, true},
		{"sibling prefix", under, repo + "2/x", false},
		{"dotdot", under, filepath.Join(repo, "..", "outside", "x"), false},
		{"symlink escape", under, filepath.Join(repo, "escape", "x"), false},
		{"outside", under, "/etc/passwd", false},
		{"plan file", files, plan, true},
		{"other file", files, filepath.Join(root, "plan.md.bak"), false},
		{"any: plan", both, plan, true},
		{"any: repo", both, filepath.Join(repo, "x"), true},
		{"any: neither", both, filepath.Join(outside, "x"), false},
	} {
		err := c.g.Check(filepath.Clean(c.path))
		if (err == nil) != c.allow {
			t.Errorf("%s: %s allowed=%v (err %v)", c.name, c.path, err == nil, err)
		}
	}
}

func TestWriteToolsUseGuard(t *testing.T) {
	sh := newShell(t)
	g := AllowFiles(filepath.Join(sh.Workdir, "ok.txt"))
	w, r := WriteFileToolWith(sh, g), ReplaceToolWith(sh, g)
	if _, err := call(t, w, map[string]string{"path": "ok.txt", "content": "a b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, r, map[string]string{"path": "ok.txt", "target_block": "a", "replacement": "c"}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, w, map[string]string{"path": "src.go", "content": "x"}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("write outside the guard: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sh.Workdir, "src.go")); err == nil {
		t.Fatal("denied file was written")
	}
	_ = os.WriteFile(filepath.Join(sh.Workdir, "other.txt"), []byte("a"), 0o644)
	if _, err := call(t, r, map[string]string{"path": "other.txt", "target_block": "a", "replacement": "b"}); err == nil {
		t.Fatal("replace outside the guard allowed")
	}
}

func TestReadOnlySet(t *testing.T) {
	sh := newShell(t)
	var names []string
	for _, tl := range ReadOnly(sh) {
		names = append(names, tl.Def().Function.Name)
	}
	if got := strings.Join(names, ","); got != "read_file,list_directory,grep_search,git_inspect" {
		t.Fatalf("read-only tools %s", got)
	}
}

func TestGitInspect(t *testing.T) {
	for _, c := range []struct {
		sub  string
		args []string
		ok   bool
	}{
		{"diff", []string{"--stat", "HEAD~1..HEAD"}, true},
		{"log", []string{"--oneline", "-n", "5"}, true},
		{"rev-parse", []string{"--show-toplevel"}, true},
		{"blame", []string{"-L", "1,5", "a.go"}, true},
		{"commit", nil, false},
		{"config", nil, false},
		{"diff", []string{"-c", "x"}, false},
		{"log", []string{"-ccore.pager=sh"}, false},
		{"diff", []string{"--output=/tmp/x"}, false},
		{"diff", []string{"--output", "/tmp/x"}, false},
		{"diff", []string{"--outp=/tmp/x"}, false}, // abbreviation
		{"diff", []string{"--ext-diff"}, false},
		{"log", []string{"--upload-pack=evil"}, false},
		{"show", []string{"--textconv"}, false},
	} {
		err := ValidateGitInspect(c.sub, c.args)
		if (err == nil) != c.ok {
			t.Errorf("%s %v: ok=%v err=%v", c.sub, c.args, err == nil, err)
		}
	}

	sh := newShell(t)
	run := func(args ...string) {
		t.Helper()
		cmd := []string{"-C", sh.Workdir, "-c", "user.name=t", "-c", "user.email=t@t"}
		if out, err := execGit(append(cmd, args...)...); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q")
	_ = os.WriteFile(filepath.Join(sh.Workdir, "a.txt"), []byte("hello\n"), 0o644)
	run("add", ".")
	run("commit", "-q", "-m", "first")
	tool := GitInspectTool(sh)
	out, err := call(t, tool, map[string]any{"subcommand": "log", "args": []string{"--format=%s"}})
	if err != nil || !strings.Contains(out, "first") {
		t.Fatalf("log: %q %v", out, err)
	}
	if _, err := call(t, tool, map[string]any{"subcommand": "diff", "args": []string{"-c", "core.pager=touch pwned"}}); err == nil {
		t.Fatal("-c accepted")
	}
	if _, err := call(t, tool, map[string]any{"subcommand": "push"}); err == nil {
		t.Fatal("push accepted")
	}
}

func TestTodoTool(t *testing.T) {
	var got []Todo
	tool := TodoTool(func(l []Todo) { got = l })
	out, err := call(t, tool, map[string]any{"todos": []map[string]string{
		{"content": "a", "status": "in_progress", "priority": "high"},
		{"content": "b", "status": "pending"},
		{"content": " ", "status": "pending"},
	}})
	if err != nil || len(got) != 2 || got[1].Priority != "medium" || !strings.Contains(out, "2 items") {
		t.Fatalf("%q %v %+v", out, err, got)
	}
	if _, err := call(t, tool, map[string]any{"todos": []map[string]string{{"content": "a", "status": "done"}}}); err == nil {
		t.Fatal("unknown status accepted")
	}
}

func execGit(args ...string) (string, error) {
	out, err := exec.Command("git", args...).CombinedOutput()
	return string(out), err
}
