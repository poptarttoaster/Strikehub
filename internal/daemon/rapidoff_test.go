package daemon

import (
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"strikehub/internal/hidpp"
	"strikehub/internal/store"
)

// The tests in this file are hermetic (review M6): a socket pair stands in
// for the hidraw node and a responder goroutine speaks the wire protocol the
// software-mode apply path uses — IRoot feature lookup, classic DPI (0x2201),
// classic report rate (0x8060) and the analog buttons (0x1B0C). The fake
// rejects a rapid-trigger level-0 write the way the tested firmware does
// (hardware evidence in docs/reliability-pass.md section 6: the level-0 "off"
// write is refused and the device stays at level 1), so the invariant under
// test — the rejected command is never sent, even for older saved settings —
// is exercisable without hardware.

// analogWireSet is one analog set call as it arrived on the wire.
type analogWireSet struct {
	button, actuation, rapid, haptics int
}

// fakeApplyMouse is the test side of the socket pair. It tracks the
// "hardware" state read-backs observe, records every analog set call, and
// rejects a rapid-trigger level-0 write like the tested firmware does. It
// also serves the gaming-surface (0x8090) and bunny-hop (0x80E0) features
// and records their writes, so the surface/bhop apply and setter paths are
// exercisable without hardware.
type fakeApplyMouse struct {
	t *testing.T
	w *os.File

	mu         sync.Mutex
	hwDPI      int
	rateHz     int
	analog     [2][3]int // actuation, rapid, haptics per button
	analogSets []analogWireSet
	rejected   []analogWireSet // level-0 rapid writes the fake refused

	// Gaming surface (ModeStatus 0x8090) and bunny hop (0x80E0).
	surface1      byte     // status1 the fake reports/accepts (bits 1-2 = mode)
	surfaceWrites [][]byte // fn1 ModeStatus writes as received (params[:4])
	bhopBytes     []byte   // fn2 bunny-hop bytes as received
	// noSurface/noBhop make IRoot report the feature absent (index 0), so
	// the daemon's ErrUnsupported silent-skip discipline is testable.
	noSurface bool
	noBhop    bool

	// Extended DPI + lift-off distance (0x2202 at index 8). extDPILOD
	// opts the feature in (default off: the tests above run against the
	// classic 0x2201 wire). extCaps is the sensor-capabilities byte fn1
	// reports (bit 0 = independent DPI_Y, bit 1 = LOD control; newApplyFake
	// defaults it to 0x03). hwDPIY/lodByte are the Y axis and the fn5 LOD
	// byte the fake reports — the LOD byte is the documented stale getter,
	// so tests script it independently of the fn6 writes. lodErrCode, when
	// non-zero, refuses every fn6 write with that device error code;
	// lodWrites records the fn6 parameter sets as received
	// ([sensor, Xhi, Xlo, Yhi, Ylo, lod]).
	extDPILOD  bool
	extCaps    byte
	hwDPIY     int
	lodByte    byte
	lodErrCode byte
	lodWrites  [][]byte
}

