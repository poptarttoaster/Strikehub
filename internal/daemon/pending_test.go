package daemon

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"strikehub/internal/hidpp"
	"strikehub/internal/store"
)

func silentDaemon(t *testing.T) *Daemon {
	t.Helper()
	return New(store.DefaultConfig(), func(string, ...any) {})
}

// TestPendingDelayBounded pins the retry backoff curve: 500 ms doubling up
// to a 15 s ceiling, never unbounded (review finding 1).
func TestPendingDelayBounded(t *testing.T) {
	if d := pendingDelay(0); d != backoffBase {
		t.Errorf("pendingDelay(0) = %v, want %v", d, backoffBase)
	}
	prev := time.Duration(0)
	for i := 1; i <= 30; i++ {
		d := pendingDelay(i)
		if d > backoffMax {
			t.Fatalf("pendingDelay(%d) = %v exceeds ceiling %v", i, d, backoffMax)
		}
		if d < prev {
			t.Fatalf("pendingDelay not monotonic at %d: %v < %v", i, d, prev)
		}
		prev = d
	}
	if d := pendingDelay(30); d != backoffMax {
		t.Errorf("backoff should saturate at the ceiling, got %v", d)
	}
}

// TestPendingStateTransitions covers the desired-vs-confirmed engine:
// notePending marks the snapshot pending, the attempt ceiling pauses
// retries, and clear/reset clear the state (review findings 1 and 5).
func TestPendingStateTransitions(t *testing.T) {
	d := silentDaemon(t)
	if s := d.Snapshot(); s.Pending || s.PendingWhy != "" {
		t.Errorf("fresh daemon must not be pending: %+v", s)
	}

	d.notePending("report rate rejected")
	s := d.Snapshot()
	if !s.Pending || s.PendingWhy != "report rate rejected" {
		t.Errorf("notePending not reflected in snapshot: %+v", s)
	}
	due, why := d.pendingDue()
	if !due || why != "report rate rejected" {
		t.Errorf("first failure must schedule an immediate retry: due=%v why=%q", due, why)
	}

	// Hitting the attempt ceiling pauses automatic retries.
	d.mu.Lock()
	d.pendingAttempts = maxPendingAttempts
	d.mu.Unlock()
	if due, _ := d.pendingDue(); due {
		t.Error("retries must pause at the attempt ceiling")
	}

	d.clearPending()
	s = d.Snapshot()
	if s.Pending || s.PendingWhy != "" || s.PendingAfter != 0 {
		t.Errorf("clearPending left state behind: %+v", s)
	}

	d.notePending("x")
	d.resetPending()
	if s := d.Snapshot(); s.Pending || s.PendingAfter != 0 {
		t.Errorf("resetPending left state behind: %+v", s)
	}
}

// TestDeferredErrorType covers the deferral marker used when the desired
// polling rate exceeds what the current connection supports.
func TestDeferredErrorType(t *testing.T) {
	e := &deferredError{msg: "report rate 8000 Hz deferred"}
	var de *deferredError
	if !errors.As(error(e), &de) {
		t.Fatal("deferredError must be findable with errors.As")
	}
	if de.Error() != "report rate 8000 Hz deferred" {
		t.Errorf("unexpected message: %q", de.Error())
	}
	if errors.As(error(errors.New("plain")), &de) {
		t.Error("plain errors must not match deferredError")
	}
}

// TestDeferredScheduleArming covers the slow schedule a deferred apply
// arms (review finding 5): the deferral marks the snapshot pending with its
// reason, the re-check sits deferredRetry away instead of being due at
// once, and pendingDue flips only once that schedule has elapsed.
func TestDeferredScheduleArming(t *testing.T) {
	d := silentDaemon(t)
	d.notePendingDeferred("report rate 8000 Hz deferred")
	s := d.Snapshot()
	if !s.Pending || s.PendingWhy == "" {
		t.Errorf("deferral must mark pending with a reason: %+v", s)
	}
	d.mu.Lock()
	deferred := d.pendingDeferred
	next := d.pendingNext
	d.mu.Unlock()
	if !deferred {
		t.Error("deferral must set the deferred flag")
	}
	if until := time.Until(next); until < deferredRetry-time.Second || until > deferredRetry+time.Second {
		t.Errorf("deferred re-check must be ~%v away, got %v", deferredRetry, until)
	}
	if due, _ := d.pendingDue(); due {
		t.Error("a freshly armed deferral must not be due immediately")
	}
	// Once the schedule elapses the re-check is due with the reason.
	d.mu.Lock()
	d.pendingNext = time.Now().Add(-time.Second)
	d.mu.Unlock()
	if due, why := d.pendingDue(); !due || why == "" {
		t.Errorf("elapsed deferral must be due with its reason: due=%v why=%q", due, why)
	}
}

func TestRateInList(t *testing.T) {
	wireless := []int{125, 250, 500, 1000, 2000, 4000, 8000}
	wired := []int{125, 250, 500, 1000}
	if !rateInList(wireless, 8000) {
		t.Error("8000 must be in the wireless list")
	}
	if rateInList(wired, 8000) {
		t.Error("8000 must not be reported supported on a wired-only ceiling")
	}
	if rateInList(nil, 1000) || rateInList([]int{}, 1000) {
		t.Error("empty lists must not match")
	}
}

