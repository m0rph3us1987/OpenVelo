package job

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"agent-cli/internal/orchestrator"
	"agent-cli/internal/workflow"
)

var anyTag = regexp.MustCompile(`\{\{[#^/]?[A-Z0-9_]+\}\}`)

func promptJob(skills string) *Job {
	return New(Config{Story: "STORY-X", JobTitle: "T", StagingBranch: "dev", BuildCmd: "make", TestCmd: "make test"},
		Options{RepoPath: "/r", ReviewPath: "/rev.json", PlanPath: "/p/plan.md", SkillsDir: skills, DataPath: "/vol"})
}

// systemPrompts are the role prompts of the system workflows by
// "workflow/role".
func systemPrompts() map[string]string {
	out := map[string]string{}
	for _, kind := range workflow.Kinds() {
		wf := workflow.Default(kind)
		for name, r := range wf.Roles {
			if r.HasPrompt() {
				out[wf.Name+"/"+name] = r.PromptText
			}
		}
	}
	return out
}

// TestPromptsRender renders every prompt with real values, with and without
// a skill library: no placeholder may be left.
func TestPromptsRender(t *testing.T) {
	prompts := systemPrompts()
	if len(prompts) != 10 {
		t.Fatalf("%d prompts, want coder planner, implementer, reviewer, documenter, setup, testprep and tester planner, tester, verdict, setup", len(prompts))
	}
	for _, skills := range []string{"/lib/SKILLS", ""} {
		j := promptJob(skills)
		values := j.promptValues()
		for k, v := range map[string]string{"REPO_IS_EMPTY": "false", "BUILD_OUTPUT": "out", "TEST_OUTPUT": "out",
			"SETUP_SH_PATH": "/r/setup.sh", "VERDICT_PATH": "/tmp/VERDICT", "STORY_TITLE": "T"} {
			values[k] = v
		}
		for name, raw := range prompts {
			out := renderText(raw, values)
			if strings.Contains(out, "{{") || strings.Contains(out, "}}") {
				t.Errorf("%s (skills %q): unrendered placeholder near %q", name, skills, out[max(0, strings.Index(out, "{{")-40):][:80])
			}
			if !strings.Contains(raw, "SKILLS_PATH") {
				continue
			}
			if skills != "" && (!strings.Contains(out, "/lib/SKILLS/INDEX.md") || strings.Contains(out, "No skill library")) {
				t.Errorf("%s: skills section missing", name)
			}
			if skills == "" && (strings.Contains(out, "INDEX.md`") && strings.Contains(out, "SKILLS/") || !strings.Contains(out, "No skill library is available")) {
				t.Errorf("%s: should say the skills are unavailable", name)
			}
		}
	}
	impl := promptJob("").roleIntro("implementer")
	for _, want := range []string{"/p/plan.md", "/r/implementer-notes.md", "/app/mcp/run.sh", "/app/mcp/stop.sh", "/vol", "todo_write", "STORY-X"} {
		if !strings.Contains(impl, want) {
			t.Errorf("implementer prompt lacks %q", want)
		}
	}
	plan := promptJob("").roleIntro("planner")
	for _, want := range []string{"/p/plan.md", "[ALREADY_IMPLEMENTED]", "/r/docs/index.md", "OKF v0.1", "/vol", "todo_write", "blocking"} {
		if !strings.Contains(plan, want) {
			t.Errorf("planner prompt lacks %q", want)
		}
	}
	test := promptJob("").taskPrompt("testprep", promptJob("").promptValues())
	for _, want := range []string{"State X", "git clean -fd", "make test", "Do NOT modify source code"} {
		if !strings.Contains(test, want) {
			t.Errorf("test prompt lacks %q", want)
		}
	}
	doc := promptJob("").roleIntro("documenter")
	for _, want := range []string{"/r/docs/index.md", "OKF", "okf_version", "only modify files under docs/"} {
		if !strings.Contains(doc, want) {
			t.Errorf("documenter prompt lacks %q", want)
		}
	}
}

// TestPromptsNoHardcodedPaths: prompts take paths from placeholders.
func TestPromptsNoHardcodedPaths(t *testing.T) {
	texts := map[string]string{}
	for name, p := range systemPrompts() {
		texts[name] = anyTag.ReplaceAllString(p, "")
	}
	j := promptJob("")
	texts["coordinator system prompt"] = orchestrator.BuildCoordinatorPrompt("P", orchestrator.PromptOptions{Workdir: "/r"}, 4)
	texts["coordinator brief"] = j.coordinatorBrief(false)
	for _, st := range j.wf.CoordinatorStages() {
		texts["stage turn "+st] = j.stageTurn(st, 1, "failure")
	}
	for name, s := range texts {
		for _, bad := range []string{"/SKILLS", ".openvelo/", "/tmp/IMPLEMENTATION_PLAN", "/root/REVIEW", "todowrite", "set_stage", "kilo"} {
			if strings.Contains(s, bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
	}
}

func TestRenderSections(t *testing.T) {
	in := "a{{#K}}[{{K}}]{{/K}}{{^K}}none{{/K}}b{{#M}}m{{/M}}"
	if got := renderText(in, map[string]string{"K": "v"}); got != "a[v]b" {
		t.Errorf("set: %q", got)
	}
	if got := renderText(in, map[string]string{}); got != "anoneb" {
		t.Errorf("unset: %q", got)
	}
}

// TestSkillsResolution checks the legacy lookup order with temp dirs.
func TestSkillsResolution(t *testing.T) {
	if c := skillsCandidates("windows", `C:\agent`); c[0] != `C:\SKILLS` {
		t.Fatalf("windows mount %q", c[0])
	}
	root := t.TempDir()
	cwd := filepath.Join(root, "components", "agent")
	c := skillsCandidates("linux", cwd)
	if c[0] != "/SKILLS" || c[1] != filepath.Join(root, "data", "SKILLS") || c[2] != filepath.Join(cwd, "data", "SKILLS") || c[3] != filepath.Join(cwd, "prompts", "SKILLS") {
		t.Fatalf("candidates %v", c)
	}
	c[0] = filepath.Join(root, "mount", "SKILLS") // stand-in for /SKILLS
	if got := firstDir(c); got != "" {
		t.Fatalf("nothing exists yet, got %q", got)
	}
	// Create from lowest to highest priority: each new one wins.
	for i := len(c) - 1; i >= 0; i-- {
		if err := os.MkdirAll(c[i], 0o755); err != nil {
			t.Fatal(err)
		}
		if got := firstDir(c); got != c[i] {
			t.Fatalf("with %d candidates present got %q, want %q", len(c)-i, got, c[i])
		}
	}
	// A file is not a skill library.
	f := filepath.Join(root, "file")
	_ = os.WriteFile(f, nil, 0o644)
	if got := firstDir([]string{f}); got != "" {
		t.Fatalf("file accepted: %q", got)
	}
}
