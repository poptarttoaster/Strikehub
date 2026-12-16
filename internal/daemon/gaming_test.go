package daemon

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"strikehub/internal/hidpp"
	"strikehub/internal/store"
)

// The tests here pin the gaming-surface (ModeStatus 0x8090) and bunny-hop
// (0x80E0) paths at the daemon layer, against the socket-pair fake in
// rapidoff_test.go: apply writes the verified wire bytes and caches the
// live value, the live setters persist without retry churn, an absent
// feature is silently skipped everywhere (ErrUnsupported discipline), and
// verification buckets the surface read-back like every other field
// (review M2: a failed read is never a silent pass).

// gamingConfig fills in the rest of the software settings the apply engine
// needs so a test's assertions stay about surface/bhop only: DPI, rate and
// both buttons' analog sets are written and confirmed alongside.
func gamingConfig(d *Daemon, mutate func(sw *store.Software)) {
	d.mu.Lock()
	sw := &d.cfg.Software
	sw.DPIX, sw.DPIY = 800, 600
	sw.RateHz = 1000
	sw.AnalogL = store.AnalogSet{Actuation: 2, Rapid: 3, Haptics: 1}
	sw.AnalogR = store.AnalogSet{Actuation: 2, Rapid: 4, Haptics: 0}
	if mutate != nil {
		mutate(sw)
	}
	d.mu.Unlock()
}

// seedFakeAwayFromDefault puts the fake in a state where the desired
// surface/bhop writes must happen (Auto surface, stale DPI/rate), proving
// the apply wrote rather than skipped.
func seedFakeAwayFromDefault(fm *fakeApplyMouse) {
	fm.mu.Lock()
	fm.hwDPI = 400
	fm.rateHz = 500
	fm.surface1 = 0x00 // Auto: any configured mode differs
	fm.analog = [2][3]int{{1, 1, 0}, {1, 1, 0}}
	fm.mu.Unlock()
}

// TestApplySurfaceAndBhopWireBytes: a configured surface mode and bunny-hop
// window reach the wire with the verified encodings — ModeStatus fn1
// read-modify-write ([0x00, status1, 0x00, 0x06], mode in bits 1-2) and
// bunny-hop fn2 (ms/10 byte) — the verified write is cached for the
// snapshot, and the confirmed apply leaves no pending state.
func TestApplySurfaceAndBhopWireBytes(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	gamingConfig(d, func(sw *store.Software) {
		mode := hidpp.SurfaceOn
		sw.SurfaceMode = &mode
		v := 500
		sw.BunnyHopMs = &v
	})
	seedFakeAwayFromDefault(fm)

	warn, err := d.applyPolicyTracked()
	if err != nil || warn != "" {
		t.Fatalf("surface/bhop apply must be clean: warn=%q err=%v", warn, err)
	}

	d.mu.Lock()
	pending, why := d.pending, d.pendingWhy
	liveSurface, surfaceOK := d.liveSurface, d.surfaceOK
	d.mu.Unlock()
	if pending || why != "" {
		t.Errorf("confirmed surface/bhop apply left pending: pending=%v why=%q", pending, why)
	}
	if !surfaceOK || liveSurface != hidpp.SurfaceOn {
		t.Errorf("cache = (ok=%v, surface=%d), want (true, On)", surfaceOK, liveSurface)
	}
	// The snapshot exposes the verified mode right away, before the next
	// live poll.
	snap := d.Snapshot()
	if snap.Live == nil || snap.Live.Surface == nil || *snap.Live.Surface != hidpp.SurfaceOn {
		t.Errorf("snapshot live surface = %+v, want On", snap.Live)
	}

	fm.mu.Lock()
	writes := append([][]byte(nil), fm.surfaceWrites...)
	bhop := append([]byte(nil), fm.bhopBytes...)
	s1 := fm.surface1
	fm.mu.Unlock()

	if len(writes) != 1 {
		t.Fatalf("want exactly one ModeStatus write, got %d: % x", len(writes), writes)
	}
	// On occupies status1 bits 1-2 => 0x02; every other bit carries
	// through from the fake's Auto baseline (0x00).
	want := []byte{0x00, 0x02, 0x00, 0x06}
	if len(writes[0]) != len(want) {
		t.Errorf("ModeStatus write = % x, want % x", writes[0], want)
	} else {
		for i := range want {
			if writes[0][i] != want[i] {
				t.Errorf("ModeStatus write = % x, want % x", writes[0], want)
				break
			}
		}
	}
	if s1 != 0x02 {
		t.Errorf("device status1 = 0x%02x, want 0x02 (On)", s1)
	}
	if len(bhop) != 1 || bhop[0] != 50 {
		t.Errorf("bunny-hop wire bytes = %v, want [50] (500 ms / 10)", bhop)
	}
}

