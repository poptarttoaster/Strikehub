package hidpp

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The tests in this file are hermetic: a socket pair stands in for the hidraw
// node and scripts the wire protocol the lift-off-distance paths use (og.md).
// Invariants under test: the LOD write rides 0x2202 fn6 with the sensor's
// current DPI carried through unchanged; the fn5 getter's LOD byte is stale,
// so a read-back that fails after the ack is "applied" and a getter mismatch
// is never a write failure; and the onboard write touches only record 1's LOD
// byte plus the recomputed CRC — every layout or stage-mapping ambiguity is
// refused with the exact missing evidence and zero writes.

// lodFake is the test side of one socket pair acting as a programmable
// HID++ device for the LOD tests: IRoot feature lookup, the fn1 sensor
// capabilities byte (capsByte), a scripted fn5 current-DPI queue and an fn6
// set recorder. fn5Queue semantics: the front entry is consumed while the
// queue holds more than one entry (the last entry is sticky); a nil entry (or
// an empty queue) answers fn5 with a device error.
type lodFake struct {
	t *testing.T
	w *os.File

	mu    sync.Mutex
	feats map[uint16]byte // getFeature script: id -> index (absent when missing)
	busy  map[uint16]bool // ids answered with device error 0x08 (busy)
	stall map[uint16]bool // ids answered with no reply (caller times out)

	capsByte byte     // fn1 sensor-caps reply: params [0x00, 0x00, capsByte]
	fn5Queue [][]byte // scripted fn5 replies; nil entry = device error
	fn6Err   bool     // fn6 answered with device error 0x03

	wire []lookupCall // every request received, in order
}

// newLodFake builds the device/fake pair but does not start serving: the
// test scripts the fake first, then calls start. The returned cleanup closes
// both ends of the socketpair.
func newLodFake(t *testing.T) (*Device, *lodFake, func()) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	devSide := os.NewFile(uintptr(fds[0]), "lod-fake-dev")
	fakeSide := os.NewFile(uintptr(fds[1]), "lod-fake-test")
	f := &lodFake{
		t:        t,
		w:        fakeSide,
		feats:    map[uint16]byte{},
		busy:     map[uint16]bool{},
		stall:    map[uint16]bool{},
		capsByte: 0x03, // dpiY + LOD control (Superstrike)
	}
	dev := NewDevice(devSide, "/dev/fake-hidraw", 0xFF)
	return dev, f, func() {
		dev.Close()
		fakeSide.Close()
	}
}

func (f *lodFake) start() { go f.serve() }

func (f *lodFake) serve() {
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
		case fn == 0x01:
			// Sensor capabilities: sensorCaps reads bit 0 (DPI_Y) and bit 1
			// (LOD) of the third parameter byte.
			reply = []byte{ReportLong, 0xFF, idx, fnRaw, 0x00, 0x00, f.capsByte}
		case fn == 0x05:
			if len(f.fn5Queue) == 0 {
				// Unscripted: answer with a device error so the caller fails.
				reply = []byte{ReportLong, 0xFF, errMarkerV20, idx, fnRaw, 0x03}
			} else {
				r := f.fn5Queue[0]
				if len(f.fn5Queue) > 1 {
					f.fn5Queue = f.fn5Queue[1:] // consume; last entry is sticky
				}
				if r == nil {
					reply = []byte{ReportLong, 0xFF, errMarkerV20, idx, fnRaw, 0x03}
				} else {
					reply = append([]byte{ReportLong, 0xFF, idx, fnRaw}, r...)
				}
			}
		case fn == 0x06:
			if f.fn6Err {
				reply = []byte{ReportLong, 0xFF, errMarkerV20, idx, fnRaw, 0x03}
			} else {
				reply = []byte{ReportLong, 0xFF, idx, fnRaw}
			}
		default:
			// Any other well-formed function: ack with no parameters.
			reply = []byte{ReportLong, 0xFF, idx, fnRaw}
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

func (f *lodFake) write(resp []byte) {
	if _, err := f.w.Write(resp); err != nil {
		f.t.Errorf("lod fake write: %v", err)
	}
}

// calls returns a copy of every request the fake received, in order.
func (f *lodFake) calls() []lookupCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]lookupCall(nil), f.wire...)
}

// fn6Calls returns the recorded fn6 (set-DPI/LOD) requests, in order.
func (f *lodFake) fn6Calls() []lookupCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []lookupCall
	for _, c := range f.wire {
		if c.fn == 0x06 {
			out = append(out, c)
		}
	}
	return out
}

// fn5CountBeforeFn6 returns how many fn5 calls precede the first fn6 call —
// the carry-read that must not happen when the LOD capability is clear.
func (f *lodFake) fn5CountBeforeFn6() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.wire {
		if c.fn == 0x06 {
			n := 0
			for _, p := range f.wire[:i] {
				if p.fn == 0x05 {
					n++
				}
			}
			return n
		}
	}
	return -1 // no fn6 recorded
}

// ---------------------------------------------------------------------------
// SetLOD (software mode)
// ---------------------------------------------------------------------------

// lod800x600 is the fn5 reply for a sensor at 800/600 with LOD byte 2:
// X BE at 1..3, the second word at 3..5, Y BE at 5..7, LOD at 9 (og.md
// capture). The LOD byte is stale — the tests below never rely on it.
var lod800x600 = []byte{0x00, 0x03, 0x20, 0x00, 0x00, 0x02, 0x58, 0x00, 0x00, 0x02}

// extDPIFake scripts the standard extended-DPI LOD device: 0x2202 served at
// index 0x05, caps 0x03 (DPI_Y + LOD), fn5 answering 800/600.
func extDPIFake(t *testing.T) (*Device, *lodFake, func()) {
	t.Helper()
	dev, f, done := newLodFake(t)
	f.feats[FeatExtAdjDPI] = 0x05
	f.start()
	return dev, f, done
}

// TestSetLODWireCarriesCurrentDPI pins the live LOD write: 0x2202 fn6 with
// [sensor, Xhi, Xlo, Yhi, Ylo, lod], the sensor's current DPI carried through
// unchanged (800/600 — changing LOD must never change DPI), and the fn5
// read-back of the same DPI confirming the ack.
func TestSetLODWireCarriesCurrentDPI(t *testing.T) {
	dev, f, done := extDPIFake(t)
	defer done()
	f.fn5Queue = [][]byte{lod800x600} // carry-read and read-back both 800/600

	if err := dev.SetLOD(LODHigh); err != nil {
		t.Fatalf("SetLOD: %v", err)
	}

	fns := f.fn6Calls()
	if len(fns) != 1 {
		t.Fatalf("fn6 calls = %d, want 1", len(fns))
	}
	if fns[0].idx != 0x05 || fns[0].fn != 0x06 {
		t.Errorf("fn6 call = (idx %#02x fn %#02x), want (05 06)", fns[0].idx, fns[0].fn)
	}
	if !paramPrefixOK(fns[0].params, []byte{0x00, 0x03, 0x20, 0x02, 0x58, LODHigh}) {
		t.Errorf("fn6 params = % x, want [00 03 20 02 58 03] (sensor, 800, 600, High)", fns[0].params)
	}
}

