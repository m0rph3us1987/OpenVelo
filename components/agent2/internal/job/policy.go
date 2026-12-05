package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"agent-cli/internal/tools"
)

// Tool permissions per agent role come from the workflow's roles
// (internal/workflow/workflows/*.yaml):
//
//   - tools read_only: the read tools plus the write tools behind the
//     role's write rules (coder: coordinator and planner write the plan
//     file, the coordinator only while blueprinting; reviewer the review
//     verdict file; documenter <repo>/docs)
//   - tools full (the default, also for undeclared roles): every native
//     tool; write_file / replace_file_content are confined to the write
//     rules, else to the repository, /tmp and /data. bash_execute is NOT
//     confined: it runs as root, so the confinement is best-effort against
//     mistakes, not a sandbox.
//
// Every role gets todo_write and the MCP tools that AGENT_MCP_DENY and the
// role's mcp_deny allow (the tester's planner and verdict agents must not
// drive the UI). The coordinator's subagent tools, complete_stage and
// install_tool are added in newCoordinator.

// DefaultMCPDeny matches MCP tools that would block a headless job (asking
// the user a question, spawning an opaque nested agent).
var DefaultMCPDeny = []*regexp.Regexp{regexp.MustCompile(`(^|__)(ask_user|question|task)$`)}

// writeRoots are the directories full-tool roles may write with the file
// tools.
func (j *Job) writeRoots() []string {
	roots := []string{j.opts.RepoPath, "/tmp", "/data"}
	if j.opts.DataPath != "" && j.opts.DataPath != "/data" {
		roots = append(roots, j.opts.DataPath)
	}
	if t := os.TempDir(); t != "/tmp" {
		roots = append(roots, t)
	}
	return roots
}

// writeGuard returns the file-write guard of role: any of its write rules
// (nil = a read-only role without write rules).
func (j *Job) writeGuard(role string) tools.Guard {
	r := j.role(role)
	if len(r.Write) == 0 {
		if r.ReadOnly() {
			return nil
		}
		return tools.AllowUnder(j.writeRoots()...)
	}
	values := j.promptValues()
	var guards []tools.Guard
	for _, w := range r.Write {
		var g tools.Guard
		target := renderText(w.File+w.Under, values)
		if w.File != "" {
			g = tools.AllowFiles(target)
		} else {
			g = tools.AllowUnder(target)
		}
		if len(w.Stages) > 0 {
			g = j.stageGuard(g, target, w.Stages)
		}
		guards = append(guards, g)
	}
	if len(guards) == 1 {
		return guards[0]
	}
	return tools.AnyOf(guards...)
}

// stageGuard allows what g allows, but only during the coordinator stages
// (checked at call time, so the tool list stays byte-identical).
func (j *Job) stageGuard(g tools.Guard, target string, stages []string) tools.Guard {
	return func(abs string) error {
		if err := g.Check(abs); err != nil {
			return err
		}
		if st := j.pipe.current(); !contains(stages, st) {
			return fmt.Errorf("%s can only be written during the %s stage (current stage: %s)", target, strings.Join(stages, " or "), orNone(st))
		}
		return nil
	}
}

// registryFor builds the tools of an agent: role decides the native tools,
// the write guard and the MCP tools; owner is the todo list owner ("" =
// coordinator, else the subagent id or "setup").
func (j *Job) registryFor(role, owner string) *tools.Registry {
	r := j.role(role)
	sh := tools.NewShell(j.opts.RepoPath)
	guard := j.writeGuard(role)
	reg := tools.NewRegistry()
	native := tools.NativeWith(sh, guard)
	if r.ReadOnly() {
		native = tools.ReadOnly(sh)
		if guard != nil {
			native = append(native, tools.GuardedWrites(sh, guard)...)
		}
	}
	for _, t := range native {
		reg.Register(t)
	}
	reg.Register(tools.TodoTool(func(list []tools.Todo) { j.tel.setTodos(owner, list) }))
	for _, t := range j.mcpTools() {
		if denied(t.Def().Function.Name, r.MCPDenyRE) {
			continue
		}
		reg.Register(t)
	}
	return reg
}

