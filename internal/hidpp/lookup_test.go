package hidpp

import (
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The tests in this file are hermetic (review M-transient-lookup-errors): a
// socketpair stands in for the hidraw node and scripts the IRoot getFeature
// lookup for one or more feature ids — served index, busy error, or no reply
// at all — plus the few feature calls the happy paths need. Invariant under
// test: a lookup that fails transiently (timeout, device busy) must surface
// as that transient error, never dressed up as ErrUnsupported ("the device
// lacks this feature"). Only a successful lookup reporting index 0 is genuine
// absence. The classic DPI fallback may only be reached when the extended
// lookup genuinely reported absence.

// lookupFake is the test side of one socketpair acting as a programmable
// HID++ device.
type lookupFake struct {
	t *testing.T
	w *os.File

	mu          sync.Mutex
	feats       map[uint16]byte    // getFeature script: id -> index (absent when missing)
	busy        map[uint16]bool    // ids answered with device error 0x08 (busy)
	stall       map[uint16]bool    // ids answered with no reply (caller times out)
	fnResponses map[[2]byte][]byte // (idx, fn) -> response params for feature calls
	wire        []lookupCall       // every request received, in order
}

// lookupCall is one parsed request: feature index, function, parameters.
// params is the raw tail of the 20-byte HID++ long report, so it carries zero
// padding past the meaningful bytes; use paramPrefixOK to compare.
type lookupCall struct {
	idx, fn byte
	params  []byte
}

// paramPrefixOK reports whether the recorded params begin with want, ignoring
// the zero padding a long report carries past the meaningful bytes.
func paramPrefixOK(got, want []byte) bool {
	if len(got) < len(want) {
		return false
	}
	for i, b := range want {
		if got[i] != b {
			return false
		}
	}
	return true
}

// newLookupFake builds the device/fake pair but does not start serving: the
// test scripts the fake first (before any request can arrive), then calls
// start. The returned cleanup closes both ends of the socketpair.
func newLookupFake(t *testing.T) (*Device, *lookupFake, func()) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	devSide := os.NewFile(uintptr(fds[0]), "lookup-fake-dev")
	fakeSide := os.NewFile(uintptr(fds[1]), "lookup-fake-test")
	f := &lookupFake{
		t:           t,
		w:           fakeSide,
		feats:       map[uint16]byte{},
		busy:        map[uint16]bool{},
		stall:       map[uint16]bool{},
		fnResponses: map[[2]byte][]byte{},
	}
	dev := NewDevice(devSide, "/dev/fake-hidraw", 0xFF)
	return dev, f, func() {
		dev.Close()
		fakeSide.Close()
	}
}

func (f *lookupFake) start() { go f.serve() }

func (f *lookupFake) serve() {
	buf := make([]byte, 64)
	for {
		n, err := f.w.Read(buf)
		if err != nil {
			return // device side closed: the test is over
		}
		req := buf[:n]
		if len(req) < 4 || req[0] != ReportLong {
			continue
		}
		idx, fnRaw, params := req[2], req[3], req[4:]
		fn := fnRaw >> 4

		f.mu.Lock()
		f.wire = append(f.wire, lookupCall{idx: idx, fn: fn, params: append([]byte(nil), params...)})
		var reply []byte
		stall := false
		switch {
		case idx == 0x00 && fn == 0x00 && len(params) >= 2:
			// IRoot getFeature: script the answer for the requested id.
			id := uint16(params[0])<<8 | uint16(params[1])
			switch {
			case f.stall[id]:
				stall = true // no reply: the caller's read timeout fires
			case f.busy[id]:
				reply = []byte{ReportLong, 0xFF, errMarkerV20, idx, fnRaw, 0x08}
			default:
				reply = []byte{ReportLong, 0xFF, idx, fnRaw, f.feats[id], 0x00}
			}
		default:
			if r, ok := f.fnResponses[[2]byte{idx, fn}]; ok {
				reply = append([]byte{ReportLong, 0xFF, idx, fnRaw}, r...)
			}
			// Unscripted feature calls get no reply; the caller times out.
		}
		f.mu.Unlock()

		if stall {
			continue
		}
		if reply != nil {
			f.write(reply)
		}
	}
}

func (f *lookupFake) write(resp []byte) {
	if _, err := f.w.Write(resp); err != nil {
		f.t.Errorf("lookup fake write: %v", err)
	}
}

// calls returns a copy of every request the fake received, in order.
func (f *lookupFake) calls() []lookupCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]lookupCall(nil), f.wire...)
}