func (f *fakeApplyMouse) serve() {
	buf := make([]byte, 64)
	for {
		n, err := f.w.Read(buf)
		if err != nil {
			return // socket closed: the test is over
		}
		req := buf[:n]
		if len(req) < 4 || req[0] != 0x11 {
			continue
		}
		idx, fn, params := req[2], req[3]>>4, req[4:]
		switch {
		case idx == 0x00 && fn == 0 && len(params) >= 2: // IRoot: feature lookup
			id := uint16(params[0])<<8 | uint16(params[1])
			f.mu.Lock()
			noSurface, noBhop, extDPILOD := f.noSurface, f.noBhop, f.extDPILOD
			f.mu.Unlock()
			switch id {
			case 0x2201: // classic adjustable DPI at index 1
				f.respond(idx, req[3], 0x01, 0x00)
			case 0x2202: // extended DPI + lift-off distance at index 8 (opt-in)
				if extDPILOD {
					f.respond(idx, req[3], 0x08, 0x00)
				} else {
					f.respond(idx, req[3], 0x00, 0x00) // absent: classic wire only
				}
			case 0x8060: // classic report rate at index 2
				f.respond(idx, req[3], 0x02, 0x00)
			case 0x1B0C: // analog buttons at index 5
				f.respond(idx, req[3], 0x05, 0x00)
			case 0x8090: // ModeStatus (gaming surface) at index 6
				if noSurface {
					f.respond(idx, req[3], 0x00, 0x00) // absent
				} else {
					f.respond(idx, req[3], 0x06, 0x00)
				}
			case 0x80E0: // BunnyHopping at index 7
				if noBhop {
					f.respond(idx, req[3], 0x00, 0x00) // absent
				} else {
					f.respond(idx, req[3], 0x07, 0x00)
				}
			default: // extended DPI/rate, onboard profiles, everything else: absent
				f.respond(idx, req[3], 0x00, 0x00)
			}
		case idx == 0x01 && fn == 0x03 && len(params) >= 3: // classic DPI set
			x := int(params[1])<<8 | int(params[2])
			f.mu.Lock()
			f.hwDPI = x
			f.mu.Unlock()
			f.respond(idx, req[3])
		case idx == 0x01 && fn == 0x02: // classic DPI get
			f.mu.Lock()
			x := f.hwDPI
			f.mu.Unlock()
			f.respond(idx, req[3], 0x00, byte(x>>8), byte(x&0xFF), byte(x>>8), byte(x&0xFF))
		case idx == 0x02 && fn == 0x00: // rate list: 125/250/500/1000 all supported
			f.respond(idx, req[3], 0x0F)
		case idx == 0x02 && fn == 0x01: // rate get
			f.mu.Lock()
			hz := f.rateHz
			f.mu.Unlock()
			f.respond(idx, req[3], rateValueByte(hz))
		case idx == 0x02 && fn == 0x02 && len(params) >= 1: // rate set
			f.mu.Lock()
			f.rateHz = rateValueHz(params[0])
			f.mu.Unlock()
			f.respond(idx, req[3])
		case idx == 0x05 && fn == 0x02 && len(params) >= 1: // analog get
			f.mu.Lock()
			st := f.analog[params[0]]
			f.mu.Unlock()
			f.respond(idx, req[3], 0x00, byte(st[0]<<2), byte(st[1]<<2), byte(st[2]<<2))
		case idx == 0x05 && fn == 0x01 && len(params) >= 4: // analog set
			w := analogWireSet{
				button:    int(params[0]),
				actuation: int(params[1] >> 2),
				rapid:     int(params[2] >> 2),
				haptics:   int(params[3] >> 2),
			}
			if w.rapid == 0 {
				// The tested firmware rejects the level-0 "off" encoding
				// (hardware evidence above): answer with a well-formed
				// HID++ 2.0 error and never apply it.
				f.mu.Lock()
				f.rejected = append(f.rejected, w)
				f.mu.Unlock()
				f.respondError(idx, req[3])
				continue
			}
			f.mu.Lock()
			f.analogSets = append(f.analogSets, w)
			f.analog[w.button] = [3]int{w.actuation, w.rapid, w.haptics}
			f.mu.Unlock()
			f.respond(idx, req[3])
		case idx == 0x06 && fn == 0x00: // ModeStatus get: [version, status1]
			f.mu.Lock()
			s1 := f.surface1
			f.mu.Unlock()
			f.respond(idx, req[3], 0x03, s1)
		case idx == 0x06 && fn == 0x01 && len(params) >= 4: // ModeStatus set
			// [field0, status1, changeMask0, changeMask1]; the write
			// replaces status1, so store it for the read-back.
			f.mu.Lock()
			f.surfaceWrites = append(f.surfaceWrites, append([]byte(nil), params[:4]...))
			f.surface1 = params[1]
			f.mu.Unlock()
			f.respond(idx, req[3])
		case idx == 0x07 && fn == 0x02 && len(params) >= 1: // bunny-hop set: ms/10 byte
			f.mu.Lock()
			f.bhopBytes = append(f.bhopBytes, params[0])
			f.mu.Unlock()
			f.respond(idx, req[3])
		case idx == 0x07 && fn == 0x00: // bunny-hop get: no getter, reads zeros
			f.respond(idx, req[3], 0x00, 0x00, 0x00, 0x00)
		case idx == 0x08 && fn == 0x01: // sensor caps: [_, _, caps] (bit 0 DPI-Y, bit 1 LOD)
			f.mu.Lock()
			caps := f.extCaps
			f.mu.Unlock()
			f.respond(idx, req[3], 0x00, 0x00, caps)
		case idx == 0x08 && fn == 0x05: // current DPI + LOD: 10 params
			f.mu.Lock()
			x, y, lod := f.hwDPI, f.hwDPIY, f.lodByte
			f.mu.Unlock()
			f.respond(idx, req[3], 0x00, byte(x>>8), byte(x&0xFF), 0x00, 0x00,
				byte(y>>8), byte(y&0xFF), 0x00, 0x00, lod)
		case idx == 0x08 && fn == 0x06 && len(params) >= 6: // DPI + LOD set
			f.mu.Lock()
			if f.lodErrCode != 0 {
				code := f.lodErrCode
				f.mu.Unlock()
				f.respondErrorCode(idx, req[3], code)
				continue
			}
			f.hwDPI = int(params[1])<<8 | int(params[2])
			f.hwDPIY = int(params[3])<<8 | int(params[4])
			f.lodByte = params[5]
			f.lodWrites = append(f.lodWrites, append([]byte(nil), params...))
			f.mu.Unlock()
			f.respond(idx, req[3])
		default:
			// Unknown call: a well-formed empty success keeps the daemon
			// from stalling on a timeout.
			f.respond(idx, req[3])
		}
	}
}