// TestSetLODRejectsOutOfRange pins the range gate: values outside 1..3 are
// refused before any IO — the wire stays empty.
func TestSetLODRejectsOutOfRange(t *testing.T) {
	dev, f, done := extDPIFake(t)
	defer done()

	for _, lod := range []int{0, 4, -1} {
		err := dev.SetLOD(lod)
		if err == nil || !strings.Contains(err.Error(), "out of range") {
			t.Errorf("SetLOD(%d): want out-of-range error, got %v", lod, err)
		}
	}
	if calls := f.calls(); len(calls) != 0 {
		t.Errorf("out-of-range LOD performed %d wire calls: %+v", len(calls), calls)
	}
}

// TestSetLODRequiresLODCapability pins the capability gate: the firmware
// silently drops writes whose LOD byte contradicts the sensor's
// capabilities, so a device with the LOD bit clear (caps 0x01 = DPI_Y only)
// fails with ErrUnsupported after fn1 — before any fn5 or fn6.
func TestSetLODRequiresLODCapability(t *testing.T) {
	dev, f, done := extDPIFake(t)
	defer done()
	f.capsByte = 0x01

	err := dev.SetLOD(LODHigh)
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("caps without LOD bit: want ErrUnsupported, got %v", err)
	}
	if !strings.Contains(err.Error(), "lift-off-distance control") {
		t.Errorf("err = %v, want the missing-capability wording", err)
	}
	for _, c := range f.calls() {
		if c.fn == 0x05 || c.fn == 0x06 {
			t.Errorf("capability gate must abort before fn5/fn6, saw %+v", c)
		}
	}
}

// TestSetLODClassicOnlyIsUnsupported pins that the classic DPI feature
// (0x2201) carries no LOD byte: the write is refused with ErrUnsupported,
// and LODStatus reports "not capable" rather than a lookup failure.
func TestSetLODClassicOnlyIsUnsupported(t *testing.T) {
	dev, f, done := newLodFake(t)
	defer done()
	f.feats[FeatAdjustableDPI] = 0x04 // 0x2202 absent, classic at 0x04
	f.start()

	err := dev.SetLOD(LODHigh)
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("classic-only device: want ErrUnsupported, got %v", err)
	}
	if !strings.Contains(err.Error(), "extended DPI feature") {
		t.Errorf("err = %v, want the extended-feature requirement", err)
	}
	capable, lod, serr := dev.LODStatus()
	if capable || lod != 0 || serr != nil {
		t.Errorf("LODStatus on classic-only: (%v, %d, %v), want (false, 0, nil)", capable, lod, serr)
	}
	for _, c := range f.calls() {
		if c.idx != 0x00 {
			t.Errorf("classic-only LOD must not call the classic feature: %+v", c)
		}
	}
}

// TestSetLODTransientLookupIsNotUnsupported pins review
// M-transient-lookup-errors for the LOD paths: a lookup timeout or busy
// answer propagates as-is — never dressed up as ErrUnsupported — and nothing
// is written.
func TestSetLODTransientLookupIsNotUnsupported(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		dev, f, done := newLodFake(t)
		defer done()
		f.stall[FeatExtAdjDPI] = true
		f.start()
		dev.Timeout = 100 * time.Millisecond

		if err := dev.SetLOD(LODHigh); !errors.Is(err, ErrTimeout) {
			t.Errorf("SetLOD after lookup timeout: want ErrTimeout, got %v", err)
		}
		if _, _, err := dev.LODStatus(); !errors.Is(err, ErrTimeout) {
			t.Errorf("LODStatus after lookup timeout: want ErrTimeout, got %v", err)
		}
		if fn6 := f.fn6Calls(); len(fn6) != 0 {
			t.Errorf("transient lookup failure must write nothing, fn6 calls = %d", len(fn6))
		}
	})
	t.Run("busy", func(t *testing.T) {
		dev, f, done := newLodFake(t)
		defer done()
		f.busy[FeatExtAdjDPI] = true
		f.start()

		err := dev.SetLOD(LODHigh)
		var herr *HIDPPError
		if !errors.As(err, &herr) {
			t.Fatalf("SetLOD after busy lookup: want *HIDPPError, got %v", err)
		}
		if herr.Code != 0x08 {
			t.Errorf("busy code = %#02x, want 0x08", herr.Code)
		}
		if errors.Is(err, ErrUnsupported) {
			t.Errorf("transient busy must not be ErrUnsupported: %v", err)
		}
	})
}

// TestSetLODReadFailureBeforeWriteAborts pins that a fn5 failure while
// reading the current DPI aborts before any write — the LOD write needs the
// DPI words to carry, and guessing them could disturb the sensor.
func TestSetLODReadFailureBeforeWriteAborts(t *testing.T) {
	dev, f, done := extDPIFake(t)
	defer done()
	f.fn5Queue = nil // every fn5 answers with a device error

	err := dev.SetLOD(LODHigh)
	if err == nil || !strings.Contains(err.Error(), "read current DPI for the LOD write") {
		t.Fatalf("fn5 failure before write: want the read-current-DPI error, got %v", err)
	}
	if fn6 := f.fn6Calls(); len(fn6) != 0 {
		t.Errorf("read failure must abort before fn6, fn6 calls = %d", len(fn6))
	}
}

// TestSetLODReadbackFailureAfterAckIsApplied pins the stale-getter doctrine
// (og.md: "The getter can still report stale state"): the fn6 ack is the
// write; a fn5 read-back that fails after the ack is treated as applied, not
// a failure.
func TestSetLODReadbackFailureAfterAckIsApplied(t *testing.T) {
	dev, f, done := extDPIFake(t)
	defer done()
	f.fn5Queue = [][]byte{lod800x600, nil} // carry-read OK; read-back fails

	if err := dev.SetLOD(LODMedium); err != nil {
		t.Fatalf("read-back failure after ack must be treated as applied, got %v", err)
	}
	if fn6 := f.fn6Calls(); len(fn6) != 1 {
		t.Errorf("fn6 calls = %d, want exactly 1", len(fn6))
	}
}

// TestSetLODReadbackMismatchIsBounded pins the confirmation rule: the fn5
// LOD byte is stale, so the DPI words are what confirm the ack — and a
// mismatch that persists across both bounded attempts surfaces as an error
// naming the device's reported DPI. The fn6 write is issued exactly once:
// the retry re-reads, it never re-writes.
func TestSetLODReadbackMismatchIsBounded(t *testing.T) {
	dev, f, done := extDPIFake(t)
	defer done()
	mismatch := []byte{0x00, 0x06, 0x40, 0x00, 0x00, 0x04, 0xB0, 0x00, 0x00, 0x01} // 1600/1200
	f.fn5Queue = [][]byte{lod800x600, mismatch}                                    // carry 800/600, read-back 1600/1200

	err := dev.SetLOD(LODHigh)
	if err == nil {
		t.Fatal("persistent read-back mismatch did not surface")
	}
	if !strings.Contains(err.Error(), "did not confirm") {
		t.Errorf("err = %v, want the read-back mismatch wording", err)
	}
	if !strings.Contains(err.Error(), "1600/1200") {
		t.Errorf("err = %v, want the device-reported DPI in the message", err)
	}
	if fn6 := f.fn6Calls(); len(fn6) != 1 {
		t.Errorf("fn6 calls = %d, want exactly 1 (the retry must not re-write)", len(fn6))
	}
}

