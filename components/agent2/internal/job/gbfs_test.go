package job

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMounter imitates `gbfs mount <branch> <repo>`: the repo gets the
// shared repository's local branches and origin/* refs, the shared repo's
// origin URL, and <branch> checked out (the default branch if it is missing).
type fakeMounter struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeMounter) Mount(ctx context.Context, branch, repo, shared string) error {
	f.mu.Lock()
	f.calls = append(f.calls, branch+" "+repo+" cwd="+shared)
	f.mu.Unlock()
	run := func(dir string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "init.defaultBranch=gbfs-unborn"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out)), nil
	}
	url, err := run(shared, "remote", "get-url", "origin")
	if err != nil {
		return err
	}
	tmp := repo + ".mount"
	steps := [][]string{
		{"init", tmp},
		{"-C", tmp, "remote", "add", "origin", url},
		{"-C", tmp, "fetch", "--update-head-ok", shared, "+refs/heads/*:refs/heads/*", "+refs/remotes/origin/*:refs/remotes/origin/*"},
	}
	for _, s := range steps {
		if _, err := run("/", s...); err != nil {
			return err
		}
	}
	target := branch
	if _, err := run(tmp, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
		target = "main"
	}
	if _, err := run(tmp, "checkout", "-f", target); err != nil {
		return err
	}
	// Appear atomically at the mount point, like a finished mount.
	entries, _ := os.ReadDir(tmp)
	for _, e := range entries {
		if err := os.Rename(filepath.Join(tmp, e.Name()), filepath.Join(repo, e.Name())); err != nil {
			return err
		}
	}
	return os.Remove(tmp)
}

// sharedClone clones bare as the orchestrator's shared repository.
func sharedClone(t *testing.T, bare string) string {
	t.Helper()
	shared := filepath.Join(t.TempDir(), "shared_repo")
	git(t, "/", "clone", bare, shared)
	return shared
}

func commitFile(t *testing.T, dir, name, content, branch string) {
	t.Helper()
	_ = os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
	git(t, dir, "add", name)
	git(t, dir, "commit", "-m", "add "+name)
	if branch != "" {
		git(t, dir, "push", "origin", "HEAD:"+branch)
	}
}

func gbfsHarness(t *testing.T, shared string) (*harness, *fakeMounter) {
	fake := &scripted{fn: delegating(call("write_file", map[string]string{"path": "new.txt", "content": "new\n"}), "done")}
	h := newHarness(t, fake)
	m := &fakeMounter{}
	h.opts.RepoMode = ""
	h.opts.SharedRepoPath = shared
	h.opts.Mounter = m
	_ = os.MkdirAll(h.opts.RepoPath, 0o755)
	return h, m
}

// TestGbfsRemoteWins: the shared repository has a stale local staging
// branch and origin moved on; the job fetches, mounts and resets staging to
// origin/staging before branching.
func TestGbfsRemoteWins(t *testing.T) {
	bare := origin(t, false)
	shared := sharedClone(t, bare)
	git(t, shared, "branch", "staging", "origin/staging") // local staging, about to be stale
	other := sharedClone(t, bare)
	git(t, other, "checkout", "staging")
	commitFile(t, other, "remote.txt", "remote\n", "staging")

	h, m := gbfsHarness(t, shared)
	o := New(Config{RepoURL: bare, StagingBranch: "staging", JobTitle: "x"}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	if len(m.calls) != 1 || m.calls[0] != "staging "+h.opts.RepoPath+" cwd="+shared {
		t.Fatalf("mount calls %v", m.calls)
	}
	if !strings.Contains(h.log.String(), "Repository mode: gbfs") {
		t.Fatal("auto mode should pick gbfs when the shared repository exists")
	}
	git(t, bare, "show", o.Branch+":remote.txt")
	git(t, bare, "show", o.Branch+":new.txt")
	if len(h.prs) != 1 || h.prs[0].Target != "staging" {
		t.Fatalf("PRs %+v", h.prs)
	}
}

// TestGbfsRemoteOnlyStaging: origin has staging, the shared repository has
// no local branch for it: it is checked out from origin.
func TestGbfsRemoteOnlyStaging(t *testing.T) {
	bare := origin(t, false)
	other := sharedClone(t, bare)
	git(t, other, "checkout", "staging")
	commitFile(t, other, "only-staging.txt", "s\n", "staging")
	shared := sharedClone(t, bare) // local: main only

	h, _ := gbfsHarness(t, shared)
	j := New(Config{RepoURL: bare, StagingBranch: "staging"}, h.opts)
	if err := j.prepareRepository(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, h.log)
	}
	if got, want := git(t, h.opts.RepoPath, "rev-parse", "staging"), git(t, bare, "rev-parse", "staging"); got != want {
		t.Fatalf("staging %s, origin/staging %s", got, want)
	}
	if !exists(filepath.Join(h.opts.RepoPath, "only-staging.txt")) || !strings.HasPrefix(j.branch, "feature-42-") {
		t.Fatalf("work branch %q not based on staging", j.branch)
	}
}

