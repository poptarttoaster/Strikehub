// Package polltest implements the on-demand polling-rate diagnostic: it
// measures the rate at which the PRO X2 SUPERSTRIKE actually delivers motion
// reports, by reading the mouse's evdev node (read-only, no input grab) and
// counting motion-bearing report frames.
//
// Design constraints (see the Diagnostics tab and docs/reliability-pass.md):
//
//   - The measurement handle exists only while a test is active. It is opened
//     at Start and closed on completion, cancellation, device loss, or
//     Shutdown — never parked open between tests.
//   - Sampling runs on its own goroutine, off the UI thread and completely
//     independent of the daemon's HID++ command/reply path: it never touches
//     the device handle (devMu) or the HID++ wire.
//   - Only one test may be active at a time; Start refuses a second one.
//   - UI refresh is driven by bounded status snapshots (a few per second);
//     the graph aggregates motion frames into fixed time windows, so the
//     display never depends on the sampling rate.
package polltest

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// Test timing. The test runs for TestDuration after valid motion begins; a
// test that never sees motion gives up after IdleTimeout.
const (
	TestDuration = 10 * time.Second
	IdleTimeout  = 15 * time.Second

	// slicePeriod is how often the read loop wakes on a quiet stream to check
	// cancellation, the idle deadline, and the wall-clock test duration. The
	// UI polls status independently of this.
	slicePeriod = 250 * time.Millisecond
)

// Test states.
const (
	StateIdle      = "idle"      // no test has run in this daemon session
	StateWaiting   = "waiting"   // handle open, waiting for the first motion
	StateRunning   = "running"   // measuring after motion began
	StateDone      = "done"      // test completed (reliable or not)
	StateCancelled = "cancelled" // cancelled by the user or on tab exit
	StateTimeout   = "timeout"   // no motion within IdleTimeout
	StateError     = "error"     // device loss, permission, or read failure
)

// Status is the snapshot the daemon API serves to the GUI. Terminal states
// carry the final numbers; waiting/running carry the live graph and rate.
// RunID identifies the test the snapshot describes: the daemon assigns it
// when Start reserves the run, and CancelPollTest checks it under the runner
// lock so a cancel can only ever stop the run it names (review finding: a
// delayed cancel must not stop a newer test).
type Status struct {
	State     string    `json:"state"`
	RunID     int64     `json:"runId"`
	Device    string    `json:"device"`
	ElapsedMs int64     `json:"elapsedMs"` // ms since motion began
	RateHz    float64   `json:"rateHz"`    // live rate of the most recent reported window (0 until one is reportable)
	TypicalHz float64   `json:"typicalHz"`
	MedianMs  float64   `json:"medianMs"`
	Samples   int       `json:"samples"`
	Graph     []float64 `json:"graph"` // Hz per graph window
	Gaps      int       `json:"gaps"`
	Drops     int       `json:"drops"`
	Reliable  bool      `json:"reliable"`
	Message   string    `json:"message"`
}

// activeState reports whether a state means a test is in flight (handle open).
func activeState(s string) bool { return s == StateWaiting || s == StateRunning }

// active reports whether this snapshot's test is in flight.
func (s Status) active() bool { return activeState(s.State) }

// Option customises a Runner; the seams exist so tests can substitute
// discovery roots, device opens, and the clock without touching real
// hardware.
type Option func(*Runner)

// WithSysfsRoot points discovery at an alternate /sys/class/input tree.
func WithSysfsRoot(root string) Option { return func(r *Runner) { r.sysfsRoot = root } }

// WithDevRoot points event-node paths at an alternate /dev/input root.
func WithDevRoot(root string) Option { return func(r *Runner) { r.devRoot = root } }

// WithOpenFn substitutes how device nodes are opened (tests inject a
// synthetic stream).
func WithOpenFn(fn func(path string) (Source, error)) Option {
	return func(r *Runner) { r.openFn = fn }
}

// WithNow substitutes the clock used for wall-clock deadlines and elapsed
// time (event-interval maths always uses the kernel stamps themselves).
func WithNow(fn func() time.Time) Option { return func(r *Runner) { r.now = fn } }

// runState is the per-test mutable state shared between the read loop and
// Status snapshots. Published once at Start; the read loop writes the motion
// fields under mu (then col.mu, never the reverse), Status reads under mu.
type runState struct {
	mu        sync.Mutex
	cand      Candidate
	col       *collector
	motion    bool      // first motion frame seen
	wallStart time.Time // wall time when motion began (r.now domain)
}

