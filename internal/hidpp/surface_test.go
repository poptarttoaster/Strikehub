package hidpp

import (
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

// The tests in this file are hermetic (same socketpair pattern as
// devicename_test.go): the fake side serves ModeStatus (0x8090) and
// BunnyHopping (0x80E0) exactly as the live device answered during the
// 2026-12-16 verification session — fn0 get returns [version, status1, …]
// with the surface mode in status1 bits 1-2, fn1 set takes
// [0x00, status1, 0x00, 0x06], and bunny-hop fn2 takes a single ms/10 byte.
// Invariants under test: the fn1 write is a read-modify-write that carries
// every non-surface bit of status1 through, an unchanged mode is skipped
// (no write at all), a read-back mismatch fails the setter, and bunny-hop
// values outside 0 / 100..1000 step 10 never reach the wire.

// surfaceFake is the test side of one socketpair serving 0x8090 + 0x80E0.
type surfaceFake struct {
	t *testing.T
	w *os.File

	mu          sync.Mutex
	status1     byte // ModeStatus status1 the fake reports/accepts
	version     byte // ModeStatus feature version echoed by fn0
	surfaceIdx  byte // runtime index for 0x8090 (0 = absent)
	bhopIdx     byte // runtime index for 0x80E0 (0 = absent)
	ignoreWrite bool // when true, fn1 writes do not change status1
	bhopErr     bool // when true, fn2 bunny-hop writes are rejected

	writes   [][]byte // fn1 writes to ModeStatus, in order (params)
	bhopSeen []byte   // fn2 bunny-hop bytes, in order
}

func newSurfaceFake(t *testing.T) (*Device, *surfaceFake, func()) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	devSide := os.NewFile(uintptr(fds[0]), "surface-fake-dev")
	fakeSide := os.NewFile(uintptr(fds[1]), "surface-fake-test")
	f := &surfaceFake{
		t: t, w: fakeSide,
		status1: 0x02, // On, the verified live baseline
		version: 0x03,
		// Index choices are arbitrary but distinct from 0x00 (IRoot) and
		// from each other, mirroring a real feature table.
		surfaceIdx: 0x04,
		bhopIdx:    0x05,
	}
	dev := NewDevice(devSide, "/dev/fake-hidraw", 0xFF)
	go f.serve()
	return dev, f, func() {
		dev.Close()
		fakeSide.Close()
	}
}

func (f *surfaceFake) serve() {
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
		fn := fnRaw >> 4 // wire byte carries (function << 4) | softwareID
		switch {
		case idx == 0x00 && fn == 0x00:
			// IRoot getFeature: serve the configured indices; 0 = absent.
			if len(params) >= 2 {
				id := uint16(params[0])<<8 | uint16(params[1])
				switch id {
				case FeatModeStatus:
					f.respond(idx, fnRaw, f.surfaceIdx, 0x00)
				case FeatBunnyHop:
					f.respond(idx, fnRaw, f.bhopIdx, 0x00)
				default:
					f.respond(idx, fnRaw, 0x00, 0x00)
				}
			} else {
				f.respond(idx, fnRaw, 0x00, 0x00)
			}
		case idx == f.surfaceIdx && fn == 0x00:
			// ModeStatus get: [version, status1, …].
			f.mu.Lock()
			s1 := f.status1
			f.mu.Unlock()
			f.respond(idx, fnRaw, f.version, s1)
		case idx == f.surfaceIdx && fn == 0x01:
			// ModeStatus set: [field0, status1, changeMask0, changeMask1].
			// The long report is zero-padded to a fixed size, so only the
			// first 4 params are meaningful; record just those.
			f.mu.Lock()
			if len(params) >= 4 {
				f.writes = append(f.writes, append([]byte(nil), params[:4]...))
				if !f.ignoreWrite {
					f.status1 = params[1]
				}
			}
			f.mu.Unlock()
			f.respond(idx, fnRaw) // ack with no payload
		case idx == f.bhopIdx && fn == 0x02:
			// BunnyHopping set: one ms/10 byte.
			f.mu.Lock()
			reject := f.bhopErr
			if len(params) >= 1 {
				f.bhopSeen = append(f.bhopSeen, params[0])
			}
			f.mu.Unlock()
			if reject {
				f.write([]byte{ReportLong, 0xFF, errMarkerV20, idx, fnRaw, 0x03})
			} else {
				f.respond(idx, fnRaw)
			}
		case idx == f.bhopIdx && fn == 0x00:
			// The real device has no getter: fn0 reads zeros.
			f.respond(idx, fnRaw, 0x00, 0x00, 0x00, 0x00)
		default:
			f.write([]byte{ReportLong, 0xFF, errMarkerV20, idx, fnRaw, 0x09})
		}
	}
}

