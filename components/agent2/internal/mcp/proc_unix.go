//go:build !windows

package mcp

import (
	"os/exec"
	"syscall"
)

// setProcessGroup isolates the server (npx/uvx spawn child processes) so it
// can be killed as a group and doesn't receive the terminal's Ctrl-C.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
