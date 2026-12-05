package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"agent-cli/internal/repohost"
)

// prepareRepository sets up the repository and creates (or resumes) the
// work branch. In gbfs mode it mounts a view of the orchestrator's shared
// clone; in clone mode it clones repo_url and makes sure the staging branch
// exists.
func (j *Job) prepareRepository(ctx context.Context) error {
	j.gitMu.Lock()
	defer j.gitMu.Unlock()

	mode := ResolveRepoMode(j.opts.RepoMode, j.opts.SharedRepoPath)
	j.logf("Repository mode: %s", mode)
	var err error
	if mode == RepoModeGbfs {
		err = j.prepareGbfs(ctx)
		if err == nil {
			j.ensureIdentity(ctx)
		}
	} else {
		err = j.prepareClone(ctx)
	}
	if err != nil {
		return err
	}
	if err := j.ensureFeatureBranch(ctx); err != nil {
		return err
	}
	j.setupDotnet(ctx)
	j.repoReady = true
	return nil
}

// prepareClone clones repo_url into the (empty) repo path and checks out
// the staging branch, creating it (and the initial commit of an empty
// repository) when needed.
func (j *Job) prepareClone(ctx context.Context) error {
	if entries, _ := os.ReadDir(j.opts.RepoPath); len(entries) > 0 {
		return fmt.Errorf("%s is not empty; refusing to clone into it", j.opts.RepoPath)
	}
	if r := j.run(ctx, "/", "git", "clone", j.cfg.RepoURL, j.opts.RepoPath); !r.ok() {
		return fmt.Errorf("git clone failed (exit %d)", r.Code)
	}
	j.ensureIdentity(ctx)

	staging := j.cfg.StagingBranch
	// The remote's branches decide emptiness: HEAD can also be unborn when
	// the remote's default branch points at a branch that doesn't exist.
	remoteBranches := strings.Fields(j.git(ctx, "for-each-ref", "--format=%(refname:lstrip=3)", "refs/remotes/origin").Output)
	remoteBranches = slices.DeleteFunc(remoteBranches, func(b string) bool { return b == "HEAD" })
	if len(remoteBranches) == 0 {
		j.logf("Repository is empty. Initializing the foundational branches...")
		j.git(ctx, "checkout", "-b", "main")
		if err := os.WriteFile(j.repo(".gitkeep"), nil, 0o644); err != nil {
			return err
		}
		for _, s := range [][]string{
			{"add", ".gitkeep"},
			{"commit", "-m", "chore: initial commit"},
			{"push", "origin", "main"},
		} {
			if r := j.git(ctx, s...); !r.ok() {
				return fmt.Errorf("git %s failed (exit %d)", s[0], r.Code)
			}
		}
		if staging != "main" {
			j.git(ctx, "checkout", "-b", staging)
			if r := j.git(ctx, "push", "origin", staging); !r.ok() {
				return fmt.Errorf("pushing %s failed (exit %d)", staging, r.Code)
			}
		}
		j.git(ctx, "fetch", "origin")
	} else {
		local := j.git(ctx, "rev-parse", "--verify", "--quiet", staging).ok()
		remote := j.git(ctx, "rev-parse", "--verify", "--quiet", "origin/"+staging).ok()
		if !local && !remote {
			base := "HEAD"
			if !j.git(ctx, "rev-parse", "--verify", "--quiet", "HEAD").ok() {
				base = "origin/" + remoteBranches[0] // no checkout: the remote HEAD is dangling
				if slices.Contains(remoteBranches, "main") {
					base = "origin/main"
				}
			}
			j.logf("Staging branch %s not found locally or on the remote. Creating it from %s...", staging, base)
			j.git(ctx, "checkout", "-b", staging, base)
			if r := j.git(ctx, "push", "origin", staging); !r.ok() {
				return fmt.Errorf("pushing %s failed (exit %d)", staging, r.Code)
			}
			j.git(ctx, "fetch", "origin")
		} else {
			j.logf("Checking out staging branch %s...", staging)
			if r := j.git(ctx, "checkout", staging); !r.ok() {
				return fmt.Errorf("checking out %s failed (exit %d)", staging, r.Code)
			}
			j.git(ctx, "pull", "origin", staging)
		}
	}
	return nil
}

// ensureIdentity sets a commit identity for the repository when git has
// none configured (the image configures one globally).
func (j *Job) ensureIdentity(ctx context.Context) {
	if j.git(ctx, "config", "user.email").ok() {
		return
	}
	j.git(ctx, "config", "user.email", "openvelo-agent@openvelo.org")
	j.git(ctx, "config", "user.name", "OpenVelo Agent")
}