// TestSetLODWriteRejected pins the fn6 rejection path: a device error on the
// set surfaces as "LOD write rejected" and no read-back is attempted.
func TestSetLODWriteRejected(t *testing.T) {
	dev, f, done := extDPIFake(t)
	defer done()
	f.fn6Err = true
	f.fn5Queue = [][]byte{lod800x600}

	err := dev.SetLOD(LODHigh)
	if err == nil || !strings.Contains(err.Error(), "LOD write rejected") {
		t.Fatalf("fn6 rejection: want 'LOD write rejected', got %v", err)
	}
	var herr *HIDPPError
	if !errors.As(err, &herr) || herr.Code != 0x03 {
		t.Errorf("err = %v, want the wrapped device error 0x03", err)
	}
	// fn5 must be called exactly once (the carry-read); no read-back.
	n5 := 0
	for _, c := range f.calls() {
		if c.fn == 0x05 {
			n5++
		}
	}
	if n5 != 1 {
		t.Errorf("fn5 calls = %d, want 1 (carry-read only, no read-back after rejection)", n5)
	}
}

// ---------------------------------------------------------------------------
// SetDPI LOD carry (the inverse direction: DPI changes must not disturb LOD)
// ---------------------------------------------------------------------------

// TestSetDPICarriesCurrentLOD pins that the DPI setter keeps the sensor's
// current LOD when the LOD capability bit is set: fn6's byte 5 carries the
// fn5 getter's LOD value (the firmware silently drops writes whose LOD byte
// contradicts the sensor's capabilities).
func TestSetDPICarriesCurrentLOD(t *testing.T) {
	dev, f, done := extDPIFake(t)
	defer done()
	f.capsByte = 0x0f                                                             // dpiY + LOD + the two reserved bits (Superstrike: 0x0F)
	withLOD := []byte{0x00, 0x06, 0x40, 0x00, 0x00, 0x04, 0xB0, 0x00, 0x00, 0x02} // 1600/1200, LOD 2
	f.fn5Queue = [][]byte{withLOD}

	if err := dev.SetDPI(1600, 1200, nil); err != nil {
		t.Fatalf("SetDPI: %v", err)
	}
	fns := f.fn6Calls()
	if len(fns) != 1 {
		t.Fatalf("fn6 calls = %d, want 1", len(fns))
	}
	if !paramPrefixOK(fns[0].params, []byte{0x00, 0x06, 0x40, 0x04, 0xB0, 0x02}) {
		t.Errorf("fn6 params = % x, want [00 06 40 04 B0 02] (1600/1200, LOD carried)", fns[0].params)
	}
}

// TestSetDPINoLODCapClearsByte pins the companion rule: when the LOD
// capability bit is clear, fn6's byte 5 is 0 and no carry-read happens (the
// getter would answer with a stale byte the firmware ignores anyway).
func TestSetDPINoLODCapClearsByte(t *testing.T) {
	dev, f, done := extDPIFake(t)
	defer done()
	f.capsByte = 0x01 // dpiY only, no LOD control
	f.fn5Queue = [][]byte{{0x00, 0x06, 0x40, 0x00, 0x00, 0x04, 0xB0, 0x00, 0x00, 0x02}}

	if err := dev.SetDPI(1600, 1200, nil); err != nil {
		t.Fatalf("SetDPI: %v", err)
	}
	if n := f.fn5CountBeforeFn6(); n != 0 {
		t.Errorf("fn5 carry-reads before fn6 = %d, want 0 (no LOD capability)", n)
	}
	fns := f.fn6Calls()
	if len(fns) != 1 {
		t.Fatalf("fn6 calls = %d, want 1", len(fns))
	}
	if !paramPrefixOK(fns[0].params, []byte{0x00, 0x06, 0x40, 0x04, 0xB0, 0x00}) {
		t.Errorf("fn6 params = % x, want [00 06 40 04 B0 00] (LOD byte zeroed)", fns[0].params)
	}
}

// TestSetDPIClassicWireUnchanged pins that the classic feature's set path
// (fn3, X only) is untouched by the LOD work: no caps read, no fn5, no fn6.
func TestSetDPIClassicWireUnchanged(t *testing.T) {
	dev, f, done := newLodFake(t)
	defer done()
	f.feats[FeatAdjustableDPI] = 0x04 // 0x2202 absent; classic at 0x04
	f.start()

	if err := dev.SetDPI(1600, 1200, nil); err != nil {
		t.Fatalf("SetDPI classic: %v", err)
	}
	var got [][2]byte
	for _, c := range f.calls() {
		if c.idx == 0x00 {
			continue // IRoot lookups
		}
		got = append(got, [2]byte{c.idx, c.fn})
		if !paramPrefixOK(c.params, []byte{0x00, 0x06, 0x40}) {
			t.Errorf("classic set params = % x, want leading [00 06 40]", c.params)
		}
	}
	if len(got) != 1 || got[0] != [2]byte{0x04, 0x03} {
		t.Errorf("classic wire sequence = %v, want [(04 03)]", got)
	}
}

// TestSetDPILodRidesSameRequest pins the saved-LOD ride: an explicit level
// goes into fn6's byte 5 in the same request as the DPI, and the stale fn5
// carry-read is skipped — no fn5 precedes the fn6.
func TestSetDPILodRidesSameRequest(t *testing.T) {
	dev, f, done := extDPIFake(t)
	defer done()
	f.fn5Queue = [][]byte{{0x00, 0x06, 0x40, 0x00, 0x00, 0x04, 0xB0, 0x00, 0x00, 0x02}} // read-back: 1600/1200

	lod := LODHigh
	if err := dev.SetDPI(1600, 1200, &lod); err != nil {
		t.Fatalf("SetDPI with explicit LOD: %v", err)
	}
	if n := f.fn5CountBeforeFn6(); n != 0 {
		t.Errorf("fn5 carry-reads before fn6 = %d, want 0 (an explicit LOD skips the stale carry-read)", n)
	}
	fns := f.fn6Calls()
	if len(fns) != 1 {
		t.Fatalf("fn6 calls = %d, want 1", len(fns))
	}
	if !paramPrefixOK(fns[0].params, []byte{0x00, 0x06, 0x40, 0x04, 0xB0, LODHigh}) {
		t.Errorf("fn6 params = % x, want [00 06 40 04 B0 03] (1600/1200 with High riding the same request)", fns[0].params)
	}
}

// TestSetDPILodIgnoredWithoutCap pins the unavailable-LOD handling with an
// explicit level: the LOD capability bit clear zeroes fn6's byte 5 and
// ignores the requested level — the DPI still applies, no error.
func TestSetDPILodIgnoredWithoutCap(t *testing.T) {
	dev, f, done := extDPIFake(t)
	defer done()
	f.capsByte = 0x01 // dpiY only, no LOD control
	f.fn5Queue = [][]byte{{0x00, 0x06, 0x40, 0x00, 0x00, 0x04, 0xB0, 0x00, 0x00, 0x02}}

	lod := LODMedium
	if err := dev.SetDPI(1600, 1200, &lod); err != nil {
		t.Fatalf("SetDPI without LOD capability: %v", err)
	}
	if n := f.fn5CountBeforeFn6(); n != 0 {
		t.Errorf("fn5 carry-reads before fn6 = %d, want 0 (no LOD capability)", n)
	}
	fns := f.fn6Calls()
	if len(fns) != 1 {
		t.Fatalf("fn6 calls = %d, want 1", len(fns))
	}
	if !paramPrefixOK(fns[0].params, []byte{0x00, 0x06, 0x40, 0x04, 0xB0, 0x00}) {
		t.Errorf("fn6 params = % x, want [00 06 40 04 B0 00] (LOD byte zeroed, requested level ignored)", fns[0].params)
	}
}

