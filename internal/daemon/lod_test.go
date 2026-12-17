package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"strikehub/internal/hidpp"
	"strikehub/internal/store"
)

// The tests here pin the lift-off-distance (LOD) paths at the daemon layer,
// against the socket-pair fake in rapidoff_test.go extended with the
// extended DPI feature (0x2202 at index 8): the live setter persists the
// preference and writes the verified fn6 wire (carrying the sensor's DPI
// unchanged), the apply engine gates the write on the gaming surface (Off
// defers, Auto/On/unknown attempts), the reconnect re-applies the volatile
// setting, and verification treats the documented stale fn5 LOD byte as
// non-blocking (og.md: a getter mismatch is never a write failure; review
// M2: a failed read is never a silent pass).

// lodApplyFake builds a fake daemon whose device exposes the extended DPI +
// lift-off-distance feature (both capability bits set: independent DPI_Y and
// LOD control), seeded away from the configured state — DPI 400/300 instead
// of 800/600, LOD at Medium instead of High, rate 500 instead of 1000,
// analog at level 1 — so a test's assertions prove the writes happened
// rather than skipped. The surface starts unknown (no 0x8090 read landed),
// which is the state a fresh connect with no surface read produces.
func lodApplyFake(t *testing.T) (*Daemon, *fakeApplyMouse, func()) {
	t.Helper()
	d, fm, done := newApplyFakeDaemon(t)
	fm.mu.Lock()
	fm.extDPILOD = true
	fm.hwDPI, fm.hwDPIY = 400, 300
	fm.lodByte = hidpp.LODMedium
	fm.rateHz = 500
	fm.analog = [2][3]int{{1, 1, 0}, {1, 1, 0}}
	fm.mu.Unlock()
	return d, fm, done
}

// lodPairDevice builds a reconnect-test candidate: a socket-pair device
// serving the extended DPI + LOD wire with the wireless Superstrike identity,
// seeded away from the configured state.
func lodPairDevice(t *testing.T, path string) (*hidpp.Device, *fakeApplyMouse, func()) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	devSide := os.NewFile(uintptr(fds[0]), "lod-reconnect-dev")
	testSide := os.NewFile(uintptr(fds[1]), "lod-reconnect-test")
	fm := &fakeApplyMouse{t: t, w: testSide, extCaps: 0x03, extDPILOD: true}
	fm.mu.Lock()
	fm.hwDPI, fm.hwDPIY = 400, 300
	fm.lodByte = hidpp.LODMedium
	fm.rateHz = 500
	fm.analog = [2][3]int{{1, 1, 0}, {1, 1, 0}}
	fm.mu.Unlock()
	dev := hidpp.NewDevice(devSide, path, 0x01)
	dev.VendorID, dev.ProductID = 0x046D, 0x40BD
	dev.Name = "Logitech X2 SUPERSTRIKE"
	dev.Timeout = 10 * time.Second
	go fm.serve()
	return dev, fm, func() {
		dev.Close()
		testSide.Close()
	}
}

// diskLOD reads the persisted lift-off-distance preference straight from
// disk: (value, configured). A nil preference reports (0, false).
func diskLOD(t *testing.T) (int, bool) {
	t.Helper()
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Software.LOD == nil {
		return 0, false
	}
	return *cfg.Software.LOD, true
}

// lodWriteCount counts the fn6 records whose LOD byte equals lod. The DPI
// write rides fn6 too — carrying the saved LOD when the surface permits,
// the sensor's current byte otherwise — so the byte is what tells a
// lift-off-distance write apart from a DPI write.
func lodWriteCount(fm *fakeApplyMouse, lod byte) int {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	var n int
	for _, w := range fm.lodWrites {
		if len(w) >= 6 && w[5] == lod {
			n++
		}
	}
	return n
}

// TestSetLODPersistsAndWrites: the live setter stores the preference, writes
// the verified fn6 wire carrying the sensor's current DPI unchanged (a LOD
// change must not disturb DPI), and leaves no pending state — the fn6 ack
// plus the DPI read-back inside SetLOD is the confirmation.
func TestSetLODPersistsAndWrites(t *testing.T) {
	d, fm, done := lodApplyFake(t)
	defer done()

	if err := d.setLOD(hidpp.LODHigh); err != nil {
		t.Fatalf("setLOD(High): %v", err)
	}

	if got, ok := diskLOD(t); !ok || got != hidpp.LODHigh {
		t.Errorf("disk LOD = (%d, %v), want (%d, true)", got, ok, hidpp.LODHigh)
	}

	fm.mu.Lock()
	writes := append([][]byte(nil), fm.lodWrites...)
	lodByte, hwX, hwY := fm.lodByte, fm.hwDPI, fm.hwDPIY
	fm.mu.Unlock()

	// The fake records the padded 16-byte long-report tail (zero padding
	// past the meaningful bytes), so compare by prefix — see
	// hidpp paramPrefixOK in lookup_test.go.
	if len(writes) != 1 || len(writes[0]) < 6 {
		t.Fatalf("want exactly one 6-param fn6 write, got %d: % x", len(writes), writes)
	}
	w := writes[0]
	if w[5] != hidpp.LODHigh {
		t.Errorf("fn6 LOD byte = %d, want High", w[5])
	}
	if x, y := int(w[1])<<8|int(w[2]), int(w[3])<<8|int(w[4]); x != 400 || y != 300 {
		t.Errorf("LOD write carried DPI %d/%d, want the sensor's current 400/300", x, y)
	}
	if lodByte != hidpp.LODHigh || hwX != 400 || hwY != 300 {
		t.Errorf("device state = LOD %d, DPI %d/%d; want High, 400/300", lodByte, hwX, hwY)
	}

	d.mu.Lock()
	pending, why := d.pending, d.pendingWhy
	d.mu.Unlock()
	if pending || why != "" {
		t.Errorf("confirmed LOD write left pending: pending=%v why=%q", pending, why)
	}
}

