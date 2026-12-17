package daemon

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"strikehub/internal/hidpp"
	"strikehub/internal/store"
)

// The tests here pin the daemon's WriteProfile path against the review
// findings: the lift-off-distance evidence gate must refuse a sector that
// cannot take the requested LOD before ANY device write — the control-sector
// enabled flag included — so a refused patch leaves the device untouched;
// same-sector field edits combine into ONE flash read-modify-write; a DPI
// patch never resurrects an unpatched axis from the stale profile cache; a
// partial multi-sector outcome (enabled flag landed, sector edit failed) is
// reported precisely and still refreshes the profile cache.

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

// profileSectorFixture builds a 255-byte profile sector with the established
// extended-DPI layout (mirroring the live capture): rate byte, stored stage,
// five [LOD, Xlo, Xhi, Ylo, Yhi] records at bytes 3..27 — record 0 unused,
// record 1 the edited stage (LOD Low, 800/600), records 2..4 Medium 1600/1200
// — and a valid CRC-16 tail.
func profileSectorFixture() []byte {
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
	crc := crc16Fixture(raw[:253])
	raw[253], raw[254] = byte(crc>>8), byte(crc&0xFF)
	return raw
}

// profileCtrlFixture builds the RAM control sector: a 4-byte-per-slot header
// table (sector BE16, enabled flag, pad) for slots 1..5 with the given
// enabled flags, plus a valid CRC tail (writeSector recomputes it anyway).
func profileCtrlFixture(enabled [5]bool) []byte {
	raw := make([]byte, 255)
	for i := 0; i < 5; i++ {
		raw[i*4+1] = byte(i + 1)
		if enabled[i] {
			raw[i*4+2] = 0x01
		}
	}
	crc := crc16Fixture(raw[:253])
	raw[253], raw[254] = byte(crc>>8), byte(crc&0xFF)
	return raw
}

// ---------------------------------------------------------------------------
// Fake device: onboard profile memory (0x8100) over a socket pair
// ---------------------------------------------------------------------------

// profileWriteFake is the test side of a socket pair serving the onboard
// profile memory feature (0x8100) over stored sectors: IRoot lookup,
// ProfileInfo (fn0), mode set (fn1), current sector get/set (fn4/fn3),
// 16-byte sector reads (fn5) and the begin/chunk/commit write transaction
// (fn6/fn7/fn8) staging into the target sector on commit. Sector 0 is the
// RAM control sector; sectors 1..5 the data sectors. corrupt keyed by
// begin-transaction number corrupts the verification read-back of a chosen
// write only. Every wire interaction is logged in order so tests can pin
// call ordering (gate reads before any write, the reload after the sector
// edit). The classic features are deliberately NOT served: refreshLive
// tolerates their failures, and the writeProfile path never touches them.
type profileWriteFake struct {
	t *testing.T
	w *os.File

	mu       sync.Mutex
	sectors  map[int][]byte // data sector number -> stored payload
	ctrl     []byte         // RAM control sector (sector 0)
	info     []byte         // fn0 ProfileInfo params
	corrupt  func(int) bool // begin-transaction number -> corrupt its read-backs
	cur      int            // sector number the device reports as current
	begins   int
	chunks   int
	commits  int
	readReqs int
	staged   []byte
	n        int // true sector length from the begin-write's length word
	log      []string
}