// TestApplySurfaceNilLeavesModeAlone: a config saved before the surface
// field existed (nil = never configured) must not touch the device's
// current mode — no write, no cached value. Bunny hop is volatile, so an
// explicit off (0) is still re-issued on every apply to keep wire and
// config in agreement; nil (never configured) is pinned separately by
// TestApplyBhopNilLeavesWindowAlone.
func TestApplySurfaceNilLeavesModeAlone(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	gamingConfig(d, func(sw *store.Software) {
		sw.SurfaceMode = nil
		v := 0
		sw.BunnyHopMs = &v
	})
	fm.mu.Lock()
	fm.hwDPI = 400
	fm.rateHz = 500
	fm.surface1 = 0x04 // device sits in Off; nil must leave it alone
	fm.analog = [2][3]int{{1, 1, 0}, {1, 1, 0}}
	fm.mu.Unlock()

	warn, err := d.applyPolicyTracked()
	if err != nil || warn != "" {
		t.Fatalf("nil-surface apply must be clean: warn=%q err=%v", warn, err)
	}

	fm.mu.Lock()
	writes := len(fm.surfaceWrites)
	bhop := append([]byte(nil), fm.bhopBytes...)
	s1 := fm.surface1
	fm.mu.Unlock()

	if writes != 0 {
		t.Errorf("nil SurfaceMode must not write ModeStatus, got %d writes", writes)
	}
	if s1 != 0x04 {
		t.Errorf("device status1 = 0x%02x, want untouched 0x04 (Off)", s1)
	}
	if len(bhop) != 1 || bhop[0] != 0 {
		t.Errorf("bunny-hop wire bytes = %v, want [0] (off re-issued on every apply)", bhop)
	}

	d.mu.Lock()
	surfaceOK := d.surfaceOK
	d.mu.Unlock()
	if surfaceOK {
		t.Error("nil SurfaceMode apply must not cache a surface value")
	}
}

// TestApplyBhopNilLeavesWindowAlone pins the pointer semantics of the
// bunny-hop window: a config that never set it (nil) must not write the
// device — only an explicit value (including 0 = off) is re-issued on
// apply, so an upgrade never silently turns the filter off on a device
// that has one.
func TestApplyBhopNilLeavesWindowAlone(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	gamingConfig(d, func(sw *store.Software) {
		sw.SurfaceMode = nil
		sw.BunnyHopMs = nil
	})
	seedFakeAwayFromDefault(fm)

	warn, err := d.applyPolicyTracked()
	if err != nil || warn != "" {
		t.Fatalf("nil-bhop apply must be clean: warn=%q err=%v", warn, err)
	}

	fm.mu.Lock()
	bhop := append([]byte(nil), fm.bhopBytes...)
	fm.mu.Unlock()
	if len(bhop) != 0 {
		t.Errorf("nil BunnyHopMs must not write, got wire bytes %v", bhop)
	}
}

// TestApplySurfaceUnsupportedSilent: a device without ModeStatus applies
// cleanly — the absent feature produces no warning (which would feed the
// retry engine) and is not cached as available, while bunny hop still
// applies on the same device.
func TestApplySurfaceUnsupportedSilent(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	fm.mu.Lock()
	fm.noSurface = true
	fm.mu.Unlock()
	seedFakeAwayFromDefault(fm)

	gamingConfig(d, func(sw *store.Software) {
		mode := hidpp.SurfaceOn
		sw.SurfaceMode = &mode
		v := 200
		sw.BunnyHopMs = &v
	})

	warn, err := d.applyPolicyTracked()
	if err != nil || warn != "" {
		t.Fatalf("absent surface feature must apply silently: warn=%q err=%v", warn, err)
	}

	d.mu.Lock()
	pending := d.pending
	surfaceOK := d.surfaceOK
	d.mu.Unlock()
	if pending {
		t.Error("ErrUnsupported surface must not churn the retry engine")
	}
	if surfaceOK {
		t.Error("absent surface feature must not be cached as available")
	}

	fm.mu.Lock()
	bhop := append([]byte(nil), fm.bhopBytes...)
	fm.mu.Unlock()
	if len(bhop) != 1 || bhop[0] != 20 {
		t.Errorf("bunny hop still applies on a surface-less device: %v", bhop)
	}
}