// TestSetLODZeroRemovesPreferenceWithoutWrite: 0 is "do not set" — the
// preference is removed config-only, the device keeps its current LOD (no
// wire write), and no pending retry is created (apply skips a nil LOD).
func TestSetLODZeroRemovesPreferenceWithoutWrite(t *testing.T) {
	d, fm, done := lodApplyFake(t)
	defer done()

	if err := d.setLOD(hidpp.LODMedium); err != nil {
		t.Fatalf("setLOD(Medium): %v", err)
	}
	fm.mu.Lock()
	fm.lodWrites = fm.lodWrites[:0] // count only the clear
	fm.mu.Unlock()

	if err := d.setLOD(0); err != nil {
		t.Fatalf("setLOD(0): %v", err)
	}

	if got, ok := diskLOD(t); ok {
		t.Errorf("clear left LOD=%d on disk, want the preference removed", got)
	}
	fm.mu.Lock()
	writes := append([][]byte(nil), fm.lodWrites...)
	lodByte := fm.lodByte
	fm.mu.Unlock()
	if len(writes) != 0 {
		t.Errorf("config-only clear wrote to the wire: % x", writes)
	}
	if lodByte != hidpp.LODMedium {
		t.Errorf("device LOD = %d, want it untouched at Medium", lodByte)
	}
	d.mu.Lock()
	pending := d.pending
	d.mu.Unlock()
	if pending {
		t.Error("config-only clear left pending set")
	}
}

// TestSetLODGuards: an out-of-range level is refused before anything is
// persisted or written, and the feature is host-mode-only — onboard mode is
// refused even for the clear (the mode check precedes the preference
// removal), so a mode switch cannot silently drop the setting.
func TestSetLODGuards(t *testing.T) {
	d, fm, done := lodApplyFake(t)
	defer done()

	for _, lod := range []int{-1, 4, 99} {
		if err := d.setLOD(lod); err == nil {
			t.Errorf("setLOD(%d) must be refused", lod)
		}
	}
	if got, ok := diskLOD(t); ok {
		t.Errorf("refused LOD=%d reached disk", got)
	}

	d.mu.Lock()
	d.cfg.Mode = store.ModeOnboard
	d.mu.Unlock()
	if err := d.setLOD(hidpp.LODHigh); err == nil || !strings.Contains(err.Error(), "software mode") {
		t.Errorf("setLOD in onboard mode: %v", err)
	}
	if err := d.setLOD(0); err == nil || !strings.Contains(err.Error(), "software mode") {
		t.Errorf("setLOD(0) in onboard mode must also be refused: %v", err)
	}

	fm.mu.Lock()
	writes := append([][]byte(nil), fm.lodWrites...)
	fm.mu.Unlock()
	if len(writes) != 0 {
		t.Errorf("guard refusals reached the wire: % x", writes)
	}
}

// TestSetLODSurfaceOffDefers: with the surface confirmed Off, the setter
// still stores the preference (it is the desired state) but defers the
// write — LOD only applies with Auto or On — on the slow deferred schedule,
// and nothing reaches the wire.
func TestSetLODSurfaceOffDefers(t *testing.T) {
	d, fm, done := lodApplyFake(t)
	defer done()

	// The surface state is only trusted once 0x8090 confirmed and a read
	// landed: connected + surfaceOK + Off.
	d.mu.Lock()
	d.surfaceOK, d.liveSurface = true, hidpp.SurfaceOff
	d.mu.Unlock()

	err := d.setLOD(hidpp.LODHigh)
	var de *deferredError
	if !errors.As(err, &de) {
		t.Fatalf("surface-Off LOD set must defer, got %v", err)
	}
	if !strings.Contains(de.Error(), "lift-off distance deferred") {
		t.Errorf("deferral reason = %q", de.Error())
	}

	if got, ok := diskLOD(t); !ok || got != hidpp.LODHigh {
		t.Errorf("disk LOD = (%d, %v), want (%d, true)", got, ok, hidpp.LODHigh)
	}
	fm.mu.Lock()
	writes := append([][]byte(nil), fm.lodWrites...)
	fm.mu.Unlock()
	if len(writes) != 0 {
		t.Errorf("deferred LOD reached the wire: % x", writes)
	}

	d.mu.Lock()
	pending, why, deferred := d.pending, d.pendingWhy, d.pendingDeferred
	d.mu.Unlock()
	if !pending || !deferred || !strings.Contains(why, "lift-off distance deferred") {
		t.Errorf("deferral not recorded: pending=%v why=%q deferred=%v", pending, why, deferred)
	}
}

