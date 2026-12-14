//go:build !windows

package agent

import (
	"syscall"
	"time"
)

func bridgeSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

func killBridgeProcessTree(pid int) error {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	time.Sleep(300 * time.Millisecond)
	return syscall.Kill(-pid, syscall.SIGKILL)
}