// TestSetGamingSurfacePersistsAndWrites: the live setter stores the mode,
// writes the verified RMW, caches the live value immediately, and leaves
// no pending state (the read-back inside SetGamingSurface is the
// confirmation).
func TestSetGamingSurfacePersistsAndWrites(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	// Connect-time discovery cached the feature as available.
	d.mu.Lock()
	d.surfaceOK = true
	d.mu.Unlock()

	if err := d.setGamingSurface(hidpp.SurfaceOff); err != nil {
		t.Fatalf("setGamingSurface(Off): %v", err)
	}

	d.mu.Lock()
	saved := d.cfg.Software.SurfaceMode
	pending, why := d.pending, d.pendingWhy
	liveSurface, surfaceOK := d.liveSurface, d.surfaceOK
	d.mu.Unlock()
	if saved == nil || *saved != hidpp.SurfaceOff {
		t.Errorf("stored SurfaceMode = %v, want Off", saved)
	}
	if pending || why != "" {
		t.Errorf("confirmed setter left pending: pending=%v why=%q", pending, why)
	}
	if !surfaceOK || liveSurface != hidpp.SurfaceOff {
		t.Errorf("cache = (ok=%v, surface=%d), want (true, Off)", surfaceOK, liveSurface)
	}

	fm.mu.Lock()
	writes := append([][]byte(nil), fm.surfaceWrites...)
	s1 := fm.surface1
	fm.mu.Unlock()
	if len(writes) != 1 {
		t.Fatalf("want exactly one ModeStatus write, got %d: % x", len(writes), writes)
	}
	// Off occupies status1 bits 1-2 => 0x04, carried through from the
	// fake's Auto baseline (0x00).
	if s1 != 0x04 {
		t.Errorf("device status1 = 0x%02x, want 0x04 (Off)", s1)
	}
}

// TestSetGamingSurfaceGuards: an out-of-range mode and onboard mode are
// rejected before anything is stored or sent.
func TestSetGamingSurfaceGuards(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()
	d.mu.Lock()
	d.surfaceOK = true
	d.mu.Unlock()

	if err := d.setGamingSurface(3); err == nil {
		t.Error("mode 3 must be rejected")
	}
	if err := d.setGamingSurface(-1); err == nil {
		t.Error("mode -1 must be rejected")
	}
	d.mu.Lock()
	saved := d.cfg.Software.SurfaceMode
	d.mu.Unlock()
	if saved != nil {
		t.Errorf("rejected modes must not be stored: %v", *saved)
	}
	fm.mu.Lock()
	writes := len(fm.surfaceWrites)
	fm.mu.Unlock()
	if writes != 0 {
		t.Errorf("rejected modes must not reach the wire: %d writes", writes)
	}

	// Onboard mode: the feature is host-mode only.
	d2, fm2, done2 := newApplyFakeDaemon(t)
	defer done2()
	d2.mu.Lock()
	d2.surfaceOK = true
	d2.cfg.Mode = store.ModeOnboard
	d2.mu.Unlock()
	if err := d2.setGamingSurface(hidpp.SurfaceOn); err == nil {
		t.Error("onboard mode must reject the surface setter")
	}
	d2.mu.Lock()
	saved2 := d2.cfg.Software.SurfaceMode
	d2.mu.Unlock()
	if saved2 != nil {
		t.Error("onboard-mode rejection must not store")
	}
	fm2.mu.Lock()
	writes2 := len(fm2.surfaceWrites)
	fm2.mu.Unlock()
	if writes2 != 0 {
		t.Error("onboard-mode rejection must not write")
	}
}