// Runner owns at most one test. All methods are safe for
// concurrent use; the API server may call them from any goroutine. The
// per-run identifier the API exposes is the generation: it is assigned when
// a Start reserves the run and published with the run's status, so a cancel
// can name the exact run it means to stop.
type Runner struct {
	mu           sync.Mutex
	status       Status
	cur          *runState     // active test's state; nil when none
	cancelCh     chan struct{} // closed to cancel the active test; nil when none
	gen          int           // test generation; stale loops never write state
	reserved     int           // generation a Start reserved while opening; 0 when none
	cancelReq    int           // generation a Cancel claimed while Start was still opening
	shuttingDown bool          // Shutdown ran; loops wind down silently; later Starts are rejected

	sysfsRoot string
	devRoot   string
	openFn    func(path string) (Source, error)
	now       func() time.Time
}

// NewRunner builds a Runner around the real sysfs tree, real /dev/input, and
// the real clock unless options say otherwise.
func NewRunner(opts ...Option) *Runner {
	r := &Runner{
		status:    Status{State: StateIdle},
		sysfsRoot: sysfsRootDefault,
		devRoot:   devRootDefault,
		openFn:    OpenEvent,
		now:       time.Now,
	}
	for _, o := range opts {
		o(r)
	}
	return r
}

// Start begins a test. It fails fast — with a clear error and no state
// change — when the runner is shutting down, when one is already active or
// starting, when no SUPERSTRIKE input node exists, when the node choice is
// ambiguous, or when the device cannot be opened. The run is identified by
// its generation, assigned here at reservation and published in the status;
// a Cancel that arrives while the device is still being opened is recorded
// against that reserved run and honored before the test publishes. On
// success the test is in the waiting state: the measurement clock starts at
// the first motion frame.
func (r *Runner) Start() error {
	r.mu.Lock()
	if r.shuttingDown {
		r.mu.Unlock()
		return errors.New("strikehub is shutting down; polling-rate test not started")
	}
	if r.status.active() {
		r.mu.Unlock()
		return errors.New("a polling-rate test is already running")
	}
	if r.reserved != 0 {
		r.mu.Unlock()
		return errors.New("a polling-rate test is already starting")
	}
	r.gen++
	gen := r.gen
	r.reserved = gen
	r.mu.Unlock()

	cands, err := Discover(r.sysfsRoot, r.devRoot)
	if err != nil {
		r.releaseReserved(gen)
		return fmt.Errorf("scan input devices: %w", err)
	}
	cand, err := SelectX2(cands)
	if err != nil {
		r.releaseReserved(gen)
		return err
	}
	src, err := r.openFn(cand.Path)
	if err != nil {
		r.releaseReserved(gen)
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("cannot read %s: permission denied — see README for how to grant read-only access to the device", cand.Path)
		}
		return fmt.Errorf("open %s: %w", cand.Path, err)
	}

	rs := &runState{cand: cand, col: newCollector()}
	// The idle deadline is pinned here, synchronously: the loop must not
	// recompute it from a clock that may already have moved.
	idleDeadline := r.now().Add(IdleTimeout)

	// Publish under one lock hold, re-checking the two things that may have
	// changed while the device was open: a Shutdown (the handle must not be
	// left open behind us) and a Cancel claimed for this very generation.
	r.mu.Lock()
	if r.shuttingDown {
		r.mu.Unlock()
		src.Close()
		r.releaseReserved(gen)
		return errors.New("strikehub is shutting down; polling-rate test not started")
	}
	if r.cancelReq == gen {
		r.mu.Unlock()
		src.Close()
		r.releaseReserved(gen)
		return errors.New("polling-rate test cancelled before it started")
	}
	r.cancelCh = make(chan struct{})
	r.cur = rs
	r.status = Status{State: StateWaiting, Device: cand.Describe(), RunID: int64(gen)}
	r.reserved = 0
	r.cancelReq = 0
	r.mu.Unlock()

	go r.loop(src, rs, gen, idleDeadline)
	return nil
}

// releaseReserved drops the reservation (and any cancel claimed for it) made
// by a Start of this generation. Only the still-reserved generation can match:
// a second Start is refused while a reservation stands, so the generation can
// never move on from under us.
func (r *Runner) releaseReserved(gen int) {
	r.mu.Lock()
	if r.reserved == gen {
		r.reserved = 0
		r.cancelReq = 0
	}
	r.mu.Unlock()
}