// TestSetDPILodRangeRefused pins the entry gate: an explicit LOD outside
// 1..3 is refused before any IO — the wire stays empty and the DPI is not
// written.
func TestSetDPILodRangeRefused(t *testing.T) {
	dev, f, done := extDPIFake(t)
	defer done()

	for _, lod := range []int{0, 4, -1} {
		v := lod
		err := dev.SetDPI(1600, 1200, &v)
		if err == nil || !strings.Contains(err.Error(), "out of range") {
			t.Errorf("SetDPI with LOD %d: want out-of-range error, got %v", lod, err)
		}
	}
	if calls := f.calls(); len(calls) != 0 {
		t.Errorf("out-of-range LOD ride performed %d wire calls: %+v", len(calls), calls)
	}
}

// TestSetDPIClassicIgnoresLod pins that the classic feature carries no LOD
// byte: an explicit level is ignored (the fn3 write is unchanged) rather
// than failing — the DPI still applies.
func TestSetDPIClassicIgnoresLod(t *testing.T) {
	dev, f, done := newLodFake(t)
	defer done()
	f.feats[FeatAdjustableDPI] = 0x04 // 0x2202 absent; classic at 0x04
	f.start()

	lod := LODHigh
	if err := dev.SetDPI(1600, 1200, &lod); err != nil {
		t.Fatalf("SetDPI classic with explicit LOD: %v", err)
	}
	var got [][2]byte
	for _, c := range f.calls() {
		if c.idx == 0x00 {
			continue // IRoot lookups
		}
		got = append(got, [2]byte{c.idx, c.fn})
	}
	if len(got) != 1 || got[0] != [2]byte{0x04, 0x03} {
		t.Errorf("classic wire sequence = %v, want [(04 03)] (LOD ignored)", got)
	}
}

// ---------------------------------------------------------------------------
// LODStatus / LODName
// ---------------------------------------------------------------------------

// TestLODStatusReports pins the getter contract: the fn5 LOD byte is
// reported alongside the capability bit; a clear capability bit reports
// not-capable; a short or failing read propagates.
func TestLODStatusReports(t *testing.T) {
	t.Run("capable", func(t *testing.T) {
		dev, f, done := extDPIFake(t)
		defer done()
		f.fn5Queue = [][]byte{lod800x600}

		capable, lod, err := dev.LODStatus()
		if err != nil {
			t.Fatalf("LODStatus: %v", err)
		}
		if !capable || lod != 2 {
			t.Errorf("LODStatus = (%v, %d), want (true, 2)", capable, lod)
		}
	})
	t.Run("capability bit clear", func(t *testing.T) {
		dev, f, done := extDPIFake(t)
		defer done()
		f.capsByte = 0x01 // DPI_Y only: no LOD control
		f.fn5Queue = [][]byte{lod800x600}

		capable, _, err := dev.LODStatus()
		if err != nil {
			t.Fatalf("LODStatus with caps 0x01: %v", err)
		}
		if capable {
			t.Errorf("caps 0x01 must report not-capable, got capable=true")
		}
	})
	t.Run("short read", func(t *testing.T) {
		dev, f, done := extDPIFake(t)
		defer done()
		f.fn5Queue = [][]byte{{0x00, 0x03, 0x20, 0x00, 0x00, 0x02, 0x58, 0x00, 0x00}} // 9 bytes

		if _, _, err := dev.LODStatus(); !errors.Is(err, ErrShortRead) {
			t.Errorf("short fn5: want ErrShortRead, got %v", err)
		}
	})
	t.Run("fn5 failure propagates", func(t *testing.T) {
		dev, f, done := extDPIFake(t)
		defer done()
		f.fn5Queue = nil

		if _, _, err := dev.LODStatus(); err == nil {
			t.Errorf("fn5 failure must propagate, got nil")
		}
	})
}

// TestLODName pins the display mapping.
func TestLODName(t *testing.T) {
	for lod, want := range map[int]string{
		LODLow:    "Low",
		LODMedium: "Medium",
		LODHigh:   "High",
		0:         "reserved(0)",
		4:         "reserved(4)",
	} {
		if got := LODName(lod); got != want {
			t.Errorf("LODName(%d) = %q, want %q", lod, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// Onboard LOD: lodSectorFake
// ---------------------------------------------------------------------------

// lodSectorFake is the test side of one socket pair acting as the onboard
// memory feature (0x8100) over a stored set of profile sectors: scripted
// IRoot lookup, ProfileInfo (fn0), 16-byte sector reads (fn5) and the
// begin/chunk/commit write transaction (fn6/fn7/fn8) staging into the target
// sector on commit. corrupt keyed by transaction number lets a test corrupt
// the verification read-back of a chosen write only.
type lodSectorFake struct {
	t *testing.T
	w *os.File

	sectors map[int][]byte // sector number -> stored payload
	info    []byte         // fn0 ProfileInfo params
	corrupt func(int) bool // begin-transaction number -> corrupt its read-backs

	mu       sync.Mutex
	begins   int
	chunks   int
	commits  int
	readReqs int
	staged   []byte // bytes received via chunk writes
	cur      int    // sector number of the in-flight write transaction
	n        int    // true sector length from the begin-write's length word
}

// lodBaseSector builds a 255-byte profile sector with the established
// extended-DPI layout (og.md, live capture 2026-12-15): rate byte, stored
// stage, shift stage, then five [LOD, Xlo, Xhi, Ylo, Yhi] records at bytes
// 3..27 — record 0 unused (LOD 0x00, disabled words), record 1 the edited
// stage (LOD 1, 800/600), records 2..4 populated — and a valid CRC-16 tail.
func lodBaseSector() []byte {
	raw := make([]byte, 255)
	raw[0] = 0x03 // 1000 Hz
	raw[1] = 0x03 // stored default stage
	raw[3] = 0x00 // record 0: no LOD set
	raw[4], raw[5], raw[6], raw[7] = 0xFF, 0xFF, 0xFF, 0xFF
	raw[8] = 0x01                 // record 1: LOD Low
	raw[9], raw[10] = 0x20, 0x03  // X 800 LE
	raw[11], raw[12] = 0x58, 0x02 // Y 600 LE
	for i := 2; i < 5; i++ {      // records 2..4: LOD Medium, 1600/1200
		base := 3 + i*5
		raw[base] = 0x02
		raw[base+1], raw[base+2] = 0x40, 0x06 // X 1600 LE
		raw[base+3], raw[base+4] = 0xB0, 0x04 // Y 1200 LE
	}
	crc := crc16(raw[:253])
	raw[253], raw[254] = byte(crc>>8), byte(crc&0xFF)
	return raw
}

func newLodSectorFake(t *testing.T) (*Device, *lodSectorFake, func()) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	devSide := os.NewFile(uintptr(fds[0]), "lod-sector-fake-dev")
	fakeSide := os.NewFile(uintptr(fds[1]), "lod-sector-fake-test")
	f := &lodSectorFake{
		t:       t,
		w:       fakeSide,
		sectors: map[int][]byte{},
		// ProfileInfo: model 0x01, count 5, buttons 2, sector size 255
		// (BE16 at p[7..8]).
		info: []byte{0x01, 0x00, 0x00, 0x05, 0x00, 0x02, 0x00, 0x00, 0xFF, 0x00},
	}
	dev := NewDevice(devSide, "/dev/fake-hidraw", 0xFF)
	go f.serve()
	return dev, f, func() {
		dev.Close()
		fakeSide.Close()
	}
}

func (f *lodSectorFake) serve() {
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
		var reply []byte
		switch {
		case idx == 0x00 && fn == 0x00 && len(params) >= 2:
			// IRoot getFeature: 0x8100 served at index 0x03, everything
			// else genuinely absent.
			id := uint16(params[0])<<8 | uint16(params[1])
			index := byte(0)
			if id == FeatOnboardProfile {
				index = 0x03
			}
			reply = []byte{ReportLong, 0xFF, idx, fnRaw, index, 0x00}
		case fn == 0x00:
			reply = append([]byte{ReportLong, 0xFF, idx, fnRaw}, f.info...)
		case fn == 0x05 && len(params) >= 4:
			f.readReqs++
			sec := int(params[0])<<8 | int(params[1])
			off := int(params[2])<<8 | int(params[3])
			page := make([]byte, 16)
			if s, ok := f.sectors[sec]; ok {
				for i := range page {
					if off+i < len(s) {
						page[i] = s[off+i]
					}
				}
			}
			if f.corrupt != nil && f.corrupt(f.begins) {
				page[0] ^= 0xFF
			}
			reply = append([]byte{ReportLong, 0xFF, idx, fnRaw}, page...)
		case fn == 0x06 && len(params) >= 2:
			// begin write: [secHi, secLo, 0, 0, nHi, nLo]
			f.begins++
			f.cur = int(params[0])<<8 | int(params[1])
			if len(params) >= 6 {
				f.n = int(params[4])<<8 | int(params[5])
			}
			f.staged = f.staged[:0]
			reply = []byte{ReportLong, 0xFF, idx, fnRaw}
		case fn == 0x07:
			f.chunks++
			// A long report pads the tail with zeros past the meaningful
			// chunk bytes; keep only what the begin-write's length allows.
			take := params
			if f.n > 0 && len(f.staged)+len(take) > f.n {
				take = take[:f.n-len(f.staged)]
			}
			f.staged = append(f.staged, take...)
			reply = []byte{ReportLong, 0xFF, idx, fnRaw}
		case fn == 0x08:
			f.commits++
			f.sectors[f.cur] = append([]byte(nil), f.staged...)
			reply = []byte{ReportLong, 0xFF, idx, fnRaw}
		default:
			// Unsupported function: a v2.0 error, which Call fails fast on.
			reply = []byte{ReportLong, 0xFF, errMarkerV20, idx, fnRaw, 0x09}
		}
		f.mu.Unlock()
		if _, err := f.w.Write(reply); err != nil {
			f.t.Errorf("lod sector fake write: %v", err)
		}
	}
}

func (f *lodSectorFake) seed(sec int, raw []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sectors[sec] = append([]byte(nil), raw...)
}

func (f *lodSectorFake) stored(sec int) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.sectors[sec]...)
}

