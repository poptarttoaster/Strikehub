package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSpawnGUIUsesPathStub covers review finding 3: with no GUI installed
// next to the daemon, spawnGUI must find "strikehub-gui" on PATH and launch
// it — never re-executing the daemon itself. A shell stub stands in for the
// real GUI and records that it was launched.
func TestSpawnGUIUsesPathStub(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "gui-launched")
	stub := filepath.Join(dir, "strikehub-gui")
	// The stub inherits the daemon's environment, whose PATH is this dir
	// alone — so it must not rely on external commands like touch. Shell
	// builtin redirection creates the marker without needing any binary.
	script := "#!/bin/sh\n: > '" + marker + "'\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	d := silentDaemon(t)
	d.spawnGUI()

	// The stub exits immediately; wait for its marker (the spawn itself is
	// synchronous, process start is not).
	deadline := time.Now().Add(5 * time.Second)
	var launched bool
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			launched = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !launched {
		t.Fatal("PATH stub was never launched")
	}
	d.mu.Lock()
	lastErr := d.lastErr
	d.mu.Unlock()
	if strings.Contains(lastErr, "not found") {
		t.Errorf("launch must not report a missing binary: %q", lastErr)
	}
}

// TestSpawnGUIReportsMissingBinary is the other half of finding 3: when no
// GUI exists next to the daemon or on PATH, the daemon records a clear
// error instead of launching itself as a second daemon.
func TestSpawnGUIReportsMissingBinary(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // empty: nothing findable

	d := silentDaemon(t)
	d.spawnGUI()

	d.mu.Lock()
	lastErr := d.lastErr
	d.mu.Unlock()
	if !strings.Contains(lastErr, "not found") {
		t.Errorf("want a 'not found' lastError, got %q", lastErr)
	}
	if d.guiPidForTest() != 0 {
		t.Error("a failed launch must not record a pid")
	}
}

// guiPidForTest reads the recorded GUI pid under the daemon lock.
func (d *Daemon) guiPidForTest() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.guiPid
}
