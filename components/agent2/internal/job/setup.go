package job

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"agent-cli/internal/tools"
)

// Setup verdicts reported by the setup agent (setup_verdict tool or the
// verdict file).
const (
	VerdictSetupOK        = "SETUP_OK"
	VerdictSetupAdjusted  = "SETUP_ADJUSTED"
	VerdictInScopeFailure = "IN_SCOPE_FAILURE"
	VerdictBuildError     = "BUILD_ERROR"
	VerdictEmptyProject   = "EMPTY_PROJECT"
)

var setupVerdicts = []string{VerdictSetupOK, VerdictSetupAdjusted, VerdictInScopeFailure, VerdictBuildError, VerdictEmptyProject}

// setupScript returns the setup script to run and to let the setup agent
// edit: the repo-root setup.sh, else the legacy .openvelo/setup.sh, else
// (neither exists) the repo-root path.
func (j *Job) setupScript() string {
	root := j.repo("setup.sh")
	if exists(root) {
		return root
	}
	if legacy := j.repo(".openvelo", "setup.sh"); exists(legacy) {
		return legacy
	}
	return root
}

// setupEnvironment is OpenVelo's SETUP phase (legacy workflow.ts runSetup):
// up to MaxRetries times it runs setup.sh, the build and (if the build
// passed and the project is not empty) the tests, all bounded. When the
// build or the tests fail, a fresh setup agent decides with a verdict:
// SETUP_OK / EMPTY_PROJECT end the phase, IN_SCOPE_FAILURE ends it and marks
// the baseline failures as in scope for the job, SETUP_ADJUSTED commits the
// edited setup script and runs the next iteration, BUILD_ERROR or no verdict
// fail the job permanently. It returns true for an empty project.
func (j *Job) setupEnvironment(ctx context.Context) (bool, error) {
	if !j.opts.SkipAptUpdate {
		if _, err := exec.LookPath("apt-get"); err == nil && os.Geteuid() == 0 {
			j.logf("Updating package lists...")
			j.runBounded(ctx, "/", "apt-get update -y")
		}
	}
	buildCmd := strings.TrimSpace(j.cfg.BuildCmd)
	testCmd := strings.TrimSpace(j.cfg.TestCmd)
	emptyProject := false
	done := false
	for attempt := 1; attempt <= j.opts.MaxRetries && !done; attempt++ {
		setupSh := j.setupScript()
		if exists(setupSh) {
			j.logf("Running setup script %s (iteration %d/%d)", setupSh, attempt, j.opts.MaxRetries)
			if r := j.runBounded(ctx, j.opts.RepoPath, "bash "+shellQuote(setupSh)); !r.ok() {
				j.logf("Warning: the setup script exited with code %d (continuing with the build).", r.Code)
			}
		}
		var build, test result
		if buildCmd != "" {
			build = j.buildTest(ctx, "build", buildCmd)
		}
		empty := len(repoFiles(j.opts.RepoPath)) == 0
		if build.ok() && testCmd != "" && !empty && !emptyProject {
			test = j.buildTest(ctx, "test", testCmd)
		} else if build.ok() && testCmd != "" {
			j.logf("Empty project detected. Skipping the baseline tests.")
		}
		if build.ok() && test.ok() {
			done = true
			break
		}
		if !build.ok() {
			j.logf("The baseline build fails; asking the setup agent.")
		} else {
			j.logf("The baseline tests fail; asking the setup agent.")
		}

		verdict, err := j.runSetupAgent(ctx, setupSh, empty, buildCmd, build.Output, testCmd, test.Output)
		if err != nil {
			return false, err
		}
		j.logf("[setup] verdict: %s", orNone(verdict))
		switch verdict {
		case VerdictSetupOK:
			done = true
		case VerdictInScopeFailure:
			j.logf("[setup] Baseline build/test failures are within the job scope. Proceeding to implementation; post-implementation checks must still pass.")
			j.baselineInScope = true
			done = true
		case VerdictEmptyProject:
			j.logf("The project is still empty; the story scaffolds it. Proceeding.")
			emptyProject, done = true, true
		case VerdictSetupAdjusted:
			used := j.setupScript()
			rel, err := filepath.Rel(j.opts.RepoPath, used)
			if err != nil {
				rel = used
			}
			j.logf("The setup agent adjusted %s. Committing it...", rel)
			j.git(ctx, "add", "--", rel)
			j.git(ctx, "commit", "--no-verify", "-m", "chore: adjust setup.sh for missing dependencies/tools")
		case VerdictBuildError:
			return false, maxRetries("Setup blocked: Build or test failure is outside the job repair scope or could not be confidently matched to it (setup agent verdict BUILD_ERROR).")
		default:
			return false, maxRetries("the setup agent reported no valid verdict (expected one of %s)", strings.Join(setupVerdicts, ", "))
		}
	}
	if !done {
		return false, maxRetries("Setup (build/test) failed after max retries.")
	}
	j.logf("Setup phase complete.")
	return emptyProject || len(repoFiles(j.opts.RepoPath)) == 0, nil
}