// TestSetLODOfflineStoresPreference: not connected — the preference is
// stored (the live setter runs on connect) and nothing else happens: no
// error, no pending.
func TestSetLODOfflineStoresPreference(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	d := silentDaemon(t)
	d.mu.Lock()
	d.cfg.Mode = store.ModeSoftware
	d.mu.Unlock()

	if err := d.setLOD(hidpp.LODMedium); err != nil {
		t.Fatalf("offline setLOD: %v", err)
	}
	if got, ok := diskLOD(t); !ok || got != hidpp.LODMedium {
		t.Errorf("disk LOD = (%d, %v), want (%d, true)", got, ok, hidpp.LODMedium)
	}
	d.mu.Lock()
	pending, why := d.pending, d.pendingWhy
	d.mu.Unlock()
	if pending || why != "" {
		t.Errorf("offline store left pending: pending=%v why=%q", pending, why)
	}
}

// TestSetLODWriteFailureRecordsPending: a refused write (device error, not
// "unsupported") keeps the preference as the desired state and records the
// failure on the normal retry schedule — not the deferred one.
func TestSetLODWriteFailureRecordsPending(t *testing.T) {
	d, fm, done := lodApplyFake(t)
	defer done()

	fm.mu.Lock()
	fm.lodErrCode = 0x08 // busy: transient, not "unsupported"
	fm.mu.Unlock()

	err := d.setLOD(hidpp.LODHigh)
	if err == nil {
		t.Fatal("refused LOD write must surface an error")
	}
	if errors.Is(err, hidpp.ErrUnsupported) {
		t.Errorf("a device-error refusal must not look unsupported: %v", err)
	}

	if got, ok := diskLOD(t); !ok || got != hidpp.LODHigh {
		t.Errorf("disk LOD = (%d, %v), want (%d, true)", got, ok, hidpp.LODHigh)
	}
	d.mu.Lock()
	pending, why, deferred := d.pending, d.pendingWhy, d.pendingDeferred
	d.mu.Unlock()
	if !pending || !strings.Contains(why, "lift-off distance") || !strings.Contains(why, "High") {
		t.Errorf("failure not recorded: pending=%v why=%q", pending, why)
	}
	if deferred {
		t.Error("hard failure kept the deferred flag: it must ride the normal schedule")
	}
	if n := lodWriteCount(fm, hidpp.LODHigh); n != 0 {
		t.Errorf("refused write reached the wire: %d records", n)
	}
}

// TestSetLODCapabilityClearSkipsSilently: the sensor's LOD capability bit
// clear — SetLOD fails with ErrUnsupported before anything is written, and
// the setter records no pending retry (an absent feature must not churn the
// retry engine). The preference is still stored: the config is the desired
// state for a device that gains the capability.
func TestSetLODCapabilityClearSkipsSilently(t *testing.T) {
	d, fm, done := lodApplyFake(t)
	defer done()

	fm.mu.Lock()
	fm.extCaps = 0x01 // DPI-Y only, no LOD bit
	fm.mu.Unlock()

	err := d.setLOD(hidpp.LODHigh)
	if !errors.Is(err, hidpp.ErrUnsupported) {
		t.Fatalf("capability-clear LOD set must report unsupported, got %v", err)
	}
	d.mu.Lock()
	pending, why := d.pending, d.pendingWhy
	d.mu.Unlock()
	if pending || why != "" {
		t.Errorf("absent feature left pending: pending=%v why=%q", pending, why)
	}
	if n := lodWriteCount(fm, hidpp.LODHigh); n != 0 {
		t.Errorf("capability-clear write reached the wire: %d records", n)
	}
	if got, ok := diskLOD(t); !ok || got != hidpp.LODHigh {
		t.Errorf("disk LOD = (%d, %v), want (%d, true)", got, ok, hidpp.LODHigh)
	}
}

// TestSetLODKeepsUnrelatedPending pins the single-field-setter discipline
// (pre-push review finding 3) for LOD: a successful setter must not start a
// fresh retry cycle — an unconfirmed setting from an earlier write keeps its
// reason and attempt budget.
func TestSetLODKeepsUnrelatedPending(t *testing.T) {
	d, _, done := lodApplyFake(t)
	defer done()

	d.mu.Lock()
	d.pending = true
	d.pendingWhy = "DPI read-back 800, wanted 1600"
	d.pendingAttempts = 2
	d.pendingNext = time.Now().Add(time.Hour) // nothing fires during the test
	d.mu.Unlock()

	if err := d.setLOD(hidpp.LODHigh); err != nil {
		t.Fatalf("setLOD(High): %v", err)
	}

	d.mu.Lock()
	pending, why, attempts := d.pending, d.pendingWhy, d.pendingAttempts
	d.mu.Unlock()
	if !pending || why != "DPI read-back 800, wanted 1600" || attempts != 2 {
		t.Errorf("successful setLOD restarted the retry cycle: pending=%v why=%q attempts=%d",
			pending, why, attempts)
	}
}

