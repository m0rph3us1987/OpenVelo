package job

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// The prompts of the agents are the roles of the job's workflow
// (prompt_text, inline in the YAML; ported from the legacy agent's
// prompts/*.txt). A coordinator subagent gets its role's rendered prompt
// plus the role's note as its instructions (roleIntro); a harness task
// agent (setup, testprep, the tester builtins, agent steps) runs on the
// role's intro plus its rendered prompt (taskPrompt).

var placeholder = regexp.MustCompile(`\{\{([A-Z0-9_]+)\}\}`)

// renderText fills a prompt: {{#KEY}}…{{/KEY}} is kept only when KEY has a
// non-empty value, {{^KEY}}…{{/KEY}} only when it has none, and {{KEY}} is
// replaced by the value.
func renderText(s string, values map[string]string) string {
	s = renderSections(s, values)
	return placeholder.ReplaceAllStringFunc(s, func(m string) string {
		return values[placeholder.FindStringSubmatch(m)[1]]
	})
}

var sectionOpen = regexp.MustCompile(`\{\{([#^])([A-Z0-9_]+)\}\}`)

// renderSections resolves the (non-nested) conditional sections.
func renderSections(s string, values map[string]string) string {
	var out strings.Builder
	for {
		loc := sectionOpen.FindStringSubmatchIndex(s)
		if loc == nil {
			out.WriteString(s)
			return out.String()
		}
		kind, key := s[loc[2]:loc[3]], s[loc[4]:loc[5]]
		closeTag := "{{/" + key + "}}"
		end := strings.Index(s[loc[1]:], closeTag)
		if end < 0 { // unbalanced: leave the rest as is
			out.WriteString(s)
			return out.String()
		}
		out.WriteString(s[:loc[0]])
		body := s[loc[1] : loc[1]+end]
		if set := strings.TrimSpace(values[key]) != ""; set == (kind == "#") {
			out.WriteString(body)
		}
		s = s[loc[1]+end+len(closeTag):]
	}
}

// roleIntro returns the instructions given to a subagent of role: its
// rendered prompt and its note ("" for a role without a prompt).
func (j *Job) roleIntro(role string) string {
	r := j.role(role)
	if !r.HasPrompt() {
		return ""
	}
	s := renderText(r.PromptText, j.promptValues())
	if n := strings.TrimSpace(r.Note); n != "" {
		s += "\n\n" + n
	}
	return s
}

// taskPrompt is the prompt of a harness task agent of role: the role's
// intro (unrendered) and its prompt rendered with values.
func (j *Job) taskPrompt(role string, values map[string]string) string {
	r := j.role(role)
	s := renderText(r.PromptText, values)
	if r.Intro != "" {
		s = r.Intro + "\n\n" + s
	}
	return s
}

func (j *Job) promptValues() map[string]string {
	return map[string]string{
		"STORY_TITLE":    orNone(j.cfg.JobTitle),
		"STORY_CONTENT":  j.storyText(),
		"REPO_PATH":      j.opts.RepoPath,
		"SKILLS_PATH":    j.opts.SkillsDir,
		"PLAN_PATH":      j.opts.PlanPath,
		"DATA_PATH":      j.opts.DataPath,
		"REVIEW_PATH":    j.opts.ReviewPath,
		"NOTES_PATH":     j.notesPath(),
		"DOCS_PATH":      j.repo("docs"),
		"BUILD_CMD":      orNone(j.cfg.BuildCmd),
		"TEST_CMD":       orNone(j.cfg.TestCmd),
		"STAGING_BRANCH": j.cfg.StagingBranch,
		// The legacy checkpoint branch usually doesn't exist; the staging
		// branch always does.
		"CHECKPOINT_BRANCH": j.cfg.StagingBranch,
		// Tester-pipeline placeholders. Defaults make the test prompts
		// renderable even on the agent pipeline; tester-only prompts
		// override the relevant keys per turn.
		"TEST_PLAN":        orNone(j.cfg.TestPlan),
		"VERDICTS_DIR":     orNone(j.opts.VerdictsDir),
		"VERDICT_PATH":     orNone(j.opts.FinalVerdictPath),
		"ENTRY_INDEX":      "",
		"ENTRY_TOTAL":      "",
		"ENTRY_CONTENT":    "",
		"PLAN_STATE":       "",
		"PASSED_TESTS":     orNone(j.cfg.PassedTests),
		"ENTRIES_EXECUTED": "",
		"ENTRIES_TOTAL":    "",
	}
}

