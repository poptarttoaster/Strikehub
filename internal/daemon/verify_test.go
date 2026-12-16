package daemon

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"strikehub/internal/hidpp"
	"strikehub/internal/store"
)

// The tests in this file are hermetic (review M2): every getter's reply —
// or failure — is scripted by a fake, so the confirmation logic is
// exercisable without hardware. The invariant under test: a failed
// read-back must never be silently marked confirmed.

// fakeVerifyDevice scripts every verifyDevice getter.
type fakeVerifyDevice struct {
	mode       byte
	modeErr    error
	dpiX       int
	dpiY       int
	dpiHasY    bool
	dpiErr     error
	rate       int
	rateSup    []int
	rateErr    error
	analog     [2]hidpp.AnalogConfig
	analogErr  [2]error
	sector     int
	sectorErr  error
	surface    int
	surfaceErr error
	lod        int
	lodCap     bool
	lodErr     error
}

func (f fakeVerifyDevice) OnboardMode() (byte, error) { return f.mode, f.modeErr }
func (f fakeVerifyDevice) CurrentDPIXY() (int, int, bool, error) {
	return f.dpiX, f.dpiY, f.dpiHasY, f.dpiErr
}
func (f fakeVerifyDevice) ReportRate() (int, []int, error) { return f.rate, f.rateSup, f.rateErr }
func (f fakeVerifyDevice) AnalogConfig(b int) (hidpp.AnalogConfig, error) {
	return f.analog[b], f.analogErr[b]
}
func (f fakeVerifyDevice) CurrentProfileSector() (int, error) { return f.sector, f.sectorErr }
func (f fakeVerifyDevice) GamingSurface() (int, error)        { return f.surface, f.surfaceErr }
func (f fakeVerifyDevice) LODStatus() (bool, int, error)      { return f.lodCap, f.lod, f.lodErr }

// matchingSoftware returns the desired settings the fake below reports, so
// a fully-matching verdict is the baseline every failure test deviates from.
// Rapid-off is deliberately absent from the baseline: this firmware has no
// verified off encoding (review M6), so the rapid-off convention has its own
// dedicated test below.
func matchingSoftware() store.Software {
	return store.Software{
		DPIX:    800,
		DPIY:    600,
		RateHz:  1000,
		AnalogL: store.AnalogSet{Actuation: 2, Rapid: 3, Haptics: 1},
		AnalogR: store.AnalogSet{Actuation: 2, Rapid: 4, Haptics: 0},
	}
}

func matchingFake() fakeVerifyDevice {
	return fakeVerifyDevice{
		mode:    store.ModeSoftware,
		dpiX:    800,
		dpiY:    600,
		dpiHasY: true,
		rate:    1000,
		analog: [2]hidpp.AnalogConfig{
			0: {Actuation: 2, RapidTrigger: 3, Haptics: 1},
			1: {Actuation: 2, RapidTrigger: 4, Haptics: 0},
		},
	}
}

// TestVerifyAppliedAllMatchConfirmed: every getter matches the desired
// settings → confirmed, every bucket empty.
func TestVerifyAppliedAllMatchConfirmed(t *testing.T) {
	sw := matchingSoftware()
	v := verifyAppliedOn(matchingFake(), store.ModeSoftware, sw, 0, false, 0, nil)
	if !v.confirmed() {
		t.Errorf("matching read-back must confirm: %+v", v)
	}
	if len(v.Mismatched)+len(v.Unreadable)+len(v.Unsupported) != 0 {
		t.Errorf("matching read-back must leave every bucket empty: %+v", v)
	}
}