// TestSetLODFailureKeepsBudgetAndClearsDeferred pins the other half: a
// failed LOD write re-arms pending on the normal retry schedule —
// superseding any deferred state — without resetting the attempt budget
// that bounds the cycle.
func TestSetLODFailureKeepsBudgetAndClearsDeferred(t *testing.T) {
	d, fm, done := lodApplyFake(t)
	defer done()

	fm.mu.Lock()
	fm.lodErrCode = 0x08
	fm.mu.Unlock()

	d.mu.Lock()
	d.pending = true
	d.pendingWhy = "report rate 8000 Hz deferred"
	d.pendingAttempts = 3
	d.pendingDeferred = true
	d.pendingNext = time.Now().Add(deferredRetry)
	d.mu.Unlock()

	if err := d.setLOD(hidpp.LODHigh); err == nil {
		t.Fatal("refused LOD write must fail")
	}

	d.mu.Lock()
	pending, why, attempts, deferred := d.pending, d.pendingWhy, d.pendingAttempts, d.pendingDeferred
	d.mu.Unlock()
	if !pending {
		t.Error("failed setter left pending clear")
	}
	if !strings.Contains(why, "lift-off distance") {
		t.Errorf("pending reason %q does not name the failed setter", why)
	}
	if attempts != 3 {
		t.Errorf("failed setter reset the attempt budget: attempts = %d, want 3", attempts)
	}
	if deferred {
		t.Error("failed setter kept the deferred flag: a hard failure must ride the normal schedule")
	}
}