// lookupIDs returns the feature ids requested via IRoot getFeature, in order.
func (f *lookupFake) lookupIDs() []uint16 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []uint16
	for _, c := range f.wire {
		if c.idx == 0x00 && c.fn == 0x00 && len(c.params) >= 2 {
			ids = append(ids, uint16(c.params[0])<<8|uint16(c.params[1]))
		}
	}
	return ids
}

// awaitCalls waits (bounded) until the fake has recorded at least n requests.
// Stall-case assertions need this: with no reply to order against, the
// recording and the assertion could otherwise interleave on a loaded machine.
func (f *lookupFake) awaitCalls(n int) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		got := len(f.wire)
		f.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			return // let the caller's assertion report the shortfall
		}
		time.Sleep(time.Millisecond)
	}
}

// TestOnboardIndexTransientLookupIsNotUnsupported pins review
// M-transient-lookup-errors for OnboardProfiles (0x8100): a lookup that
// times out or answers busy must surface as that transient error — the
// daemon buckets anything but ErrUnsupported as "read failed, leave the
// setting unconfirmed" — while genuine absence (successful lookup, index 0)
// is the only case that wraps ErrUnsupported.
func TestOnboardIndexTransientLookupIsNotUnsupported(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		f.stall[FeatOnboardProfile] = true
		f.start()
		dev.Timeout = 100 * time.Millisecond

		_, err := dev.OnboardMode()
		if !errors.Is(err, ErrTimeout) {
			t.Errorf("OnboardMode after lookup timeout: want ErrTimeout, got %v", err)
		}
		if errors.Is(err, ErrUnsupported) {
			t.Errorf("transient lookup timeout must not be ErrUnsupported: %v", err)
		}
	})
	t.Run("busy", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		f.busy[FeatOnboardProfile] = true
		f.start()

		_, err := dev.OnboardMode()
		var herr *HIDPPError
		if !errors.As(err, &herr) {
			t.Fatalf("OnboardMode after busy lookup: want *HIDPPError, got %v", err)
		}
		if herr.Code != 0x08 {
			t.Errorf("busy code = %#02x, want 0x08", herr.Code)
		}
		if errors.Is(err, ErrUnsupported) {
			t.Errorf("transient busy must not be ErrUnsupported: %v", err)
		}
	})
	t.Run("genuine absence", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		// No script for 0x8100: the lookup succeeds and reports index 0.
		f.start()

		_, err := dev.OnboardMode()
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("absent feature: want ErrUnsupported, got %v", err)
		}
		if errors.Is(err, ErrTimeout) {
			t.Errorf("genuine absence must not surface as a timeout: %v", err)
		}
	})
}

// TestAnalogIndexTransientLookupIsNotUnsupported is the same contract for
// ANALOG_BUTTONS (0x1B0C), reached through AnalogCaps.
func TestAnalogIndexTransientLookupIsNotUnsupported(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		f.stall[FeatAnalogButtons] = true
		f.start()
		dev.Timeout = 100 * time.Millisecond

		_, err := dev.AnalogCaps()
		if !errors.Is(err, ErrTimeout) {
			t.Errorf("AnalogCaps after lookup timeout: want ErrTimeout, got %v", err)
		}
		if errors.Is(err, ErrUnsupported) {
			t.Errorf("transient lookup timeout must not be ErrUnsupported: %v", err)
		}
	})
	t.Run("busy", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		f.busy[FeatAnalogButtons] = true
		f.start()

		_, err := dev.AnalogCaps()
		var herr *HIDPPError
		if !errors.As(err, &herr) {
			t.Fatalf("AnalogCaps after busy lookup: want *HIDPPError, got %v", err)
		}
		if herr.Code != 0x08 {
			t.Errorf("busy code = %#02x, want 0x08", herr.Code)
		}
		if errors.Is(err, ErrUnsupported) {
			t.Errorf("transient busy must not be ErrUnsupported: %v", err)
		}
	})
	t.Run("genuine absence", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		f.start()

		_, err := dev.AnalogCaps()
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("absent feature: want ErrUnsupported, got %v", err)
		}
	})
}