func (f *profileWriteFake) serve() {
	buf := make([]byte, 64)
	for {
		n, err := f.w.Read(buf)
		if err != nil {
			return // socket closed: the test is over
		}
		req := buf[:n]
		if len(req) < 4 || req[0] != hidpp.ReportLong {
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
			if id == hidpp.FeatOnboardProfile {
				index = 0x03
			}
			f.log = append(f.log, "root")
			reply = []byte{hidpp.ReportLong, 0xFF, idx, fnRaw, index, 0x00}
		case idx == 0x03 && fn == 0x00:
			f.log = append(f.log, "info")
			reply = append([]byte{hidpp.ReportLong, 0xFF, idx, fnRaw}, f.info...)
		case idx == 0x03 && fn == 0x01:
			f.log = append(f.log, "mode") // SetOnboardMode
			reply = []byte{hidpp.ReportLong, 0xFF, idx, fnRaw}
		case idx == 0x03 && fn == 0x04:
			f.log = append(f.log, "current")
			reply = []byte{hidpp.ReportLong, 0xFF, idx, fnRaw, byte(f.cur >> 8), byte(f.cur & 0xFF)}
		case idx == 0x03 && fn == 0x03 && len(params) >= 2:
			f.cur = int(params[0])<<8 | int(params[1])
			f.log = append(f.log, "switch")
			reply = []byte{hidpp.ReportLong, 0xFF, idx, fnRaw}
		case idx == 0x03 && fn == 0x05 && len(params) >= 4:
			f.readReqs++
			sec := int(params[0])<<8 | int(params[1])
			off := int(params[2])<<8 | int(params[3])
			src := f.ctrl
			if sec != 0 {
				if s, ok := f.sectors[sec]; ok {
					src = s
				}
			}
			f.log = append(f.log, fmt.Sprintf("read:%d@%d", sec, off))
			page := make([]byte, 16)
			for i := range page {
				if off+i < len(src) {
					page[i] = src[off+i]
				}
			}
			if f.corrupt != nil && f.corrupt(f.begins) {
				page[0] ^= 0xFF
			}
			reply = append([]byte{hidpp.ReportLong, 0xFF, idx, fnRaw}, page...)
		case idx == 0x03 && fn == 0x06 && len(params) >= 2:
			// begin write: [secHi, secLo, 0, 0, nHi, nLo]
			f.begins++
			f.cur = int(params[0])<<8 | int(params[1])
			if len(params) >= 6 {
				f.n = int(params[4])<<8 | int(params[5])
			}
			f.staged = f.staged[:0]
			f.log = append(f.log, fmt.Sprintf("begin:%d", f.cur))
			reply = []byte{hidpp.ReportLong, 0xFF, idx, fnRaw}
		case idx == 0x03 && fn == 0x07:
			f.chunks++
			// A long report pads the tail with zeros past the meaningful
			// chunk bytes; keep only what the begin-write's length allows.
			take := params
			if f.n > 0 && len(f.staged)+len(take) > f.n {
				take = take[:f.n-len(f.staged)]
			}
			f.staged = append(f.staged, take...)
			reply = []byte{hidpp.ReportLong, 0xFF, idx, fnRaw}
		case idx == 0x03 && fn == 0x08:
			f.commits++
			if f.cur == 0 {
				f.ctrl = append([]byte(nil), f.staged...)
			} else {
				f.sectors[f.cur] = append([]byte(nil), f.staged...)
			}
			f.log = append(f.log, fmt.Sprintf("commit:%d", f.cur))
			reply = []byte{hidpp.ReportLong, 0xFF, idx, fnRaw}
		default:
			// Unsupported function: a v2.0 error (0x8F marker), which Call
			// fails fast on.
			reply = []byte{hidpp.ReportLong, 0xFF, 0x8F, idx, fnRaw, 0x09}
		}
		f.mu.Unlock()
		if _, err := f.w.Write(reply); err != nil {
			f.t.Errorf("profile fake write: %v", err)
		}
	}
}

// logIndex returns the index of the first log entry with the given prefix,
// or -1 when absent.
func (f *profileWriteFake) logIndex(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, e := range f.log {
		if strings.HasPrefix(e, prefix) {
			return i
		}
	}
	return -1
}

// newProfileFakeDaemon builds a daemon connected to a socket-pair fake
// serving the onboard profile memory with five valid data sectors and a
// control sector carrying the given enabled flags. The daemon's profile
// cache is seeded to match (validateSlot consults it while connected) and
// config persistence is redirected to a temp dir.
func newProfileFakeDaemon(t *testing.T, enabled [5]bool) (*Daemon, *profileWriteFake, func()) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	devSide := os.NewFile(uintptr(fds[0]), "profile-fake-dev")
	testSide := os.NewFile(uintptr(fds[1]), "profile-fake-test")
	f := &profileWriteFake{
		t:       t,
		w:       testSide,
		sectors: map[int][]byte{},
		// ProfileInfo: model 0x01, count 5, buttons 2, sector size 255
		// (BE16 at p[7..8]).
		info: []byte{0x01, 0x00, 0x00, 0x05, 0x00, 0x02, 0x00, 0x00, 0xFF, 0x00},
		cur:  1,
	}
	for i := 1; i <= 5; i++ {
		f.sectors[i] = profileSectorFixture()
	}
	f.ctrl = profileCtrlFixture(enabled)

	dev := hidpp.NewDevice(devSide, "/dev/fake-hidraw", 0xFF)
	dev.Timeout = 5 * time.Second
	go f.serve()

	d := silentDaemon(t)
	d.devMu.Lock()
	d.dev = dev
	d.devMu.Unlock()
	profs := make([]hidpp.Profile, 0, 5)
	for i := 0; i < 5; i++ {
		p := hidpp.DecodeProfile(i+1, profileSectorFixture())
		p.Index = i + 1
		p.Sector = i + 1
		p.Enabled = enabled[i]
		profs = append(profs, p)
	}
	d.mu.Lock()
	d.cfg.Mode = store.ModeOnboard
	d.connected = true
	d.profiles = profs
	d.mu.Unlock()

	return d, f, func() {
		dev.Close()
		testSide.Close()
	}
}