func (f *surfaceFake) respond(idx, fnByte byte, params ...byte) {
	resp := []byte{ReportLong, 0xFF, idx, fnByte}
	resp = append(resp, params...)
	f.write(resp)
}

func (f *surfaceFake) write(resp []byte) {
	if _, err := f.w.Write(resp); err != nil {
		f.t.Errorf("surface fake write: %v", err)
	}
}

// recorded returns copies of the fake's write/bhop logs.
func (f *surfaceFake) recorded() (writes [][]byte, bhop []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writes = append([][]byte(nil), f.writes...)
	bhop = append([]byte(nil), f.bhopSeen...)
	return
}

// TestGamingSurfaceRoundTrip pins the verified wire sequence: setting the
// mode writes fn1 [0x00, status1, 0x00, 0x06] and the read-back agrees.
func TestGamingSurfaceRoundTrip(t *testing.T) {
	dev, f, done := newSurfaceFake(t)
	defer done()

	// Baseline: status1 = 0x02 → surface mode On (bits 1-2 = 0b10).
	got, err := dev.GamingSurface()
	if err != nil {
		t.Fatalf("GamingSurface: %v", err)
	}
	if got != SurfaceOn {
		t.Errorf("GamingSurface = %d, want %d (On)", got, SurfaceOn)
	}

	if err := dev.SetGamingSurface(SurfaceOff); err != nil {
		t.Fatalf("SetGamingSurface(Off): %v", err)
	}
	got, err = dev.GamingSurface()
	if err != nil {
		t.Fatalf("GamingSurface after set: %v", err)
	}
	if got != SurfaceOff {
		t.Errorf("GamingSurface = %d, want %d (Off)", got, SurfaceOff)
	}

	writes, _ := f.recorded()
	if len(writes) != 1 {
		t.Fatalf("fn1 writes = %d, want 1", len(writes))
	}
	// Off = 0b10 in the 2-bit field at bits 2:1 → 0b100 within status1.
	want := []byte{0x00, 0x04, 0x00, 0x06}
	if string(writes[0]) != string(want) {
		t.Errorf("fn1 write = % x, want % x", writes[0], want)
	}
}

// TestGamingSurfaceRMWCarriesOtherBits is the load-bearing invariant: the
// fn1 write replaces the whole status1 byte, so bits outside the surface
// field (bit 0 here, bits 3-7 always) must survive the write. The live
// device's captures show bits 3-7 as 0 but the purpose is unknown, so the
// setter must not clobber them.
func TestGamingSurfaceRMWCarriesOtherBits(t *testing.T) {
	dev, f, done := newSurfaceFake(t)
	defer done()

	f.mu.Lock()
	f.status1 = 0b1000_1001 // bit 0 set, bits 3-7 set, surface field = Auto
	f.mu.Unlock()

	if err := dev.SetGamingSurface(SurfaceOff); err != nil {
		t.Fatalf("SetGamingSurface(Off): %v", err)
	}
	writes, _ := f.recorded()
	if len(writes) != 1 {
		t.Fatalf("fn1 writes = %d, want 1", len(writes))
	}
	want := []byte{0x00, 0b1000_1101, 0x00, 0x06} // only bits 1-2 changed
	if string(writes[0]) != string(want) {
		t.Errorf("fn1 write = %08b, want %08b (non-surface bits carried through)", writes[0][1], want[1])
	}
}

// TestGamingSurfaceSkipUnchanged pins the reconnect discipline: re-applying
// the mode the device already reports must not write the feature at all.
func TestGamingSurfaceSkipUnchanged(t *testing.T) {
	dev, f, done := newSurfaceFake(t)
	defer done()

	// Baseline is On; setting On again must skip the write.
	if err := dev.SetGamingSurface(SurfaceOn); err != nil {
		t.Fatalf("SetGamingSurface(On): %v", err)
	}
	writes, _ := f.recorded()
	if len(writes) != 0 {
		t.Errorf("fn1 writes = %d, want 0 (unchanged mode must be skipped)", len(writes))
	}
}

