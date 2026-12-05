package job

import (
	"context"
	"os"
)

// builtin is a Go step of a workflow (workflow.Builtins). A failed result
// goes to the step's routes ("failed"); an error ends the job.
type builtin func(j *Job, ctx context.Context) (stepResult, error)

// builtins are the Go steps the workflows can use.
var builtins = map[string]builtin{
	// workdir prepares REPO_PATH for a job without a repository.
	"workdir": func(j *Job, _ context.Context) (stepResult, error) {
		if err := os.MkdirAll(j.opts.RepoPath, 0o755); err != nil {
			return stepResult{}, err
		}
		j.logf("No repo_url: working on %s as is (no clone, push or pull request).", j.opts.RepoPath)
		return stepResult{}, nil
	},
	// setup prepares the repository (gbfs or clone, work branch) and checks
	// the environment (setup.sh → build → test, setup agent). Nothing to do
	// without a repository.
	"setup": func(j *Job, ctx context.Context) (stepResult, error) {
		if j.local() {
			return stepResult{}, nil
		}
		if err := j.prepareRepository(ctx); err != nil {
			return stepResult{}, err
		}
		empty, err := j.setupEnvironment(ctx)
		j.emptyProject = empty
		return stepResult{}, err
	},
	// build_test stages the changes, runs the test-prep agent and the
	// bounded build and tests.
	"build_test": func(j *Job, ctx context.Context) (stepResult, error) {
		ok, out := j.runTesting(ctx)
		return stepResult{failed: !ok, detail: out}, nil
	},
	// commit_docs commits docs/ on its own.
	"commit_docs": func(j *Job, ctx context.Context) (stepResult, error) {
		if j.local() {
			return stepResult{}, nil
		}
		j.commitDocs(ctx)
		return stepResult{}, nil
	},
	// push commits, rebases and pushes the work and creates the PR.
	"push": func(j *Job, ctx context.Context) (stepResult, error) {
		if j.local() {
			return stepResult{}, nil
		}
		return stepResult{}, j.finish(ctx)
	},

	// The tester's steps (pipeline_tester.go).
	"tester.wipe": func(j *Job, _ context.Context) (stepResult, error) {
		return stepResult{}, j.wipeTesterArtifacts()
	},
	"tester.plan":    (*Job).testerPlan,
	"tester.entries": (*Job).testerEntries,
	"tester.verdict": (*Job).testerVerdict,
}

// outcomeReporters build a workflow's finish fields from the job's state,
// after it succeeded or failed (err) (workflow.Outcomes).
var outcomeReporters = map[string]func(j *Job, err error) Outcome{
	"tester": (*Job).testerOutcome,
}