// respond writes one long-report success: report id, wildcard device index
// (accepted by Call), the requested feature, the requested function byte
// (echoed, so the software-id nibble matches), then the params.
func (f *fakeApplyMouse) respond(idx, fnByte byte, params ...byte) {
	resp := []byte{0x11, 0xFF, idx, fnByte}
	resp = append(resp, params...)
	if _, err := f.w.Write(resp); err != nil {
		f.t.Errorf("fake mouse write: %v", err)
	}
}

// respondError writes a well-formed HID++ 2.0 error referencing the request.
func (f *fakeApplyMouse) respondError(idx, fnByte byte) {
	f.respondErrorCode(idx, fnByte, 0x09)
}

// respondErrorCode writes a well-formed HID++ 2.0 error carrying the given
// device error code (0x08 busy, 0x09 unsupported, …).
func (f *fakeApplyMouse) respondErrorCode(idx, fnByte, code byte) {
	if _, err := f.w.Write([]byte{0x11, 0xFF, 0x8F, idx, fnByte, code}); err != nil {
		f.t.Errorf("fake mouse write: %v", err)
	}
}

// rateValueByte maps Hz to the classic 0x8060 value byte (hidpp's
// legacyRateValues, mirrored here because it is unexported).
func rateValueByte(hz int) byte {
	switch hz {
	case 125:
		return 8
	case 250:
		return 4
	case 500:
		return 2
	default:
		return 1 // 1000
	}
}

func rateValueHz(v byte) int {
	switch v {
	case 8:
		return 125
	case 4:
		return 250
	case 2:
		return 500
	default:
		return 1000
	}
}

// newApplyFake builds a fake device on a socket pair, without a daemon:
// enough for the pure writer/reader functions under test.
func newApplyFake(t *testing.T) (*hidpp.Device, *fakeApplyMouse, func()) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	devSide := os.NewFile(uintptr(fds[0]), "strikehub-fake-dev")
	testSide := os.NewFile(uintptr(fds[1]), "strikehub-fake-test")

	fm := &fakeApplyMouse{t: t, w: testSide, extCaps: 0x03} // DPI-Y + LOD capability bits set
	dev := hidpp.NewDevice(devSide, "/dev/fake-hidraw", 0xFF)
	dev.Timeout = 10 * time.Second

	go fm.serve()

	return dev, fm, func() {
		dev.Close()
		testSide.Close()
	}
}

// newApplyFakeDaemon builds a daemon that believes it is connected to the
// fake mouse, with the config directory redirected to a temp dir so
// persistence is observable and isolated.
func newApplyFakeDaemon(t *testing.T) (*Daemon, *fakeApplyMouse, func()) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	dev, fm, closeFn := newApplyFake(t)
	d := silentDaemon(t)
	d.devMu.Lock()
	d.dev = dev
	d.devMu.Unlock()
	d.mu.Lock()
	d.cfg.Mode = store.ModeSoftware
	d.connected = true
	d.mu.Unlock()

	return d, fm, closeFn
}