// TestVerifyAppliedFailedReadNotConfirmed pins review M2: every getter
// failing must NOT be confirmed — the fields are unreadable, the settings
// stay pending, and no mismatch is invented.
func TestVerifyAppliedFailedReadNotConfirmed(t *testing.T) {
	sw := matchingSoftware()
	f := matchingFake()
	f.modeErr = errors.New("timed out")
	f.dpiErr = errors.New("timed out")
	f.rateErr = errors.New("busy")
	f.analogErr = [2]error{errors.New("busy"), errors.New("busy")}
	v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
	if v.confirmed() {
		t.Errorf("failed read-backs must stay unconfirmed: %+v", v)
	}
	if len(v.Mismatched) != 0 {
		t.Errorf("failed reads must not invent mismatches: %+v", v.Mismatched)
	}
	// mode + DPI + rate + both analog buttons = 5 unreadable fields.
	if len(v.Unreadable) != 5 {
		t.Errorf("want 5 unreadable fields, got %d: %+v", len(v.Unreadable), v.Unreadable)
	}
	if v.reason() == "" || !strings.Contains(v.reason(), "read-back failed") {
		t.Errorf("pending reason must name the failed reads: %q", v.reason())
	}
}

// TestVerifyAppliedYOnlyMismatch pins review M2: X matches but Y differs —
// the protocol exposes Y, so the mismatch must be reported.
func TestVerifyAppliedYOnlyMismatch(t *testing.T) {
	sw := matchingSoftware()
	f := matchingFake()
	f.dpiY = 800 // device reports a different Y than desired (600)
	v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
	if v.confirmed() {
		t.Errorf("Y-only mismatch must stay unconfirmed: %+v", v)
	}
	if len(v.Mismatched) != 1 || !strings.Contains(v.Mismatched[0], "DPI Y is 800, wanted 600") {
		t.Errorf("want exactly one Y mismatch, got %+v", v.Mismatched)
	}
	if len(v.Unreadable) != 0 {
		t.Errorf("no field failed to read: %+v", v.Unreadable)
	}
}

// TestVerifyAppliedYNotExposed: a device without an independent Y axis must
// not be flagged for Y — the field is unsupported, and unsupported never
// blocks confirmation.
func TestVerifyAppliedYNotExposed(t *testing.T) {
	sw := matchingSoftware()
	sw.DPIY = 800 // desired Y the device cannot express
	f := matchingFake()
	f.dpiHasY = false
	f.dpiY = 0
	v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
	if !v.confirmed() {
		t.Errorf("unexposed Y must not block confirmation: %+v", v)
	}
	if len(v.Mismatched) != 0 {
		t.Errorf("unexposed Y must not be a mismatch: %+v", v.Mismatched)
	}
	found := false
	for _, s := range v.Unsupported {
		if strings.Contains(s, "DPI Y") {
			found = true
		}
	}
	if !found {
		t.Errorf("unexposed Y must be bucketed unsupported: %+v", v.Unsupported)
	}
}

// TestVerifyAppliedUnsupportedNeverBlocks: an explicitly unsupported
// feature (errors.Is ErrUnsupported) is bucketed unsupported and never
// counts as a failed confirmation (review M2).
func TestVerifyAppliedUnsupportedNeverBlocks(t *testing.T) {
	sw := matchingSoftware()
	f := matchingFake()
	unsupported := fmt.Errorf("ANALOG_BUTTONS (0x1B0C) unavailable on this device: %w", hidpp.ErrUnsupported)
	f.modeErr = unsupported
	f.analogErr = [2]error{unsupported, unsupported}
	f.rateErr = fmt.Errorf("no report-rate feature: %w", hidpp.ErrUnsupported)
	v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
	if !v.confirmed() {
		t.Errorf("unsupported features must not block confirmation: %+v", v)
	}
	if len(v.Unreadable) != 0 {
		t.Errorf("unsupported must not land in unreadable: %+v", v.Unreadable)
	}
	if len(v.Unsupported) < 4 { // mode + rate + 2 analog buttons
		t.Errorf("want the unsupported features bucketed, got %+v", v.Unsupported)
	}
}