// TestGbfsLocalOnlyStaging: staging exists only in the shared repository.
// The work branch starts from it and finish pushes it as the PR base.
func TestGbfsLocalOnlyStaging(t *testing.T) {
	bare := origin(t, false)
	shared := sharedClone(t, bare)
	git(t, shared, "checkout", "-b", "develop")
	commitFile(t, shared, "dev.txt", "dev\n", "")
	git(t, shared, "checkout", "main")

	h, _ := gbfsHarness(t, shared)
	o := New(Config{RepoURL: bare, StagingBranch: "develop", JobTitle: "x"}, h.opts).Run(context.Background())
	if o.Status != "success" {
		t.Fatalf("outcome %+v\n%s", o, h.log)
	}
	git(t, bare, "show", "develop:dev.txt") // pushed as the PR base
	git(t, bare, "show", o.Branch+":dev.txt")
	git(t, bare, "show", o.Branch+":new.txt")
	if len(h.prs) != 1 || h.prs[0].Target != "develop" {
		t.Fatalf("PRs %+v", h.prs)
	}
	if !strings.Contains(h.log.String(), "from develop...") {
		t.Fatalf("work branch should start from the local staging branch:\n%s", h.log)
	}
}

// TestGbfsCreatesStaging: staging exists nowhere: it is created from the
// default branch and pushed.
func TestGbfsCreatesStaging(t *testing.T) {
	bare := origin(t, false)
	shared := sharedClone(t, bare)
	h, _ := gbfsHarness(t, shared)
	j := New(Config{RepoURL: bare, StagingBranch: "fresh"}, h.opts)
	if err := j.prepareRepository(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, h.log)
	}
	if got, want := git(t, bare, "rev-parse", "fresh"), git(t, bare, "rev-parse", "main"); got != want {
		t.Fatalf("fresh %s, main %s", got, want)
	}
}

func TestGbfsMissingSharedGit(t *testing.T) {
	h, m := gbfsHarness(t, t.TempDir()) // exists, but no .git
	o := New(Config{RepoURL: origin(t, false), StagingBranch: "staging"}, h.opts).Run(context.Background())
	if o.Status != "error" || !strings.Contains(o.Error, "shared_repo bind missing") || len(m.calls) != 0 {
		t.Fatalf("outcome %+v, mounts %v", o, m.calls)
	}
}

type noopMounter struct{}

func (noopMounter) Mount(context.Context, string, string, string) error { return nil }

func TestGbfsMountTimeout(t *testing.T) {
	h, _ := gbfsHarness(t, sharedClone(t, origin(t, false)))
	h.opts.Mounter = noopMounter{}
	h.opts.MountTimeout = 200 * time.Millisecond
	err := New(Config{RepoURL: "x", StagingBranch: "staging"}, h.opts).prepareRepository(context.Background())
	if err == nil || !strings.Contains(err.Error(), "did not become ready") {
		t.Fatalf("err %v", err)
	}
}

func TestResolveRepoMode(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope")
	for _, c := range []struct{ mode, shared, want string }{
		{"", dir, RepoModeGbfs},
		{"", missing, RepoModeClone},
		{"clone", dir, RepoModeClone},
		{"gbfs", missing, RepoModeGbfs},
	} {
		if got := ResolveRepoMode(c.mode, c.shared); got != c.want {
			t.Errorf("ResolveRepoMode(%q, %q) = %q, want %q", c.mode, c.shared, got, c.want)
		}
	}
}
