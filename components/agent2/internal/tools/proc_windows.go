//go:build windows

package tools

import (
	"os/exec"
	"time"
)

// setProcessGroup is a no-op on Windows (the agent targets Linux containers).
func setProcessGroup(cmd *exec.Cmd) {}

// killProcessTree is a no-op on Windows.
func killProcessTree(pid int, grace time.Duration) {}

// processAlive always reports false on Windows.
func processAlive(pid int) bool { return false }