// TestGamingSurfaceReadBackMismatch verifies review M2: a write the device
// does not actually apply must fail the setter instead of being reported as
// success (the fake ignores fn1 writes).
func TestGamingSurfaceReadBackMismatch(t *testing.T) {
	dev, f, done := newSurfaceFake(t)
	defer done()

	f.mu.Lock()
	f.ignoreWrite = true
	f.mu.Unlock()

	err := dev.SetGamingSurface(SurfaceOff)
	if err == nil {
		t.Fatal("SetGamingSurface(Off) succeeded despite the device keeping the old mode")
	}
	if !strings.Contains(err.Error(), "read-back mismatch") {
		t.Errorf("error = %v, want a read-back mismatch", err)
	}
}

// TestGamingSurfaceModeRange pins validation: modes outside 0..2 never reach
// the wire.
func TestGamingSurfaceModeRange(t *testing.T) {
	dev, f, done := newSurfaceFake(t)
	defer done()

	for _, mode := range []int{-1, 3, 255} {
		if err := dev.SetGamingSurface(mode); err == nil {
			t.Errorf("SetGamingSurface(%d) succeeded, want range error", mode)
		}
	}
	writes, _ := f.recorded()
	if len(writes) != 0 {
		t.Errorf("fn1 writes = %d, want 0 (invalid modes must not write)", len(writes))
	}
}

// TestBunnyHopWireBytes pins the verified encoding: fn2 with a single byte
// = ms/10, 0 = off. Values observed live: 100 ms → 0x0A, 1000 ms → 0x64.
func TestBunnyHopWireBytes(t *testing.T) {
	dev, f, done := newSurfaceFake(t)
	defer done()

	cases := []struct {
		ms   int
		byte byte
	}{
		{0, 0x00},    // off
		{100, 0x0A},  // minimum
		{250, 0x19},  // mid range
		{1000, 0x64}, // maximum
	}
	for _, c := range cases {
		if err := dev.SetHostBunnyHopMs(c.ms); err != nil {
			t.Fatalf("SetHostBunnyHopMs(%d): %v", c.ms, err)
		}
	}
	_, seen := f.recorded()
	if len(seen) != len(cases) {
		t.Fatalf("fn2 writes = %d, want %d", len(seen), len(cases))
	}
	for i, c := range cases {
		if seen[i] != c.byte {
			t.Errorf("SetHostBunnyHopMs(%d) wrote byte 0x%02x, want 0x%02x", c.ms, seen[i], c.byte)
		}
	}
}

// TestBunnyHopValidation pins that values outside 0 / 100..1000 step 10 are
// rejected before any wire traffic: they cannot be encoded in the ms/10 byte.
func TestBunnyHopValidation(t *testing.T) {
	dev, f, done := newSurfaceFake(t)
	defer done()

	for _, ms := range []int{-10, 50, 90, 105, 995, 1005, 1500} {
		if err := dev.SetHostBunnyHopMs(ms); err == nil {
			t.Errorf("SetHostBunnyHopMs(%d) succeeded, want range error", ms)
		}
	}
	_, seen := f.recorded()
	if len(seen) != 0 {
		t.Errorf("fn2 writes = %d, want 0 (invalid values must not write)", len(seen))
	}
}

// TestSurfaceAbsentFeatures pins the absent-vs-transient discipline: when
// IRoot reports index 0 for a feature, the setters return a plain
// ErrUnsupported (callers skip it silently); a failed feature lookup must
// NOT be misreported as absence.
func TestSurfaceAbsentFeatures(t *testing.T) {
	dev, f, done := newSurfaceFake(t)
	defer done()

	f.mu.Lock()
	f.surfaceIdx, f.bhopIdx = 0, 0
	f.mu.Unlock()

	if _, err := dev.GamingSurface(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("GamingSurface on absent feature = %v, want ErrUnsupported", err)
	}
	if err := dev.SetGamingSurface(SurfaceOff); !errors.Is(err, ErrUnsupported) {
		t.Errorf("SetGamingSurface on absent feature = %v, want ErrUnsupported", err)
	}
	if err := dev.SetHostBunnyHopMs(250); !errors.Is(err, ErrUnsupported) {
		t.Errorf("SetHostBunnyHopMs on absent feature = %v, want ErrUnsupported", err)
	}
}