// TestSetGamingSurfaceNotExposedGuard mirrors setRate's ceiling guard: a
// connected device that never confirmed the feature fails clearly instead
// of persisting a setting that can never apply.
func TestSetGamingSurfaceNotExposedGuard(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()
	// Connected, but surfaceOK is false (feature never confirmed).

	err := d.setGamingSurface(hidpp.SurfaceOn)
	if err == nil || !strings.Contains(err.Error(), "not exposed") {
		t.Errorf("want a clear not-exposed error, got %v", err)
	}
	d.mu.Lock()
	saved := d.cfg.Software.SurfaceMode
	pending := d.pending
	d.mu.Unlock()
	if saved != nil {
		t.Error("not-exposed rejection must not store")
	}
	if pending {
		t.Error("not-exposed rejection must not churn pending")
	}
	fm.mu.Lock()
	writes := len(fm.surfaceWrites)
	fm.mu.Unlock()
	if writes != 0 {
		t.Error("not-exposed rejection must not write")
	}
}

// TestSetGamingSurfaceOfflineStores: offline, the setter stores the mode
// and reports success — the live write runs on the next connect.
func TestSetGamingSurfaceOfflineStores(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	d.devMu.Lock()
	d.dev = nil
	d.devMu.Unlock()
	d.mu.Lock()
	d.connected = false
	d.mu.Unlock()

	if err := d.setGamingSurface(hidpp.SurfaceOn); err != nil {
		t.Fatalf("offline setter must store for the next connect: %v", err)
	}
	d.mu.Lock()
	saved := d.cfg.Software.SurfaceMode
	d.mu.Unlock()
	if saved == nil || *saved != hidpp.SurfaceOn {
		t.Errorf("stored SurfaceMode = %v, want On", saved)
	}
	fm.mu.Lock()
	writes := len(fm.surfaceWrites)
	fm.mu.Unlock()
	if writes != 0 {
		t.Error("offline setter must not write")
	}
}

// TestSetGamingSurfaceUnsupportedNoPending: when the write fails with
// ErrUnsupported (the availability cache said yes but the feature is
// absent), the error surfaces to the caller but never feeds the retry
// engine; the desired mode stays stored for a device that exposes it.
func TestSetGamingSurfaceUnsupportedNoPending(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	fm.mu.Lock()
	fm.noSurface = true
	fm.mu.Unlock()
	d.mu.Lock()
	d.surfaceOK = true // stale/raced availability cache
	d.mu.Unlock()

	err := d.setGamingSurface(hidpp.SurfaceOn)
	if err == nil || !errors.Is(err, hidpp.ErrUnsupported) {
		t.Fatalf("want ErrUnsupported from the write, got %v", err)
	}
	d.mu.Lock()
	pending := d.pending
	saved := d.cfg.Software.SurfaceMode
	d.mu.Unlock()
	if pending {
		t.Error("ErrUnsupported must not churn pending")
	}
	if saved == nil || *saved != hidpp.SurfaceOn {
		t.Error("the desired mode stays stored for a device that exposes it later")
	}
}

// TestSetBunnyHopPersistsAndWrites: every valid window (including the
// boundaries and off) stores and writes the ms/10 wire byte, confirmed
// without pending churn.
func TestSetBunnyHopPersistsAndWrites(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	cases := []struct {
		ms   int
		wire byte
	}{
		{500, 50},
		{100, 10},   // lowest allowed
		{1000, 100}, // highest allowed
		{0, 0},      // off
	}
	for _, tc := range cases {
		if err := d.setBunnyHopMs(tc.ms); err != nil {
			t.Fatalf("setBunnyHopMs(%d): %v", tc.ms, err)
		}
		d.mu.Lock()
		saved := d.cfg.Software.BunnyHopMs
		pending := d.pending
		d.mu.Unlock()
		if saved == nil {
			t.Errorf("stored = nil, want %d", tc.ms)
		} else if *saved != tc.ms {
			t.Errorf("stored = %d, want %d", *saved, tc.ms)
		}
		if pending {
			t.Errorf("confirmed bhop write left pending (ms=%d)", tc.ms)
		}
	}

	fm.mu.Lock()
	bhop := append([]byte(nil), fm.bhopBytes...)
	fm.mu.Unlock()
	if len(bhop) != len(cases) {
		t.Fatalf("wire bytes = %v, want one per setter call", bhop)
	}
	for i, tc := range cases {
		if bhop[i] != tc.wire {
			t.Errorf("call %d (ms=%d): wire byte = %d, want %d", i, tc.ms, bhop[i], tc.wire)
		}
	}
}

