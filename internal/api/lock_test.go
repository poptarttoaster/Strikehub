package api

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// useTempRuntime points the instance lock (and the default socket path) at a
// fresh temp dir so tests never touch the real user runtime dir, never
// contend with a daemon on the machine, and stay hermetic (review H3).
func useTempRuntime(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
}

// TestInstanceLockHandover pins review H3: the flock serializes daemons for
// one user; a second acquisition is refused with the holder's PID; releasing
// hands the lock over. The rejected attempt must not clobber the holder's
// PID record.
func TestInstanceLockHandover(t *testing.T) {
	useTempRuntime(t)

	release, err := AcquireInstanceLock()
	if err != nil {
		t.Fatalf("first AcquireInstanceLock: %v", err)
	}
	// The holder's PID is recorded for diagnostics.
	b, rerr := os.ReadFile(LockPath())
	if rerr != nil {
		t.Fatalf("read lock file: %v", rerr)
	}
	if got := strings.TrimSpace(string(b)); got != strconv.Itoa(os.Getpid()) {
		t.Errorf("lock file should record the holder PID %d, got %q", os.Getpid(), got)
	}

	_, err2 := AcquireInstanceLock()
	if !errors.Is(err2, ErrAlreadyRunning) {
		t.Errorf("second acquisition must be refused, got: %v", err2)
	} else if !strings.Contains(err2.Error(), strconv.Itoa(os.Getpid())) {
		t.Errorf("refusal should name the holder PID, got: %v", err2)
	}
	if b2, _ := os.ReadFile(LockPath()); strings.TrimSpace(string(b2)) != strconv.Itoa(os.Getpid()) {
		t.Errorf("lock file clobbered by rejected attempt: %q", b2)
	}

	release()

	release2, err3 := AcquireInstanceLock()
	if err3 != nil {
		t.Fatalf("lock not handed over after release: %v", err3)
	}
	release2()
}

// TestServeConcurrentStartup pins review H3: two daemons started at once on
// the same socket path — exactly one wins the instance lock and binds; the
// other is refused before it can touch the winner's socket, and the winner
// keeps serving.
func TestServeConcurrentStartup(t *testing.T) {
	useTempRuntime(t)
	sock := filepath.Join(t.TempDir(), "strikehub.sock")

	type outcome struct {
		cleanup func()
		err     error
	}
	results := make(chan outcome, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, stopAPI, releaseLock, err := Serve(sock, testHandler)
			results <- outcome{cleanup: func() { stopAPI(); releaseLock() }, err: err}
		}()
	}
	wg.Wait()
	close(results)

	var winner outcome
	winnerFound := false
	var refusals []error
	for r := range results {
		if r.err == nil {
			winner, winnerFound = r, true
		} else {
			refusals = append(refusals, r.err)
		}
	}
	if !winnerFound {
		t.Fatal("one concurrent startup must win the lock")
	}
	defer winner.cleanup()
	if len(refusals) != 1 || !errors.Is(refusals[0], ErrAlreadyRunning) {
		t.Errorf("the other startup must be refused with ErrAlreadyRunning, got: %v", refusals)
	}
	if _, serr := os.Lstat(sock); serr != nil {
		t.Errorf("winner's socket file missing: %v", serr)
	}
	if err := NewClient(sock).Call("Ping", nil, nil); err != nil {
		t.Errorf("winner must serve after a refused concurrent start: %v", err)
	}
}

// TestServeCustomPathsShareLock pins review H3: the instance lock is a fixed
// per-user path, independent of -socket. Two daemons with different custom
// socket paths still serialize, because they share device and config
// ownership; the refused one touches nothing, and handover lets it bind.
func TestServeCustomPathsShareLock(t *testing.T) {
	useTempRuntime(t)
	dir := t.TempDir()
	sockA := filepath.Join(dir, "a.sock")
	sockB := filepath.Join(dir, "b.sock")

	if got, want := LockPath(), filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "strikehub.lock"); got != want {
		t.Fatalf("lock path should be the fixed runtime-dir path, got %s (want %s)", got, want)
	}

	_, stopA, releaseA, err := Serve(sockA, testHandler)
	if err != nil {
		t.Fatalf("Serve A: %v", err)
	}
	// B, with a different custom path, is refused by the same lock.
	_, _, _, err = Serve(sockB, testHandler)
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("custom-path B must be refused while A holds the lock, got: %v", err)
	}
	if _, serr := os.Lstat(sockB); serr == nil {
		t.Error("refused B must not have created its socket file")
	}
	stopA()
	// The lock survives A's API stop: B is still refused until it is
	// released (review M-instance-lock).
	if _, _, _, err = Serve(sockB, testHandler); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("custom-path B must be refused while A's lock is held after API stop, got: %v", err)
	}
	releaseA()

	// Handover: B now binds cleanly at its custom path.
	_, stopB, releaseB, err := Serve(sockB, testHandler)
	if err != nil {
		t.Fatalf("Serve B after handover: %v", err)
	}
	defer func() { stopB(); releaseB() }()
	if err := NewClient(sockB).Call("Ping", nil, nil); err != nil {
		t.Errorf("B after handover: %v", err)
	}
}