// TestDPITransientLookupIsNotUnsupported pins review M-transient-lookup-errors
// for DPI feature resolution: an extended (0x2202) lookup failure propagates
// immediately — the classic fallback is NOT tried, because a failed lookup
// says nothing about whether the extended feature exists — and when the
// extended lookup genuinely reported absence, a classic (0x2201) lookup
// failure propagates too. ErrUnsupported is returned only when both lookups
// succeed and both report index 0.
func TestDPITransientLookupIsNotUnsupported(t *testing.T) {
	t.Run("extended timeout propagates, classic not tried", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		f.stall[FeatExtAdjDPI] = true
		f.start()
		dev.Timeout = 100 * time.Millisecond

		_, err := dev.DPI()
		if !errors.Is(err, ErrTimeout) {
			t.Errorf("DPI after extended-lookup timeout: want ErrTimeout, got %v", err)
		}
		if errors.Is(err, ErrUnsupported) {
			t.Errorf("transient lookup timeout must not be ErrUnsupported: %v", err)
		}

		f.awaitCalls(1)
		if ids := f.lookupIDs(); len(ids) != 1 || ids[0] != FeatExtAdjDPI {
			t.Errorf("after an extended-lookup timeout the classic fallback must not be tried: lookups = %v", ids)
		}
	})
	t.Run("extended absent, classic timeout propagates", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		// 0x2202 unscripted: the lookup succeeds and reports index 0, so the
		// classic fallback is tried — and stalls.
		f.stall[FeatAdjustableDPI] = true
		f.start()
		dev.Timeout = 100 * time.Millisecond

		_, err := dev.DPI()
		if !errors.Is(err, ErrTimeout) {
			t.Errorf("DPI after classic-lookup timeout: want ErrTimeout, got %v", err)
		}
		if errors.Is(err, ErrUnsupported) {
			t.Errorf("transient classic timeout must not be ErrUnsupported: %v", err)
		}

		f.awaitCalls(2)
		if ids := f.lookupIDs(); len(ids) != 2 || ids[0] != FeatExtAdjDPI || ids[1] != FeatAdjustableDPI {
			t.Errorf("lookup sequence = %v, want [0x2202 0x2201]", ids)
		}
	})
	t.Run("every DPI caller propagates the transient error", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		f.stall[FeatExtAdjDPI] = true
		f.start()
		dev.Timeout = 100 * time.Millisecond

		if _, err := dev.CurrentDPI(); !errors.Is(err, ErrTimeout) {
			t.Errorf("CurrentDPI: want ErrTimeout, got %v", err)
		}
		if _, _, _, err := dev.CurrentDPIXY(); !errors.Is(err, ErrTimeout) {
			t.Errorf("CurrentDPIXY: want ErrTimeout, got %v", err)
		}
		if err := dev.SetDPI(800, 800, nil); !errors.Is(err, ErrTimeout) {
			t.Errorf("SetDPI: want ErrTimeout, got %v", err)
		}
	})
	t.Run("genuine absence on both features", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		// Both lookups unscripted: both succeed and report index 0.
		f.start()

		_, err := dev.DPI()
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("both DPI features absent: want ErrUnsupported, got %v", err)
		}
		if errors.Is(err, ErrTimeout) {
			t.Errorf("genuine absence must not surface as a timeout: %v", err)
		}
	})
}

// TestDPIClassicFallbackOnGenuineAbsence pins that the classic 0x2201
// fallback is still reached — and still sends the classic wire sequence —
// when the extended lookup genuinely reported absence (index 0, no error).
func TestDPIClassicFallbackOnGenuineAbsence(t *testing.T) {
	dev, f, done := newLookupFake(t)
	defer done()
	// 0x2202 unscripted (absent); classic served at index 0x04.
	f.feats[FeatAdjustableDPI] = 0x04
	// Classic list (fn 1): one reply, data at byte 1: 100, 3200, terminator.
	f.fnResponses[[2]byte{0x04, 0x01}] = []byte{0x00, 0x00, 0x64, 0x0C, 0x80, 0x00, 0x00}
	// Classic get (fn 2): current 800, default 800.
	f.fnResponses[[2]byte{0x04, 0x02}] = []byte{0x00, 0x03, 0x20, 0x03, 0x20}
	f.start()

	info, err := dev.DPI()
	if err != nil {
		t.Fatalf("DPI on a classic-only device: %v", err)
	}
	if info.Current != 800 || info.Default != 800 {
		t.Errorf("current/default = %d/%d, want 800/800", info.Current, info.Default)
	}
	if info.Min != 100 || info.Max != 3200 {
		t.Errorf("min/max = %d/%d, want 100/3200", info.Min, info.Max)
	}
	if info.Step != 50 {
		t.Errorf("step = %d, want the 50 default", info.Step)
	}

	if ids := f.lookupIDs(); len(ids) != 2 || ids[0] != FeatExtAdjDPI || ids[1] != FeatAdjustableDPI {
		t.Errorf("lookup sequence = %v, want [0x2202 0x2201]", ids)
	}
	// The classic wire sequence must be unchanged: list fn 1, then get fn 2,
	// on the classic index, each carrying the sensor byte 0 (long reports pad
	// the tail with zeros, so compare the meaningful prefix).
	var got [][2]byte
	for _, c := range f.calls() {
		if c.idx == 0x00 {
			continue // IRoot lookups
		}
		got = append(got, [2]byte{c.idx, c.fn})
		if !paramPrefixOK(c.params, []byte{0x00}) {
			t.Errorf("classic call (idx %#02x fn %#02x) params = % x, want leading 00", c.idx, c.fn, c.params)
		}
	}
	if len(got) != 2 || got[0] != [2]byte{0x04, 0x01} || got[1] != [2]byte{0x04, 0x02} {
		t.Errorf("classic wire sequence = %v, want [(04 01) (04 02)]", got)
	}
}

