package daemon

import (
	"os"
	"os/exec"
	"testing"
)

// TestProcessIdentity covers the pid-recycling guard behind review finding
// 11: a liveness check alone must not make a pid trusted as the GUI. Only a
// process whose /proc comm is exactly "strikehub-gui" may receive SIGUSR1.
func TestProcessIdentity(t *testing.T) {
	if !processAlive(os.Getpid()) {
		t.Error("this test process must be alive")
	}
	if isStrikeHubGUI(os.Getpid()) {
		t.Error("the test binary is not strikehub-gui")
	}
	// Beyond the kernel pid limit: never alive, never a GUI.
	const beyond = 99999999 // kernel PID_MAX_LIMIT is 2^22
	if processAlive(beyond) {
		t.Error("pid beyond the kernel limit must not be alive")
	}
	if isStrikeHubGUI(beyond) {
		t.Error("pid beyond the kernel limit must not be a GUI")
	}
	// A reaped child is dead: liveness false, identity false.
	cmd := exec.Command("/bin/true")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot spawn /bin/true: %v", err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if processAlive(pid) {
		t.Errorf("reaped child pid %d still reported alive", pid)
	}
	if isStrikeHubGUI(pid) {
		t.Errorf("reaped child pid %d reported as GUI", pid)
	}
}
