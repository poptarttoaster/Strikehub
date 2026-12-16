package daemon

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"strikehub/internal/polltest"
)

// The tests here pin the Diagnostics-tab API surface (StartPollTest /
// CancelPollTest / PollTestStatus) at the daemon layer. The runner is
// injected with a fake sysfs tree and a synthetic device source, so no test
// ever opens a real input node; the full measurement matrix (1 kHz/8 kHz
// streams, sparse motion, cancellation races) lives in internal/polltest.

// blockingPollSource is a minimal Source stand-in for daemon tests: Read
// parks until the read deadline expires or Close is called, mirroring the
// real pollFile's deadline semantics (the runner loop only notices
// cancellation on wake-up, so the fake must wake up too). It proves handle
// lifetime — open only while a test is active — without event decoding.
type blockingPollSource struct {
	mu       sync.Mutex
	closed   bool
	deadline time.Time
	done     chan struct{} // closed by Close; Read parks on it
}

func newBlockingPollSource() *blockingPollSource {
	return &blockingPollSource{done: make(chan struct{})}
}

func (f *blockingPollSource) SetReadDeadline(t time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deadline = t
	return nil
}

func (f *blockingPollSource) Read(p []byte) (int, error) {
	f.mu.Lock()
	closed, deadline := f.closed, f.deadline
	f.mu.Unlock()
	if closed {
		return 0, os.ErrClosed
	}
	if deadline.IsZero() {
		<-f.done
		return 0, os.ErrClosed
	}
	d := time.Until(deadline)
	if d <= 0 {
		return 0, os.ErrDeadlineExceeded
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-f.done:
		return 0, os.ErrClosed
	case <-timer.C:
		return 0, os.ErrDeadlineExceeded
	}
}

func (f *blockingPollSource) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.closed = true
		close(f.done)
	}
	return nil
}