// ---------------------------------------------------------------------------
// Issue 2: LOD evidence gate before any device write
// ---------------------------------------------------------------------------

// TestWriteProfileLodGateRefusesBeforeAnyWrite pins the core ordering fix:
// a patch carrying both an enabled flag and a LOD whose sector cannot take
// it (corrupt payload: neither a computed CRC nor the factory 0xFFFF tail)
// is refused by the gate BEFORE the control-sector write — zero write
// transactions on the wire, the enabled flag never lands, the data sector
// is untouched.
func TestWriteProfileLodGateRefusesBeforeAnyWrite(t *testing.T) {
	d, f, done := newProfileFakeDaemon(t, [5]bool{true})
	defer done()

	// Corrupt sector 1's payload without re-CRCing: a genuine mismatch.
	f.mu.Lock()
	f.sectors[1][50] ^= 0xFF
	origCtrl := append([]byte(nil), f.ctrl...)
	origSec := append([]byte(nil), f.sectors[1]...)
	f.mu.Unlock()

	yes := true
	high := hidpp.LODHigh
	err := d.writeProfile(1, profilePatch{Enabled: &yes, LOD: &high})
	if err == nil || !strings.Contains(err.Error(), "set lift-off distance") || !strings.Contains(err.Error(), "CRC mismatch") {
		t.Fatalf("corrupt sector: want the LOD gate refusal, got %v", err)
	}

	f.mu.Lock()
	begins, chunks, commits := f.begins, f.chunks, f.commits
	ctrl := append([]byte(nil), f.ctrl...)
	sec := append([]byte(nil), f.sectors[1]...)
	f.mu.Unlock()

	if begins != 0 || chunks != 0 || commits != 0 {
		t.Errorf("refused patch performed %d begin-writes / %d chunks / %d commits, want all 0", begins, chunks, commits)
	}
	if f.logIndex("begin:") >= 0 || f.logIndex("commit:") >= 0 {
		t.Errorf("refused patch wrote to the device: log = %v", f.log)
	}
	if !bytes.Equal(ctrl, origCtrl) {
		t.Error("control sector changed although the patch was refused: the enabled flag must not land before the gate passes")
	}
	if !bytes.Equal(sec, origSec) {
		t.Error("data sector changed although the patch was refused")
	}

	// The gate reads before it refuses: the sector was read (and the
	// evidence checked), just never written.
	if f.readReqs == 0 {
		t.Error("the gate performed no reads: the sector was never examined")
	}
}

// TestWriteProfileLodOutOfRangeNoIO pins the pure-validation layer: an
// out-of-range level is refused before the device session even opens — the
// wire stays completely empty.
func TestWriteProfileLodOutOfRangeNoIO(t *testing.T) {
	d, f, done := newProfileFakeDaemon(t, [5]bool{true})
	defer done()

	bad := 4
	err := d.writeProfile(1, profilePatch{LOD: &bad})
	if err == nil || !strings.Contains(err.Error(), "lift-off distance must be") {
		t.Fatalf("want the range error, got %v", err)
	}
	f.mu.Lock()
	reads, begins, nlog := f.readReqs, f.begins, len(f.log)
	f.mu.Unlock()
	if reads != 0 || begins != 0 || nlog != 0 {
		t.Errorf("out-of-range LOD touched the wire: reads=%d begins=%d log entries=%d, want all 0", reads, begins, nlog)
	}
}

// ---------------------------------------------------------------------------
// Issue 2: combined single read-modify-write
// ---------------------------------------------------------------------------

