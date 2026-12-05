//go:build !windows

package tools

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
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

// killProcessTree stops a background process and everything it spawned.
// The process was started with setsid, so it leads its own process group:
// signalling the negative pid reaches the whole group. SIGTERM first, then
// SIGKILL after the grace period.
func killProcessTree(pid int, grace time.Duration) {
	if pid <= 0 {
		return
	}
	signalProcessGroup(pid, syscall.SIGTERM)
	if grace > 0 {
		time.AfterFunc(grace, func() { signalProcessGroup(pid, syscall.SIGKILL) })
	}
}

// signalProcessGroup signals a process group, falling back to the single
// process when the group is gone.
func signalProcessGroup(pid int, sig syscall.Signal) {
	if err := syscall.Kill(-pid, sig); err != nil {
		_ = syscall.Kill(pid, sig)
	}
}

// processAlive reports whether the pid still exists.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && err != syscall.EPERM {
		return false
	}
	// A zombie still answers signal 0 but is done: its parent just has not
	// reaped it yet (Linux only; elsewhere /proc does not exist).
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		if i := bytes.LastIndexByte(b, ')'); i >= 0 && i+2 < len(b) && b[i+2] == 'Z' {
			return false
		}
	}
	return true
}
