//go:build linux

package bridge

import (
	"errors"
	"syscall"
)

func killPID(pid int) {
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

func pidAlive(pid int) bool {
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