// TestWriteProfileCombinedSingleRMW pins the combined edit at the daemon
// layer: name + both DPI axes + LOD + rate on one sector apply in ONE flash
// transaction (no control-sector write while Enabled is unset), every
// requested byte lands, every other byte is preserved, the rate-triggered
// reload runs only AFTER the sector edit, and the profile cache is
// refreshed from what the device now holds.
func TestWriteProfileCombinedSingleRMW(t *testing.T) {
	d, f, done := newProfileFakeDaemon(t, [5]bool{true})
	defer done()

	name := "Gaming"
	x, y := 1600, 1200
	lod := hidpp.LODHigh
	hz := 500
	if err := d.writeProfile(1, profilePatch{Name: &name, DPIX: &x, DPIY: &y, LOD: &lod, RateHz: &hz}); err != nil {
		t.Fatalf("writeProfile combined: %v", err)
	}

	f.mu.Lock()
	begins, chunks, commits := f.begins, f.chunks, f.commits
	sec := append([]byte(nil), f.sectors[1]...)
	ctrl := append([]byte(nil), f.ctrl...)
	f.mu.Unlock()

	// One flash transaction for the whole edit: 255 bytes stream as 16
	// chunks (15 full + one 15-byte tail).
	if begins != 1 || commits != 1 || chunks != 16 {
		t.Errorf("combined edit performed begins=%d chunks=%d commits=%d, want 1 / 16 / 1", begins, chunks, commits)
	}
	if f.logIndex("begin:0") >= 0 || f.logIndex("commit:0") >= 0 {
		t.Error("a control-sector write happened although Enabled was unset")
	}
	if !bytes.Equal(ctrl, profileCtrlFixture([5]bool{true})) {
		t.Error("control sector changed although Enabled was unset")
	}

	// Ordering: the gate read the sector before the first write, and the
	// rate-triggered reload only after the sector edit landed.
	if gateRead, firstBegin := f.logIndex("read:1@0"), f.logIndex("begin:1"); gateRead < 0 || firstBegin < 0 || gateRead > firstBegin {
		t.Errorf("gate read (idx %d) must precede the first write (idx %d)", gateRead, firstBegin)
	}
	if commit, mode := f.logIndex("commit:1"), f.logIndex("mode"); commit < 0 || mode < 0 || commit > mode {
		t.Errorf("reload (mode, idx %d) must follow the sector edit (commit:1, idx %d)", mode, commit)
	}
	if f.logIndex("current") < 0 {
		t.Error("ReloadProfile did not consult the current sector")
	}

	// Every requested byte landed.
	if sec[0] != 0x02 {
		t.Errorf("rate byte = %#02x, want 0x02 (500 Hz)", sec[0])
	}
	if sec[8] != hidpp.LODHigh {
		t.Errorf("record 1 LOD byte = %#02x, want %#02x (High)", sec[8], hidpp.LODHigh)
	}
	if dx, dy := int(sec[9])|int(sec[10])<<8, int(sec[11])|int(sec[12])<<8; dx != 1600 || dy != 1200 {
		t.Errorf("record 1 DPI = %d/%d, want 1600/1200", dx, dy)
	}
	wantName := make([]byte, 48)
	for i, r := range []rune(name) {
		wantName[i*2] = byte(r)
		wantName[i*2+1] = byte(r >> 8)
	}
	if !bytes.Equal(sec[160:208], wantName) {
		t.Errorf("name region = % x, want % x", sec[160:208], wantName)
	}
	// Everything else preserved except the patched fields and the CRC tail.
	orig := profileSectorFixture()
	patched := map[int]bool{0: true, 8: true, 9: true, 10: true, 11: true, 12: true, 253: true, 254: true}
	for i := 160; i < 208; i++ {
		patched[i] = true
	}
	for i := range orig {
		if sec[i] != orig[i] && !patched[i] {
			t.Errorf("byte %d changed (%02x -> %02x): only the patched fields and the CRC tail may differ", i, orig[i], sec[i])
		}
	}
	if wantCRC := crc16Fixture(sec[:253]); uint16(sec[253])<<8|uint16(sec[254]) != wantCRC {
		t.Errorf("CRC tail = %#04x, want the recomputed %#04x", uint16(sec[253])<<8|uint16(sec[254]), wantCRC)
	}

	// The cached profile list reflects what the device now holds.
	d.mu.Lock()
	cached := d.profiles[0]
	d.mu.Unlock()
	if cached.Name != name || cached.DPIX != 1600 || cached.DPIY != 1200 || cached.ReportRateHz != 500 || !cached.Enabled {
		t.Errorf("cache not refreshed: slot 1 = %+v, want name %q, 1600/1200, 500 Hz, enabled", cached, name)
	}
}