func (f *lodSectorFake) counts() (begins, chunks, commits, reads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.begins, f.chunks, f.commits, f.readReqs
}

const lodTestSector = 0x0002

// ---------------------------------------------------------------------------
// WriteProfileLOD (onboard mode)
// ---------------------------------------------------------------------------

// TestWriteProfileLODByteOnlyEdit pins the core onboard invariant: the write
// changes exactly one data byte — record 1's LOD (raw[8]) — plus the
// recomputed CRC tail; every other byte of the sector is preserved.
func TestWriteProfileLODByteOnlyEdit(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	orig := lodBaseSector()
	f.seed(lodTestSector, orig)

	if err := dev.WriteProfileLOD(lodTestSector, LODHigh); err != nil {
		t.Fatalf("WriteProfileLOD: %v", err)
	}

	got := f.stored(lodTestSector)
	if len(got) != len(orig) {
		t.Fatalf("stored sector = %d bytes, want %d", len(got), len(orig))
	}
	for i := range orig {
		if got[i] != orig[i] && i != 8 && i != 253 && i != 254 {
			t.Errorf("byte %d changed (%02x -> %02x): only record 1's LOD byte and the CRC tail may differ", i, orig[i], got[i])
		}
	}
	if got[8] != LODHigh {
		t.Errorf("record 1 LOD byte = %#02x, want %#02x (High)", got[8], LODHigh)
	}
	wantCRC := crc16(got[:253])
	if uint16(got[253])<<8|uint16(got[254]) != wantCRC {
		t.Errorf("CRC tail = %#04x, want the recomputed %#04x", uint16(got[253])<<8|uint16(got[254]), wantCRC)
	}
	if begins, _, _, _ := f.counts(); begins != 1 {
		t.Errorf("begins = %d, want 1", begins)
	}
}

// TestWriteProfileLODUnchangedSkipsWrite pins the wear guard: requesting the
// LOD the stage already carries performs no flash write at all.
func TestWriteProfileLODUnchangedSkipsWrite(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	f.seed(lodTestSector, lodBaseSector()) // record 1 already LOD Low

	if err := dev.WriteProfileLOD(lodTestSector, LODLow); err != nil {
		t.Fatalf("WriteProfileLOD (unchanged): %v", err)
	}
	if begins, chunks, commits, _ := f.counts(); begins != 0 || chunks != 0 || commits != 0 {
		t.Errorf("unchanged LOD wrote to flash: begins=%d chunks=%d commits=%d, want all 0", begins, chunks, commits)
	}
}

// TestWriteProfileLODRejectsOutOfRange pins the range gate: values outside
// 1..3 are refused before any IO — the wire stays empty.
func TestWriteProfileLODRejectsOutOfRange(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()

	for _, lod := range []int{0, 4} {
		err := dev.WriteProfileLOD(lodTestSector, lod)
		if err == nil || !strings.Contains(err.Error(), "lift-off distance must be") {
			t.Errorf("WriteProfileLOD(%d): want range error, got %v", lod, err)
		}
	}
	if begins, _, _, reads := f.counts(); begins != 0 || reads != 0 {
		t.Errorf("out-of-range LOD performed IO: begins=%d reads=%d, want 0", begins, reads)
	}
}

// TestWriteProfileLODBadCRCRefused pins the corruption gate: a sector whose
// CRC neither matches nor is the factory 0xFFFF tail is refused as
// corruption, with zero writes.
func TestWriteProfileLODBadCRCRefused(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	orig := lodBaseSector()
	orig[50] ^= 0xFF // corrupt a payload byte; the tail stays a computed CRC
	f.seed(lodTestSector, orig)

	err := dev.WriteProfileLOD(lodTestSector, LODHigh)
	if err == nil || !strings.Contains(err.Error(), "CRC mismatch") {
		t.Fatalf("corrupt sector: want CRC mismatch, got %v", err)
	}
	if begins, _, _, _ := f.counts(); begins != 0 {
		t.Errorf("corrupt sector performed %d begin-writes, want 0", begins)
	}
}

// TestWriteProfileLODFactoryTailBadLayout pins the factory-ROM tolerance
// boundary (og.md): a 0xFFFF tail is tolerated, but only that exact tail —
// and the layout gate must still pass. A factory-tail sector whose layout
// evidence fails is refused with both facts named, zero writes.
func TestWriteProfileLODFactoryTailBadLayout(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	orig := lodBaseSector()
	orig[8] = 0x07 // LOD byte outside the known values: layout not established
	orig[253], orig[254] = 0xFF, 0xFF
	f.seed(lodTestSector, orig)

	err := dev.WriteProfileLOD(lodTestSector, LODHigh)
	if err == nil {
		t.Fatal("factory-tail sector with bad layout was not refused")
	}
	if !strings.Contains(err.Error(), "factory-ROM 0xFFFF tail") {
		t.Errorf("err = %v, want the factory-tail annotation", err)
	}
	if !strings.Contains(err.Error(), "zero writes performed") {
		t.Errorf("err = %v, want the zero-writes statement", err)
	}
	if begins, _, _, _ := f.counts(); begins != 0 {
		t.Errorf("refused sector performed %d begin-writes, want 0", begins)
	}
}