// TestDPIExtendedHappyPathWire pins the extended-feature wire sequence (list
// paging fn 2, get fn 5 on the extended index; no classic lookup once the
// extended feature is found) — unchanged by the transient-error fix.
func TestDPIExtendedHappyPathWire(t *testing.T) {
	dev, f, done := newLookupFake(t)
	defer done()
	f.feats[FeatExtAdjDPI] = 0x05
	// Extended list page 0 (fn 2, params sensor/dir/page): data at byte 3:
	// 100, 3200, terminator.
	f.fnResponses[[2]byte{0x05, 0x02}] = []byte{0x00, 0x00, 0x00, 0x00, 0x64, 0x0C, 0x80, 0x00, 0x00}
	// Extended get (fn 5): current 1600, default 800.
	f.fnResponses[[2]byte{0x05, 0x05}] = []byte{0x00, 0x06, 0x40, 0x03, 0x20}
	f.start()

	info, err := dev.DPI()
	if err != nil {
		t.Fatalf("DPI on an extended device: %v", err)
	}
	if info.Current != 1600 || info.Default != 800 {
		t.Errorf("current/default = %d/%d, want 1600/800", info.Current, info.Default)
	}
	if info.Min != 100 || info.Max != 3200 {
		t.Errorf("min/max = %d/%d, want 100/3200", info.Min, info.Max)
	}

	if ids := f.lookupIDs(); len(ids) != 1 || ids[0] != FeatExtAdjDPI {
		t.Errorf("lookups = %v, want the extended lookup only", ids)
	}
	var got [][2]byte
	for _, c := range f.calls() {
		if c.idx == 0x00 {
			continue
		}
		got = append(got, [2]byte{c.idx, c.fn})
	}
	if len(got) != 2 || got[0] != [2]byte{0x05, 0x02} || got[1] != [2]byte{0x05, 0x05} {
		t.Errorf("extended wire sequence = %v, want [(05 02) (05 05)]", got)
	}
}