// TestApplyAnalogSetRapidOffSkipsWire pins review M6 at the writer: a
// rapid-off request must not put the rejected level-0 command on the wire —
// not even as a "try and fall back" — and must not produce warnings (which
// would feed the retry engine). The other analog settings still apply, and
// the device's rapid level stays where it is.
func TestApplyAnalogSetRapidOffSkipsWire(t *testing.T) {
	dev, fm, done := newApplyFake(t)
	defer done()

	// Seed the device: rapid sits at level 1, as the tested firmware keeps
	// it (a level-0 write never lands there).
	fm.mu.Lock()
	fm.analog[0] = [3]int{1, 1, 0}
	fm.mu.Unlock()

	warns := applyAnalogSet(dev, 0, store.AnalogSet{Actuation: 2, Rapid: 3, RapidOff: true, Haptics: 1})
	if len(warns) != 0 {
		t.Errorf("rapid-off must not produce warnings (no retry churn), got %v", warns)
	}

	fm.mu.Lock()
	sets := append([]analogWireSet(nil), fm.analogSets...)
	rej := append([]analogWireSet(nil), fm.rejected...)
	st := fm.analog[0]
	fm.mu.Unlock()

	if len(rej) != 0 {
		t.Errorf("the rejected level-0 write reached the wire: %+v", rej)
	}
	for _, s := range sets {
		if s.rapid == 0 {
			t.Errorf("level-0 rapid write on the wire: %+v", s)
		}
	}
	if len(sets) != 2 {
		t.Errorf("want exactly the actuation and haptics sets (rapid skipped), got %+v", sets)
	}
	if st[0] != 2 || st[1] != 1 || st[2] != 1 {
		t.Errorf("device state = %v, want actuation 2, rapid untouched at 1, haptics 1", st)
	}
}

// TestApplyAnalogSetRapidOnWritesLevel pins the other half of review M6:
// rapid-on writes still reach the wire at the requested level, so skipping
// the off encoding does not disable the verified rapid-trigger path.
func TestApplyAnalogSetRapidOnWritesLevel(t *testing.T) {
	dev, fm, done := newApplyFake(t)
	defer done()

	fm.mu.Lock()
	fm.analog[1] = [3]int{1, 1, 0}
	fm.mu.Unlock()

	warns := applyAnalogSet(dev, 1, store.AnalogSet{Actuation: 2, Rapid: 4, Haptics: 1})
	if len(warns) != 0 {
		t.Errorf("rapid-on apply must be clean, got %v", warns)
	}

	fm.mu.Lock()
	sets := append([]analogWireSet(nil), fm.analogSets...)
	st := fm.analog[1]
	fm.mu.Unlock()

	var sawRapid4 bool
	for _, s := range sets {
		if s.rapid == 0 {
			t.Errorf("level-0 rapid write on the wire: %+v", s)
		}
		if s.button == 1 && s.rapid == 4 {
			sawRapid4 = true
		}
	}
	if !sawRapid4 {
		t.Errorf("rapid level 4 never written on the wire: %+v", sets)
	}
	if st[0] != 2 || st[1] != 4 || st[2] != 1 {
		t.Errorf("device state = %v, want {2 4 1}", st)
	}
}