// TestStaleRecoveryOnlyUnderLock pins review H3: stale-socket recovery runs
// only under the instance lock. While the lock is held, a refused Serve
// leaves the stale file alone; after handover, recovery proceeds and the
// server binds over the recovered path.
func TestStaleRecoveryOnlyUnderLock(t *testing.T) {
	useTempRuntime(t)
	sock := filepath.Join(t.TempDir(), "stale.sock")
	if err := os.WriteFile(sock, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}

	release, err := AcquireInstanceLock()
	if err != nil {
		t.Fatalf("AcquireInstanceLock: %v", err)
	}
	_, _, _, serr := Serve(sock, testHandler)
	if !errors.Is(serr, ErrAlreadyRunning) {
		release()
		t.Fatalf("Serve while the lock is held must be refused, got: %v", serr)
	}
	if _, lerr := os.Lstat(sock); lerr != nil {
		release()
		t.Fatalf("refused Serve must not have removed the stale file: %v", lerr)
	}
	release()

	_, stopAPI, releaseLock, err := Serve(sock, testHandler)
	if err != nil {
		t.Fatalf("Serve under the lock after handover: %v", err)
	}
	defer func() { stopAPI(); releaseLock() }()
	if err := NewClient(sock).Call("Ping", nil, nil); err != nil {
		t.Errorf("server behind recovered stale file: %v", err)
	}
}

// TestLiveSplitReplyNotStolen pins review H3: a live server whose Ping reply
// arrives late and split across writes must not be mistaken for a stale
// socket. The old single short read fell through to os.Remove on a live
// listener; the probe now accumulates reads until the full reply, the peer
// closes, or the deadline passes.
func TestLiveSplitReplyNotStolen(t *testing.T) {
	useTempRuntime(t)
	sock := filepath.Join(t.TempDir(), "slow.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
				buf := make([]byte, 1024)
				_, _ = c.Read(buf) // the probe's request
				_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
				// Reply split across two writes with a pause between:
				// one short read would miss the tail.
				_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n{\"ok\": "))
				time.Sleep(250 * time.Millisecond)
				_, _ = c.Write([]byte("true}\r\n"))
			}(conn)
		}
	}()

	_, _, _, serr := Serve(sock, testHandler)
	if !errors.Is(serr, ErrAlreadyRunning) {
		t.Errorf("a live server must not be stolen, got: %v", serr)
	}
	if _, lerr := os.Lstat(sock); lerr != nil {
		t.Errorf("live socket file must survive the refused bind: %v", lerr)
	}
}

// TestSocketStaysPrivate pins review H3: the socket (and the lock file) are
// created 0600 — only the same user can reach them.
func TestSocketStaysPrivate(t *testing.T) {
	useTempRuntime(t)
	sock := filepath.Join(t.TempDir(), "strikehub.sock")
	_, stopAPI, releaseLock, err := Serve(sock, testHandler)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	defer func() { stopAPI(); releaseLock() }()

	st, serr := os.Lstat(sock)
	if serr != nil {
		t.Fatalf("stat socket: %v", serr)
	}
	if mode := st.Mode().Perm(); mode != 0o600 {
		t.Errorf("socket mode = %o, want 600", mode)
	}
	lst, lerr := os.Lstat(LockPath())
	if lerr != nil {
		t.Fatalf("stat lock file: %v", lerr)
	}
	if mode := lst.Mode().Perm(); mode != 0o600 {
		t.Errorf("lock file mode = %o, want 600", mode)
	}
}

// TestLockPathResolution pins review H3: the lock path is fixed per user and
// mirrors the socket path's directory resolution — it never depends on the
// -socket flag.
func TestLockPathResolution(t *testing.T) {
	t.Run("xdg runtime dir", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", dir)
		if got, want := LockPath(), filepath.Join(dir, "strikehub.lock"); got != want {
			t.Errorf("LockPath = %s, want %s", got, want)
		}
		if got, want := SocketPath(), filepath.Join(dir, "strikehub.sock"); got != want {
			t.Errorf("SocketPath = %s, want %s", got, want)
		}
	})
	t.Run("home fallback", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", "")
		home := t.TempDir()
		t.Setenv("HOME", home)
		if got, want := LockPath(), filepath.Join(home, ".config", "strikehub", "strikehub.lock"); got != want {
			t.Errorf("LockPath = %s, want %s", got, want)
		}
	})
	t.Run("temp fallback", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", "")
		t.Setenv("HOME", "")
		if got, want := LockPath(), filepath.Join(os.TempDir(), "strikehub.lock"); got != want {
			t.Errorf("LockPath = %s, want %s", got, want)
		}
	})
}

// TestServeStopKeepsLockUntilReleased pins review M-instance-lock at the API
// layer: Serve's stop function stops API work and removes the socket file but
// keeps the instance lock — a replacement daemon is refused until the caller
// explicitly releases it (in the daemon: only after hardware shutdown). The
// release function is idempotent.
func TestServeStopKeepsLockUntilReleased(t *testing.T) {
	useTempRuntime(t)
	sock := filepath.Join(t.TempDir(), "strikehub.sock")
	_, stopAPI, releaseLock, err := Serve(sock, testHandler)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}

	// While serving, a second instance is refused at the lock.
	if _, rerr := AcquireInstanceLock(); !errors.Is(rerr, ErrAlreadyRunning) {
		t.Errorf("second instance must be refused while serving, got %v", rerr)
	}

	stopAPI()

	// API work stopped and the socket file gone, but the lock is still held:
	// a replacement arriving mid-hardware-shutdown must be refused.
	if _, rerr := AcquireInstanceLock(); !errors.Is(rerr, ErrAlreadyRunning) {
		t.Errorf("instance lock must survive the API stop, got %v", rerr)
	}
	if _, serr := os.Lstat(sock); !os.IsNotExist(serr) {
		t.Errorf("stopAPI should have removed the socket file, lstat err = %v", serr)
	}

	releaseLock()
	releaseLock() // idempotent: no panic, no double hand-over

	re, err := AcquireInstanceLock()
	if err != nil {
		t.Fatalf("lock must be acquirable after release: %v", err)
	}
	re()
}