// TestVerifyAppliedRapidOffUnsupported pins review M6: a desired rapid-off
// is never a mismatch and never blocks confirmation. This firmware has no
// verified encoding for rapid trigger Off (the level-0 write is rejected —
// hardware evidence in docs/reliability-pass.md section 6), so the field is
// bucketed unsupported whatever level the device reports: the older saved
// settings with RapidOff=true cannot churn the retry engine.
func TestVerifyAppliedRapidOffUnsupported(t *testing.T) {
	for _, level := range []int{0, 1, 5} {
		sw := matchingSoftware()
		sw.AnalogR = store.AnalogSet{Actuation: 2, RapidOff: true, Haptics: 0}
		f := matchingFake()
		f.analog[1] = hidpp.AnalogConfig{Actuation: 2, RapidTrigger: level, Haptics: 0}
		v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
		if !v.confirmed() {
			t.Errorf("rapid-off at device level %d must not block confirmation: %+v", level, v)
		}
		if len(v.Mismatched) != 0 {
			t.Errorf("rapid-off must never be a mismatch (level %d): %+v", level, v.Mismatched)
		}
		found := false
		for _, s := range v.Unsupported {
			if strings.Contains(s, "button 1 rapid-off not supported by this firmware") {
				found = true
			}
		}
		if !found {
			t.Errorf("rapid-off must be bucketed unsupported (level %d): %+v", level, v.Unsupported)
		}
	}
}

// TestVerifyAppliedMismatchBucketed: a plain value mismatch lands in
// Mismatched only — not in Unreadable — and keeps the settings unconfirmed.
func TestVerifyAppliedMismatchBucketed(t *testing.T) {
	sw := matchingSoftware()
	f := matchingFake()
	f.rate = 125
	v := verifyAppliedOn(f, store.ModeSoftware, sw, 0, false, 0, nil)
	if v.confirmed() {
		t.Errorf("rate mismatch must stay unconfirmed: %+v", v)
	}
	if len(v.Unreadable) != 0 {
		t.Errorf("a readable mismatch must not be unreadable: %+v", v.Unreadable)
	}
	found := false
	for _, s := range v.Mismatched {
		if strings.Contains(s, "report rate is 125 Hz, wanted 1000 Hz") {
			found = true
		}
	}
	if !found {
		t.Errorf("want the rate mismatch reported, got %+v", v.Mismatched)
	}
}

// TestVerifyAppliedOnboardSector: the onboard-mode sector check buckets a
// failed read as unreadable (unconfirmed) and an unsupported read as
// unsupported (confirmed).
func TestVerifyAppliedOnboardSector(t *testing.T) {
	profiles := []hidpp.Profile{{Index: 1, Sector: 3, Enabled: true}}
	sw := store.Software{}

	t.Run("unreadable", func(t *testing.T) {
		f := fakeVerifyDevice{mode: store.ModeOnboard, sectorErr: errors.New("busy")}
		v := verifyAppliedOn(f, store.ModeOnboard, sw, 1, false, 0, profiles)
		if v.confirmed() {
			t.Errorf("failed sector read must stay unconfirmed: %+v", v)
		}
		if len(v.Unreadable) != 1 || !strings.Contains(v.Unreadable[0], "active profile sector") {
			t.Errorf("want the sector read bucketed unreadable: %+v", v.Unreadable)
		}
	})
	t.Run("unsupported", func(t *testing.T) {
		// The onboard-mode getter itself unsupported (feature missing):
		// the sector still reads back the wanted value, and the missing
		// feature must not block confirmation.
		f := fakeVerifyDevice{mode: store.ModeOnboard, sector: 3,
			modeErr: fmt.Errorf("OnboardProfiles (0x8100) unavailable: %w", hidpp.ErrUnsupported)}
		v := verifyAppliedOn(f, store.ModeOnboard, sw, 1, false, 0, profiles)
		if !v.confirmed() {
			t.Errorf("unsupported mode getter must not block confirmation: %+v", v)
		}
		if len(v.Unsupported) == 0 {
			t.Errorf("unsupported mode getter must be bucketed: %+v", v.Unsupported)
		}
		if len(v.Unreadable) != 0 {
			t.Errorf("unsupported must not land in unreadable: %+v", v.Unreadable)
		}
	})
	t.Run("mismatch", func(t *testing.T) {
		f := fakeVerifyDevice{mode: store.ModeOnboard, sector: 5}
		v := verifyAppliedOn(f, store.ModeOnboard, sw, 1, false, 0, profiles)
		if v.confirmed() {
			t.Errorf("wrong active sector must stay unconfirmed: %+v", v)
		}
		found := false
		for _, s := range v.Mismatched {
			if strings.Contains(s, "active profile sector is 5, wanted 3") {
				found = true
			}
		}
		if !found {
			t.Errorf("want the sector mismatch reported, got %+v", v.Mismatched)
		}
	})
}

