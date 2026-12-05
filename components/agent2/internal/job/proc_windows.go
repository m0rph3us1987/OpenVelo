//go:build windows

package job

import "os/exec"

// setProcessGroup is a no-op on Windows (the agent targets Linux containers).
func setProcessGroup(cmd *exec.Cmd) {}

// detachSession is a no-op on Windows (gbfs is Linux-only).
func detachSession(cmd *exec.Cmd) {}