// TestWriteProfileDpiPerAxisIgnoresStaleCache pins the per-axis contract at
// the daemon layer: a DPIX-only patch writes X and leaves Y at the sector's
// stored value — the stale cached DPIY must never be resurrected into the
// write (the old fill-in behavior did exactly that).
func TestWriteProfileDpiPerAxisIgnoresStaleCache(t *testing.T) {
	d, f, done := newProfileFakeDaemon(t, [5]bool{true})
	defer done()

	// Stale the cache: it believes slot 1 is 800/999 while the sector
	// stores 800/600.
	d.mu.Lock()
	d.profiles[0].DPIY = 999
	d.mu.Unlock()

	x := 1600
	if err := d.writeProfile(1, profilePatch{DPIX: &x}); err != nil {
		t.Fatalf("writeProfile DPIX-only: %v", err)
	}
	f.mu.Lock()
	sec := append([]byte(nil), f.sectors[1]...)
	f.mu.Unlock()

	if dx, dy := int(sec[9])|int(sec[10])<<8, int(sec[11])|int(sec[12])<<8; dx != 1600 || dy != 600 {
		t.Errorf("record 1 DPI = %d/%d, want X patched to 1600 with Y untouched at the sector's 600 (not the stale cache's 999)", dx, dy)
	}
	if sec[8] != 0x01 || sec[0] != 0x03 {
		t.Errorf("LOD byte = %#02x, rate byte = %#02x; want Low (0x01) and 1000 Hz (0x03) untouched", sec[8], sec[0])
	}
}

// ---------------------------------------------------------------------------
// Issue 2: partial multi-sector outcomes and cache refresh
// ---------------------------------------------------------------------------

// TestWriteProfilePartialFailureReportsAndRefreshesCache pins the partial
// outcome: the enabled flag lands in the control sector, then the sector
// edit's verification read-back is corrupt — the edit fails, its recovery
// write restores the original sector, and the error says precisely that the
// enabled flag was set and the original was restored. The profile cache is
// refreshed anyway: the device now holds the enabled flag, and the cache
// must show it.
func TestWriteProfilePartialFailureReportsAndRefreshesCache(t *testing.T) {
	// Slot 1 starts disabled so the cache refresh is observable.
	d, f, done := newProfileFakeDaemon(t, [5]bool{false, false, false, false, false})
	defer done()

	f.mu.Lock()
	// Transaction 1 = the control-sector enabled write (read-back clean),
	// transaction 2 = the data-sector edit (read-back corrupt),
	// transaction 3 = its recovery write (clean).
	f.corrupt = func(txn int) bool { return txn == 2 }
	origSec := append([]byte(nil), f.sectors[1]...)
	f.mu.Unlock()

	yes := true
	x := 1600
	lod := hidpp.LODHigh
	err := d.writeProfile(1, profilePatch{Enabled: &yes, DPIX: &x, LOD: &lod})
	if err == nil {
		t.Fatal("corrupt verification read-back did not surface")
	}
	if !strings.Contains(err.Error(), "enabled flag was set") {
		t.Errorf("err = %v, want the partial-outcome wording (the enabled flag landed before the edit failed)", err)
	}
	if !strings.Contains(err.Error(), "original sector restored") {
		t.Errorf("err = %v, want the recovery wording", err)
	}

	f.mu.Lock()
	begins := f.begins
	ctrl := append([]byte(nil), f.ctrl...)
	sec := append([]byte(nil), f.sectors[1]...)
	f.mu.Unlock()

	if begins != 3 {
		t.Errorf("begins = %d, want 3 (control-sector write, failed edit write, recovery write)", begins)
	}
	// The enabled flag landed in the control sector...
	if ctrl[2] != 0x01 {
		t.Errorf("control sector slot 1 enabled byte = %#02x, want 0x01 (the flag write landed)", ctrl[2])
	}
	// ...while the data sector was restored from the recoverable copy.
	if !bytes.Equal(sec, origSec) {
		t.Error("data sector after recovery does not match the original")
	}

	// The cache was refreshed even though the edit failed: the enabled
	// flag the device now holds must show up in the cached list.
	d.mu.Lock()
	cached := d.profiles[0].Enabled
	d.mu.Unlock()
	if !cached {
		t.Error("cache not refreshed after the partial failure: slot 1 still cached disabled although the device enabled it")
	}
}
