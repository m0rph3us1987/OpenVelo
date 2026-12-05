package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Repository modes (Options.RepoMode, AGENT_REPO_MODE).
const (
	RepoModeGbfs  = "gbfs"  // mount a gbfs view of the orchestrator's /shared_repo at the repo path
	RepoModeClone = "clone" // git clone repo_url into the repo path (tests, CLI, no shared repo)
)

// ResolveRepoMode picks the repository mode: an explicit "gbfs" or "clone"
// wins; otherwise gbfs when sharedRepoPath is a directory, else clone.
func ResolveRepoMode(mode, sharedRepoPath string) string {
	switch mode {
	case RepoModeGbfs, RepoModeClone:
		return mode
	}
	if st, err := os.Stat(sharedRepoPath); err == nil && st.IsDir() {
		return RepoModeGbfs
	}
	return RepoModeClone
}

// Mounter mounts the view of branch of the shared repository at repoPath.
// Mount may return before the view is ready; the caller waits for
// repoPath/.git.
type Mounter interface {
	Mount(ctx context.Context, branch, repoPath, sharedRepoPath string) error
}

// GbfsMounter runs `gbfs mount <branch> <repoPath>` with cwd=sharedRepoPath,
// detached in its own session so the FUSE process outlives the call (legacy
// git-helpers/gbfs.ts spawnGbfsMount).
type GbfsMounter struct{}

func (GbfsMounter) Mount(ctx context.Context, branch, repoPath, sharedRepoPath string) error {
	bin := ResolveGbfsBinary()
	if bin == "" {
		return errors.New("gbfs binary not found. Expected /gbfs/gbfs (or on PATH, or via GBFS_BINARY env). " +
			"The container image must install gbfs and fuse3; see components/agent2/Dockerfile")
	}
	cmd := exec.Command(bin, "mount", branch, repoPath) // not CommandContext: the mount must survive
	cmd.Dir = sharedRepoPath
	detachSession(cmd) // stdio stays nil: /dev/null
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("gbfs mount failed to start: %w", err)
	}
	go func() { _ = cmd.Wait() }() // reap it when it exits (unmount / failure)
	return nil
}

// ResolveGbfsBinary returns the gbfs binary: GBFS_BINARY / OPENVELO_GBFS_PATH,
// then /gbfs/gbfs, then PATH; "" if none.
func ResolveGbfsBinary() string {
	for _, env := range []string{"GBFS_BINARY", "OPENVELO_GBFS_PATH"} {
		if p := os.Getenv(env); p != "" && exists(p) {
			return p
		}
	}
	if exists("/gbfs/gbfs") {
		return "/gbfs/gbfs"
	}
	if p, err := exec.LookPath("gbfs"); err == nil {
		return p
	}
	return ""
}

var gbfsVersionRe = regexp.MustCompile(`(?i)version\s+v?(\d+\.\d+\.\d+)`)