// TestApplySoftwareLOD gates the apply-engine write on the gaming surface
// and pins the deferral-merge rule: the LOD write happens with Auto/On (or
// an unknown surface), defers with Off while the rest of the settings still
// get written, never happens for a nil preference, and merges with a rate
// deferral into one reason.
func TestApplySoftwareLOD(t *testing.T) {
	for _, surface := range []int{hidpp.SurfaceAuto, hidpp.SurfaceOn} {
		t.Run(hidpp.SurfaceName(surface), func(t *testing.T) {
			d, fm, done := lodApplyFake(t)
			defer done()

			lod := hidpp.LODHigh
			gamingConfig(d, func(sw *store.Software) {
				s := surface
				sw.SurfaceMode = &s
				sw.LOD = &lod
			})

			warn, err := d.applyPolicyTracked()
			if err != nil || warn != "" {
				t.Fatalf("LOD apply must be clean: warn=%q err=%v", warn, err)
			}

			d.mu.Lock()
			pending, why := d.pending, d.pendingWhy
			liveSurface, surfaceOK := d.liveSurface, d.surfaceOK
			d.mu.Unlock()
			if pending || why != "" {
				t.Errorf("confirmed LOD apply left pending: pending=%v why=%q", pending, why)
			}
			if !surfaceOK || liveSurface != surface {
				t.Errorf("surface cache = (ok=%v, %d), want (true, %d)", surfaceOK, liveSurface, surface)
			}

			fm.mu.Lock()
			writes := append([][]byte(nil), fm.lodWrites...)
			lodByte, hwX, hwY := fm.lodByte, fm.hwDPI, fm.hwDPIY
			fm.mu.Unlock()

			// Two fn6 records carry the High byte: the DPI write rides the
			// saved LOD in the same request, and the verified SetLOD write
			// follows. Both carry the configured DPI unchanged — the LOD
			// write must not disturb it.
			var lodWrites int
			for _, w := range writes {
				if len(w) < 6 { // padded long-report tail; prefix is meaningful
					t.Errorf("fn6 record = % x, want 6-param prefix", w)
					continue
				}
				if w[5] == hidpp.LODHigh {
					lodWrites++
					if x, y := int(w[1])<<8|int(w[2]), int(w[3])<<8|int(w[4]); x != 800 || y != 600 {
						t.Errorf("LOD write carried DPI %d/%d, want the configured 800/600", x, y)
					}
				}
			}
			if lodWrites != 2 {
				t.Errorf("want the LOD-High fn6 ride plus the verified write, got %d: % x", lodWrites, writes)
			}
			if lodByte != hidpp.LODHigh || hwX != 800 || hwY != 600 {
				t.Errorf("device state = LOD %d, DPI %d/%d; want High, 800/600", lodByte, hwX, hwY)
			}
		})
	}

	t.Run("surface off defers and recovers", func(t *testing.T) {
		d, fm, done := lodApplyFake(t)
		defer done()

		lod := hidpp.LODHigh
		gamingConfig(d, func(sw *store.Software) {
			s := hidpp.SurfaceOff
			sw.SurfaceMode = &s
			sw.LOD = &lod
		})

		warn, err := d.applyPolicyTracked()
		if err != nil {
			t.Fatalf("deferral must not be a hard error: %v", err)
		}
		if !strings.Contains(warn, "lift-off distance deferred") || !strings.Contains(warn, "gaming surface is Off") {
			t.Errorf("deferred reason = %q", warn)
		}
		d.mu.Lock()
		pending, why, deferred := d.pending, d.pendingWhy, d.pendingDeferred
		d.mu.Unlock()
		if !pending || !deferred || !strings.Contains(why, "lift-off distance deferred") {
			t.Errorf("deferral not recorded: pending=%v why=%q deferred=%v", pending, why, deferred)
		}
		if lodWriteCount(fm, hidpp.LODHigh) != 0 {
			t.Error("deferred LOD reached the wire")
		}
		// The rest of the settings still get written first.
		fm.mu.Lock()
		hwX, hz := fm.hwDPI, fm.rateHz
		fm.mu.Unlock()
		if hwX != 800 || hz != 1000 {
			t.Errorf("DPI/rate = %d/%d, want the configured 800/1000 written despite the deferral", hwX, hz)
		}

		// The deferral recovers: with the surface back on Auto, the next
		// apply writes the stored preference and confirms it.
		d.mu.Lock()
		auto := hidpp.SurfaceAuto
		d.cfg.Software.SurfaceMode = &auto
		d.mu.Unlock()
		warn, err = d.applyPolicyTracked()
		if err != nil || warn != "" {
			t.Fatalf("re-apply with surface Auto must be clean: warn=%q err=%v", warn, err)
		}
		if lodWriteCount(fm, hidpp.LODHigh) != 2 {
			t.Error("surface-Auto re-apply must write the deferred LOD (the DPI ride plus the verified write)")
		}
		d.mu.Lock()
		pending = d.pending
		d.mu.Unlock()
		if pending {
			t.Error("recovered apply left pending set")
		}
	})

	t.Run("nil preference never written", func(t *testing.T) {
		d, fm, done := lodApplyFake(t)
		defer done()

		gamingConfig(d, nil) // LOD stays nil: never configured

		warn, err := d.applyPolicyTracked()
		if err != nil || warn != "" {
			t.Fatalf("apply must be clean: warn=%q err=%v", warn, err)
		}

		// The sensor starts at Medium and stays there: every fn6 record
		// (the DPI write carries the LOD byte through) keeps the current
		// value — no lift-off-distance write happened.
		fm.mu.Lock()
		writes := append([][]byte(nil), fm.lodWrites...)
		lodByte := fm.lodByte
		fm.mu.Unlock()
		if len(writes) == 0 {
			t.Fatal("expected the DPI write to ride fn6")
		}
		for _, w := range writes {
			if len(w) >= 6 && w[5] != hidpp.LODMedium {
				t.Errorf("nil-LOD apply wrote LOD byte %d, want the sensor's Medium carried through: % x", w[5], w)
			}
		}
		if lodByte != hidpp.LODMedium {
			t.Errorf("device LOD = %d, want it untouched at Medium", lodByte)
		}
	})

	t.Run("unknown surface attempts the write", func(t *testing.T) {
		d, fm, done := lodApplyFake(t)
		defer done()

		// newApplyFakeDaemon leaves the surface unknown (no 0x8090 read
		// landed): an unknown surface must attempt the write rather than
		// defer — a sensor without the LOD capability fails with
		// ErrUnsupported, which stays silent.
		d.mu.Lock()
		surfaceOK := d.surfaceOK
		d.mu.Unlock()
		if surfaceOK {
			t.Fatal("test premise: the fake daemon must start with an unknown surface")
		}

		lod := hidpp.LODHigh
		gamingConfig(d, func(sw *store.Software) { sw.LOD = &lod })

		warn, err := d.applyPolicyTracked()
		if err != nil || warn != "" {
			t.Fatalf("apply must be clean: warn=%q err=%v", warn, err)
		}
		if n := lodWriteCount(fm, hidpp.LODHigh); n != 2 {
			t.Errorf("unknown surface must attempt the LOD write (ride + verified write), got %d writes with the High byte", n)
		}
	})

	t.Run("rate and LOD deferrals merge", func(t *testing.T) {
		d, fm, done := lodApplyFake(t)
		defer done()

		lod := hidpp.LODHigh
		gamingConfig(d, func(sw *store.Software) {
			sw.RateHz = 8000 // above the fake's wired ceiling (1000 Hz)
			s := hidpp.SurfaceOff
			sw.SurfaceMode = &s
			sw.LOD = &lod
		})

		warn, err := d.applyPolicyTracked()
		if err != nil {
			t.Fatalf("deferral must not be a hard error: %v", err)
		}
		if !strings.Contains(warn, "report rate 8000 Hz deferred") ||
			!strings.Contains(warn, "lift-off distance deferred") {
			t.Errorf("both deferral reasons must be reported, got %q", warn)
		}
		if !strings.Contains(warn, "; ") {
			t.Errorf("the two deferrals must merge into one reason, got %q", warn)
		}
		if lodWriteCount(fm, hidpp.LODHigh) != 0 {
			t.Error("deferred LOD reached the wire")
		}
		fm.mu.Lock()
		hz := fm.rateHz
		fm.mu.Unlock()
		if hz != 500 {
			t.Errorf("deferred rate write reached the wire: device rate = %d Hz", hz)
		}
	})
}

