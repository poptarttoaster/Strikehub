package daemon

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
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

// cancelParams builds the CancelPollTest params body naming runID.
func cancelParams(runID int64) json.RawMessage {
	return json.RawMessage([]byte(`{"runId":` + strconv.FormatInt(runID, 10) + `}`))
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
// start reports the selected device, the waiting state, and the run id; a
// second start is refused; status snapshots pass through; cancel names the
// run and lands immediately; a repeated cancel of the same run is a harmless
// no-op; and the measurement handle closes once the loop winds down.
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
	if st.RunID <= 0 {
		t.Errorf("run id = %d, want a positive id", st.RunID)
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

	res, err = d.Handle("CancelPollTest", cancelParams(st.RunID))
	if err != nil {
		t.Fatalf("CancelPollTest: %v", err)
	}
	if st := pollStatus(t, res); st.State != polltest.StateCancelled {
		t.Errorf("state = %q, want %q", st.State, polltest.StateCancelled)
	}

	// A repeated cancel of the same run is a harmless no-op: the run
	// already reached its terminal state, and the repeat just reports it.
	if res, err := d.Handle("CancelPollTest", cancelParams(st.RunID)); err != nil {
		t.Fatalf("repeated CancelPollTest: %v; want a harmless no-op", err)
	} else if st := pollStatus(t, res); st.State != polltest.StateCancelled {
		t.Errorf("state after repeat = %q, want %q", st.State, polltest.StateCancelled)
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

// TestPollTestAPIDelayedCancelCannotStopNewerRun is the server-side
// regression for the review finding: run A ends, run B starts, and a cancel
// that was in flight for A — delivered only now — must not stop B. The old
// id-less cancel shape would have killed whatever happened to be running;
// the ownership check refuses the stale id instead, and B survives untouched.
func TestPollTestAPIDelayedCancelCannotStopNewerRun(t *testing.T) {
	srcA, srcB := newBlockingPollSource(), newBlockingPollSource()
	var opens int
	d := pollDaemon(t, func(string) (polltest.Source, error) {
		opens++ // Start opens synchronously; the test drives the calls in order
		if opens == 1 {
			return srcA, nil
		}
		return srcB, nil
	})
	defer d.Shutdown()

	// Run A starts; the response publishes its id.
	res, err := d.Handle("StartPollTest", nil)
	if err != nil {
		t.Fatalf("StartPollTest A: %v", err)
	}
	idA := pollStatus(t, res).RunID
	if idA <= 0 {
		t.Fatalf("run A id = %d, want a positive id", idA)
	}

	// End A — a cancel is the deterministic terminal path without feeding
	// a full frame stream — and let its loop close the handle.
	if _, err := d.Handle("CancelPollTest", cancelParams(idA)); err != nil {
		t.Fatalf("CancelPollTest A: %v", err)
	}
	waitForCond(t, 5*time.Second, func() bool { return srcA.isClosed() })

	// B starts on the same runner: the generation moves on, so B carries a
	// fresh id distinct from A's.
	res, err = d.Handle("StartPollTest", nil)
	if err != nil {
		t.Fatalf("StartPollTest B: %v", err)
	}
	stB := pollStatus(t, res)
	if stB.RunID == idA {
		t.Fatalf("run B id = %d, want a fresh id distinct from A's %d", stB.RunID, idA)
	}

	// A's cancel, delivered only now — after A ended and B started: the
	// ownership check refuses it, naming the stale id.
	_, err = d.Handle("CancelPollTest", cancelParams(idA))
	if err == nil {
		t.Fatal("stale CancelPollTest(A) succeeded while B is active; want a refusal")
	}
	if !strings.Contains(err.Error(), strconv.FormatInt(idA, 10)) {
		t.Errorf("err = %v, want it to name the stale id %d", err, idA)
	}

	// B is untouched: still active, handle still open.
	res, err = d.Handle("PollTestStatus", nil)
	if err != nil {
		t.Fatalf("PollTestStatus: %v", err)
	}
	if st := pollStatus(t, res); st.State != polltest.StateWaiting || st.RunID != stB.RunID {
		t.Errorf("status after stale cancel = %+v, want B still %q (id %d)", st, polltest.StateWaiting, stB.RunID)
	}
	if srcB.isClosed() {
		t.Error("B's handle closed after a stale cancel")
	}

	// B's own cancel still works and lands.
	if _, err := d.Handle("CancelPollTest", cancelParams(stB.RunID)); err != nil {
		t.Fatalf("CancelPollTest B: %v", err)
	}
	if res, err := d.Handle("PollTestStatus", nil); err != nil || pollStatus(t, res).State != polltest.StateCancelled {
		t.Errorf("state after cancel B = %+v, err = %v", res, err)
	}
	waitForCond(t, 5*time.Second, func() bool { return srcB.isClosed() })
}

// TestPollTestAPICancelMissingID: a cancel that cannot name a run — no
// params at all, an empty body, or an explicit zero — is refused with the
// missing-id error and stops nothing. The old shape treated a missing id as
// "cancel whatever is running".
func TestPollTestAPICancelMissingID(t *testing.T) {
	src := newBlockingPollSource()
	d := pollDaemon(t, func(string) (polltest.Source, error) { return src, nil })
	defer d.Shutdown()

	for _, params := range []json.RawMessage{nil, json.RawMessage(`{}`), json.RawMessage(`{"runId":0}`)} {
		_, err := d.Handle("CancelPollTest", params)
		if err == nil || !strings.Contains(err.Error(), "missing polling-rate test id") {
			t.Errorf("CancelPollTest(%s) = %v, want the missing-id error", params, err)
		}
	}

	// With a test active the refusal still stands: nothing is stopped.
	if _, err := d.Handle("StartPollTest", nil); err != nil {
		t.Fatalf("StartPollTest: %v", err)
	}
	if _, err := d.Handle("CancelPollTest", nil); err == nil {
		t.Fatal("CancelPollTest with no id succeeded while a test was active")
	}
	if res, _ := d.Handle("PollTestStatus", nil); pollStatus(t, res).State != polltest.StateWaiting {
		t.Errorf("state = %+v, want the active test untouched", res)
	}
}

// TestPollTestAPICancelDuringStart covers the reserved-run path at the API
// layer: a cancel that names the generation a Start reserved while it was
// still opening the device is recorded, and Start honors it before
// publishing — the handle closes, nothing is published, and the runner is
// immediately reusable. (The GUI never fires this RPC mid-start — it records
// the intent and hands the test back when the start response lands — but a
// client that knows the id must be served.)
func TestPollTestAPICancelDuringStart(t *testing.T) {
	gate := make(chan struct{})
	opened := make(chan struct{})
	var once sync.Once
	src := newBlockingPollSource()
	d := pollDaemon(t, func(string) (polltest.Source, error) {
		once.Do(func() { close(opened) })
		<-gate
		return src, nil
	})
	defer d.Shutdown()

	errCh := make(chan error, 1)
	go func() {
		_, err := d.Handle("StartPollTest", nil)
		errCh <- err
	}()
	select {
	case <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("open never began")
	}

	// A fresh daemon's first Start reserves generation 1, and the run has
	// no published status yet: the cancel can only name it through the
	// runner's own counter. A wrong id is refused and records nothing.
	if _, err := d.Handle("CancelPollTest", cancelParams(99)); err == nil ||
		!strings.Contains(err.Error(), "no starting polling-rate test with id 99") {
		t.Errorf("mid-open CancelPollTest with a wrong id = %v, want a no-starting-test error", err)
	}
	// The reserved id is recorded: Start honors it before publishing.
	if _, err := d.Handle("CancelPollTest", cancelParams(1)); err != nil {
		t.Fatalf("mid-open CancelPollTest with the reserved id: %v", err)
	}
	close(gate)

	err := <-errCh
	if err == nil || !strings.Contains(err.Error(), "cancelled before it started") {
		t.Errorf("StartPollTest = %v, want the cancelled-before-started error", err)
	}
	if !src.isClosed() {
		t.Error("handle left open after a start cancelled mid-open")
	}
	if res, _ := d.Handle("PollTestStatus", nil); pollStatus(t, res).State != polltest.StateIdle {
		t.Errorf("state = %+v, want idle (nothing was published)", res)
	}

	// The reservation and the claimed cancel are cleared: a fresh test
	// starts immediately — and its id proves the generation arithmetic
	// (the consumed gen 1 is gone, so this run is gen 2).
	res, err := d.Handle("StartPollTest", nil)
	if err != nil {
		t.Fatalf("restart after mid-open cancel: %v", err)
	}
	if st := pollStatus(t, res); st.RunID != 2 {
		t.Errorf("run id after a consumed gen 1 = %d, want 2", st.RunID)
	}
}
