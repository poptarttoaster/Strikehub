package polltest

import (
	"io/fs"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The runner tests substitute every external dependency: a fake sysfs tree,
// a synthetic event stream, and a controllable clock. No real device, no
// wall-clock waits — every assertion is on exact state and numbers.

// fakeClock is a controllable clock in the runner's time domain. Event-
// interval maths never consults it (that runs on kernel stamps); only the
// wall-clock deadlines and elapsed figures do.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Unix(1000, 0)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeSource is a synthetic evdev stream: queued encoded events, an
// injectable read error, and a fake-clock-aware read deadline. Read returns
// queued data first, so a test can queue frames and then arm an error
// without racing the loop.
type fakeSource struct {
	clock    *fakeClock
	mu       sync.Mutex
	queue    []byte
	err      error
	deadline time.Time
	closed   bool
}

func (f *fakeSource) SetReadDeadline(t time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deadline = t
	return nil
}

func (f *fakeSource) Read(p []byte) (int, error) {
	for {
		f.mu.Lock()
		if f.closed {
			f.mu.Unlock()
			return 0, os.ErrClosed
		}
		if len(f.queue) > 0 {
			n := copy(p, f.queue)
			f.queue = f.queue[n:]
			f.mu.Unlock()
			return n, nil
		}
		err, deadline := f.err, f.deadline
		f.mu.Unlock()
		if err != nil {
			return 0, err
		}
		if !deadline.IsZero() && !f.clock.now().Before(deadline) {
			return 0, os.ErrDeadlineExceeded
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (f *fakeSource) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// push appends pre-encoded event bytes to the stream.
func (f *fakeSource) push(b []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue = append(f.queue, b...)
}

// setErr arms a read error for once the queue drains.
func (f *fakeSource) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeSource) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// pushMotionFrame appends one motion-bearing report frame at ts.
func pushMotionFrame(f *fakeSource, ts int64) {
	f.push(encodeEvent(ts, evRel, relX, 1))
	f.push(encodeEvent(ts, evSyn, synReport, 0))
}

// fakeTree builds a sysfs root with one unrelated mouse and one wireless X2.
func fakeTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mkNode(t, root, "input10", "0003", "3710", "5406", "event9")  // unrelated
	mkNode(t, root, "input25", "0003", "046d", "40bd", "event11") // X2 wireless
	return root
}

// newTestRunner builds a runner over the fake tree, the given source, and
// the fake clock.
func newTestRunner(t *testing.T, clock *fakeClock, src Source) *Runner {
	t.Helper()
	return NewRunner(
		WithSysfsRoot(fakeTree(t)),
		WithDevRoot("/dev/input"),
		WithOpenFn(func(string) (Source, error) { return src, nil }),
		WithNow(clock.now),
	)
}

// waitFor polls cond until it holds or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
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

func waitForState(t *testing.T, r *Runner, want string) Status {
	t.Helper()
	var st Status
	waitFor(t, 10*time.Second, func() bool {
		st = r.Status()
		return st.State == want
	})
	return st
}

func TestRunnerWaitingForMotion(t *testing.T) {
	clock := newFakeClock()
	src := &fakeSource{clock: clock}
	r := newTestRunner(t, clock, src)

	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	st := r.Status()
	if st.State != StateWaiting {
		t.Fatalf("state = %q, want %q", st.State, StateWaiting)
	}
	if !strings.Contains(st.Device, "event11") || !strings.Contains(st.Device, "046d:40bd") {
		t.Errorf("device = %q, want it to name event11 (046d:40bd)", st.Device)
	}

	// A second test cannot start while one is in flight.
	if err := r.Start(); err == nil {
		t.Fatal("second Start succeeded; want an already-running error")
	}

	// Motion begins: the test moves to running.
	pushMotionFrame(src, baseTs)
	waitFor(t, 5*time.Second, func() bool { return r.Status().State == StateRunning })

	// While running, the live snapshot carries the frame count so far.
	if st := r.Status(); st.Samples < 1 {
		t.Errorf("live samples = %d, want >= 1 while running", st.Samples)
	}

	// Cancel stops the run it names, and a repeat of the same cancel is a
	// harmless no-op: the run already reached its terminal state.
	runID := r.Status().RunID
	if runID <= 0 {
		t.Fatalf("run id = %d, want a positive id", runID)
	}
	if err := r.Cancel(runID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if err := r.Cancel(runID); err != nil {
		t.Fatalf("repeated Cancel of the same run: %v; want a harmless no-op", err)
	}
	if st := r.Status(); st.State != StateCancelled {
		t.Errorf("state = %q, want %q", st.State, StateCancelled)
	}

	// The loop notices the cancellation within one slice period and closes
	// the handle: advance the fake clock past the read deadline.
	clock.advance(slicePeriod + 50*time.Millisecond)
	waitFor(t, 5*time.Second, func() bool { return src.isClosed() })
}

func TestRunner1000HzStream(t *testing.T) {
	clock := newFakeClock()
	src := &fakeSource{clock: clock}
	r := newTestRunner(t, clock, src)
	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// 10001 motion frames at 1 kHz: the last lands exactly TestDuration
	// after the first, so event-driven completion fires on it.
	for i := 0; i <= 10000; i++ {
		pushMotionFrame(src, baseTs+int64(i)*int64(time.Millisecond))
	}

	st := waitForState(t, r, StateDone)
	if !st.Reliable {
		t.Errorf("reliable = false, message = %q", st.Message)
	}
	if st.TypicalHz != 1000 {
		t.Errorf("typical = %v Hz, want 1000", st.TypicalHz)
	}
	if st.MedianMs != 1.0 {
		t.Errorf("median = %v ms, want 1.0", st.MedianMs)
	}
	if st.Samples != 10001 {
		t.Errorf("samples = %d, want 10001", st.Samples)
	}
	if st.Gaps != 0 || st.Drops != 0 {
		t.Errorf("gaps/drops = %d/%d, want 0/0", st.Gaps, st.Drops)
	}
	// 10 s of frames spans the 40 full windows 0..39. The frame at exactly
	// the 10 s mark opens window 40 observed for 0 ms: held back by the
	// half-span gate rather than drawn as a 4 Hz sliver.
	if len(st.Graph) != 40 {
		t.Errorf("graph windows = %d, want 40", len(st.Graph))
	}
	waitFor(t, 5*time.Second, func() bool { return src.isClosed() })
}

func TestRunner8000HzStream(t *testing.T) {
	clock := newFakeClock()
	src := &fakeSource{clock: clock}
	r := newTestRunner(t, clock, src)
	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// 80001 motion frames at 8 kHz (125 µs apart), last one at +10 s.
	for i := 0; i <= 80000; i++ {
		pushMotionFrame(src, baseTs+int64(i)*125_000)
	}

	st := waitForState(t, r, StateDone)
	if !st.Reliable {
		t.Errorf("reliable = false, message = %q", st.Message)
	}
	if st.TypicalHz != 8000 {
		t.Errorf("typical = %v Hz, want 8000", st.TypicalHz)
	}
	if st.MedianMs != 0.125 {
		t.Errorf("median = %v ms, want 0.125", st.MedianMs)
	}
	if st.Samples != 80001 {
		t.Errorf("samples = %d, want 80001", st.Samples)
	}
	waitFor(t, 5*time.Second, func() bool { return src.isClosed() })
}

func TestRunnerSparseMotionUnreliable(t *testing.T) {
	clock := newFakeClock()
	src := &fakeSource{clock: clock}
	r := newTestRunner(t, clock, src)
	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// 60 frames spaced 170 ms: every interval exceeds the 100 ms gap
	// threshold, so there are no usable samples even though the stream
	// spans the full test window (frame 59 lands at +10.03 s).
	for i := 0; i < 60; i++ {
		pushMotionFrame(src, baseTs+int64(i)*170_000_000)
	}

	st := waitForState(t, r, StateDone)
	if st.Reliable {
		t.Error("sparse motion must not be reliable")
	}
	if st.TypicalHz != 0 {
		t.Errorf("typical = %v, want 0 for an unreliable result", st.TypicalHz)
	}
	if st.Samples != 60 {
		t.Errorf("samples = %d, want 60", st.Samples)
	}
	if st.Gaps != 59 {
		t.Errorf("gaps = %d, want 59", st.Gaps)
	}
	if !strings.Contains(st.Message, NotEnoughMotionMsg) {
		t.Errorf("message = %q, want it to contain %q", st.Message, NotEnoughMotionMsg)
	}
}

func TestRunnerWallClockCompletion(t *testing.T) {
	clock := newFakeClock()
	src := &fakeSource{clock: clock}
	r := newTestRunner(t, clock, src)
	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// A short burst (10 frames at 1 kHz — 9 ms of motion): event-driven
	// completion never fires, but the wall-clock check must end the test.
	for i := 0; i < 10; i++ {
		pushMotionFrame(src, baseTs+int64(i)*int64(time.Millisecond))
	}
	waitFor(t, 5*time.Second, func() bool { return r.Status().State == StateRunning })

	clock.advance(TestDuration + time.Second)
	st := waitForState(t, r, StateDone)
	if st.Reliable {
		t.Error("10 samples must not be reliable")
	}
	if st.Samples != 10 {
		t.Errorf("samples = %d, want 10", st.Samples)
	}
	if !strings.Contains(st.Message, NotEnoughMotionMsg) {
		t.Errorf("message = %q, want it to contain %q", st.Message, NotEnoughMotionMsg)
	}
}

func TestRunnerIdleTimeout(t *testing.T) {
	clock := newFakeClock()
	src := &fakeSource{clock: clock}
	r := newTestRunner(t, clock, src)
	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// No motion ever arrives: after IdleTimeout the test must give up and
	// close the handle.
	clock.advance(IdleTimeout + time.Second)
	st := waitForState(t, r, StateTimeout)
	if !strings.Contains(st.Message, "timed out") {
		t.Errorf("message = %q, want it to mention the timeout", st.Message)
	}
	waitFor(t, 5*time.Second, func() bool { return src.isClosed() })
}

func TestRunnerDeviceLost(t *testing.T) {
	clock := newFakeClock()
	src := &fakeSource{clock: clock}
	r := newTestRunner(t, clock, src)
	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	pushMotionFrame(src, baseTs)
	src.setErr(syscall.ENODEV) // the device vanishes after the queued frame

	st := waitForState(t, r, StateError)
	if !strings.Contains(st.Message, "disconnected") {
		t.Errorf("message = %q, want it to mention disconnection", st.Message)
	}
	waitFor(t, 5*time.Second, func() bool { return src.isClosed() })
}

func TestRunnerPermissionError(t *testing.T) {
	clock := newFakeClock()
	opened := false
	r := NewRunner(
		WithSysfsRoot(fakeTree(t)),
		WithOpenFn(func(string) (Source, error) {
			opened = true
			// Exactly what os.OpenFile returns when the node is not
			// readable by this user: a PathError wrapping EACCES.
			return nil, &fs.PathError{Op: "open", Path: "/dev/input/event11", Err: syscall.EACCES}
		}),
		WithNow(clock.now),
	)
	err := r.Start()
	if err == nil {
		t.Fatal("Start succeeded despite the permission error")
	}
	if !opened {
		t.Error("open was never attempted")
	}
	msg := err.Error()
	if !strings.Contains(msg, "permission denied") || !strings.Contains(msg, "README") {
		t.Errorf("err = %v, want the permission message pointing at the README", err)
	}
	if strings.Contains(msg, "input group") {
		t.Errorf("err = %v, want no input-group advice; the README documents narrow read-only access", err)
	}
	if st := r.Status(); st.State != StateIdle {
		t.Errorf("state = %q after a failed start, want %q", st.State, StateIdle)
	}
}

func TestRunnerNoDevice(t *testing.T) {
	root := t.TempDir()
	mkNode(t, root, "input10", "0003", "3710", "5406", "event9") // only unrelated mice
	called := false
	r := NewRunner(
		WithSysfsRoot(root),
		WithOpenFn(func(string) (Source, error) {
			called = true
			return nil, os.ErrNotExist
		}),
		WithNow(newFakeClock().now),
	)
	err := r.Start()
	if err == nil {
		t.Fatal("Start succeeded with no SUPERSTRIKE node")
	}
	if !strings.Contains(err.Error(), "no PRO X2 SUPERSTRIKE") {
		t.Errorf("err = %v, want the not-found message", err)
	}
	if called {
		t.Error("a device was opened despite no match")
	}
}

func TestRunnerAmbiguousDevice(t *testing.T) {
	root := t.TempDir()
	mkNode(t, root, "input10", "0003", "046d", "40bd", "event11")
	mkNode(t, root, "input11", "0003", "046d", "40bd", "event12")
	r := NewRunner(
		WithSysfsRoot(root),
		WithOpenFn(func(string) (Source, error) {
			return nil, os.ErrNotExist
		}),
		WithNow(newFakeClock().now),
	)
	err := r.Start()
	if err == nil {
		t.Fatal("Start succeeded with two SUPERSTRIKE nodes")
	}
	msg := err.Error()
	if !strings.Contains(msg, "ambiguous") ||
		!strings.Contains(msg, "event11") ||
		!strings.Contains(msg, "event12") {
		t.Errorf("err = %v, want an ambiguity message naming both nodes", err)
	}
}

func TestRunnerShutdownClosesHandle(t *testing.T) {
	clock := newFakeClock()
	src := &fakeSource{clock: clock}
	r := newTestRunner(t, clock, src)
	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	r.Shutdown()
	if st := r.Status(); st.State != StateCancelled {
		t.Errorf("state = %q after Shutdown, want %q", st.State, StateCancelled)
	}
	// The loop wakes within one slice period and closes the handle.
	clock.advance(slicePeriod + 50*time.Millisecond)
	waitFor(t, 5*time.Second, func() bool { return src.isClosed() })

	// Shutdown with no active test is a no-op, not a panic.
	r.Shutdown()
}

func TestRunnerRestartAfterCancel(t *testing.T) {
	clock := newFakeClock()
	src1 := &fakeSource{clock: clock}
	cur := src1
	r := NewRunner(
		WithSysfsRoot(fakeTree(t)),
		WithOpenFn(func(string) (Source, error) { return cur, nil }),
		WithNow(clock.now),
	)

	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := r.Cancel(r.Status().RunID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	clock.advance(slicePeriod + 50*time.Millisecond)
	waitFor(t, 5*time.Second, func() bool { return src1.isClosed() })

	// A fresh test starts immediately on a new stream; the superseded loop
	// must not touch the new state.
	src2 := &fakeSource{clock: clock}
	cur = src2
	if err := r.Start(); err != nil {
		t.Fatalf("restart after cancel: %v", err)
	}
	if st := r.Status(); st.State != StateWaiting {
		t.Errorf("state = %q, want %q", st.State, StateWaiting)
	}
	pushMotionFrame(src2, baseTs)
	waitFor(t, 5*time.Second, func() bool { return r.Status().State == StateRunning })
	if st := r.Status(); st.State != StateRunning {
		t.Errorf("state = %q, want %q (stale loop must not overwrite)", st.State, StateRunning)
	}
}

// gatedRunner builds a runner whose device opens park on gate until the test
// releases them, signalling the first open through opened. getSrc supplies
// the source each open returns, so a test can swap in a fresh stream for a
// restart. It exists so the Start/Cancel/Shutdown races can be driven from
// the test goroutine while a Start is still opening the device.
func gatedRunner(t *testing.T, clock *fakeClock, getSrc func() Source) (*Runner, chan struct{}, chan struct{}) {
	t.Helper()
	gate := make(chan struct{})
	opened := make(chan struct{})
	var once sync.Once
	r := NewRunner(
		WithSysfsRoot(fakeTree(t)),
		WithOpenFn(func(string) (Source, error) {
			once.Do(func() { close(opened) })
			<-gate
			return getSrc(), nil
		}),
		WithNow(clock.now),
	)
	return r, gate, opened
}

// waitOpenBegun fails the test if the gated open has not begun in time.
func waitOpenBegun(t *testing.T, opened chan struct{}) {
	t.Helper()
	select {
	case <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("open never began")
	}
}

// reservedRunID reads the generation the in-flight Start reserved. Test-only:
// a reserved run has no published status yet, so a cancel that arrives
// mid-open can only name it through the runner itself. (The GUI never fires
// this — it records the intent and hands the test back when the start
// response lands — but a client that knows the id must be served.)
func reservedRunID(r *Runner) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return int64(r.gen)
}

// TestRunnerStartRejectedWhileOpening is the regression test for the review
// finding: a Start that is still opening the device must block a second Start
// instead of letting two tests race for the reservation. The second Start
// fails fast; the first completes normally once its open is released, and the
// reservation is gone by the time it publishes.
func TestRunnerStartRejectedWhileOpening(t *testing.T) {
	clock := newFakeClock()
	src := &fakeSource{clock: clock}
	r, gate, opened := gatedRunner(t, clock, func() Source { return src })

	errCh := make(chan error, 1)
	go func() { errCh <- r.Start() }()
	waitOpenBegun(t, opened)

	// The reservation stands: a second Start fails fast with a clear error.
	if err := r.Start(); err == nil || !strings.Contains(err.Error(), "already starting") {
		t.Errorf("second Start = %v, want an already-starting error", err)
	}

	close(gate)
	if err := <-errCh; err != nil {
		t.Fatalf("first Start: %v", err)
	}
	if st := r.Status(); st.State != StateWaiting {
		t.Errorf("state = %q, want %q", st.State, StateWaiting)
	}

	// The reservation is released once the test publishes: Cancel works.
	if err := r.Cancel(r.Status().RunID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	clock.advance(slicePeriod + 50*time.Millisecond)
	waitFor(t, 5*time.Second, func() bool { return src.isClosed() })
}

// TestRunnerCancelDuringStart covers the cancel-during-open race: a Cancel
// that arrives while Start is still opening the device is recorded against
// the reserved generation, and Start honors it before publishing — the
// handle is closed, nothing is published, and the runner is immediately
// reusable.
func TestRunnerCancelDuringStart(t *testing.T) {
	clock := newFakeClock()
	src1 := &fakeSource{clock: clock}
	src2 := &fakeSource{clock: clock}
	cur := Source(src1) // the restart below swaps in src2
	r, gate, opened := gatedRunner(t, clock, func() Source { return cur })

	errCh := make(chan error, 1)
	go func() { errCh <- r.Start() }()
	waitOpenBegun(t, opened)

	// A cancel naming any other id is refused and records nothing: the
	// reservation belongs to the in-flight Start alone.
	if err := r.Cancel(reservedRunID(r) + 100); err == nil {
		t.Fatal("Cancel with a wrong id mid-open succeeded; want an error")
	}
	// Cancel mid-open: no error, the request is recorded for Start.
	if err := r.Cancel(reservedRunID(r)); err != nil {
		t.Fatalf("Cancel during start: %v", err)
	}
	close(gate)

	err := <-errCh
	if err == nil || !strings.Contains(err.Error(), "cancelled before it started") {
		t.Errorf("Start = %v, want the cancelled-before-started error", err)
	}
	if !src1.isClosed() {
		t.Error("handle left open after a start cancelled mid-open")
	}
	if st := r.Status(); st.State != StateIdle {
		t.Errorf("state = %q, want %q (nothing was published)", st.State, StateIdle)
	}

	// Both the reservation and the claimed cancel are cleared: a fresh test
	// starts immediately on a new stream.
	cur = src2
	if err := r.Start(); err != nil {
		t.Fatalf("restart after mid-open cancel: %v", err)
	}
	if st := r.Status(); st.State != StateWaiting {
		t.Errorf("state = %q, want %q", st.State, StateWaiting)
	}
	if err := r.Cancel(r.Status().RunID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	clock.advance(slicePeriod + 50*time.Millisecond)
	waitFor(t, 5*time.Second, func() bool { return src2.isClosed() })
}

// TestRunnerShutdownDuringOpen covers shutdown landing while Start is still
// opening the device: Start must not publish behind the shutdown, must close
// the handle it opened, and the runner stays terminal.
func TestRunnerShutdownDuringOpen(t *testing.T) {
	clock := newFakeClock()
	src := &fakeSource{clock: clock}
	r, gate, opened := gatedRunner(t, clock, func() Source { return src })

	errCh := make(chan error, 1)
	go func() { errCh <- r.Start() }()
	waitOpenBegun(t, opened)

	r.Shutdown()
	close(gate)

	err := <-errCh
	if err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Errorf("Start = %v, want the shutting-down error", err)
	}
	if !src.isClosed() {
		t.Error("handle left open after shutdown during start")
	}
	if st := r.Status(); st.State != StateIdle {
		t.Errorf("state = %q, want %q (nothing was published)", st.State, StateIdle)
	}

	// Shutdown is terminal: a later Start is rejected, not started.
	if err := r.Start(); err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Errorf("Start after shutdown = %v, want the shutting-down error", err)
	}
}

// TestRunnerCancelOwnership pins the run-id ownership guarantee: a cancel
// names the run it means to stop, and a missing, wrong, or stale id never
// touches an active test. This is the runner-layer half of the delayed-cancel
// regression; the API-layer scenario lives in internal/daemon.
func TestRunnerCancelOwnership(t *testing.T) {
	clock := newFakeClock()
	src := &fakeSource{clock: clock}
	r := newTestRunner(t, clock, src)

	if err := r.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	runID := r.Status().RunID
	if runID <= 0 {
		t.Fatalf("run id = %d, want a positive id", runID)
	}

	// A missing id is refused; the active test is untouched.
	if err := r.Cancel(0); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("Cancel(0) = %v, want a missing-id error", err)
	}
	// An id no run carries is refused; the active test is untouched.
	if err := r.Cancel(runID + 100); err == nil || !strings.Contains(err.Error(), "no active") {
		t.Errorf("Cancel(wrong id) = %v, want a no-active-test error", err)
	}
	if st := r.Status(); st.State != StateWaiting {
		t.Errorf("state = %q after refused cancels, want %q", st.State, StateWaiting)
	}

	// The id the run actually carries cancels it.
	if err := r.Cancel(runID); err != nil {
		t.Fatalf("Cancel(correct id): %v", err)
	}
	if st := r.Status(); st.State != StateCancelled {
		t.Errorf("state = %q, want %q", st.State, StateCancelled)
	}
	clock.advance(slicePeriod + 50*time.Millisecond)
	waitFor(t, 5*time.Second, func() bool { return src.isClosed() })
}

// TestRunnerStaleCancelCannotStopNewerRun is the deterministic delayed-cancel
// regression at the runner layer: run A ends, run B starts, and a cancel that
// was in flight for A — delivered only now — must not stop B. The old
// id-less cancel would have killed B; the ownership check refuses the stale
// id instead.
func TestRunnerStaleCancelCannotStopNewerRun(t *testing.T) {
	clock := newFakeClock()
	src1 := &fakeSource{clock: clock}
	cur := Source(src1)
	r := NewRunner(
		WithSysfsRoot(fakeTree(t)),
		WithOpenFn(func(string) (Source, error) { return cur, nil }),
		WithNow(clock.now),
	)

	if err := r.Start(); err != nil {
		t.Fatalf("Start A: %v", err)
	}
	idA := r.Status().RunID
	if idA <= 0 {
		t.Fatalf("run A id = %d, want a positive id", idA)
	}
	// End A. A cancel is the deterministic terminal path without feeding
	// a full frame stream.
	if err := r.Cancel(idA); err != nil {
		t.Fatalf("Cancel A: %v", err)
	}
	clock.advance(slicePeriod + 50*time.Millisecond)
	waitFor(t, 5*time.Second, func() bool { return src1.isClosed() })

	// B starts on a fresh stream: the generation moves on, so B carries a
	// fresh id distinct from A's.
	src2 := &fakeSource{clock: clock}
	cur = src2
	if err := r.Start(); err != nil {
		t.Fatalf("Start B: %v", err)
	}
	idB := r.Status().RunID
	if idB == idA {
		t.Fatalf("run B id = %d, want a fresh id distinct from A's %d", idB, idA)
	}

	// A's cancel, delayed until B is active: refused, and B survives.
	if err := r.Cancel(idA); err == nil {
		t.Fatal("stale Cancel(A) succeeded while B is active; want a refusal")
	}
	if st := r.Status(); st.State != StateWaiting || st.RunID != idB {
		t.Errorf("status after stale cancel = %+v, want B still %q (id %d)", st, StateWaiting, idB)
	}

	// B's own cancel still works.
	if err := r.Cancel(idB); err != nil {
		t.Fatalf("Cancel B: %v", err)
	}
	if st := r.Status(); st.State != StateCancelled {
		t.Errorf("state = %q, want %q", st.State, StateCancelled)
	}
}