// TestLegacyRapidOffApplyNoRetryChurn pins review M6 through the real apply
// engine: an older saved config with RapidOff=true (the shape a pre-M6
// config stored — off with a zero rapid level) applies cleanly. The rejected
// command never reaches the wire, the off request produces no warning and no
// pending state (so the retry engine never churns on it), and every other
// desired setting — DPI, rate, both buttons' actuation and haptics — is
// written and confirmed.
func TestLegacyRapidOffApplyNoRetryChurn(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	d.mu.Lock()
	d.cfg.Software.DPIX, d.cfg.Software.DPIY = 800, 600
	d.cfg.Software.RateHz = 1000
	d.cfg.Software.AnalogL = store.AnalogSet{Actuation: 2, Rapid: 3, Haptics: 1}
	d.cfg.Software.AnalogR = store.AnalogSet{Actuation: 2, Rapid: 0, RapidOff: true, Haptics: 0}
	d.mu.Unlock()

	// The fake starts away from the desired state so the test proves the
	// writes happened; button 1's rapid stays at level 1, as the firmware
	// keeps it.
	fm.mu.Lock()
	fm.hwDPI = 400
	fm.rateHz = 500
	fm.analog = [2][3]int{{1, 1, 0}, {1, 1, 0}}
	fm.mu.Unlock()

	warn, err := d.applyPolicyTracked()
	if err != nil || warn != "" {
		t.Fatalf("legacy rapid-off apply must be clean: warn=%q err=%v", warn, err)
	}

	d.mu.Lock()
	pending, why, attempts := d.pending, d.pendingWhy, d.pendingAttempts
	d.mu.Unlock()
	if pending || why != "" || attempts != 0 {
		t.Errorf("legacy rapid-off left the retry engine busy: pending=%v why=%q attempts=%d", pending, why, attempts)
	}

	fm.mu.Lock()
	sets := append([]analogWireSet(nil), fm.analogSets...)
	rej := append([]analogWireSet(nil), fm.rejected...)
	stL, stR := fm.analog[0], fm.analog[1]
	dpi, hz := fm.hwDPI, fm.rateHz
	fm.mu.Unlock()

	if len(rej) != 0 {
		t.Errorf("the rejected level-0 write reached the wire: %+v", rej)
	}
	var rSets int
	for _, s := range sets {
		if s.rapid == 0 {
			t.Errorf("level-0 rapid write on the wire: %+v", s)
		}
		if s.button == 1 {
			rSets++
		}
	}
	if rSets != 2 {
		t.Errorf("button 1 must get exactly the actuation and haptics sets (rapid-off skipped), got %d: %+v", rSets, sets)
	}
	if stL != ([3]int{2, 3, 1}) {
		t.Errorf("button 0 state = %v, want {2 3 1}", stL)
	}
	if stR[0] != 2 || stR[1] != 1 || stR[2] != 0 {
		t.Errorf("button 1 state = %v, want actuation 2, rapid untouched at 1, haptics 0", stR)
	}
	if dpi != 800 || hz != 1000 {
		t.Errorf("DPI/rate = %d/%d, want 800/1000", dpi, hz)
	}
}

// TestSetAnalogRapidOffStoresWithoutPending pins review M6 at the live
// setter: a rapid-off change is stored (the desired state keeps its shape,
// so an older config and a newer one agree), the rejected command never
// reaches the wire, and the change is confirmed without pending churn —
// the other analog settings still apply.
func TestSetAnalogRapidOffStoresWithoutPending(t *testing.T) {
	d, fm, done := newApplyFakeDaemon(t)
	defer done()

	fm.mu.Lock()
	fm.analog[1] = [3]int{1, 1, 0}
	fm.mu.Unlock()

	warn, err := d.setAnalog(1, analogSetP{Actuation: 2, Rapid: 3, RapidOff: true, Haptics: 1})
	if err != nil {
		t.Fatalf("setAnalog with rapid-off: %v", err)
	}
	if warn != "" {
		t.Errorf("rapid-off must not surface a warning (no retry churn), got %q", warn)
	}

	d.mu.Lock()
	pending := d.pending
	saved := d.cfg.Software.AnalogR
	d.mu.Unlock()
	if pending {
		t.Error("confirmed rapid-off write left pending set")
	}
	if !saved.RapidOff || saved.Actuation != 2 || saved.Haptics != 1 {
		t.Errorf("stored shape = %+v, want the off request preserved with the other settings", saved)
	}

	fm.mu.Lock()
	sets := append([]analogWireSet(nil), fm.analogSets...)
	rej := append([]analogWireSet(nil), fm.rejected...)
	st := fm.analog[1]
	fm.mu.Unlock()

	if len(rej) != 0 {
		t.Errorf("the rejected level-0 write reached the wire: %+v", rej)
	}
	if len(sets) != 2 {
		t.Errorf("want exactly the actuation and haptics sets (rapid skipped), got %+v", sets)
	}
	if st[0] != 2 || st[1] != 1 || st[2] != 1 {
		t.Errorf("device state = %v, want actuation 2, rapid untouched at 1, haptics 1", st)
	}
}