// TestReportRateTransientLookupIsNotUnsupported pins the same contract for
// the report-rate features (0x8061 extended, 0x8060 classic) in both the
// getter and the setter: transient lookup failures propagate as-is — the
// rate stays unconfirmed, nothing is written — and ErrUnsupported is only
// returned when both lookups succeed and report absence.
func TestReportRateTransientLookupIsNotUnsupported(t *testing.T) {
	t.Run("extended timeout propagates, classic not tried", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		f.stall[FeatExtReportRate] = true
		f.start()
		dev.Timeout = 100 * time.Millisecond

		_, _, rerr := dev.ReportRate()
		if !errors.Is(rerr, ErrTimeout) {
			t.Errorf("ReportRate: want ErrTimeout, got %v", rerr)
		}
		if errors.Is(rerr, ErrUnsupported) {
			t.Errorf("transient lookup timeout must not be ErrUnsupported: %v", rerr)
		}
		if serr := dev.SetReportRate(1000); !errors.Is(serr, ErrTimeout) {
			t.Errorf("SetReportRate: want ErrTimeout, got %v", serr)
		}

		f.awaitCalls(2) // one lookup per call above
		if ids := f.lookupIDs(); len(ids) != 2 || ids[0] != FeatExtReportRate || ids[1] != FeatExtReportRate {
			t.Errorf("lookups = %v, want the extended lookup only (classic must not be tried after a transient failure)", ids)
		}
	})
	t.Run("busy", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		f.busy[FeatExtReportRate] = true
		f.start()

		_, _, err := dev.ReportRate()
		var herr *HIDPPError
		if !errors.As(err, &herr) {
			t.Fatalf("ReportRate after busy lookup: want *HIDPPError, got %v", err)
		}
		if herr.Code != 0x08 {
			t.Errorf("busy code = %#02x, want 0x08", herr.Code)
		}
		if errors.Is(err, ErrUnsupported) {
			t.Errorf("transient busy must not be ErrUnsupported: %v", err)
		}
	})
	t.Run("extended absent, classic timeout propagates", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		// 0x8061 unscripted (absent); the classic lookup stalls.
		f.stall[FeatReportRate] = true
		f.start()
		dev.Timeout = 100 * time.Millisecond

		_, _, err := dev.ReportRate()
		if !errors.Is(err, ErrTimeout) {
			t.Errorf("ReportRate: want ErrTimeout, got %v", err)
		}
		if errors.Is(err, ErrUnsupported) {
			t.Errorf("transient classic timeout must not be ErrUnsupported: %v", err)
		}

		f.awaitCalls(2)
		if ids := f.lookupIDs(); len(ids) != 2 || ids[0] != FeatExtReportRate || ids[1] != FeatReportRate {
			t.Errorf("lookup sequence = %v, want [0x8061 0x8060]", ids)
		}
	})
	t.Run("genuine absence on both features", func(t *testing.T) {
		dev, f, done := newLookupFake(t)
		defer done()
		// Both lookups unscripted: both succeed and report index 0.
		f.start()

		if _, _, err := dev.ReportRate(); !errors.Is(err, ErrUnsupported) {
			t.Errorf("ReportRate with both features absent: want ErrUnsupported, got %v", err)
		}
		if err := dev.SetReportRate(1000); !errors.Is(err, ErrUnsupported) {
			t.Errorf("SetReportRate with both features absent: want ErrUnsupported, got %v", err)
		}
	})
}

// TestReportRateExtendedHappyPathWire pins the extended rate wire sequence
// (list fn 1, get fn 2 with the inferred connection type) — unchanged by the
// transient-error fix.
func TestReportRateExtendedHappyPathWire(t *testing.T) {
	dev, f, done := newLookupFake(t)
	defer done()
	f.feats[FeatExtReportRate] = 0x06
	// List (fn 1): mask byte 1 with bits 0 and 3 set → 125 Hz and 1000 Hz.
	f.fnResponses[[2]byte{0x06, 0x01}] = []byte{0x00, 0x09}
	// Get (fn 2): index 3 → 1000 Hz.
	f.fnResponses[[2]byte{0x06, 0x02}] = []byte{0x03}
	f.start()

	current, supported, err := dev.ReportRate()
	if err != nil {
		t.Fatalf("ReportRate: %v", err)
	}
	if current != 1000 {
		t.Errorf("current = %d Hz, want 1000", current)
	}
	if len(supported) != 2 || supported[0] != 125 || supported[1] != 1000 {
		t.Errorf("supported = %v, want [125 1000]", supported)
	}

	// Wire: lookup, list, get — the get carries the connection byte inferred
	// from the mask (no >1000 Hz bits → wired, 0). Long reports pad the tail,
	// so compare meaningful prefixes.
	calls := f.calls()
	if len(calls) != 3 {
		t.Fatalf("wire sequence = %d calls, want 3: %+v", len(calls), calls)
	}
	if calls[0].idx != 0x00 || calls[0].fn != 0x00 {
		t.Errorf("first call = (idx %#02x fn %#02x), want the IRoot lookup", calls[0].idx, calls[0].fn)
	}
	if calls[1].idx != 0x06 || calls[1].fn != 0x01 {
		t.Errorf("second call = (idx %#02x fn %#02x), want the extended list (06 01)", calls[1].idx, calls[1].fn)
	}
	if calls[2].idx != 0x06 || calls[2].fn != 0x02 || !paramPrefixOK(calls[2].params, []byte{0x00}) {
		t.Errorf("third call = %+v, want the extended get (06 02) with connection byte 0", calls[2])
	}
}

// TestDeviceNameTransientLookupIsNotUnavailable is the audit follow-up for
// DeviceName (0x0005): a failed lookup must surface as the transient error,
// not as "unavailable", which reads as genuine absence. Callers that swallow
// the error fall back to the configured name either way.
func TestDeviceNameTransientLookupIsNotUnavailable(t *testing.T) {
	dev, f, done := newLookupFake(t)
	defer done()
	f.stall[FeatDeviceName] = true
	f.start()
	dev.Timeout = 100 * time.Millisecond

	_, err := dev.DeviceName()
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("DeviceName after lookup timeout: want ErrTimeout, got %v", err)
	}
}