// Cancel stops the run named by runID and reports it immediately (the read
// loop notices the closed channel within one slice period and closes the
// measurement handle). The ID is checked under the runner lock before
// anything is cancelled: a missing, stale, or unknown ID never stops the
// active test — that is the ownership guarantee a delayed duplicate cancel
// (tab exit and hide-to-tray both cancelling, one landing after a newer
// test started) relies on. Repeated cancellation of the same run is
// harmless: once the run reached a terminal state the repeat just reports
// the current status. A Cancel that arrives while a Start is still opening
// the device is recorded against the reserved run: Start notices it before
// publishing and hands the test back unstarted. The state flip and the
// close happen under one lock hold, so two concurrent Cancels of the same
// run cannot double-close, and an immediate restart is not blocked by the
// dying loop.
func (r *Runner) Cancel(runID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if runID <= 0 {
		return errors.New("missing polling-rate test id")
	}
	if r.status.active() {
		if int64(r.gen) != runID {
			// A test is in flight, but it is not the run this cancel
			// names: leave it alone (the delayed-cancel case).
			return fmt.Errorf("no active polling-rate test with id %d", runID)
		}
		r.status.State = StateCancelled
		r.status.Message = "Test cancelled."
		close(r.cancelCh)
		r.cur = nil
		return nil
	}
	if r.reserved != 0 {
		if int64(r.reserved) != runID {
			return fmt.Errorf("no starting polling-rate test with id %d", runID)
		}
		// A Start is still opening the device; remember the request so
		// Start can honor it before publishing.
		r.cancelReq = r.reserved
		return nil
	}
	if int64(r.status.RunID) == runID {
		// The run already reached a terminal state (cancelled, done,
		// timeout, or error): a repeated cancel of the same run is a
		// harmless no-op that reports the current status.
		return nil
	}
	return fmt.Errorf("no polling-rate test with id %d", runID)
}

// Shutdown marks the runner shut down and cancels any active test without
// complaining when none is running. The daemon calls it on its way down so
// the measurement handle is never left open: the read loop notices the flag
// within one slice period and closes the handle. Shutdown is terminal — a
// later Start is rejected.
//
// The cancel channel is dropped rather than closed here: Cancel may already
// have closed it, and the shutting-down flag alone is enough to stop the
// loop.
func (r *Runner) Shutdown() {
	r.mu.Lock()
	r.shuttingDown = true
	if r.status.active() {
		r.status.State = StateCancelled
		r.status.Message = "Test cancelled."
	}
	r.cancelCh = nil
	r.mu.Unlock()
}

// Status returns a snapshot: terminal states as finished, active states with
// the live graph, window rate, and elapsed time.
func (r *Runner) Status() Status {
	r.mu.Lock()
	st := r.status
	rs := r.cur
	r.mu.Unlock()

	if st.active() && rs != nil {
		rs.mu.Lock()
		motion, wallStart := rs.motion, rs.wallStart
		rs.mu.Unlock()
		graph, rateHz, gaps, drops := rs.col.live()
		st.Graph, st.RateHz, st.Gaps, st.Drops = graph, rateHz, gaps, drops
		// Live frame count so the GUI can show progress while running; the
		// terminal States carry the finished Stats.Samples instead.
		if n, _ := rs.col.countAndFirst(); n > 0 {
			st.Samples = n
		}
		if motion {
			st.ElapsedMs = r.now().Sub(wallStart).Milliseconds()
		}
	}
	return st
}

// loop is the measurement goroutine. It owns src and closes it on every exit
// path (defer), so the handle only exists while a test is active. retire runs
// on every exit too, dropping the references this loop still owns; a
// superseded loop leaves the newer test's state alone.
func (r *Runner) loop(src Source, rs *runState, gen int, idleDeadline time.Time) {
	defer src.Close()
	defer r.retire(gen)
	rd := &recReader{src: src}

	for {
		// Cancellation (or supersession by a newer test) wins over everything.
		if r.windDown(gen) {
			return
		}

		rs.mu.Lock()
		motion, wallStart := rs.motion, rs.wallStart
		rs.mu.Unlock()

		// Slice deadline: wake periodically even on a silent stream so the
		// idle timeout, cancellation, and wall-clock duration are
		// enforceable. The deadline is capped at the next scheduled
		// checkpoint — the idle timeout before motion, the wall-clock test
		// end once motion began — so a clock jump can never push the
		// wake-up past the checkpoint it must hit.
		next := r.now().Add(slicePeriod)
		if !motion {
			if next.After(idleDeadline) {
				next = idleDeadline
			}
		} else if end := wallStart.Add(TestDuration); next.After(end) {
			next = end
		}

		if err := src.SetReadDeadline(next); err != nil {
			r.failRead(gen, err)
			return
		}
		ev, err := rd.next()
		if err != nil {
			// Re-check cancellation first: the read may have failed because
			// we were cancelled (or the stream ended underneath us).
			if r.windDown(gen) {
				return
			}
			if isTimeoutErr(err) {
				if r.sliceTick(gen, rs, idleDeadline) {
					return
				}
				continue
			}
			r.failRead(gen, err)
			return
		}

		rs.col.add(ev)
		n, firstTs := rs.col.countAndFirst()

		rs.mu.Lock()
		if !rs.motion && n > 0 {
			rs.motion = true
			rs.wallStart = r.now()
		}
		motion = rs.motion
		rs.mu.Unlock()

		if !motion {
			continue
		}
		r.mu.Lock()
		if r.gen == gen && r.status.State == StateWaiting {
			r.status.State = StateRunning
		}
		r.mu.Unlock()

		// Event-driven completion. Only a closing SYN_REPORT ends a frame,
		// so the check fires on frame boundaries — the completing frame is
		// already counted by the add above — and never mid-frame on a lone
		// REL event. Kernel stamps are CLOCK_MONOTONIC, the same domain as
		// wallStart.
		if ev.Type == evSyn && ev.Code == synReport && ev.Ts-firstTs >= int64(TestDuration) {
			r.finalize(gen, rs)
			return
		}
	}
}

