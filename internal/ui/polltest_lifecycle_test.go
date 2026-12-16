package ui

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/theme"

	"strikehub/internal/api"
)

// The polling-rate lifecycle tests are hermetic (no device, no window run):
// a fake daemon over a unix socket scripts StartPollTest / CancelPollTest /
// PollTestStatus, and the real App drives them exactly as the UI does.
//
// Synchronization note: under the fyne test driver, fyne.Do closures run
// inline on the RPC goroutine that queued them (async.EnsureNotMain), so
// widget fields have no happens-before edge against the test goroutine and
// must never be read here — that would be a data race under -race. The
// tests therefore assert only through atomics (pollActive / pollStarting /
// pollGen), the fake daemon's mutex-protected request log, and gated
// responses that order the closures deliberately. The final stores in
// applyPollStatus (pollActive) and the start handler (pollStarting) are the
// synchronization points: observing them proves the whole snapshot render
// completed on its goroutine.

// fakePollDaemon is a minimal stand-in for the daemon's poll-test API. It
// logs every request (mutex-protected, safe to read from the test
// goroutine) and answers from a scriptable responder. gateResponse queues
// a gate for one call of a method; the n-th call to the method waits on
// gates[method][n-1], and calls beyond the queued gates share the last one
// (the legacy per-method behaviour, which tests with a single gate per
// method rely on). release unblocks the queued gates in call order, so a
// test can decide exactly when each RPC closure runs — even when the same
// method is called several times and the closures must not interleave.
type fakePollDaemon struct {
	mu        sync.Mutex
	calls     map[string]int
	order     []string
	bodies    map[string][]string // method → raw request bodies, in call order
	responder func(method string, n int) (result any, errMsg string)
	gates     map[string][]chan struct{} // per-call gates, in call order
	released  map[string]int             // gates released per method, FIFO
}

func (fd *fakePollDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/")
	raw, _ := io.ReadAll(r.Body)

	fd.mu.Lock()
	fd.calls[method]++
	n := fd.calls[method]
	fd.order = append(fd.order, method)
	fd.bodies[method] = append(fd.bodies[method], string(raw))
	responder := fd.responder
	var gate chan struct{}
	if q := fd.gates[method]; len(q) > 0 {
		if n-1 < len(q) {
			gate = q[n-1] // this call's own gate
		} else {
			gate = q[len(q)-1] // extra calls share the last queued gate
		}
	}
	fd.mu.Unlock()

	if gate != nil {
		<-gate // released by the test, or by cleanup so nothing hangs
	}

	var body map[string]any
	if responder == nil {
		body = map[string]any{"ok": false, "error": "unscripted method " + method}
	} else {
		result, errMsg := responder(method, n)
		if errMsg != "" {
			body = map[string]any{"ok": false, "error": errMsg}
		} else {
			body = map[string]any{"ok": true, "result": result}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// gateResponse queues a gate for the next unreleased call of method. Each
// call sees its own gate (the n-th call waits on the n-th queued gate), so
// repeated calls to one method can be released one at a time.
func (fd *fakePollDaemon) gateResponse(method string) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	fd.gates[method] = append(fd.gates[method], make(chan struct{}))
}

// release unblocks the next queued gate of method, in call order. A method
// whose gates are all released (or never queued) is a no-op, so the drain
// cleanup may release unconditionally.
func (fd *fakePollDaemon) release(method string) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	q := fd.gates[method]
	if fd.released[method] >= len(q) {
		return
	}
	close(q[fd.released[method]])
	fd.released[method]++
}

func (fd *fakePollDaemon) count(method string) int {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	return fd.calls[method]
}

// lastBody returns the most recent recorded request body for method,
// parsed as JSON. It fails the test when no request was recorded.
func (fd *fakePollDaemon) lastBody(t *testing.T, method string) map[string]any {
	t.Helper()
	fd.mu.Lock()
	defer fd.mu.Unlock()
	bodies := fd.bodies[method]
	if len(bodies) == 0 {
		t.Fatalf("no %s request was recorded", method)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(bodies[len(bodies)-1]), &m); err != nil {
		t.Fatalf("bad %s request body %q: %v", method, bodies[len(bodies)-1], err)
	}
	return m
}

func newFakePollDaemon(t *testing.T) (*fakePollDaemon, *api.Client) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "strikehub.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	fd := &fakePollDaemon{
		calls:    map[string]int{},
		bodies:   map[string][]string{},
		gates:    map[string][]chan struct{}{},
		released: map[string]int{},
	}
	srv := &http.Server{Handler: fd}
	go srv.Serve(ln)
	t.Cleanup(func() {
		// Release gated responses first so blocked handler goroutines
		// finish (and any RPC they unblock errors out quickly), then shut
		// the server down.
		fd.mu.Lock()
		for m, q := range fd.gates {
			for k := fd.released[m]; k < len(q); k++ {
				close(q[k])
			}
			fd.released[m] = len(q)
		}
		fd.mu.Unlock()
		_ = srv.Close()
	})
	return fd, api.NewClient(sock)
}