// CheckGbfs verifies that the gbfs binary runs (legacy gbfs-check.ts): it
// prints a "GitBranchFS version X.Y.Z" banner (and exits non-zero) without
// arguments. It returns the binary path and version.
func CheckGbfs() (path, version string, err error) {
	path = ResolveGbfsBinary()
	if path == "" {
		return "", "", errors.New("gbfs binary not found. Expected at /gbfs/gbfs or on PATH (GBFS_BINARY / OPENVELO_GBFS_PATH override it)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, runErr := exec.CommandContext(ctx, path).CombinedOutput()
	var ee *exec.ExitError
	if runErr != nil && !errors.As(runErr, &ee) {
		return path, "", fmt.Errorf("gbfs found at %s but failed to execute: %w", path, runErr)
	}
	if !strings.Contains(strings.ToLower(string(out)), "gitbranchfs") {
		return path, "", fmt.Errorf("gbfs at %s ran but did not emit a recognized banner: %s", path, clip(strings.TrimSpace(string(out)), 200))
	}
	if m := gbfsVersionRe.FindStringSubmatch(string(out)); m != nil {
		version = m[1]
	}
	return path, version, nil
}

// waitForMount polls repoPath/.git until it appears or timeout passes.
func waitForMount(ctx context.Context, repoPath string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	probe := filepath.Join(repoPath, ".git")
	for {
		if exists(probe) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("gbfs mount did not become ready at %s within %s", repoPath, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// prepareGbfs mounts the staging view of the shared repository at the repo
// path and aligns it with the remote (legacy git-helpers/reset.ts
// resetToStaging):
//
//  1. origin/<staging> exists → checkout -B <staging> origin/<staging> (remote wins)
//  2. only a local <staging>  → checkout <staging>
//  3. neither                 → create <staging> from the default branch, push -u (best effort)
//
// Unlike the legacy helper, case 1 doesn't require a local branch: a
// remote-only staging branch is checked out from origin instead of being
// re-created from the default branch.
func (j *Job) prepareGbfs(ctx context.Context) error {
	shared := j.opts.SharedRepoPath
	repo := j.opts.RepoPath
	staging := j.cfg.StagingBranch
	if !exists(filepath.Join(shared, ".git")) {
		return fmt.Errorf("shared_repo bind missing or empty at %s: %s not found. "+
			"The orchestrator must bind the project cache (shared_repos/<projectId>/repository) into the container at %s",
			shared, filepath.Join(shared, ".git"), shared)
	}
	if r := j.run(ctx, shared, "git", "fetch", "--prune", "origin"); !r.ok() {
		// A failed fetch (offline, deleted remote) doesn't invalidate the local refs.
		j.logf("Warning: git fetch --prune origin failed (continuing): %s", lastLine(r.Output))
	}
	if err := os.MkdirAll(repo, 0o755); err != nil {
		return err
	}
	j.logf("gbfs mount %s %s (cwd=%s)", staging, repo, shared)
	m := j.opts.Mounter
	if m == nil {
		m = GbfsMounter{}
	}
	if err := m.Mount(ctx, staging, repo, shared); err != nil {
		return err
	}
	timeout := j.opts.MountTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if err := waitForMount(ctx, repo, timeout); err != nil {
		return err
	}

	remote := j.git(ctx, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+staging).ok()
	local := j.git(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+staging).ok()
	switch {
	case remote:
		if r := j.git(ctx, "checkout", "-B", staging, "origin/"+staging); !r.ok() {
			return fmt.Errorf("git checkout -B %s origin/%s failed: %s", staging, staging, lastLine(r.Output))
		}
	case local:
		if r := j.git(ctx, "checkout", staging); !r.ok() {
			return fmt.Errorf("git checkout %s failed: %s", staging, lastLine(r.Output))
		}
	default:
		if def := j.defaultBranch(ctx, shared); def != "" {
			if r := j.git(ctx, "checkout", def); !r.ok() {
				j.logf("Warning: checkout of the default branch %s failed (continuing)", def)
			}
		}
		j.logf("Staging branch %s not found locally or on the remote. Creating it...", staging)
		if r := j.git(ctx, "checkout", "-B", staging); !r.ok() {
			return fmt.Errorf("git checkout -B %s failed: %s", staging, lastLine(r.Output))
		}
		if r := j.git(ctx, "push", "-u", "origin", staging); !r.ok() {
			j.logf("Warning: push -u origin %s failed (continuing): %s", staging, lastLine(r.Output))
		}
	}
	return nil
}

var headBranchRe = regexp.MustCompile(`(?i)HEAD branch:\s*(\S+)`)

// defaultBranch resolves the remote's default branch in dir from
// refs/remotes/origin/HEAD, falling back to `git remote show origin`.
func (j *Job) defaultBranch(ctx context.Context, dir string) string {
	if r := j.run(ctx, dir, "git", "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); r.ok() {
		if ref := strings.TrimSpace(r.Output); strings.HasPrefix(ref, "refs/remotes/origin/") {
			return strings.TrimPrefix(ref, "refs/remotes/origin/")
		}
	}
	if r := j.run(ctx, dir, "git", "remote", "show", "origin"); r.ok() {
		if m := headBranchRe.FindStringSubmatch(r.Output); m != nil && m[1] != "(unknown)" {
			return m[1]
		}
	}
	return ""
}