// TestWriteProfileLODFactoryTailValidLayout pins the other side of the
// tolerance: a factory-ROM sector (0xFFFF tail) with an established layout
// is written, and the recomputed CRC tail replaces the 0xFFFF one.
func TestWriteProfileLODFactoryTailValidLayout(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	orig := lodBaseSector()
	orig[253], orig[254] = 0xFF, 0xFF
	f.seed(lodTestSector, orig)

	if err := dev.WriteProfileLOD(lodTestSector, LODMedium); err != nil {
		t.Fatalf("factory-tail sector with valid layout: %v", err)
	}
	got := f.stored(lodTestSector)
	if got[8] != LODMedium {
		t.Errorf("record 1 LOD byte = %#02x, want %#02x (Medium)", got[8], LODMedium)
	}
	wantCRC := crc16(got[:253])
	if uint16(got[253])<<8|uint16(got[254]) != wantCRC {
		t.Errorf("CRC tail = %#04x, want the recomputed %#04x (the 0xFFFF factory tail must not survive the write)", uint16(got[253])<<8|uint16(got[254]), wantCRC)
	}
}

// TestWriteProfileLODDisabledStageRefused pins the stage-mapping gate: the
// write targets record 1 — the stage the DPI editor addresses — and refuses
// when that stage is disabled (a DPI word above MaxDPI marks an unused
// stage), naming the exact missing evidence.
func TestWriteProfileLODDisabledStageRefused(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	orig := lodBaseSector()
	orig[9], orig[10] = 0xFF, 0xFF // record 1 X = 65535 > MaxDPI: disabled
	crc := crc16(orig[:253])
	orig[253], orig[254] = byte(crc>>8), byte(crc&0xFF)
	f.seed(lodTestSector, orig)

	err := dev.WriteProfileLOD(lodTestSector, LODHigh)
	if err == nil || !strings.Contains(err.Error(), "not an enabled DPI stage") {
		t.Fatalf("disabled record 1: want the stage-mapping refusal, got %v", err)
	}
	if !strings.Contains(err.Error(), "zero writes performed") {
		t.Errorf("err = %v, want the zero-writes statement", err)
	}
	if begins, _, _, _ := f.counts(); begins != 0 {
		t.Errorf("refused write performed %d begin-writes, want 0", begins)
	}
}

// TestWriteProfileLODImplausibleWordRefused pins the layout-evidence gate on
// an implausible DPI word: a record-1 X of 50 is neither a plausible DPI
// (100..MaxDPI) nor a disabled marker (>MaxDPI), so the layout is not
// established and the write is refused with zero writes.
func TestWriteProfileLODImplausibleWordRefused(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	orig := lodBaseSector()
	orig[9], orig[10] = 0x32, 0x00 // record 1 X = 50: implausible
	crc := crc16(orig[:253])
	orig[253], orig[254] = byte(crc>>8), byte(crc&0xFF)
	f.seed(lodTestSector, orig)

	err := dev.WriteProfileLOD(lodTestSector, LODHigh)
	if err == nil || !strings.Contains(err.Error(), "neither a plausible DPI") {
		t.Fatalf("implausible word: want the layout refusal, got %v", err)
	}
	if !strings.Contains(err.Error(), "zero writes performed") {
		t.Errorf("err = %v, want the zero-writes statement", err)
	}
	if begins, _, _, _ := f.counts(); begins != 0 {
		t.Errorf("refused write performed %d begin-writes, want 0", begins)
	}
}

// TestWriteProfileLODSmallSectorRefused pins the ProfileInfo gate: an
// implausible sector size (the device-busy answer) is refused before the
// sector is even read.
func TestWriteProfileLODSmallSectorRefused(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	f.info = []byte{0x01, 0x00, 0x00, 0x05, 0x00, 0x02, 0x00, 0x00, 0x00, 0x20} // size 32
	f.seed(lodTestSector, lodBaseSector())

	err := dev.WriteProfileLOD(lodTestSector, LODHigh)
	if err == nil || !strings.Contains(err.Error(), "implausible sector size") {
		t.Fatalf("sector size 32: want the implausible-size refusal, got %v", err)
	}
	if _, _, _, reads := f.counts(); reads != 0 {
		t.Errorf("implausible sector size performed %d sector reads, want 0", reads)
	}
}

// TestWriteProfileLODRecoveryRestoresOriginal pins the recoverable-copy
// contract: when the patched write's verification fails, the original sector
// is written back from the copy held before the overwrite, and the error says
// precisely that the recovery succeeded.
func TestWriteProfileLODRecoveryRestoresOriginal(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	orig := lodBaseSector()
	f.seed(lodTestSector, orig)
	f.corrupt = func(txn int) bool { return txn == 1 } // corrupt the first write's read-back only

	err := dev.WriteProfileLOD(lodTestSector, LODHigh)
	if err == nil {
		t.Fatal("corrupt verification read-back did not surface")
	}
	if !strings.Contains(err.Error(), "original sector restored") {
		t.Errorf("err = %v, want the recovered-original wording", err)
	}
	got := f.stored(lodTestSector)
	if string(got) != string(orig) {
		t.Errorf("sector after recovery does not match the original")
	}
	if begins, _, _, _ := f.counts(); begins != 2 {
		t.Errorf("begins = %d, want 2 (the failed write plus the recovery write)", begins)
	}
}

// TestWriteProfileLODRecoveryFailureIsPrecise pins the double-fail wording:
// when the recovery write also fails, the error says the sector may be
// inconsistent and points at a backup — it never claims the original was
// restored.
func TestWriteProfileLODRecoveryFailureIsPrecise(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	f.seed(lodTestSector, lodBaseSector())
	f.corrupt = func(txn int) bool { return txn == 1 || txn == 2 } // corrupt both write read-backs; txn 0 is the pre-write read

	err := dev.WriteProfileLOD(lodTestSector, LODHigh)
	if err == nil {
		t.Fatal("double failure did not surface")
	}
	if !strings.Contains(err.Error(), "recovery write of the original sector also failed") {
		t.Errorf("err = %v, want the double-failure wording", err)
	}
	if !strings.Contains(err.Error(), "restore it from a backup") {
		t.Errorf("err = %v, want the backup pointer", err)
	}
	if strings.Contains(err.Error(), "original sector restored") {
		t.Errorf("err = %v, must not claim the original was restored", err)
	}
}

// ---------------------------------------------------------------------------
// VerifyProfileLOD / WriteProfileEdit (onboard mode, combined edit)
// ---------------------------------------------------------------------------

// TestVerifyProfileLODAcceptsValidSector pins the zero-write gate: a sector
// with the established layout passes, and no write transaction happens —
// the gate only reads.
func TestVerifyProfileLODAcceptsValidSector(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	f.seed(lodTestSector, lodBaseSector())

	if err := dev.VerifyProfileLOD(lodTestSector, LODHigh); err != nil {
		t.Fatalf("VerifyProfileLOD on a valid sector: %v", err)
	}
	if begins, chunks, commits, _ := f.counts(); begins != 0 || chunks != 0 || commits != 0 {
		t.Errorf("gate performed a write: begins=%d chunks=%d commits=%d, want all 0", begins, chunks, commits)
	}
}

