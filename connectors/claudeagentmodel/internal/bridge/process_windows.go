//go:build windows

package bridge

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Windows certification is deferred. The fallback kills only the direct
// child; the connector still refuses to run outside its certified Linux profile.
func configureProcessGroup(*exec.Cmd) {}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	err := cmd.Process.Kill()
	// After Wait reaps the leader, Go's Windows process signal reports the
	// released handle as EINVAL rather than ErrProcessDone. That state is
	// proof the direct child is gone; any other kill failure still surfaces.
	if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.EINVAL) {
		return nil
	}
	return err
}

// waitProcessGroupGone has no group to observe outside the certified Linux
// profile; it only honors the bounded wait contract.
func waitProcessGroupGone(_ *exec.Cmd, _ time.Duration) {}