// runSetupAgent runs a fresh setup agent on the failing baseline and returns
// its verdict: the setup_verdict tool call, else the verdict file.
func (j *Job) runSetupAgent(ctx context.Context, setupSh string, empty bool, buildCmd, buildOut, testCmd, testOut string) (string, error) {
	_ = os.Remove(j.opts.VerdictPath) // a stale verdict must not be inherited
	var verdict string
	var mu sync.Mutex
	tool := &tools.Func{Name: "setup_verdict",
		Description: "Report your final setup verdict. Call it exactly once, after any setup script change.",
		Schema:      `{"type":"object","properties":{"verdict":{"type":"string","enum":["` + strings.Join(setupVerdicts, `","`) + `"]}},"required":["verdict"]}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct{ Verdict string }
			if err := json.Unmarshal(raw, &a); err != nil {
				return "", err
			}
			v := strings.TrimSpace(a.Verdict)
			if !contains(setupVerdicts, v) {
				return "", fmt.Errorf("unknown verdict %q (use one of %s)", a.Verdict, strings.Join(setupVerdicts, ", "))
			}
			mu.Lock()
			verdict = v
			mu.Unlock()
			return "Verdict " + v + " recorded. End your turn now.", nil
		}}
	a := j.newTaskAgent("setup", tool)
	prompt := j.taskPrompt("setup", map[string]string{
		"REPO_IS_EMPTY": fmt.Sprint(empty),
		"BUILD_CMD":     orNone(buildCmd),
		"BUILD_OUTPUT":  tail(buildOut, 4000),
		"TEST_CMD":      orNone(testCmd),
		"TEST_OUTPUT":   tail(testOut, 4000),
		"SETUP_SH_PATH": setupSh,
		"VERDICT_PATH":  j.opts.VerdictPath,
		"STORY_TITLE":   orNone(j.cfg.JobTitle),
		"STORY_CONTENT": orNone(j.cfg.Story),
		"REPO_PATH":     j.opts.RepoPath,
	})
	_, err := a.Run(ctx, prompt)
	j.tel.removeTodos("setup")
	if err != nil {
		return "", fmt.Errorf("setup agent: %w", err)
	}
	mu.Lock()
	v := verdict
	mu.Unlock()
	if v != "" {
		return v, nil
	}
	if b, err := os.ReadFile(j.opts.VerdictPath); err == nil {
		if s := strings.TrimSpace(string(b)); contains(setupVerdicts, s) {
			j.logf("[setup] verdict read from %s", j.opts.VerdictPath)
			return s, nil
		}
		j.logf("[setup] %s holds no valid verdict: %q", j.opts.VerdictPath, clip(strings.TrimSpace(string(b)), 200))
	}
	return "", nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// ---- .NET support (ported from the TS agent's dotnet.ts) ----

var dotnetBuildRe = regexp.MustCompile(`^\s*dotnet\s+build\b`)

// isDotnetRepo looks for *.sln / *.csproj up to two directories deep.
func isDotnetRepo(root string) bool {
	found := false
	walkDepth(root, 2, func(path string, d os.DirEntry) {
		if !d.IsDir() && (strings.HasSuffix(d.Name(), ".sln") || strings.HasSuffix(d.Name(), ".csproj")) {
			found = true
		}
	})
	return found
}

type nugetFeed struct{ name, url string }

var adoFeedRe = regexp.MustCompile(`(?i)<add\s+key="([^"]+)"\s+value="(https?://pkgs\.dev\.azure\.com/[^"]+)"`)

// adoFeeds finds Azure DevOps feeds in nuget.config files (3 levels deep).
func adoFeeds(root string) []nugetFeed {
	var feeds []nugetFeed
	walkDepth(root, 3, func(path string, d os.DirEntry) {
		if d.IsDir() || !strings.EqualFold(d.Name(), "nuget.config") {
			return
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return
		}
		for _, m := range adoFeedRe.FindAllStringSubmatch(string(b), -1) {
			feeds = append(feeds, nugetFeed{name: m[1], url: m[2]})
		}
	})
	return feeds
}

func walkDepth(root string, maxDepth int, fn func(string, os.DirEntry)) {
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > maxDepth {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			fn(p, e)
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && e.Name() != "node_modules" {
				walk(p, depth+1)
			}
		}
	}
	walk(root, 0)
}