// TestVerifyProfileLODRefusesBadSector pins the gate's refusals: a corrupt
// sector (neither a computed CRC nor the factory 0xFFFF tail) is refused as
// corruption, and a factory-tail sector whose layout evidence fails is
// refused with both facts named — zero writes either way. An out-of-range
// level is refused before any IO at all.
func TestVerifyProfileLODRefusesBadSector(t *testing.T) {
	t.Run("corrupt sector", func(t *testing.T) {
		dev, f, done := newLodSectorFake(t)
		defer done()
		dev.Timeout = 2 * time.Second
		orig := lodBaseSector()
		orig[50] ^= 0xFF // corrupt a payload byte; the tail stays a computed CRC
		f.seed(lodTestSector, orig)

		err := dev.VerifyProfileLOD(lodTestSector, LODHigh)
		if err == nil || !strings.Contains(err.Error(), "CRC mismatch") {
			t.Fatalf("corrupt sector: want CRC mismatch, got %v", err)
		}
		if begins, _, _, _ := f.counts(); begins != 0 {
			t.Errorf("refused sector performed %d begin-writes, want 0", begins)
		}
	})
	t.Run("factory tail with bad layout", func(t *testing.T) {
		dev, f, done := newLodSectorFake(t)
		defer done()
		dev.Timeout = 2 * time.Second
		orig := lodBaseSector()
		orig[8] = 0x07 // LOD byte outside the known values: layout not established
		orig[253], orig[254] = 0xFF, 0xFF
		f.seed(lodTestSector, orig)

		err := dev.VerifyProfileLOD(lodTestSector, LODHigh)
		if err == nil {
			t.Fatal("factory-tail sector with bad layout was not refused")
		}
		if !strings.Contains(err.Error(), "factory-ROM 0xFFFF tail") {
			t.Errorf("err = %v, want the factory-tail annotation", err)
		}
		if begins, _, _, _ := f.counts(); begins != 0 {
			t.Errorf("refused sector performed %d begin-writes, want 0", begins)
		}
	})
	t.Run("out-of-range level", func(t *testing.T) {
		dev, f, done := newLodSectorFake(t)
		defer done()
		for _, lod := range []int{0, 4} {
			err := dev.VerifyProfileLOD(lodTestSector, lod)
			if err == nil || !strings.Contains(err.Error(), "lift-off distance must be") {
				t.Errorf("VerifyProfileLOD(%d): want range error, got %v", lod, err)
			}
		}
		if begins, _, _, reads := f.counts(); begins != 0 || reads != 0 {
			t.Errorf("out-of-range level performed IO: begins=%d reads=%d, want 0", begins, reads)
		}
	})
}

// TestWriteProfileEditCombinedSingleRMW pins the combined edit: a patch over
// name, both DPI axes, LOD and rate applies in ONE flash transaction, every
// requested byte lands, and every other byte of the sector is preserved.
func TestWriteProfileEditCombinedSingleRMW(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	orig := lodBaseSector()
	f.seed(lodTestSector, orig)

	name := "Gaming"
	x, y := 1600, 1200
	lod := LODHigh
	hz := 500
	if err := dev.WriteProfileEdit(lodTestSector, ProfileEdit{
		Name:   &name,
		DPIX:   &x,
		DPIY:   &y,
		LOD:    &lod,
		RateHz: &hz,
	}); err != nil {
		t.Fatalf("WriteProfileEdit: %v", err)
	}

	got := f.stored(lodTestSector)
	if len(got) != len(orig) {
		t.Fatalf("stored sector = %d bytes, want %d", len(got), len(orig))
	}
	// One flash transaction for the whole edit.
	if begins, _, commits, _ := f.counts(); begins != 1 || commits != 1 {
		t.Errorf("combined edit performed %d begin-writes / %d commits, want 1 / 1", begins, commits)
	}
	// Rate byte: 500 Hz encodes as code 2.
	if got[0] != 2 {
		t.Errorf("rate byte = %#02x, want 0x02 (500 Hz)", got[0])
	}
	// Record 1: LOD High, X 1600 LE, Y 1200 LE.
	if got[8] != LODHigh {
		t.Errorf("record 1 LOD byte = %#02x, want %#02x (High)", got[8], LODHigh)
	}
	if dx, dy := int(got[9])|int(got[10])<<8, int(got[11])|int(got[12])<<8; dx != 1600 || dy != 1200 {
		t.Errorf("record 1 DPI = %d/%d, want 1600/1200", dx, dy)
	}
	// Name: UTF-16LE at bytes 160..207, zero-padded.
	wantName := make([]byte, 48)
	for i, r := range []rune(name) {
		wantName[i*2] = byte(r)
		wantName[i*2+1] = byte(r >> 8)
	}
	if !bytes.Equal(got[160:208], wantName) {
		t.Errorf("name region = % x, want % x", got[160:208], wantName)
	}
	// Everything else preserved except the patched fields and the CRC tail.
	patched := map[int]bool{0: true, 8: true, 9: true, 10: true, 11: true, 12: true, 253: true, 254: true}
	for i := 160; i < 208; i++ {
		patched[i] = true
	}
	for i := range orig {
		if got[i] != orig[i] && !patched[i] {
			t.Errorf("byte %d changed (%02x -> %02x): only the patched fields and the CRC tail may differ", i, orig[i], got[i])
		}
	}
	wantCRC := crc16(got[:253])
	if uint16(got[253])<<8|uint16(got[254]) != wantCRC {
		t.Errorf("CRC tail = %#04x, want the recomputed %#04x", uint16(got[253])<<8|uint16(got[254]), wantCRC)
	}
	// The decoded view agrees with the patched sector.
	dec := DecodeProfile(lodTestSector, got)
	if dec.DPIX != 1600 || dec.DPIY != 1200 || dec.ReportRateHz != 500 || dec.Name != name {
		t.Errorf("decoded profile = %+v, want DPI 1600/1200, rate 500, name %q", dec, name)
	}
}

// TestWriteProfileEditPerAxisIndependent pins the per-axis contract: a patch
// that sets only one DPI axis leaves the other axis at the sector's stored
// value (no fill-in from a cached view).
func TestWriteProfileEditPerAxisIndependent(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	f.seed(lodTestSector, lodBaseSector()) // record 1: 800/600, LOD Low, 1000 Hz

	x := 1600
	if err := dev.WriteProfileEdit(lodTestSector, ProfileEdit{DPIX: &x}); err != nil {
		t.Fatalf("WriteProfileEdit (X only): %v", err)
	}
	got := f.stored(lodTestSector)
	if dx, dy := int(got[9])|int(got[10])<<8, int(got[11])|int(got[12])<<8; dx != 1600 || dy != 600 {
		t.Errorf("record 1 DPI = %d/%d, want X patched to 1600 with Y untouched at 600", dx, dy)
	}
	if got[8] != LODLow || got[0] != 0x03 {
		t.Errorf("LOD byte = %#02x, rate byte = %#02x; want Low (0x01) and 1000 Hz (0x03) untouched", got[8], got[0])
	}
}

// TestWriteProfileEditUnchangedSkipsWrite pins the wear guard across the
// whole edit: a patch whose fields all match the sector's current values
// performs no flash write at all.
func TestWriteProfileEditUnchangedSkipsWrite(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	f.seed(lodTestSector, lodBaseSector()) // 1000 Hz, 800/600, LOD Low, empty name

	empty := ""
	x, y := 800, 600
	lod := LODLow
	hz := 1000
	if err := dev.WriteProfileEdit(lodTestSector, ProfileEdit{
		Name:   &empty,
		DPIX:   &x,
		DPIY:   &y,
		LOD:    &lod,
		RateHz: &hz,
	}); err != nil {
		t.Fatalf("WriteProfileEdit (unchanged): %v", err)
	}
	if begins, chunks, commits, _ := f.counts(); begins != 0 || chunks != 0 || commits != 0 {
		t.Errorf("unchanged edit wrote to flash: begins=%d chunks=%d commits=%d, want all 0", begins, chunks, commits)
	}
}