// fakeDPIReader scripts CurrentDPIXY for the live-setter confirmation seam.
type fakeDPIReader struct {
	x, y int
	hasY bool
	err  error
}

func (f fakeDPIReader) CurrentDPIXY() (int, int, bool, error) { return f.x, f.y, f.hasY, f.err }

// TestVerifyDPIAfterSet pins review M2 at the live setter: a failed read
// after a successful SetDPI acknowledgement leaves the change unconfirmed,
// and a Y-only mismatch is caught where the protocol exposes Y.
func TestVerifyDPIAfterSet(t *testing.T) {
	t.Run("failed read stays unconfirmed", func(t *testing.T) {
		d := silentDaemon(t)
		why := d.verifyDPIAfterSet(800, 600, fakeDPIReader{err: errors.New("hidpp: timed out")})
		if !strings.Contains(why, "acknowledged but read-back failed") {
			t.Errorf("failed read after ack must be unconfirmed, got %q", why)
		}
	})
	t.Run("match confirms", func(t *testing.T) {
		d := silentDaemon(t)
		if why := d.verifyDPIAfterSet(800, 600, fakeDPIReader{x: 800, y: 600, hasY: true}); why != "" {
			t.Errorf("matching read-back must confirm, got %q", why)
		}
		d.mu.Lock()
		live := d.liveDPI
		d.mu.Unlock()
		if live != 800 {
			t.Errorf("live cache must refresh on successful read, got %d", live)
		}
	})
	t.Run("x mismatch", func(t *testing.T) {
		d := silentDaemon(t)
		why := d.verifyDPIAfterSet(800, 600, fakeDPIReader{x: 400, y: 600, hasY: true})
		if !strings.Contains(why, "DPI read-back 400, wanted 800") {
			t.Errorf("want the X mismatch reported, got %q", why)
		}
	})
	t.Run("y-only mismatch", func(t *testing.T) {
		d := silentDaemon(t)
		why := d.verifyDPIAfterSet(800, 600, fakeDPIReader{x: 800, y: 800, hasY: true})
		if !strings.Contains(why, "DPI Y read-back 800, wanted 600") {
			t.Errorf("want the Y-only mismatch reported, got %q", why)
		}
	})
	t.Run("y not exposed is not compared", func(t *testing.T) {
		d := silentDaemon(t)
		if why := d.verifyDPIAfterSet(800, 600, fakeDPIReader{x: 800, y: 0, hasY: false}); why != "" {
			t.Errorf("unexposed Y must not be a mismatch, got %q", why)
		}
	})
}

// fakeRateReader scripts ReportRate for the live-setter confirmation seam.
type fakeRateReader struct {
	cur int
	sup []int
	err error
}

func (f fakeRateReader) ReportRate() (int, []int, error) { return f.cur, f.sup, f.err }