// setupDotnet registers private Azure DevOps NuGet feeds with the repo PAT
// and keeps .NET build output out of git.
func (j *Job) setupDotnet(ctx context.Context) {
	if !isDotnetRepo(j.opts.RepoPath) {
		return
	}
	j.logf(".NET repository detected — running NuGet setup...")
	if feeds := adoFeeds(j.opts.RepoPath); len(feeds) > 0 && j.cfg.RepoPAT != "" {
		for _, f := range feeds {
			if !j.run(ctx, j.opts.RepoPath, "dotnet", "nuget", "add", "source", f.url, "--name", f.name,
				"--username", "openvelo-agent", "--password", j.cfg.RepoPAT, "--store-password-in-clear-text").ok() {
				j.run(ctx, j.opts.RepoPath, "dotnet", "nuget", "update", "source", f.name,
					"--username", "openvelo-agent", "--password", j.cfg.RepoPAT, "--store-password-in-clear-text")
			}
			j.probeFeed(ctx, f)
		}
	}
	exclude := j.repo(".git", "info", "exclude")
	_ = os.MkdirAll(filepath.Dir(exclude), 0o755)
	b, _ := os.ReadFile(exclude)
	var add []string
	for _, p := range []string{"bin/", "obj/", ".vs/", "TestResults/"} {
		if !strings.Contains(string(b), p) {
			add = append(add, p)
		}
	}
	if len(add) > 0 {
		if f, err := os.OpenFile(exclude, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			fmt.Fprintf(f, "\n# .NET build artifacts (auto-added by OpenVelo agent)\n%s\n", strings.Join(add, "\n"))
			f.Close()
		}
	}
}

func (j *Job) probeFeed(ctx context.Context, f nugetFeed) {
	u := strings.TrimSuffix(strings.TrimSuffix(f.url, "/"), "index.json")
	u = strings.TrimSuffix(u, "/") + "/index.json"
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("openvelo:"+j.cfg.RepoPAT)))
	resp, err := http.DefaultClient.Do(req)
	switch {
	case err != nil:
		j.logf("⚠ Feed %q unreachable: %v", f.name, err)
	case resp.StatusCode == 401:
		j.logf("⚠ Feed %q returned 401 Unauthorized. Ensure the PAT has Packaging (Read) scope.", f.name)
	case resp.StatusCode >= 300:
		j.logf("⚠ Feed %q returned HTTP %d.", f.name, resp.StatusCode)
	default:
		j.logf("✓ Feed %q is reachable.", f.name)
	}
	if resp != nil {
		resp.Body.Close()
	}
}

// dotnetBuild runs an explicit restore, then the build with --no-restore and
// NuGet auditing disabled (private feeds don't serve vulnerability data).
func (j *Job) dotnetBuild(ctx context.Context, buildCmd string) result {
	props := regexp.MustCompile(`/p:\S+`).FindAllString(buildCmd, -1)
	target := ""
	for _, p := range strings.Fields(dotnetBuildRe.ReplaceAllString(buildCmd, "")) {
		if !strings.HasPrefix(p, "-") && !strings.HasPrefix(p, "/") {
			target = p
			break
		}
	}
	restore := strings.Join(append([]string{"dotnet restore", target}, props...), " ")
	if r := j.runBounded(ctx, j.opts.RepoPath, restore); !r.ok() {
		r.Output = fmt.Sprintf("[restore] %s\n%s", restore, r.Output)
		return r
	}
	cmd := buildCmd
	if !strings.Contains(cmd, "--no-restore") {
		cmd += " --no-restore"
	}
	if !strings.Contains(cmd, "NuGetAudit") {
		cmd += " /p:NuGetAudit=false"
	}
	return j.runBounded(ctx, j.opts.RepoPath, cmd)
}