// TestWriteProfileEditRejectsInvalidBeforeIO pins the pure validation: every
// invalid field is refused before any IO — the wire stays empty.
func TestWriteProfileEditRejectsInvalidBeforeIO(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	f.seed(lodTestSector, lodBaseSector())

	longName := strings.Repeat("x", 25)
	badDPI, badY := 50, 50000 // X below 100; Y above MaxDPI (44000)
	badLOD := 0
	badRate := 1500
	for _, tc := range []struct {
		name string
		edit ProfileEdit
		want string
	}{
		{"name too long", ProfileEdit{Name: &longName}, "name too long"},
		{"DPI too low", ProfileEdit{DPIX: &badDPI}, "DPI must be"},
		{"DPIY too high", ProfileEdit{DPIY: &badY}, "DPI must be"},
		{"LOD out of range", ProfileEdit{LOD: &badLOD}, "lift-off distance must be"},
		{"rate unsupported", ProfileEdit{RateHz: &badRate}, "unsupported polling rate"},
	} {
		err := dev.WriteProfileEdit(lodTestSector, tc.edit)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want an error containing %q, got %v", tc.name, tc.want, err)
		}
	}
	if begins, _, _, reads := f.counts(); begins != 0 || reads != 0 {
		t.Errorf("invalid edit performed IO: begins=%d reads=%d, want 0", begins, reads)
	}
}

// TestWriteProfileEditRecoveryRestoresOriginal pins the recoverable-copy
// contract for the combined edit: when the patched write's verification
// fails, the original sector is written back from the copy held before the
// overwrite, and the error says precisely that the recovery succeeded.
func TestWriteProfileEditRecoveryRestoresOriginal(t *testing.T) {
	dev, f, done := newLodSectorFake(t)
	defer done()
	dev.Timeout = 2 * time.Second
	orig := lodBaseSector()
	f.seed(lodTestSector, orig)
	f.corrupt = func(txn int) bool { return txn == 1 } // corrupt the first write's read-back only

	x := 1600
	err := dev.WriteProfileEdit(lodTestSector, ProfileEdit{DPIX: &x})
	if err == nil {
		t.Fatal("corrupt verification read-back did not surface")
	}
	if !strings.Contains(err.Error(), "original sector restored") {
		t.Errorf("err = %v, want the recovered-original wording", err)
	}
	got := f.stored(lodTestSector)
	if string(got) != string(orig) {
		t.Errorf("sector after recovery does not match the original")
	}
	if begins, _, _, _ := f.counts(); begins != 2 {
		t.Errorf("begins = %d, want 2 (the failed write plus the recovery write)", begins)
	}
}

// TestWriteProfileEditFactoryTailToleranceOnlyWithLOD pins the factory-ROM
// rule for the combined edit: a 0xFFFF tail is tolerated only when the LOD
// field is present (the layout gate still runs), and refused otherwise —
// the read path for name/DPI/rate-only edits demands a computed CRC.
func TestWriteProfileEditFactoryTailToleranceOnlyWithLOD(t *testing.T) {
	t.Run("LOD field present: tolerated", func(t *testing.T) {
		dev, f, done := newLodSectorFake(t)
		defer done()
		dev.Timeout = 2 * time.Second
		orig := lodBaseSector()
		orig[253], orig[254] = 0xFF, 0xFF
		f.seed(lodTestSector, orig)

		lod := LODMedium
		if err := dev.WriteProfileEdit(lodTestSector, ProfileEdit{LOD: &lod}); err != nil {
			t.Fatalf("factory-tail sector with valid layout and LOD field: %v", err)
		}
		got := f.stored(lodTestSector)
		if got[8] != LODMedium {
			t.Errorf("record 1 LOD byte = %#02x, want %#02x (Medium)", got[8], LODMedium)
		}
		wantCRC := crc16(got[:253])
		if uint16(got[253])<<8|uint16(got[254]) != wantCRC {
			t.Errorf("CRC tail = %#04x, want the recomputed %#04x (the 0xFFFF factory tail must not survive the write)", uint16(got[253])<<8|uint16(got[254]), wantCRC)
		}
	})
	t.Run("no LOD field: refused", func(t *testing.T) {
		dev, f, done := newLodSectorFake(t)
		defer done()
		dev.Timeout = 2 * time.Second
		orig := lodBaseSector()
		orig[253], orig[254] = 0xFF, 0xFF
		f.seed(lodTestSector, orig)

		name := "Gaming"
		err := dev.WriteProfileEdit(lodTestSector, ProfileEdit{Name: &name})
		if err == nil || !strings.Contains(err.Error(), "CRC mismatch") {
			t.Fatalf("name-only edit on a factory-tail sector: want CRC mismatch, got %v", err)
		}
		if begins, _, _, _ := f.counts(); begins != 0 {
			t.Errorf("refused edit performed %d begin-writes, want 0", begins)
		}
	})
}

// ---------------------------------------------------------------------------
// Layout-evidence units
// ---------------------------------------------------------------------------

// TestProfileStageLODPins pins the display helper: the established layout
// reports record 1's LOD; a stage with no LOD set (0x00), a layout that is
// not established, or a too-small sector all report ok=false so callers show
// nothing rather than a guess.
func TestProfileStageLODPins(t *testing.T) {
	base := lodBaseSector()
	if lod, ok := ProfileStageLOD(base); !ok || lod != LODLow {
		t.Errorf("ProfileStageLOD(base) = (%d, %v), want (1, true)", lod, ok)
	}

	noLOD := append([]byte(nil), base...)
	noLOD[8] = 0x00 // record 0's value: no LOD set
	if lod, ok := ProfileStageLOD(noLOD); ok || lod != 0 {
		t.Errorf("ProfileStageLOD with LOD byte 0x00 = (%d, %v), want (0, false)", lod, ok)
	}

	badLayout := append([]byte(nil), base...)
	badLayout[13] = 0x07 // a record LOD byte outside 0x00..0x03
	if _, ok := ProfileStageLOD(badLayout); ok {
		t.Errorf("ProfileStageLOD with an unestablished layout must report ok=false")
	}

	if _, ok := ProfileStageLOD(base[:27]); ok {
		t.Errorf("ProfileStageLOD on a too-small sector must report ok=false")
	}
}

// TestLodLayoutEvidenceTooSmall pins the size gate directly: the evidence
// needs all five records (bytes 3..27), so a payload shorter than that is
// refused with the exact missing evidence. (WriteProfileLOD cannot reach
// this branch — the SectorSize gate fires first — hence the direct unit.)
func TestLodLayoutEvidenceTooSmall(t *testing.T) {
	err := lodLayoutEvidence(make([]byte, 27))
	if err == nil || !strings.Contains(err.Error(), "too small for the five 5-byte DPI stage records") {
		t.Errorf("lodLayoutEvidence(27 bytes) = %v, want the size refusal", err)
	}
	if err := lodLayoutEvidence(lodBaseSector()); err != nil {
		t.Errorf("lodLayoutEvidence(base) = %v, want nil", err)
	}
}
