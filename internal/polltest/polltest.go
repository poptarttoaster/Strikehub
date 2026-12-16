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
type Status struct {
	State     string    `json:"state"`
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
// concurrent use; the API server may call them from any goroutine.
type Runner struct {
	mu           sync.Mutex
	status       Status
	cur          *runState     // active test's state; nil when none
	cancelCh     chan struct{} // closed to cancel the active test; nil when none
	gen          int           // test generation; stale loops never write state
	shuttingDown bool          // Shutdown ran; loops wind down silently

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
// change — when one is already active, when no SUPERSTRIKE input node exists,
// when the node choice is ambiguous, or when the device cannot be opened
// (permission errors name the input group). On success the test is in the
// waiting state: the measurement clock starts at the first motion frame.
func (r *Runner) Start() error {
	r.mu.Lock()
	if r.status.active() {
		r.mu.Unlock()
		return errors.New("a polling-rate test is already running")
	}
	r.gen++
	gen := r.gen
	r.mu.Unlock()

	cands, err := Discover(r.sysfsRoot, r.devRoot)
	if err != nil {
		return fmt.Errorf("scan input devices: %w", err)
	}
	cand, err := SelectX2(cands)
	if err != nil {
		return err
	}
	src, err := r.openFn(cand.Path)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("cannot read %s: permission denied — add your user to the input group and log in again (see README)", cand.Path)
		}
		return fmt.Errorf("open %s: %w", cand.Path, err)
	}

	rs := &runState{cand: cand, col: newCollector()}
	// The idle deadline is pinned here, synchronously: the loop must not
	// recompute it from a clock that may already have moved.
	idleDeadline := r.now().Add(IdleTimeout)
	r.mu.Lock()
	r.cancelCh = make(chan struct{})
	r.cur = rs
	r.status = Status{State: StateWaiting, Device: cand.Describe()}
	r.mu.Unlock()

	go r.loop(src, rs, gen, idleDeadline)
	return nil
}

// Cancel stops the active test and reports it immediately (the read loop
// notices the closed channel within one slice period and closes the
// measurement handle). It is an error when no test is in flight. The state
// flip and the close happen under one lock hold, so two concurrent Cancels
// cannot double-close, and an immediate restart is not blocked by the dying
// loop.
func (r *Runner) Cancel() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.status.active() || r.cancelCh == nil {
		return errors.New("no active polling-rate test")
	}
	r.status.State = StateCancelled
	r.status.Message = "Test cancelled."
	close(r.cancelCh)
	return nil
}

// Shutdown marks the runner shut down and cancels any active test without
// complaining when none is running. The daemon calls it on its way down so
// the measurement handle is never left open: the read loop notices the flag
// within one slice period and closes the handle. Shutdown is terminal — a
// later Start's loop winds down immediately.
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
// path (defer), so the handle only exists while a test is active.
func (r *Runner) loop(src Source, rs *runState, gen int, idleDeadline time.Time) {
	defer src.Close()
	rd := &recReader{src: src}

	for {
		// Cancellation (or supersession by a newer test) wins over everything.
		if stop, cancelled := r.windDown(gen); stop {
			if cancelled {
				r.finish(gen, StateCancelled, "Test cancelled.")
			}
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
			if stop, cancelled := r.windDown(gen); stop {
				if cancelled {
					r.finish(gen, StateCancelled, "Test cancelled.")
				}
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
		if r.status.State == StateWaiting {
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

// windDown reports whether the loop must stop, and whether that is because
// the test was cancelled (as opposed to superseded by a newer Start or a
// Shutdown, neither of which must write state from the stale loop).
func (r *Runner) windDown(gen int) (stop, cancelled bool) {
	r.mu.Lock()
	stopped := r.gen != gen || r.shuttingDown
	ch := r.cancelCh
	r.mu.Unlock()
	if stopped {
		return true, false
	}
	if ch != nil {
		select {
		case <-ch:
			return true, true
		default:
		}
	}
	return false, false
}

// sliceTick handles one quiet-slice timeout. It reports whether the loop
// should return (finished, timed out, or cancelled).
func (r *Runner) sliceTick(gen int, rs *runState, idleDeadline time.Time) bool {
	if stop, cancelled := r.windDown(gen); stop {
		if cancelled {
			r.finish(gen, StateCancelled, "Test cancelled.")
		}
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
// publishing the final numbers in the same snapshot.
func (r *Runner) finalize(gen int, rs *runState) {
	s := rs.col.stats()
	msg := ""
	if !s.Reliable {
		msg = NotEnoughMotionMsg + " — keep the mouse moving and run the test again."
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gen != gen {
		return
	}
	if !activeState(r.status.State) {
		// Cancelled (or shut down) while the stats were computed: Cancel
		// owns the terminal state now, so this outcome is dropped.
		return
	}
	r.status = Status{
		State:     StateDone,
		Device:    r.status.Device,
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
// cancellation always wins over a concurrent timeout/error/complete).
func (r *Runner) finish(gen int, state, msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gen != gen {
		return
	}
	if !activeState(r.status.State) {
		return
	}
	r.status.State = state
	r.status.Message = msg
	r.cur = nil
	r.cancelCh = nil
}