// TestSetDPILodRide pins the live setter's saved-LOD ride: the fn6 DPI
// request carries the saved LOD in the same transaction when the surface
// permits; a surface known Off keeps the carry-the-sensor's-current-value
// behaviour; and an unset preference never rides.
func TestSetDPILodRide(t *testing.T) {
	t.Run("saved LOD rides the DPI write", func(t *testing.T) {
		d, fm, done := lodApplyFake(t)
		defer done()

		lod := hidpp.LODHigh
		gamingConfig(d, func(sw *store.Software) { sw.LOD = &lod })

		if err := d.setDPI(1600, 1200); err != nil {
			t.Fatalf("setDPI: %v", err)
		}

		// The surface starts unknown (no 0x8090 read landed): the ride is
		// attempted. The single fn6 write carries the saved High together
		// with the new DPI — the setter has no separate verified write.
		if n := lodWriteCount(fm, hidpp.LODHigh); n != 1 {
			t.Errorf("saved LOD must ride the DPI fn6 write, got %d writes with the High byte", n)
		}
		fm.mu.Lock()
		writes := append([][]byte(nil), fm.lodWrites...)
		lodByte, hwX, hwY := fm.lodByte, fm.hwDPI, fm.hwDPIY
		fm.mu.Unlock()
		if len(writes) != 1 {
			t.Fatalf("fn6 writes = %d, want 1: % x", len(writes), writes)
		}
		w := writes[0]
		if len(w) < 6 || w[5] != hidpp.LODHigh {
			t.Errorf("fn6 LOD byte = %d, want High riding the DPI write: % x", w[5], w)
		}
		if x, y := int(w[1])<<8|int(w[2]), int(w[3])<<8|int(w[4]); x != 1600 || y != 1200 {
			t.Errorf("fn6 carried DPI %d/%d, want the requested 1600/1200", x, y)
		}
		if lodByte != hidpp.LODHigh || hwX != 1600 || hwY != 1200 {
			t.Errorf("device state = LOD %d, DPI %d/%d; want High, 1600/1200", lodByte, hwX, hwY)
		}
	})

	t.Run("surface Off keeps the carry behaviour", func(t *testing.T) {
		d, fm, done := lodApplyFake(t)
		defer done()

		lod := hidpp.LODHigh
		gamingConfig(d, func(sw *store.Software) { sw.LOD = &lod })
		d.mu.Lock()
		d.surfaceOK, d.liveSurface = true, hidpp.SurfaceOff
		d.mu.Unlock()
		// The fake sensor starts at Medium (lodApplyFake's seed).

		if err := d.setDPI(1600, 1200); err != nil {
			t.Fatalf("setDPI: %v", err)
		}

		// A surface known Off does not ride the saved LOD: fn6 carries the
		// sensor's current byte through, unchanged.
		if n := lodWriteCount(fm, hidpp.LODHigh); n != 0 {
			t.Errorf("surface Off must not ride the saved LOD, got %d writes with the High byte", n)
		}
		fm.mu.Lock()
		writes := append([][]byte(nil), fm.lodWrites...)
		fm.mu.Unlock()
		if len(writes) != 1 || len(writes[0]) < 6 || writes[0][5] != hidpp.LODMedium {
			t.Errorf("fn6 must carry the sensor's Medium through: % x", writes)
		}
	})

	t.Run("unset LOD never rides", func(t *testing.T) {
		d, fm, done := lodApplyFake(t)
		defer done()

		gamingConfig(d, nil) // LOD stays nil: never configured
		d.mu.Lock()
		d.surfaceOK, d.liveSurface = true, hidpp.SurfaceAuto
		d.mu.Unlock()

		if err := d.setDPI(1600, 1200); err != nil {
			t.Fatalf("setDPI: %v", err)
		}

		if n := lodWriteCount(fm, hidpp.LODHigh); n != 0 {
			t.Errorf("unset LOD must not reach the wire, got %d writes with the High byte", n)
		}
		fm.mu.Lock()
		writes := append([][]byte(nil), fm.lodWrites...)
		fm.mu.Unlock()
		if len(writes) != 1 || len(writes[0]) < 6 || writes[0][5] != hidpp.LODMedium {
			t.Errorf("nil-LOD setter must carry the sensor's Medium through: % x", writes)
		}
	})
}