func (f *blockingPollSource) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// pollFakeTree builds a sysfs tree with one unrelated mouse and one wireless
// SUPERSTRIKE node, mirroring the polltest discovery tests. Both nodes carry
// the live-verified REL bitmap ("1943": REL_X/REL_Y set) so discovery never
// falls back to opening a real event node.
func pollFakeTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, n := range []struct{ name, bus, vid, pid, event string }{
		{"input10", "0003", "3710", "5406", "event9"},  // unrelated mouse
		{"input25", "0003", "046d", "40bd", "event11"}, // X2 wireless
	} {
		dir := filepath.Join(root, n.name)
		if err := os.MkdirAll(filepath.Join(dir, "id"), 0o755); err != nil {
			t.Fatal(err)
		}
		for name, val := range map[string]string{"bustype": n.bus, "vendor": n.vid, "product": n.pid} {
			if err := os.WriteFile(filepath.Join(dir, "id", name), []byte(val+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(dir, "capabilities"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "capabilities", "rel"), []byte("1943\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, n.event), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// pollDaemon builds a daemon whose polling runner sees only the fake tree.
// openFn decides what Start's open step does.
func pollDaemon(t *testing.T, openFn func(string) (polltest.Source, error)) *Daemon {
	t.Helper()
	d := silentDaemon(t)
	d.poll = polltest.NewRunner(
		polltest.WithSysfsRoot(pollFakeTree(t)),
		polltest.WithDevRoot("/dev/input"),
		polltest.WithOpenFn(openFn),
	)
	return d
}

// pollStatus asserts a Handle result carries a polltest.Status and returns it.
func pollStatus(t *testing.T, res any) polltest.Status {
	t.Helper()
	st, ok := res.(polltest.Status)
	if !ok {
		t.Fatalf("result type = %T, want polltest.Status", res)
	}
	return st
}

// waitForCond polls until cond holds or the timeout expires.
func waitForCond(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("condition not met within timeout")
}

// TestPollTestAPIStartCancelStatus walks the happy path through the API:
// start reports the selected device and the waiting state, a second start is
// refused, status snapshots pass through, cancel lands immediately, and the
// measurement handle closes once the loop winds down.
func TestPollTestAPIStartCancelStatus(t *testing.T) {
	src := newBlockingPollSource()
	d := pollDaemon(t, func(string) (polltest.Source, error) { return src, nil })
	defer d.Shutdown()

	res, err := d.Handle("StartPollTest", nil)
	if err != nil {
		t.Fatalf("StartPollTest: %v", err)
	}
	st := pollStatus(t, res)
	if st.State != polltest.StateWaiting {
		t.Errorf("state = %q, want %q", st.State, polltest.StateWaiting)
	}
	if !strings.Contains(st.Device, "event11") || !strings.Contains(st.Device, "046d:40bd") {
		t.Errorf("device = %q, want it to name event11 (046d:40bd)", st.Device)
	}

	if _, err := d.Handle("StartPollTest", nil); err == nil {
		t.Fatal("second StartPollTest succeeded; want already-running error")
	}

	res, err = d.Handle("PollTestStatus", nil)
	if err != nil {
		t.Fatalf("PollTestStatus: %v", err)
	}
	if st := pollStatus(t, res); st.State != polltest.StateWaiting {
		t.Errorf("status state = %q, want %q", st.State, polltest.StateWaiting)
	}

	res, err = d.Handle("CancelPollTest", nil)
	if err != nil {
		t.Fatalf("CancelPollTest: %v", err)
	}
	if st := pollStatus(t, res); st.State != polltest.StateCancelled {
		t.Errorf("state = %q, want %q", st.State, polltest.StateCancelled)
	}

	if _, err := d.Handle("CancelPollTest", nil); err == nil {
		t.Fatal("second CancelPollTest succeeded; want no-active-test error")
	}

	// The loop notices the cancellation and closes the handle.
	waitForCond(t, 5*time.Second, func() bool { return src.isClosed() })

	// A fresh test starts immediately on a new handle.
	src2 := newBlockingPollSource()
	r2 := polltest.NewRunner(
		polltest.WithSysfsRoot(pollFakeTree(t)),
		polltest.WithDevRoot("/dev/input"),
		polltest.WithOpenFn(func(string) (polltest.Source, error) { return src2, nil }),
	)
	d.poll = r2
	if _, err := d.Handle("StartPollTest", nil); err != nil {
		t.Fatalf("restart after cancel: %v", err)
	}
	if st, err := d.Handle("PollTestStatus", nil); err != nil || pollStatus(t, st).State != polltest.StateWaiting {
		t.Errorf("state after restart = %+v, err = %v", st, err)
	}
	// Shut the replaced runner down directly — the same call the daemon
	// makes on its way out — and confirm the handle closes.
	r2.Shutdown()
	waitForCond(t, 5*time.Second, func() bool { return src2.isClosed() })
}

// TestPollTestAPINoDevice: with only unrelated mice present, Start fails
// with the not-found message and no state is left behind.
func TestPollTestAPINoDevice(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "input10", "id"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, val := range map[string]string{"bustype": "0003", "vendor": "3710", "product": "5406"} {
		if err := os.WriteFile(filepath.Join(root, "input10", "id", name), []byte(val+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "input10", "event9"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := silentDaemon(t)
	d.poll = polltest.NewRunner(polltest.WithSysfsRoot(root))

	_, err := d.Handle("StartPollTest", nil)
	if err == nil {
		t.Fatal("StartPollTest succeeded with no SUPERSTRIKE node")
	}
	if !strings.Contains(err.Error(), "no PRO X2 SUPERSTRIKE") {
		t.Errorf("err = %v, want the not-found message", err)
	}
	if res, _ := d.Handle("PollTestStatus", nil); pollStatus(t, res).State != polltest.StateIdle {
		t.Errorf("state = %+v, want idle", res)
	}
}

// TestPollTestAPIAmbiguous: two SUPERSTRIKE nodes fail closed, naming both.
func TestPollTestAPIAmbiguous(t *testing.T) {
	root := t.TempDir()
	for _, n := range []struct{ name, event string }{
		{"input10", "event11"},
		{"input11", "event12"},
	} {
		if err := os.MkdirAll(filepath.Join(root, n.name, "id"), 0o755); err != nil {
			t.Fatal(err)
		}
		for name, val := range map[string]string{"bustype": "0003", "vendor": "046d", "product": "40bd"} {
			if err := os.WriteFile(filepath.Join(root, n.name, "id", name), []byte(val+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// The live-verified REL bitmap ("1943": REL_X/REL_Y set) keeps both
		// candidates qualified on the sysfs path, so discovery never falls
		// back to opening a real event node.
		if err := os.MkdirAll(filepath.Join(root, n.name, "capabilities"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, n.name, "capabilities", "rel"), []byte("1943\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, n.name, n.event), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	d := silentDaemon(t)
	d.poll = polltest.NewRunner(polltest.WithSysfsRoot(root))

	_, err := d.Handle("StartPollTest", nil)
	if err == nil {
		t.Fatal("StartPollTest succeeded with two SUPERSTRIKE nodes")
	}
	msg := err.Error()
	if !strings.Contains(msg, "ambiguous") ||
		!strings.Contains(msg, "event11") ||
		!strings.Contains(msg, "event12") {
		t.Errorf("err = %v, want an ambiguity message naming both nodes", err)
	}
}

// TestPollTestAPIPermission: an EACCES open surfaces guidance pointing at
// the README, not a raw syscall error and not input-group advice.
func TestPollTestAPIPermission(t *testing.T) {
	d := pollDaemon(t, func(string) (polltest.Source, error) {
		return nil, &fs.PathError{Op: "open", Path: "/dev/input/event11", Err: syscall.EACCES}
	})
	defer d.Shutdown()

	_, err := d.Handle("StartPollTest", nil)
	if err == nil {
		t.Fatal("StartPollTest succeeded despite the permission error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "permission denied") || !strings.Contains(msg, "README") {
		t.Errorf("err = %v, want the permission message pointing at the README", err)
	}
	if strings.Contains(msg, "input group") {
		t.Errorf("err = %v, want no input-group advice; the README documents narrow read-only access", err)
	}
}

// TestPollTestAPIShutdownClosesHandle: daemon Shutdown cancels an in-flight
// test and the measurement handle is closed before the process goes down.
func TestPollTestAPIShutdownClosesHandle(t *testing.T) {
	src := newBlockingPollSource()
	d := pollDaemon(t, func(string) (polltest.Source, error) { return src, nil })

	if _, err := d.Handle("StartPollTest", nil); err != nil {
		t.Fatalf("StartPollTest: %v", err)
	}
	d.Shutdown()
	if res, _ := d.Handle("PollTestStatus", nil); pollStatus(t, res).State != polltest.StateCancelled {
		t.Errorf("state = %+v, want cancelled after Shutdown", res)
	}
	waitForCond(t, 5*time.Second, func() bool { return src.isClosed() })
}