// newPollTestApp builds the full tab set over the fake daemon, following
// the hermetic pattern of haptics_test.go / minsize_test.go.
func newPollTestApp(t *testing.T, client *api.Client) *App {
	t.Helper()
	a := &App{client: client, done: make(chan struct{})}
	a.fyneApp = test.NewApp()
	a.fyneApp.Settings().SetTheme(accentTheme{})
	a.win = a.fyneApp.NewWindow("StrikeHub")
	a.win.Resize(fyne.NewSize(900, 600))
	a.tabs = container.NewAppTabs(
		container.NewTabItemWithIcon("Dashboard", theme.HomeIcon(), a.buildDashboard()),
		container.NewTabItemWithIcon("Profiles", theme.StorageIcon(), a.buildProfiles()),
		container.NewTabItemWithIcon("Buttons", theme.GridIcon(), a.buildButtons()),
		container.NewTabItemWithIcon("Gaming", theme.ComputerIcon(), a.buildGaming()),
		container.NewTabItemWithIcon("Diagnostics", theme.InfoIcon(), a.buildDiagnostics()),
		container.NewTabItemWithIcon("Settings", theme.SettingsIcon(), a.buildSettings()),
	)
	return a
}

// waitPollCond polls cond until it holds or the deadline passes. Conditions
// read only atomics and the fake daemon's mutex-protected log (see the
// synchronization note above).
func waitPollCond(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestPollTestDoubleStartRefused covers the in-flight window of a start:
// while the StartPollTest RPC is running, a second click must not double-
// start (the daemon would refuse it, but the UI must not even ask), and the
// generation must not move. Once the response lands, the per-test watcher
// takes over and retires on the terminal snapshot — the test must not end
// with the watcher still running.
func TestPollTestDoubleStartRefused(t *testing.T) {
	fd, client := newFakePollDaemon(t)
	fd.responder = func(method string, n int) (any, string) {
		switch method {
		case "StartPollTest":
			return pollTestView{State: pollStateWaiting, Device: "fake"}, ""
		case "PollTestStatus":
			return pollTestView{State: pollStateDone, Reliable: true, TypicalHz: 1000}, ""
		}
		t.Errorf("unexpected method %s", method)
		return nil, "unexpected " + method
	}
	fd.gateResponse("StartPollTest")
	a := newPollTestApp(t, client)

	a.startPollTest() // first click: the RPC is now in flight
	a.startPollTest() // second click must be refused

	waitPollCond(t, 3*time.Second, "the start request to reach the daemon", func() bool {
		return fd.count("StartPollTest") == 1
	})
	if !a.pollStarting.Load() {
		t.Error("pollStarting must be set while the start RPC is in flight")
	}
	if g := a.pollGen.Load(); g != 1 {
		t.Errorf("a refused second start must not bump the generation: got %d", g)
	}

	fd.release("StartPollTest")
	waitPollCond(t, 3*time.Second, "the waiting state to be applied", func() bool {
		return a.pollActive.Load()
	})
	waitPollCond(t, 5*time.Second, "the watcher to see the terminal state", func() bool {
		return !a.pollActive.Load()
	})
	n := fd.count("PollTestStatus")
	time.Sleep(3 * pollStatusPeriod)
	if got := fd.count("PollTestStatus"); got != n {
		t.Errorf("watcher kept polling after the terminal state: %d → %d", n, got)
	}
	if got := fd.count("StartPollTest"); got != 1 {
		t.Errorf("start RPCs: got %d, want exactly 1", got)
	}
}

// TestPollTestWatcherRetiresOnTerminal is the per-test watcher lifecycle:
// it polls while the test runs and stops for good once the snapshot turns
// terminal — no persistent loop outliving the test.
func TestPollTestWatcherRetiresOnTerminal(t *testing.T) {
	fd, client := newFakePollDaemon(t)
	fd.responder = func(method string, n int) (any, string) {
		switch method {
		case "StartPollTest":
			return pollTestView{State: pollStateWaiting, Device: "fake"}, ""
		case "PollTestStatus":
			if n == 1 {
				return pollTestView{State: pollStateRunning, RateHz: 1000, Samples: 100,
					Graph: []float64{500, 500}, ElapsedMs: 250}, ""
			}
			return pollTestView{State: pollStateDone, Reliable: true, TypicalHz: 1000,
				MedianMs: 1.0, Samples: 8000}, ""
		}
		t.Errorf("unexpected method %s", method)
		return nil, "unexpected " + method
	}
	a := newPollTestApp(t, client)

	a.startPollTest()
	waitPollCond(t, 3*time.Second, "the waiting state to be applied", func() bool {
		return a.pollActive.Load()
	})
	// The watcher polls while the test runs (running, then done)...
	waitPollCond(t, 5*time.Second, "the watcher to poll to the terminal state", func() bool {
		return fd.count("PollTestStatus") >= 2
	})
	// ...and stops once the terminal snapshot is applied.
	waitPollCond(t, 3*time.Second, "the terminal state to be applied", func() bool {
		return !a.pollActive.Load()
	})
	n := fd.count("PollTestStatus")
	time.Sleep(3 * pollStatusPeriod)
	if got := fd.count("PollTestStatus"); got != n {
		t.Errorf("watcher kept polling after the terminal state: %d → %d", n, got)
	}
	if g := a.pollGen.Load(); g != 1 {
		t.Errorf("generation: got %d, want 1", g)
	}
}

// TestPollTestCancelOnTabExit covers the tab-exit path: leaving the
// Diagnostics tab while a test runs fires the cancel, the cancelled
// snapshot deactivates the UI, and the watcher does not keep polling. The
// watcher's next status pull is gated so the cancel response lands first —
// mirroring the common case — but the assertions hold either way: whether
// the watcher retired at its tick-top check or applied the gated snapshot,
// it must stop afterwards.
func TestPollTestCancelOnTabExit(t *testing.T) {
	fd, client := newFakePollDaemon(t)
	fd.responder = func(method string, n int) (any, string) {
		switch method {
		case "StartPollTest":
			return pollTestView{State: pollStateWaiting, Device: "fake"}, ""
		case "CancelPollTest", "PollTestStatus":
			return pollTestView{State: pollStateCancelled, Message: "Test cancelled."}, ""
		}
		t.Errorf("unexpected method %s", method)
		return nil, "unexpected " + method
	}
	fd.gateResponse("PollTestStatus")
	a := newPollTestApp(t, client)

	a.startPollTest()
	waitPollCond(t, 3*time.Second, "the waiting state to be applied", func() bool {
		return a.pollActive.Load()
	})

	// Leave the Diagnostics tab (to the Dashboard, which has no side
	// effects) while the test runs.
	a.prevTab = "Diagnostics"
	a.onTabSelected(a.tabs.Items[0])

	waitPollCond(t, 3*time.Second, "the tab exit to fire the cancel", func() bool {
		return fd.count("CancelPollTest") == 1
	})
	waitPollCond(t, 3*time.Second, "the cancel response to be applied", func() bool {
		return !a.pollActive.Load()
	})
	fd.release("PollTestStatus")

	time.Sleep(3 * pollStatusPeriod)
	n := fd.count("PollTestStatus")
	time.Sleep(3 * pollStatusPeriod)
	if got := fd.count("PollTestStatus"); got != n {
		t.Errorf("watcher kept polling after cancellation: %d → %d", n, got)
	}
	if got := fd.count("CancelPollTest"); got != 1 {
		t.Errorf("cancel RPCs: got %d, want 1", got)
	}
	if a.pollActive.Load() {
		t.Error("pollActive must be clear after cancellation")
	}
}

// TestPollTestCancelWhileStarting covers the cancel landing while the
// StartPollTest RPC is still in flight (tab exit / hide-to-tray / window
// close in that window): the UI must fire the cancel even though no test is
// active yet, and the cancel must not bump the generation. The daemon-side
// honouring of cancelReq (the reserved generation) is covered by the runner
// tests in internal/polltest.
//
// Synchronization note: under the fyne test driver every fyne.Do closure
// runs inline on the RPC goroutine that queued it, so the start handler's
// error path and the cancel handler's response would each write the same
// widgets from two goroutines whose vector clocks the race detector cannot
// order through the unix-socket round-trips. The real app serialises these
// closures on fyne's main thread and has no such race; to keep the hermetic
// test deterministic the pending cancel is superseded with a newer
// generation before it is released — the exact supersession the generation
// guard exists for — so its handler discards the stale snapshot and the
// start handler is left as the only widget writer.
func TestPollTestCancelWhileStarting(t *testing.T) {
	fd, client := newFakePollDaemon(t)
	fd.responder = func(method string, n int) (any, string) {
		switch method {
		case "StartPollTest":
			// The daemon honours the in-flight cancel and hands the
			// start back unstarted.
			return nil, "polling-rate test cancelled before it started"
		case "CancelPollTest":
			// A cancel during the reservation reports the current state,
			// which is still idle.
			return pollTestView{State: pollStateIdle}, ""
		}
		t.Errorf("unexpected method %s", method)
		return nil, "unexpected " + method
	}
	fd.gateResponse("StartPollTest")
	fd.gateResponse("CancelPollTest")
	a := newPollTestApp(t, client)

	a.startPollTest()  // RPC in flight: pollStarting set, generation 1
	a.cancelPollTest() // hide-to-tray / tab exit / close all funnel here

	waitPollCond(t, 3*time.Second, "the cancel during start to fire the RPC", func() bool {
		return fd.count("CancelPollTest") == 1
	})
	if !a.pollStarting.Load() {
		t.Error("pollStarting must still be set: the start response is gated")
	}
	if g := a.pollGen.Load(); g != 1 {
		t.Errorf("a cancel must not bump the generation: got %d", g)
	}

	// Release the start; the daemon hands the test back unstarted. The
	// start handler's error path is the only widget writer in this test.
	fd.release("StartPollTest")
	waitPollCond(t, 3*time.Second, "the start error to be handled", func() bool {
		return !a.pollStarting.Load()
	})
	if a.pollActive.Load() {
		t.Error("a cancelled-before-started test must not be active")
	}

	// Supersede the still-pending cancel with a newer generation, then
	// release it: its handler's generation check must discard the stale
	// snapshot rather than repaint over the handled start error.
	a.pollGen.Add(1)
	fd.release("CancelPollTest")
	time.Sleep(50 * time.Millisecond) // let the stale cancel handler run
	if a.pollActive.Load() {
		t.Error("a superseded cancel must not reactivate the UI")
	}
	if g := a.pollGen.Load(); g != 2 {
		t.Errorf("generation after supersede: got %d, want 2", g)
	}
}

// TestPollTestCancelBeforeStartOrdering covers the out-of-order delivery
// the generation-keyed cancel intent exists for. The user cancels while
// the StartPollTest RPC is in flight, but the daemon processes the cancel
// first: nothing is reserved or active yet, so it fails. The daemon then
// processes the start, which reserves and runs a test the user already
// handed back. The start response must not reactivate the UI or spawn a
// watcher: the intent was recorded synchronously when the cancel was
// clicked (keyed to the generation), so the start handler fires a
// follow-up cancel and lets that response render the terminal state.
//
// Every response is gated so the closures run in the order the real
// daemon produces them — start response, the user's failed cancel, the
// status resync it triggers, the follow-up cancel — and each step is
// observed through an atomic (pollStarting / pollActive) or the fake
// daemon's log before the next gate opens, so no two widget-writing
// closures overlap without a happens-before edge.
func TestPollTestCancelBeforeStartOrdering(t *testing.T) {
	fd, client := newFakePollDaemon(t)
	fd.responder = func(method string, n int) (any, string) {
		switch method {
		case "StartPollTest":
			// The daemon already answered the cancel (nothing was
			// reserved), then processed the start: the test runs anyway.
			return pollTestView{State: pollStateWaiting, Device: "fake"}, ""
		case "CancelPollTest":
			if n == 1 {
				// Out of order: the start has not been reserved yet, so
				// the daemon finds nothing to cancel.
				return nil, "no active polling-rate test"
			}
			// The follow-up cancel from the start handler lands on the
			// now-active test: the daemon cancels it.
			return pollTestView{State: pollStateCancelled, Message: "Test cancelled."}, ""
		case "PollTestStatus":
			// The resync after the failed cancel is served once the
			// start has been processed: the daemon reports the test
			// active — that is the truth at that moment.
			return pollTestView{State: pollStateRunning, RateHz: 1000, Samples: 100}, ""
		}
		t.Errorf("unexpected method %s", method)
		return nil, "unexpected " + method
	}
	fd.gateResponse("StartPollTest")
	fd.gateResponse("CancelPollTest") // the user's cancel
	fd.gateResponse("CancelPollTest") // the follow-up cancel
	fd.gateResponse("PollTestStatus") // the resync
	a := newPollTestApp(t, client)

	a.startPollTest()  // gen 1: the RPC is in flight
	a.cancelPollTest() // intent recorded for gen 1; the RPC is in flight

	waitPollCond(t, 3*time.Second, "the cancel to reach the daemon", func() bool {
		return fd.count("CancelPollTest") == 1
	})
	// The intent must be recorded synchronously, before the RPC leaves —
	// that is what lets the start handler recognise the race later.
	if got := a.pollCancelGen.Load(); got != 2 {
		t.Errorf("cancel intent must be recorded synchronously: pollCancelGen = %d, want 2", got)
	}
	if !a.pollStarting.Load() {
		t.Error("pollStarting must be set while the start RPC is in flight")
	}
	if g := a.pollGen.Load(); g != 1 {
		t.Errorf("a cancel must not bump the generation: got %d", g)
	}

	// The start succeeds despite the earlier cancel. Its response must
	// take the cancel-intent branch: no reactivation, no watcher, and a
	// follow-up cancel for the test nobody is watching.
	fd.release("StartPollTest")
	waitPollCond(t, 3*time.Second, "the start response to be handled", func() bool {
		return !a.pollStarting.Load()
	})
	if a.pollActive.Load() {
		t.Error("a start superseded by a recorded cancel must not reactivate the UI")
	}
	waitPollCond(t, 3*time.Second, "the follow-up cancel to reach the daemon", func() bool {
		return fd.count("CancelPollTest") == 2
	})

	// Release the user's cancel: it fails (nothing was reserved), so its
	// error path resyncs via PollTestStatus. The follow-up cancel stays
	// gated until the resync has been applied, mirroring the daemon's
	// ordering — the terminal render comes last.
	fd.release("CancelPollTest")
	waitPollCond(t, 3*time.Second, "the failed cancel to resync", func() bool {
		return fd.count("PollTestStatus") == 1
	})
	fd.release("PollTestStatus")
	waitPollCond(t, 3*time.Second, "the resync to be applied", func() bool {
		return a.pollActive.Load()
	})
	fd.release("CancelPollTest")
	waitPollCond(t, 3*time.Second, "the follow-up cancel to be applied", func() bool {
		return !a.pollActive.Load()
	})
	if g := a.pollGen.Load(); g != 1 {
		t.Errorf("generation after the handed-back test: got %d, want 1", g)
	}

	// No watcher exists for the handed-back test: the single status
	// resync is the only poll, and nothing polls again afterwards.
	n := fd.count("PollTestStatus")
	time.Sleep(3 * pollStatusPeriod)
	if got := fd.count("PollTestStatus"); got != n {
		t.Errorf("a watcher was spawned for a cancelled test: %d → %d status polls", n, got)
	}
	if got := fd.count("StartPollTest"); got != 1 {
		t.Errorf("start RPCs: got %d, want exactly 1", got)
	}
	if got := fd.count("CancelPollTest"); got != 2 {
		t.Errorf("cancel RPCs: got %d, want exactly 2", got)
	}
}

// TestPollTestStaleStatusAfterCancel covers the stale-snapshot case: the
// watcher's status fetch is on the wire when the user cancels (tab exit /
// hide-to-tray / window close). The cancel's terminal response deactivates
// the UI first; the still-active snapshot that left before the cancel was
// processed is stale — applying it would reactivate the UI (Cancel button
// back, state line "Measuring") and keep the watcher polling a test the
// user already handed back. The watcher's guard discards it: no
// reactivation, and the watcher retires at its next tick-top check
// without fetching again.
func TestPollTestStaleStatusAfterCancel(t *testing.T) {
	fd, client := newFakePollDaemon(t)
	fd.responder = func(method string, n int) (any, string) {
		switch method {
		case "StartPollTest":
			return pollTestView{State: pollStateWaiting, Device: "fake"}, ""
		case "CancelPollTest":
			return pollTestView{State: pollStateCancelled, Message: "Test cancelled."}, ""
		case "PollTestStatus":
			// The watcher's in-flight fetch: served before the cancel
			// was processed, so the daemon still reports the test
			// active.
			return pollTestView{State: pollStateRunning, RateHz: 1000, Samples: 100}, ""
		}
		t.Errorf("unexpected method %s", method)
		return nil, "unexpected " + method
	}
	fd.gateResponse("PollTestStatus")
	a := newPollTestApp(t, client)

	a.startPollTest()
	waitPollCond(t, 3*time.Second, "the waiting state to be applied", func() bool {
		return a.pollActive.Load()
	})
	// Park the watcher's first fetch, then cancel from the tab exit
	// while it is on the wire.
	waitPollCond(t, 3*time.Second, "the watcher's fetch to reach the daemon", func() bool {
		return fd.count("PollTestStatus") == 1
	})
	a.prevTab = "Diagnostics"
	a.onTabSelected(a.tabs.Items[0])

	waitPollCond(t, 3*time.Second, "the tab exit to fire the cancel", func() bool {
		return fd.count("CancelPollTest") == 1
	})
	waitPollCond(t, 3*time.Second, "the cancel response to be applied", func() bool {
		return !a.pollActive.Load()
	})

	// Release the stale fetch: the guard must discard it — no
	// reactivation of a test the user already cancelled.
	fd.release("PollTestStatus")
	time.Sleep(50 * time.Millisecond)
	if a.pollActive.Load() {
		t.Error("a stale active snapshot must not reactivate the UI after cancellation")
	}

	// The watcher must not keep polling: its tick-top check sees the
	// cleared flag and retires; a second status fetch would mean the
	// cancelled test is still being measured.
	n := fd.count("PollTestStatus")
	time.Sleep(3 * pollStatusPeriod)
	if got := fd.count("PollTestStatus"); got != n {
		t.Errorf("watcher kept polling after cancellation: %d → %d", n, got)
	}
	if got := fd.count("CancelPollTest"); got != 1 {
		t.Errorf("cancel RPCs: got %d, want 1", got)
	}
	if g := a.pollGen.Load(); g != 1 {
		t.Errorf("generation after cancellation: got %d, want 1", g)
	}
}

// TestPollTestOldCancelCannotStopNewTest covers the generation keying of
// the cancel intent: after a cancelled test (gen 1), the user starts a new
// test (gen 2). The recorded intent belongs to gen 1 only — it must not
// hand the new test back — and the new test must run normally: activate,
// watch, and retire on the terminal snapshot. The old intent stays keyed
// to its own generation and can never stop the newer one.
func TestPollTestOldCancelCannotStopNewTest(t *testing.T) {
	fd, client := newFakePollDaemon(t)
	fd.responder = func(method string, n int) (any, string) {
		switch method {
		case "StartPollTest":
			return pollTestView{State: pollStateWaiting, Device: "fake"}, ""
		case "CancelPollTest":
			return pollTestView{State: pollStateCancelled, Message: "Test cancelled."}, ""
		case "PollTestStatus":
			if n == 1 {
				// Gen 1's in-flight watcher fetch: still active when
				// served, then discarded as stale (see the test above).
				return pollTestView{State: pollStateRunning, RateHz: 1000, Samples: 100}, ""
			}
			// Gen 2's watcher fetch: the new test completes normally.
			return pollTestView{State: pollStateDone, Reliable: true, TypicalHz: 1000,
				MedianMs: 1.0, Samples: 8000}, ""
		}
		t.Errorf("unexpected method %s", method)
		return nil, "unexpected " + method
	}
	fd.gateResponse("PollTestStatus")
	a := newPollTestApp(t, client)

	// --- gen 1: start, park the watcher's fetch, cancel on tab exit ---
	a.startPollTest()
	waitPollCond(t, 3*time.Second, "the waiting state to be applied", func() bool {
		return a.pollActive.Load()
	})
	waitPollCond(t, 3*time.Second, "the watcher's fetch to reach the daemon", func() bool {
		return fd.count("PollTestStatus") == 1
	})
	a.prevTab = "Diagnostics"
	a.onTabSelected(a.tabs.Items[0])
	waitPollCond(t, 3*time.Second, "the tab exit to fire the cancel", func() bool {
		return fd.count("CancelPollTest") == 1
	})
	waitPollCond(t, 3*time.Second, "the cancel response to be applied", func() bool {
		return !a.pollActive.Load()
	})
	// Discard the stale fetch (the watcher retires at its tick-top check).
	fd.release("PollTestStatus")
	time.Sleep(50 * time.Millisecond)

	// The intent is still keyed to gen 1 — and does not apply to gen 2.
	if !a.cancelPending(1) {
		t.Error("the recorded intent must still belong to gen 1")
	}
	if a.cancelPending(2) {
		t.Error("the gen-1 intent must not apply to gen 2")
	}

	// --- gen 2: a new test must start normally and run to completion ---
	a.startPollTest()
	waitPollCond(t, 3*time.Second, "the new test to activate", func() bool {
		return a.pollActive.Load()
	})
	if g := a.pollGen.Load(); g != 2 {
		t.Errorf("generation after the new start: got %d, want 2", g)
	}
	if a.cancelPending(2) {
		t.Error("the old cancel must not hand back the new test")
	}
	// The new test's watcher polls once, sees the terminal snapshot, and
	// retires — the old cancel stopped nothing.
	waitPollCond(t, 3*time.Second, "the new test to complete", func() bool {
		return !a.pollActive.Load()
	})
	n := fd.count("PollTestStatus")
	time.Sleep(3 * pollStatusPeriod)
	if got := fd.count("PollTestStatus"); got != n {
		t.Errorf("polling kept going after the new test completed: %d → %d", n, got)
	}
	if got := fd.count("StartPollTest"); got != 2 {
		t.Errorf("start RPCs: got %d, want 2", got)
	}
	if got := fd.count("CancelPollTest"); got != 1 {
		t.Errorf("cancel RPCs: got %d, want 1 (the old cancel must not fire again)", got)
	}
	if got := fd.count("PollTestStatus"); got != 2 {
		t.Errorf("status polls: got %d, want 2 (one stale fetch, one for the new test)", got)
	}
}