// TestSetBunnyHopRejectsInvalid: values outside 0 or 100..1000 ms step 10
// are rejected before anything is stored or sent.
func TestSetBunnyHopRejectsInvalid(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	// 150 is valid (100..1000 step 10); these are not.
	for _, ms := range []int{50, 105, 999, 1050, -10} {
		if err := d.setBunnyHopMs(ms); err == nil {
			t.Errorf("%d ms must be rejected", ms)
		}
	}
	d.mu.Lock()
	saved := d.cfg.Software.BunnyHopMs
	d.mu.Unlock()
	if saved != nil {
		t.Errorf("rejected values must not be stored: %d", *saved)
	}
	fm.mu.Lock()
	writes := len(fm.bhopBytes)
	fm.mu.Unlock()
	if writes != 0 {
		t.Errorf("rejected values must not reach the wire: %d writes", writes)
	}
}

// TestSetBunnyHopOfflineStores: offline, the setter stores the window and
// reports success — the volatile write runs on the next connect.
func TestSetBunnyHopOfflineStores(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	d.devMu.Lock()
	d.dev = nil
	d.devMu.Unlock()
	d.mu.Lock()
	d.connected = false
	d.mu.Unlock()

	if err := d.setBunnyHopMs(300); err != nil {
		t.Fatalf("offline setter must store for the next connect: %v", err)
	}
	d.mu.Lock()
	saved := d.cfg.Software.BunnyHopMs
	d.mu.Unlock()
	if saved == nil {
		t.Errorf("stored = nil, want 300")
	} else if *saved != 300 {
		t.Errorf("stored = %d, want 300", *saved)
	}
	fm.mu.Lock()
	writes := len(fm.bhopBytes)
	fm.mu.Unlock()
	if writes != 0 {
		t.Error("offline setter must not write")
	}
}

// TestSetBunnyHopUnsupportedNoPending: an absent feature surfaces the
// error but never churns the retry engine; the desired window stays
// stored for a device that exposes it.
func TestSetBunnyHopUnsupportedNoPending(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	fm.mu.Lock()
	fm.noBhop = true
	fm.mu.Unlock()

	err := d.setBunnyHopMs(400)
	if err == nil || !errors.Is(err, hidpp.ErrUnsupported) {
		t.Fatalf("want ErrUnsupported from the write, got %v", err)
	}
	d.mu.Lock()
	pending := d.pending
	saved := d.cfg.Software.BunnyHopMs
	d.mu.Unlock()
	if pending {
		t.Error("ErrUnsupported must not churn pending")
	}
	if saved == nil {
		t.Error("the desired window is not stored")
	} else if *saved != 400 {
		t.Errorf("the desired window stays stored: %d", *saved)
	}
}

// TestReadStateSurface pins the connect-time read: a readable feature is
// cached (mode + availability, no warning), an absent one is neither
// cached nor warned about (ErrUnsupported is not a connect warning).
func TestReadStateSurface(t *testing.T) {
	dev, fm, done := newApplyFake(t)
	defer done()

	fm.mu.Lock()
	fm.surface1 = 0x02 // On
	fm.mu.Unlock()

	st, warns := silentDaemon(t).readState(dev)
	if !st.surfaceOK || st.surface != hidpp.SurfaceOn {
		t.Errorf("readState surface = (ok=%v, mode=%d), want (true, On)", st.surfaceOK, st.surface)
	}
	for _, w := range warns {
		if strings.Contains(w, "gaming surface") {
			t.Errorf("a readable surface must not warn: %q", w)
		}
	}

	dev2, fm2, done2 := newApplyFake(t)
	defer done2()
	fm2.mu.Lock()
	fm2.noSurface = true
	fm2.mu.Unlock()
	st2, warns2 := silentDaemon(t).readState(dev2)
	if st2.surfaceOK {
		t.Error("absent surface feature must not be marked available")
	}
	for _, w := range warns2 {
		if strings.Contains(w, "gaming surface") {
			t.Errorf("an absent surface feature must not warn at connect: %q", w)
		}
	}
}

