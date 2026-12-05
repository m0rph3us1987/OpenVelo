//go:build !windows

package job

import (
	"os/exec"
	"syscall"
)

// setProcessGroup runs cmd in its own process group so a timeout kills the
// whole tree (e.g. `npm test` spawning node workers), not just bash.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// detachSession starts cmd in a new session (no controlling terminal, own
// process group) so it survives the agent's process-group kills.
func detachSession(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