// skillsCandidates are the skill library locations in the legacy order
// (workflow.ts getSkillsDir): the container mount, then paths relative to
// the working directory.
func skillsCandidates(goos, cwd string) []string {
	mount := "/SKILLS"
	if goos == "windows" {
		mount = `C:\SKILLS`
	}
	return []string{
		mount,
		filepath.Join(cwd, "..", "..", "data", "SKILLS"),
		filepath.Join(cwd, "data", "SKILLS"),
		filepath.Join(cwd, "prompts", "SKILLS"),
	}
}

// firstDir returns the first candidate that is a directory ("" = none).
func firstDir(candidates []string) string {
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && st.IsDir() {
			return c
		}
	}
	return ""
}

// resolveSkillsDir finds the skill library ("" = unavailable; the prompts
// then tell the agents to skip the skills step).
func resolveSkillsDir() string {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	return firstDir(skillsCandidates(runtime.GOOS, cwd))
}

func (j *Job) storyText() string {
	if strings.TrimSpace(j.cfg.Story) != "" {
		return j.cfg.Story
	}
	return j.cfg.JobTitle
}

// notesPath is the implementers' shared notes file (removed before the
// final commit).
func (j *Job) notesPath() string { return j.repo(notesFile) }

// coordinatorBrief is the job description at the top of the coordinator's
// first stage turn.
func (j *Job) coordinatorBrief(emptyProject bool) string {
	var b strings.Builder
	title := j.cfg.JobTitle
	if title == "" {
		title = "(untitled)"
	}
	fmt.Fprintf(&b, "# Coding job %s: %s\n\n", j.opts.JobID, title)
	fmt.Fprintf(&b, "- Repository: %s", j.opts.RepoPath)
	if j.branch != "" {
		fmt.Fprintf(&b, " (work branch %s, based on %s)", j.branch, j.cfg.StagingBranch)
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "- Build command: %s\n", orNone(j.cfg.BuildCmd))
	fmt.Fprintf(&b, "- Test command: %s\n", orNone(j.cfg.TestCmd))
	fmt.Fprintf(&b, "- Attempts: at most %d plan → implement → test → review rounds.\n", j.opts.MaxRetries)
	if emptyProject {
		b.WriteString("- The repository is empty of project files: the story scaffolds the project. The implementation must create whatever build configuration the build and test commands need.\n")
	}
	if j.baselineInScope {
		b.WriteString("- Baseline: the build and/or tests already FAIL on the unchanged repository, and the setup check judged these failures to be within this job's scope (IN_SCOPE_FAILURE). Fixing them is part of the job: tell the planner and the implementers, because the build and all tests must pass after the implementation.\n")
	}
	b.WriteString("\n## Conventions\n")
	fmt.Fprintf(&b, "- The user story is also saved at %s.\n", j.opts.StoryPath)
	fmt.Fprintf(&b, "- Implementation plan: %s (contains [ALREADY_IMPLEMENTED] if nothing needs to change).\n", j.opts.PlanPath)
	fmt.Fprintf(&b, "- Implementers' deviation and shared notes: %s (never committed).\n", j.notesPath())
	fmt.Fprintf(&b, "- Reviewer verdict (JSON with verdict, findings, repair_hint): %s.\n", j.opts.ReviewPath)
	fmt.Fprintf(&b, "- Documentation: %s (OKF v0.1, catalog docs/index.md).\n", j.repo("docs"))
	fmt.Fprintf(&b, "- System dependencies and toolchains the project needs go into %s (finite and non-interactive; no blocking servers).\n", j.setupScript())
	fmt.Fprintf(&b, "- Persistent project data shared across jobs: %s.\n", j.opts.DataPath)
	if j.opts.SkillsDir != "" {
		fmt.Fprintf(&b, "- Skill library: %s/INDEX.md (the role prompts tell subagents to use it).\n", j.opts.SkillsDir)
	} else {
		b.WriteString("- Skill library: not available in this environment.\n")
	}
	b.WriteString("\n## User story\n\n")
	b.WriteString(j.storyText())
	b.WriteString("\n")
	return b.String()
}

func orNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(none)"
	}
	return s
}