// mcpTools returns the MCP tools (Options.ExtraTools) minus those matching
// Options.MCPDeny (nil = DefaultMCPDeny).
func (j *Job) mcpTools() []tools.Tool {
	deny := j.opts.MCPDeny
	if deny == nil {
		deny = DefaultMCPDeny
	}
	var out []tools.Tool
	for _, t := range j.opts.ExtraTools {
		if denied(t.Def().Function.Name, deny) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func denied(name string, deny []*regexp.Regexp) bool {
	for _, re := range deny {
		if re != nil && re.MatchString(name) {
			return true
		}
	}
	return false
}

// installMeta are characters install_tool rejects outright: the command is
// never run by a shell, so they could only be mistaken attempts at one.
const installMeta = ";&|`$><\n\r\\'\"(){}*?!#"

var installArgRe = regexp.MustCompile(`^[A-Za-z0-9@._/:+=~^,%-]+$`)

// installers: argv prefix → allowed options (true = takes a value) and
// whether packages are required and which option must be present.
type installer struct {
	prefix   []string
	opts     map[string]bool
	require  []string // one of these options must be given (e.g. -y, -g)
	packages bool     // at least one package argument
}

var installers = []installer{
	{prefix: []string{"apt-get", "update"}, opts: map[string]bool{"-q": false, "-qq": false, "-y": false}},
	{prefix: []string{"apt-get", "install"}, opts: map[string]bool{"-y": false, "--yes": false, "--assume-yes": false, "-q": false, "-qq": false, "--no-install-recommends": false},
		require: []string{"-y", "--yes", "--assume-yes"}, packages: true},
	{prefix: []string{"npm", "install"}, opts: map[string]bool{"-g": false, "--global": false}, require: []string{"-g", "--global"}, packages: true},
	{prefix: []string{"npm", "i"}, opts: map[string]bool{"-g": false, "--global": false}, require: []string{"-g", "--global"}, packages: true},
	{prefix: []string{"pip", "install"}, opts: pipOpts, packages: true},
	{prefix: []string{"pip3", "install"}, opts: pipOpts, packages: true},
	{prefix: []string{"dotnet", "tool", "install"}, opts: map[string]bool{"-g": false, "--global": false, "--version": true}, require: []string{"-g", "--global"}, packages: true},
	{prefix: []string{"go", "install"}, opts: map[string]bool{}, packages: true},
	{prefix: []string{"cargo", "install"}, opts: map[string]bool{"--locked": false, "--version": true}, packages: true},
}

var pipOpts = map[string]bool{"--user": false, "-U": false, "--upgrade": false, "-q": false, "--quiet": false,
	"--no-cache-dir": false, "--break-system-packages": false}

// parseInstall validates an install_tool command and returns its argv.
func parseInstall(command string) ([]string, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, errors.New("command is empty")
	}
	if i := strings.IndexAny(command, installMeta); i >= 0 {
		return nil, fmt.Errorf("character %q is not allowed: the command runs without a shell, one installer invocation per call", command[i])
	}
	argv := strings.Fields(command)
	for _, in := range installers {
		if len(argv) < len(in.prefix) || !equalStrings(argv[:len(in.prefix)], in.prefix) {
			continue
		}
		var pkgs int
		seen := map[string]bool{}
		rest := argv[len(in.prefix):]
		for i := 0; i < len(rest); i++ {
			a := rest[i]
			if !installArgRe.MatchString(a) {
				return nil, fmt.Errorf("argument %q is not allowed", a)
			}
			if strings.HasPrefix(a, "-") {
				takesValue, ok := in.opts[a]
				if !ok {
					return nil, fmt.Errorf("option %q is not allowed for %s", a, strings.Join(in.prefix, " "))
				}
				seen[a] = true
				if takesValue {
					if i+1 >= len(rest) || strings.HasPrefix(rest[i+1], "-") {
						return nil, fmt.Errorf("option %s needs a value", a)
					}
					i++
				}
				continue
			}
			pkgs++
		}
		if len(in.require) > 0 {
			ok := false
			for _, r := range in.require {
				ok = ok || seen[r]
			}
			if !ok {
				return nil, fmt.Errorf("%s requires %s", strings.Join(in.prefix, " "), strings.Join(in.require, " or "))
			}
		}
		if in.packages && pkgs == 0 {
			return nil, fmt.Errorf("%s needs at least one package", strings.Join(in.prefix, " "))
		}
		if !in.packages && pkgs > 0 {
			return nil, fmt.Errorf("%s takes no packages", strings.Join(in.prefix, " "))
		}
		return argv, nil
	}
	return nil, errors.New("not an allowed installer; use one of: apt-get update | apt-get install -y <pkg>... | npm install -g <pkg>... | " +
		"pip install <pkg>... | pip3 install <pkg>... | dotnet tool install -g <tool> | go install <pkg>@<version> | cargo install <crate>")
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// installTool is the coordinator's install_tool: it runs one allowlisted
// installer (no shell), bounded by the job's command timeout, and logs it.
func (j *Job) installTool() tools.Tool {
	return &tools.Func{Name: "install_tool",
		Description: "Install a missing tool or runtime system-wide. Use it ONLY when a subagent reports that it is blocked by a missing " +
			"tool/runtime/package manager it cannot install itself; do not use it for project dependencies (those belong in the " +
			"project's build or setup.sh). Runs exactly one allowlisted installer without a shell: `apt-get update`, " +
			"`apt-get install -y <pkg>...`, `npm install -g <pkg>...` (or `npm i -g`), `pip install <pkg>...` / `pip3 install <pkg>...`, " +
			"`dotnet tool install -g <tool>`, `go install <pkg>@<version>`, `cargo install <crate>`. Shell syntax (; & | ` $ > < quotes) is rejected. " +
			"Afterwards tell the blocked subagent (subagent_send) that the tool is installed.",
		Schema: `{"type":"object","properties":{"command":{"type":"string","description":"the installer command, e.g. \"npm install -g typescript\""}},"required":["command"]}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct{ Command string }
			if err := json.Unmarshal(raw, &a); err != nil {
				return "", err
			}
			argv, err := parseInstall(a.Command)
			if err != nil {
				j.logf("[install_tool] rejected %q: %v", clip(a.Command, 200), err)
				return "", err
			}
			j.logf("[install_tool] %s", strings.Join(argv, " "))
			run := j.installRun
			if run == nil {
				run = j.runArgvBounded
			}
			r := run(ctx, argv)
			out := tail(r.Output, 6000)
			if !r.ok() {
				return out, fmt.Errorf("%s failed (exit %d)", strings.Join(argv, " "), r.Code)
			}
			return strings.TrimSpace(out + "\nInstalled (exit 0)."), nil
		}}
}

// runArgvBounded runs argv (no shell) in the repository with the job's
// command timeout, killing its process group at the timeout.
func (j *Job) runArgvBounded(ctx context.Context, argv []string) result {
	bctx, cancel := context.WithTimeout(ctx, j.opts.CmdTimeout)
	defer cancel()
	stop := j.heartbeat(strings.Join(argv, " "))
	defer stop()
	dir := j.opts.RepoPath
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		dir = filepath.Dir(dir)
	}
	r := j.run(bctx, dir, argv[0], argv[1:]...)
	if errors.Is(bctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		r.Code = -1
		r.Output = strings.TrimRight(r.Output, "\n") + "\n" + timedOutNote
		j.logf("%s (after %s: %s)", timedOutNote, j.opts.CmdTimeout, strings.Join(argv, " "))
	}
	return r
}