// TestVerifyRateAfterSet pins review M2 at the live rate setter: a failed
// read after a successful acknowledgement leaves the change unconfirmed.
func TestVerifyRateAfterSet(t *testing.T) {
	t.Run("failed read stays unconfirmed", func(t *testing.T) {
		d := silentDaemon(t)
		why := d.verifyRateAfterSet(1000, fakeRateReader{err: errors.New("busy")})
		if !strings.Contains(why, "acknowledged but read-back failed") {
			t.Errorf("failed read after ack must be unconfirmed, got %q", why)
		}
	})
	t.Run("match confirms", func(t *testing.T) {
		d := silentDaemon(t)
		sup := []int{125, 1000}
		if why := d.verifyRateAfterSet(1000, fakeRateReader{cur: 1000, sup: sup}); why != "" {
			t.Errorf("matching read-back must confirm, got %q", why)
		}
		d.mu.Lock()
		live, gotSup := d.liveRate, d.rateSupport
		d.mu.Unlock()
		if live != 1000 || len(gotSup) != 2 {
			t.Errorf("live cache must refresh on successful read, got %d %v", live, gotSup)
		}
	})
	t.Run("mismatch", func(t *testing.T) {
		d := silentDaemon(t)
		why := d.verifyRateAfterSet(1000, fakeRateReader{cur: 500, sup: []int{500}})
		if !strings.Contains(why, "report rate read-back 500 Hz, wanted 1000 Hz") {
			t.Errorf("want the rate mismatch reported, got %q", why)
		}
	})
}

// TestAnalogReadbackProblem pins review M2 at the analog setter: a failed
// read after a successful write leaves the change unconfirmed; a matching
// read confirms; a mismatch is reported.
func TestAnalogReadbackProblem(t *testing.T) {
	set := store.AnalogSet{Actuation: 2, Rapid: 3, Haptics: 1}

	t.Run("failed read stays unconfirmed", func(t *testing.T) {
		why := analogReadbackProblem(0, set, hidpp.AnalogConfig{}, false, errors.New("busy"))
		if !strings.Contains(why, "button 0 read-back failed after set") {
			t.Errorf("failed read after ack must be unconfirmed, got %q", why)
		}
	})
	t.Run("match confirms", func(t *testing.T) {
		a := hidpp.AnalogConfig{Actuation: 2, RapidTrigger: 3, Haptics: 1}
		if why := analogReadbackProblem(0, set, a, true, nil); why != "" {
			t.Errorf("matching read-back must confirm, got %q", why)
		}
	})
	t.Run("mismatch", func(t *testing.T) {
		a := hidpp.AnalogConfig{Actuation: 5, RapidTrigger: 3, Haptics: 1}
		why := analogReadbackProblem(0, set, a, true, nil)
		if !strings.Contains(why, "button 0 actuation read-back 5, wanted 2") {
			t.Errorf("want the actuation mismatch reported, got %q", why)
		}
	})
	t.Run("rapid-off not compared", func(t *testing.T) {
		// Review M6: rapid trigger Off has no verified encoding on this
		// firmware, so the read-back never compares the rapid level —
		// any device level confirms the rest of the set, and the off
		// request cannot churn the retry engine.
		off := store.AnalogSet{Actuation: 2, RapidOff: true, Haptics: 0}
		for _, level := range []int{0, 2, 5} {
			a := hidpp.AnalogConfig{Actuation: 2, RapidTrigger: level, Haptics: 0}
			if why := analogReadbackProblem(1, off, a, true, nil); why != "" {
				t.Errorf("device level %d must not block confirmation of the rest, got %q", level, why)
			}
		}
	})
}

// TestVerifyAppliedNoDevice: with no device connected the verification
// cannot read anything — the verdict must be unreadable, never confirmed
// (review M2: offline is not confirmation).
func TestVerifyAppliedNoDevice(t *testing.T) {
	d := silentDaemon(t)
	v := d.verifyApplied()
	if v.confirmed() {
		t.Errorf("offline verification must not confirm: %+v", v)
	}
	if len(v.Unreadable) == 0 {
		t.Errorf("offline verification must be unreadable: %+v", v)
	}
}