// TestReconnectReappliesLOD pins the volatile-setting rule for lift-off
// distance: the host-mode write has no durable storage behind it, so every
// connect re-issues the configured preference. The first connect applies
// it; a second connect — the mouse back after a power cycle, its LOD byte
// at the power-on state — must re-apply it and confirm without pending
// churn.
func TestReconnectReappliesLOD(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	d := silentDaemon(t)

	lod := hidpp.LODHigh
	d.mu.Lock()
	d.cfg.Mode = store.ModeSoftware
	sw := &d.cfg.Software
	sw.DPIX, sw.DPIY = 800, 600
	sw.RateHz = 1000
	sw.AnalogL = store.AnalogSet{Actuation: 2, Rapid: 3, Haptics: 1}
	sw.AnalogR = store.AnalogSet{Actuation: 2, Rapid: 4, Haptics: 0}
	sw.LOD = &lod
	d.mu.Unlock()

	dev1, fm1, cleanup1 := lodPairDevice(t, "/dev/hidraw-lod-a")
	defer cleanup1()
	d.discover = func() ([]*hidpp.Device, bool, error) {
		return []*hidpp.Device{dev1}, false, nil
	}
	d.connectAsync()

	d.mu.Lock()
	connected := d.connected
	pending, why := d.pending, d.pendingWhy
	d.mu.Unlock()
	if !connected {
		t.Fatal("daemon must connect to the identity-verified fake")
	}
	if pending || why != "" {
		t.Errorf("first connect left pending: pending=%v why=%q", pending, why)
	}
	if n := lodWriteCount(fm1, hidpp.LODHigh); n != 2 {
		t.Errorf("first connect must re-apply LOD High (ride + verified write), got %d writes with the High byte", n)
	}
	fm1.mu.Lock()
	lodByte := fm1.lodByte
	fm1.mu.Unlock()
	if lodByte != hidpp.LODHigh {
		t.Errorf("device LOD = %d after first connect, want High", lodByte)
	}

	// The mouse goes away and comes back: a power cycle leaves the LOD byte
	// at its power-on state (Medium here). connectAsync swaps the device
	// and re-applies the policy on its own — the stored preference must
	// reach the new connection.
	dev2, fm2, cleanup2 := lodPairDevice(t, "/dev/hidraw-lod-b")
	defer cleanup2()
	d.discover = func() ([]*hidpp.Device, bool, error) {
		return []*hidpp.Device{dev2}, false, nil
	}
	d.connectAsync()

	d.mu.Lock()
	connected = d.connected
	pending, why = d.pending, d.pendingWhy
	d.mu.Unlock()
	if !connected {
		t.Fatal("daemon must reconnect after the device swap")
	}
	if pending || why != "" {
		t.Errorf("reconnect left pending: pending=%v why=%q", pending, why)
	}
	if n := lodWriteCount(fm2, hidpp.LODHigh); n != 2 {
		t.Errorf("reconnect must re-apply LOD High (ride + verified write), got %d writes with the High byte", n)
	}
	fm2.mu.Lock()
	lodByte = fm2.lodByte
	fm2.mu.Unlock()
	if lodByte != hidpp.LODHigh {
		t.Errorf("device LOD = %d after reconnect, want High", lodByte)
	}
}

// TestVerifyAppliedLODBuckets pins the verification discipline for lift-off
// distance: the fn5 LOD byte is documented stale (og.md), so a getter
// mismatch is never a write failure — the fn6 acknowledgement plus the DPI
// read-back inside SetLOD is the write's confirmation. Capability absence
// never blocks (review M2), a failed read stays unconfirmed like every
// other field, and a nil preference is never compared at all.
func TestVerifyAppliedLODBuckets(t *testing.T) {
	t.Run("match confirms", func(t *testing.T) {
		sw := matchingSoftware()
		lod := hidpp.LODMedium
		sw.LOD = &lod
		f := matchingFake()
		f.lodCap, f.lod = true, hidpp.LODMedium
		v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
		if !v.confirmed() {
			t.Errorf("matching LOD read-back must confirm: %+v", v)
		}
		if mentionsLOD(v) {
			t.Errorf("a matching LOD must land in no problem bucket: %+v", v)
		}
	})
	t.Run("stale getter mismatch is never a failure", func(t *testing.T) {
		sw := matchingSoftware()
		lod := hidpp.LODHigh
		sw.LOD = &lod
		f := matchingFake()
		f.lodCap, f.lod = true, hidpp.LODLow // the getter reports a stale Low
		v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
		if !v.confirmed() {
			t.Errorf("stale LOD getter must not block confirmation: %+v", v)
		}
		if mentionsLOD(v) {
			t.Errorf("stale LOD mismatch must not be reported: %+v", v)
		}
	})
	t.Run("capability absent is unsupported", func(t *testing.T) {
		sw := matchingSoftware()
		lod := hidpp.LODHigh
		sw.LOD = &lod
		f := matchingFake()
		f.lodCap = false
		v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
		if !v.confirmed() {
			t.Errorf("absent capability must not block confirmation: %+v", v)
		}
		found := false
		for _, s := range v.Unsupported {
			if strings.Contains(s, "lift-off distance not exposed") {
				found = true
			}
		}
		if !found {
			t.Errorf("want the absent capability bucketed unsupported: %+v", v.Unsupported)
		}
	})
	t.Run("failed read stays unconfirmed", func(t *testing.T) {
		sw := matchingSoftware()
		lod := hidpp.LODHigh
		sw.LOD = &lod
		f := matchingFake()
		f.lodCap = true
		f.lodErr = errors.New("timed out")
		v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
		if v.confirmed() {
			t.Errorf("failed LOD read must stay unconfirmed: %+v", v)
		}
		found := false
		for _, s := range v.Unreadable {
			if strings.Contains(s, "lift-off distance read-back failed") {
				found = true
			}
		}
		if !found {
			t.Errorf("want the failed read bucketed unreadable: %+v", v.Unreadable)
		}
	})
	t.Run("nil preference is never compared", func(t *testing.T) {
		sw := matchingSoftware() // LOD nil: never configured
		f := matchingFake()
		// If the getter were consulted at all, this error would surface in
		// a bucket — it must not be.
		f.lodErr = errors.New("getter must not be consulted")
		v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
		if !v.confirmed() {
			t.Errorf("nil LOD preference must confirm everything else: %+v", v)
		}
		if len(v.Unreadable) != 0 || len(v.Mismatched) != 0 {
			t.Errorf("nil LOD preference must not be compared: %+v", v)
		}
	})
}