// windDown reports whether the loop must stop: superseded by a newer
// generation, shut down, the test's state has gone terminal (a Cancel owns
// the terminal state already), or the cancel channel is closed.
func (r *Runner) windDown(gen int) bool {
	r.mu.Lock()
	stopped := r.gen != gen || r.shuttingDown || !activeState(r.status.State)
	ch := r.cancelCh
	r.mu.Unlock()
	if stopped {
		return true
	}
	if ch != nil {
		select {
		case <-ch:
			return true
		default:
		}
	}
	return false
}

// retire drops the active test's references once the loop is done. It only
// touches state this loop still owns: a superseded loop (a newer generation
// has started since) must not clear the new test's handles.
func (r *Runner) retire(gen int) {
	r.mu.Lock()
	if r.gen == gen {
		r.cur = nil
		r.cancelCh = nil
	}
	r.mu.Unlock()
}

// sliceTick handles one quiet-slice timeout. It reports whether the loop
// should return (finished, timed out, or cancelled).
func (r *Runner) sliceTick(gen int, rs *runState, idleDeadline time.Time) bool {
	if r.windDown(gen) {
		return true
	}
	rs.mu.Lock()
	motion, wallStart := rs.motion, rs.wallStart
	rs.mu.Unlock()

	now := r.now()
	if !motion {
		if !now.Before(idleDeadline) {
			r.finish(gen, StateTimeout,
				fmt.Sprintf("No mouse motion detected within %s — the test timed out. Start again and move the mouse right away.", IdleTimeout))
			return true
		}
		return false
	}
	if now.Sub(wallStart) >= TestDuration {
		r.finalize(gen, rs)
		return true
	}
	return false
}

// failRead turns a non-timeout read error into a clear terminal state.
func (r *Runner) failRead(gen int, err error) {
	if isDeviceLostErr(err) {
		r.finish(gen, StateError, "Mouse disconnected during the test — the input device went away.")
		return
	}
	r.finish(gen, StateError, fmt.Sprintf("read failed: %v", err))
}

// finalize computes the statistics and moves the test to its terminal state,
// publishing the final numbers in the same snapshot. A cancel that landed
// while the stats were computed wins: the outcome is dropped, but the
// references this loop held are still cleared.
func (r *Runner) finalize(gen int, rs *runState) {
	s := rs.col.stats()
	msg := ""
	switch {
	case s.Drops > 0:
		msg = fmt.Sprintf("Measurement unreliable — the kernel's event queue overran during the test (%d drops), so some motion reports may have been lost; keep the mouse moving briskly and continuously, and run the test again.", s.Drops)
	case !s.Reliable:
		msg = NotEnoughMotionMsg + " — keep the mouse moving briskly and continuously, and run the test again."
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gen != gen {
		return
	}
	if !activeState(r.status.State) {
		// Cancelled (or shut down) while the stats were computed: Cancel
		// owns the terminal state now, so this outcome is dropped.
		r.cur = nil
		r.cancelCh = nil
		return
	}
	// The run keeps its ID through the terminal snapshot: a later cancel
	// naming this run is then a harmless repeat, not a stale-ID error.
	runID := r.status.RunID
	r.status = Status{
		State:     StateDone,
		Device:    r.status.Device,
		RunID:     runID,
		Message:   msg,
		TypicalHz: s.TypicalHz,
		MedianMs:  s.MedianMs,
		Samples:   s.Samples,
		Graph:     s.Graph,
		Gaps:      s.Gaps,
		Drops:     s.Drops,
		Reliable:  s.Reliable,
	}
	r.cur = nil
	r.cancelCh = nil
}

// finish moves the test to a terminal state, unless this loop's generation
// has been superseded by a newer Start or Shutdown (stale loops never write
// state) or the test was cancelled while this outcome was prepared (a
// cancellation always wins over a concurrent timeout/error/complete — the
// outcome is dropped, but the references this loop held are still cleared).
func (r *Runner) finish(gen int, state, msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gen != gen {
		return
	}
	if !activeState(r.status.State) {
		r.cur = nil
		r.cancelCh = nil
		return
	}
	r.status.State = state
	r.status.Message = msg
	r.cur = nil
	r.cancelCh = nil
}