// ensureFeatureBranch resumes from origin/feature-<job> (a checkpoint of an
// earlier attempt) or starts a fresh work branch from the staging branch.
func (j *Job) ensureFeatureBranch(ctx context.Context) error {
	cp := j.checkpointBranch
	stamp := strings.NewReplacer(":", "-", ".", "-").Replace(time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
	j.branch = cp + "-" + stamp
	if j.git(ctx, "ls-remote", "--exit-code", "--heads", "origin", cp).ok() {
		j.logf("Resuming from checkpoint origin/%s...", cp)
		j.git(ctx, "fetch", "origin", cp)
		if r := j.git(ctx, "checkout", "-b", j.branch, "origin/"+cp); !r.ok() {
			return fmt.Errorf("checking out the checkpoint failed (exit %d)", r.Code)
		}
		j.git(ctx, "push", "origin", "--delete", cp)
		j.logf("Checkpoint branch deleted. Working in %s.", j.branch)
		return nil
	}
	// Base the branch on origin/<staging> when the remote has it, else on
	// the local staging branch (gbfs view of a never-pushed staging branch).
	base := j.cfg.StagingBranch
	if j.stagingOnRemote(ctx) {
		base = "origin/" + base
	}
	j.logf("Starting fresh with new branch %s from %s...", j.branch, base)
	if r := j.git(ctx, "checkout", "-b", j.branch, base); !r.ok() {
		return fmt.Errorf("creating the work branch %s from %s failed: %s", j.branch, base, lastLine(r.Output))
	}
	return nil
}

// stagingOnRemote reports whether origin has the staging branch.
func (j *Job) stagingOnRemote(ctx context.Context) bool {
	return j.git(ctx, "ls-remote", "--exit-code", "--heads", "origin", j.cfg.StagingBranch).ok()
}

// ensureGitIgnore appends build-artifact patterns for the detected stacks
// (and implementer-notes.md while it exists).
func (j *Job) ensureGitIgnore() {
	path := j.repo(".gitignore")
	b, _ := os.ReadFile(path)
	existing := map[string]bool{}
	for _, l := range strings.Split(string(b), "\n") {
		existing[strings.TrimSpace(l)] = true
	}
	byMarker := []struct {
		marker   string
		patterns []string
	}{
		{"package.json", []string{"node_modules/", "dist/", ".npm/"}},
		{"Cargo.toml", []string{"target/"}},
		{"go.mod", []string{"*.exe", "*.exe~", "*.dll", "*.so", "*.dylib"}},
		{"Gemfile", []string{"vendor/bundle/"}},
		{"pyproject.toml", []string{"__pycache__/", "*.pyc", ".venv/", "*.egg-info/"}},
		{"requirements.txt", []string{"__pycache__/", "*.pyc", ".venv/"}},
	}
	var want []string
	for _, m := range byMarker {
		if exists(j.repo(m.marker)) {
			want = append(want, m.patterns...)
		}
	}
	for _, f := range repoFiles(j.opts.RepoPath) {
		switch filepath.Ext(f) {
		case ".csproj", ".sln":
			want = append(want, "bin/", "obj/")
		}
	}
	if exists(j.notesPath()) {
		want = append(want, notesFile)
	}
	var missing []string
	for _, p := range want {
		if !existing[p] {
			existing[p] = true
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return
	}
	content := strings.Join(missing, "\n") + "\n"
	if len(b) == 0 {
		content = "# Automatically added by OpenVelo agent\n" + content
	} else if !strings.HasSuffix(string(b), "\n") {
		content = "\n" + content
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		j.logf("Cannot update .gitignore: %v", err)
		return
	}
	defer f.Close()
	_, _ = f.WriteString(content)
	j.logf("Appended to .gitignore: %s", strings.Join(missing, ", "))
}

// finish commits the work, rebases it onto the staging branch, pushes it
// and creates + merges the pull request (legacy workflow.ts finish()).
func (j *Job) finish(ctx context.Context) error {
	j.gitMu.Lock()
	defer j.gitMu.Unlock()
	j.stage(stagePushing, j.attempt, j.opts.MaxRetries)
	staging := j.cfg.StagingBranch

	// Agent working files never reach the repository (legacy finish()).
	j.ensureGitIgnore()
	for _, f := range []string{notesFile, "kilo.json", "opencode.json"} {
		if p := j.repo(f); exists(p) {
			if err := os.Remove(p); err == nil {
				j.logf("Removed %s before commit.", f)
			}
		}
	}
	j.git(ctx, "rm", "--cached", "--quiet", "--ignore-unmatch", "--", notesFile)
	j.git(ctx, "add", "-A")

	// Base ref: origin/<staging> when the remote has it. A local-only
	// staging branch is pushed first so the pull request has a base.
	onRemote := j.stagingOnRemote(ctx)
	baseRef := staging
	if onRemote {
		j.git(ctx, "fetch", "origin", staging)
		baseRef = "origin/" + staging
	} else {
		j.logf("origin/%s missing; pushing the local %s to origin as the PR base...", staging, staging)
		if r := j.git(ctx, "push", "-u", "origin", staging); !r.ok() {
			j.logf("Warning: push -u origin %s failed (continuing): %s", staging, lastLine(r.Output))
		}
	}
	baseCommit := baseRef
	if r := j.git(ctx, "merge-base", baseRef, "HEAD"); r.ok() && strings.TrimSpace(r.Output) != "" {
		baseCommit = strings.TrimSpace(lastLine(r.Output))
	}
	if r := j.git(ctx, "diff", baseCommit, "--cached", "--name-only"); strings.TrimSpace(r.Output) == "" {
		j.logf("No changes compared to %s. Nothing to push — the task had no effect or was already implemented.", staging)
		j.cleanupBranches(ctx, true)
		return nil
	}
	if r := j.git(ctx, "diff", "--cached", "--name-only"); strings.TrimSpace(r.Output) != "" {
		msg := "feat"
		if j.cfg.JobTitle != "" {
			msg += ": " + j.cfg.JobTitle
		}
		if r := j.git(ctx, "commit", "--no-verify", "-m", msg); !r.ok() {
			return fmt.Errorf("commit failed (exit %d)", r.Code)
		}
	} else {
		j.logf("All changes are already committed.")
	}

	j.logf("Rebasing onto the latest %s...", staging)
	if r := j.git(ctx, "rebase", baseRef); !r.ok() {
		j.git(ctx, "rebase", "--abort")
		return errors.New("rebase failed with conflicts; cannot push a broken branch")
	}
	if r := j.git(ctx, "diff", baseRef+"..HEAD", "--name-only"); strings.TrimSpace(r.Output) == "" {
		j.logf("All changes on this branch are already present in %s. Skipping push and pull request.", staging)
		j.cleanupBranches(ctx, true)
		return nil
	}
	if r := j.git(ctx, "push", "origin", j.branch, "--force-with-lease"); !r.ok() {
		return fmt.Errorf("push failed (exit %d)", r.Code)
	}

	j.logf("Creating the pull request to %s...", staging)
	title := fmt.Sprintf("AI Implementation feature(%s): %s", j.opts.JobID, j.cfg.JobTitle)
	pr, err := j.opts.PR(ctx, repohost.Options{
		Host: j.cfg.RepoHost, RepoURL: j.cfg.RepoURL, Token: j.cfg.RepoPAT,
		Source: j.branch, Target: staging, Title: title, Logf: j.logf, APIBase: j.opts.RepoAPIBase,
	})
	if err != nil {
		j.logf("PR failed: %v. Cleaning up...", err)
		j.cleanupBranches(ctx, false)
		return fmt.Errorf("pull request: %w", err)
	}
	j.logf("Pull request #%d has been merged.", pr)
	j.cleanupBranches(ctx, false)
	return nil
}

// cleanupBranches deletes the checkpoint branch on the remote and the local
// work branch (after a hard reset when hardReset is set, i.e. nothing was
// pushed).
func (j *Job) cleanupBranches(ctx context.Context, hardReset bool) {
	if hardReset {
		j.git(ctx, "reset", "--hard")
	}
	if !j.git(ctx, "checkout", j.cfg.StagingBranch).ok() {
		j.git(ctx, "checkout", "--detach")
	}
	if j.git(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+j.branch).ok() {
		j.git(ctx, "branch", "-D", j.branch)
	}
	if j.git(ctx, "ls-remote", "--exit-code", "--heads", "origin", j.checkpointBranch).ok() {
		j.logf("Deleting checkpoint branch %s...", j.checkpointBranch)
		j.git(ctx, "push", "origin", "--delete", j.checkpointBranch)
	}
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}