// mentionsLOD reports whether any problem bucket mentions lift-off distance.
func mentionsLOD(v verifyVerdict) bool {
	all := append(append([]string{}, v.Mismatched...), v.Unreadable...)
	all = append(all, v.Unsupported...)
	for _, s := range all {
		if strings.Contains(s, "lift-off") {
			return true
		}
	}
	return false
}

// TestSetLODHandlerRejectsMalformed pins the API-layer gate (review finding
// 4): a request that does not carry an explicit lod level — missing field,
// null, empty body, wrong type — is refused without touching the config,
// and an out-of-range level is refused by the setter without changing the
// stored preference. The old handler decoded lod into a plain int, so a
// missing field silently meant 0 = "do not set" and wiped the preference.
func TestSetLODHandlerRejectsMalformed(t *testing.T) {
	d, fm, done := lodApplyFake(t)
	defer done()

	// Establish a preference first: the refusals must leave it untouched.
	if err := d.setLOD(hidpp.LODMedium); err != nil {
		t.Fatalf("setLOD(Medium): %v", err)
	}
	fm.mu.Lock()
	fm.lodWrites = fm.lodWrites[:0] // count only the refusals' traffic
	fm.mu.Unlock()

	refusals := []struct {
		name   string
		params json.RawMessage
	}{
		{"missing field", json.RawMessage(`{}`)},
		{"null level", json.RawMessage(`{"lod":null}`)},
		{"empty body", nil},
		{"wrong type", json.RawMessage(`{"lod":"high"}`)},
		{"out of range high", json.RawMessage(`{"lod":4}`)},
		{"out of range negative", json.RawMessage(`{"lod":-1}`)},
	}
	for _, r := range refusals {
		t.Run(r.name, func(t *testing.T) {
			if _, err := d.Handle("SetLOD", r.params); err == nil {
				t.Fatal("malformed SetLOD request must be refused")
			}
		})
	}

	// The preference survived every refusal, in memory and on disk.
	d.mu.Lock()
	saved := d.cfg.Software.LOD
	d.mu.Unlock()
	if saved == nil || *saved != hidpp.LODMedium {
		t.Errorf("config LOD = %+v, want Medium untouched", saved)
	}
	if got, ok := diskLOD(t); !ok || got != hidpp.LODMedium {
		t.Errorf("disk LOD = (%d, %v), want (Medium, true) untouched", got, ok)
	}
	fm.mu.Lock()
	writes := append([][]byte(nil), fm.lodWrites...)
	fm.mu.Unlock()
	if len(writes) != 0 {
		t.Errorf("refused requests reached the wire: % x", writes)
	}
}

// TestSetLODHandlerAcceptsLevels pins the API layer's happy path: an
// explicit level 1..3 reaches the setter (preference stored, verified wire
// write), and 0 remains the explicit "do not set" clear — config-only, no
// mouse write, device LOD untouched.
func TestSetLODHandlerAcceptsLevels(t *testing.T) {
	t.Run("explicit level writes", func(t *testing.T) {
		d, fm, done := lodApplyFake(t)
		defer done()

		if _, err := d.Handle("SetLOD", json.RawMessage(`{"lod":3}`)); err != nil {
			t.Fatalf("SetLOD High: %v", err)
		}
		if got, ok := diskLOD(t); !ok || got != hidpp.LODHigh {
			t.Errorf("disk LOD = (%d, %v), want (High, true)", got, ok)
		}
		if n := lodWriteCount(fm, hidpp.LODHigh); n != 1 {
			t.Errorf("want one fn6 write with the High byte, got %d", n)
		}
		d.mu.Lock()
		pending, why := d.pending, d.pendingWhy
		d.mu.Unlock()
		if pending || why != "" {
			t.Errorf("confirmed handler write left pending: pending=%v why=%q", pending, why)
		}
	})

	t.Run("zero clears without a mouse write", func(t *testing.T) {
		d, fm, done := lodApplyFake(t)
		defer done()

		// Seed the preference through the handler, then clear it through
		// the handler: the clear is config-only.
		if _, err := d.Handle("SetLOD", json.RawMessage(`{"lod":2}`)); err != nil {
			t.Fatalf("SetLOD Medium: %v", err)
		}
		fm.mu.Lock()
		fm.lodWrites = fm.lodWrites[:0] // count only the clear's traffic
		fm.mu.Unlock()

		if _, err := d.Handle("SetLOD", json.RawMessage(`{"lod":0}`)); err != nil {
			t.Fatalf("SetLOD clear: %v", err)
		}
		if got, ok := diskLOD(t); ok {
			t.Errorf("clear left LOD=%d on disk, want the preference removed", got)
		}
		fm.mu.Lock()
		writes := append([][]byte(nil), fm.lodWrites...)
		lodByte := fm.lodByte
		fm.mu.Unlock()
		if len(writes) != 0 {
			t.Errorf("clear wrote to the wire: % x", writes)
		}
		if lodByte != hidpp.LODMedium {
			t.Errorf("device LOD = %d, want it untouched at Medium", lodByte)
		}
	})
}
