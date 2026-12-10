//go:build windows

package bridge

import (
	"os/exec"
	"testing"
)

// TestKillProcessGroup_AfterWaitOnWindows pins the platform contract behind
// Process.Close's post-exit group cleanup: the leader has already been reaped
// by Wait, so killing it again must report success rather than leaking the
// Windows released-handle EINVAL as a cleanup failure.
func TestKillProcessGroup_AfterWaitOnWindows(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("cmd.exe", "/c", "exit", "0")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run trivial child: %v", err)
	}
	if err := killProcessGroup(cmd); err != nil {
		t.Fatalf("killProcessGroup after Wait = %v, want nil", err)
	}
}
