package api

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// LockPath returns the fixed per-user path of the daemon instance lock.
//
// It mirrors SocketPath's directory resolution but uses a constant file
// name, so it deliberately does NOT depend on the -socket flag: two
// daemons started with different custom socket paths still serialize on
// one lock, because they would share ownership of the mouse device and
// the config directory (review H3).
func LockPath() string {
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		return filepath.Join(rt, "strikehub.lock")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "strikehub.lock")
	}
	return filepath.Join(home, ".config", "strikehub", "strikehub.lock")
}

// AcquireInstanceLock takes the OS-held ownership lock for this user's
// StrikeHub daemon: an exclusive, non-blocking flock on LockPath, held
// until the returned release func is called (normally: for the daemon's
// whole lifetime). The kernel drops the lock when the process dies — even
// on SIGKILL — so a crashed daemon never wedges the next start.
//
// A second instance gets ErrAlreadyRunning instead of racing the first
// one's socket. Stale-socket recovery (Serve) only ever runs under this
// lock, so a live listener cannot be mistaken for a stale file by a slow
// or split API reply (review H3).
//
// The lock file is never unlinked: the lock lives on the inode, and
// removing the file would race a concurrent opener and hand out two
// different inodes. The holder's PID is recorded in the file for
// diagnostics.
func AcquireInstanceLock() (func(), error) {
	path := LockPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			if pid := lockHolderPID(); pid > 0 {
				return nil, fmt.Errorf("%w (instance lock %s held by pid %d)", ErrAlreadyRunning, path, pid)
			}
			return nil, fmt.Errorf("%w (instance lock %s is held)", ErrAlreadyRunning, path)
		}
		return nil, err
	}
	// Diagnostics only — the lock is already held; a failed PID write is
	// not worth giving the lock back.
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// lockHolderPID reads the PID recorded in the instance lock file (0 when
// the file is missing or unreadable). Diagnostic helper for error messages.
func lockHolderPID() int {
	b, err := os.ReadFile(LockPath())
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0
	}
	return pid
}