// TestVerifySurfaceMatchConfirmed: the device reports the desired mode →
// confirmed, every bucket empty.
func TestVerifySurfaceMatchConfirmed(t *testing.T) {
	sw := matchingSoftware()
	mode := hidpp.SurfaceOn
	sw.SurfaceMode = &mode
	f := matchingFake()
	f.surface = hidpp.SurfaceOn
	v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
	if !v.confirmed() {
		t.Errorf("matching surface read-back must confirm: %+v", v)
	}
	if len(v.Mismatched)+len(v.Unreadable)+len(v.Unsupported) != 0 {
		t.Errorf("matching read-back must leave every bucket empty: %+v", v)
	}
}

// TestVerifySurfaceMismatch: the device reports a different mode than
// desired — unconfirmed, exactly one mismatch naming both modes.
func TestVerifySurfaceMismatch(t *testing.T) {
	sw := matchingSoftware()
	mode := hidpp.SurfaceOn
	sw.SurfaceMode = &mode
	f := matchingFake()
	f.surface = hidpp.SurfaceOff // device reports Off, wanted On
	v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
	if v.confirmed() {
		t.Errorf("surface mismatch must stay unconfirmed: %+v", v)
	}
	if len(v.Mismatched) != 1 || !strings.Contains(v.Mismatched[0], "gaming surface is Off, wanted On") {
		t.Errorf("want exactly one surface mismatch, got %+v", v.Mismatched)
	}
	if len(v.Unreadable) != 0 {
		t.Errorf("no field failed to read: %+v", v.Unreadable)
	}
}

// TestVerifySurfaceReadFail pins review M2 for the new field: a failed
// surface read stays unconfirmed and never invents a mismatch.
func TestVerifySurfaceReadFail(t *testing.T) {
	sw := matchingSoftware()
	mode := hidpp.SurfaceOn
	sw.SurfaceMode = &mode
	f := matchingFake()
	f.surfaceErr = errors.New("timed out")
	v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
	if v.confirmed() {
		t.Errorf("failed surface read must stay unconfirmed: %+v", v)
	}
	if len(v.Mismatched) != 0 {
		t.Errorf("failed read must not invent mismatches: %+v", v.Mismatched)
	}
	found := false
	for _, s := range v.Unreadable {
		if strings.Contains(s, "gaming surface") {
			found = true
		}
	}
	if !found {
		t.Errorf("want the failed surface read bucketed unreadable: %+v", v.Unreadable)
	}
}

// TestVerifySurfaceUnsupported: an absent feature is bucketed unsupported
// and never blocks confirmation (review M2).
func TestVerifySurfaceUnsupported(t *testing.T) {
	sw := matchingSoftware()
	mode := hidpp.SurfaceOn
	sw.SurfaceMode = &mode
	f := matchingFake()
	f.surfaceErr = fmt.Errorf("ModeStatus (0x8090) unavailable: %w", hidpp.ErrUnsupported)
	v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
	if !v.confirmed() {
		t.Errorf("unsupported surface must not block confirmation: %+v", v)
	}
	found := false
	for _, s := range v.Unsupported {
		if strings.Contains(s, "gaming surface") {
			found = true
		}
	}
	if !found {
		t.Errorf("want the absent surface bucketed unsupported: %+v", v.Unsupported)
	}
}

// TestVerifySurfaceNilNotChecked: a config that never configured the
// surface (nil) skips the check entirely — even a failing getter is not a
// problem, because there is no desired value to compare.
func TestVerifySurfaceNilNotChecked(t *testing.T) {
	sw := matchingSoftware() // SurfaceMode nil: never configured
	f := matchingFake()
	f.surfaceErr = errors.New("timed out") // would be a problem if checked
	v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
	if !v.confirmed() {
		t.Errorf("nil SurfaceMode must skip the surface check entirely: %+v", v)
	}
	if len(v.Unreadable)+len(v.Mismatched)+len(v.Unsupported) != 0 {
		t.Errorf("nil SurfaceMode must leave every bucket empty: %+v", v)
	}
}