// TestAnalogViewRapidOff pins the round-trip fix for review finding 6: a
// device rapid-trigger level of 0 must map back to RapidOff=true so the
// checkbox reflects what the writer encoded.
func TestAnalogViewRapidOff(t *testing.T) {
	off := analogView(hidpp.AnalogConfig{Actuation: 2, RapidTrigger: 0, Haptics: 3}, true)
	if !off.RapidOff || off.Rapid != 0 || off.Actuation != 2 || off.Haptics != 3 {
		t.Errorf("level 0 must map to RapidOff: %+v", off)
	}
	on := analogView(hidpp.AnalogConfig{Actuation: 1, RapidTrigger: 3, Haptics: 0}, true)
	if on.RapidOff || on.Rapid != 3 {
		t.Errorf("non-zero level must not map to RapidOff: %+v", on)
	}
	unknown := analogView(hidpp.AnalogConfig{Actuation: 9, RapidTrigger: 9, Haptics: 9}, false)
	if unknown != (AnalogSetView{}) {
		t.Errorf("unavailable read must yield the zero view: %+v", unknown)
	}
}

// TestStrictDecode covers review finding 7 at the handler layer: params with
// trailing data are rejected instead of being silently half-parsed.
func TestStrictDecode(t *testing.T) {
	var v map[string]any
	if err := decode(nil, &v); err != nil {
		t.Errorf("nil params must decode cleanly: %v", err)
	}
	if err := decode(json.RawMessage(`{"a":1}`), &v); err != nil || v["a"] != float64(1) {
		t.Errorf("valid params: err=%v v=%v", err, v)
	}
	err := decode(json.RawMessage(`{"a":1} trailing`), &v)
	if err == nil || !strings.Contains(err.Error(), "trailing data") {
		t.Errorf("trailing data must be rejected: %v", err)
	}
	if err := decode(json.RawMessage(`{`), &v); err == nil {
		t.Error("malformed params must be rejected")
	}
}

// TestSingleFieldSetterKeepsUnrelatedPending pins pre-push review finding
// 3: the single-field live setters (rate, gaming surface, bunny hop) must
// not start a fresh retry cycle. An unconfirmed setting from an earlier
// write keeps its reason and attempt budget across a successful setter
// call — the old resetPending() wiped both, silently dropping the other
// setting's scheduled retries.
func TestSingleFieldSetterKeepsUnrelatedPending(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	// An earlier DPI change is unconfirmed and mid-retry-cycle.
	d.mu.Lock()
	d.pending = true
	d.pendingWhy = "DPI read-back 800, wanted 1600"
	d.pendingAttempts = 2
	d.pendingNext = time.Now().Add(time.Hour) // nothing fires during the test
	d.mu.Unlock()

	if err := d.setRate(1000); err != nil {
		t.Fatalf("setRate(1000): %v", err)
	}
	if got := diskRate(t); got != 1000 {
		t.Errorf("setRate did not persist: disk = %d, want 1000", got)
	}
	fm.mu.Lock()
	hz := fm.rateHz
	fm.mu.Unlock()
	if hz != 1000 {
		t.Errorf("rate write never reached the device: hardware reports %d Hz", hz)
	}

	d.mu.Lock()
	pending, why, attempts := d.pending, d.pendingWhy, d.pendingAttempts
	d.mu.Unlock()
	if !pending || why != "DPI read-back 800, wanted 1600" || attempts != 2 {
		t.Errorf("successful setRate restarted the retry cycle: pending=%v why=%q attempts=%d",
			pending, why, attempts)
	}
}

// TestSingleFieldSetterFailureKeepsBudgetAndClearsDeferred pins the other
// half of pre-push review finding 3: a failed setter write re-arms pending
// on the normal retry schedule — superseding any deferred state, so the
// slow schedule is not kept for a hard failure — without resetting the
// attempt budget that bounds the cycle.
func TestSingleFieldSetterFailureKeepsBudgetAndClearsDeferred(t *testing.T) {
	d, _, done := newApplyFakeDaemon(t)
	defer done()

	// A deferred rate check (the wired ceiling) parks the slow schedule;
	// an attempt budget is already burned from earlier retries.
	d.mu.Lock()
	d.pending = true
	d.pendingWhy = "report rate 8000 Hz deferred"
	d.pendingAttempts = 2
	d.pendingDeferred = true
	d.pendingNext = time.Now().Add(deferredRetry)
	d.mu.Unlock()

	// The fake exposes only the classic rate feature, where 8000 Hz does
	// not exist: the write fails and the setter records the failure.
	if err := d.setRate(8000); err == nil {
		t.Fatal("setRate(8000) against a classic-only fake must fail")
	}

	d.mu.Lock()
	pending, why, attempts, deferred := d.pending, d.pendingWhy, d.pendingAttempts, d.pendingDeferred
	d.mu.Unlock()
	if !pending {
		t.Error("failed setter left pending clear")
	}
	if !strings.Contains(why, "8000") {
		t.Errorf("pending reason %q does not name the failed setter's value", why)
	}
	if attempts != 2 {
		t.Errorf("failed setter reset the attempt budget: attempts = %d, want 2", attempts)
	}
	if deferred {
		t.Error("failed setter kept the deferred flag: a hard failure must ride the normal schedule")
	}
}
