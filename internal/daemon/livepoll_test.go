package daemon

import (
	"os"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"strikehub/internal/hidpp"
)

// The test in this file is hermetic (review L2): a socket pair stands in for
// the mouse, so the periodic live refresh can be driven without hardware.
// Invariant under test: refreshLive — the pollLoop's every-30 s read —
// consumes only the current DPI, so it must use the lightweight single-get
// (CurrentDPI) and never page the DPI capability list. The old DPI() poll
// issued a list request every cycle (and up to 16 page requests on the
// extended feature) for Min/Max/Step values nothing consumes; the snapshot
// gets those from the one-shot readState at connect instead.

// dpiPollFake answers the IRoot feature lookups refreshLive needs and counts
// every request to the classic DPI feature (0x2201 at index 1): list reads
// (fn 0x01) versus current-DPI gets (fn 0x02).
type dpiPollFake struct {
	t *testing.T
	w *os.File

	mu        sync.Mutex
	listReads int
	dpiGets   int
}

func (f *dpiPollFake) serve() {
	buf := make([]byte, 64)
	for {
		n, err := f.w.Read(buf)
		if err != nil {
			return // device side closed: the test is over
		}
		req := buf[:n]
		if len(req) < 4 || req[0] != 0x11 {
			continue
		}
		idx, fnByte, params := req[2], req[3], req[4:]
		switch {
		case idx == 0x00 && fnByte>>4 == 0x00 && len(params) >= 2: // IRoot: feature lookup
			id := uint16(params[0])<<8 | uint16(params[1])
			if id == 0x2201 { // classic adjustable DPI at index 1
				f.respond(idx, fnByte, 0x01, 0x00)
			} else { // everything else absent
				f.respond(idx, fnByte, 0x00, 0x00)
			}
		case idx == 0x01 && fnByte>>4 == 0x01: // classic DPI: get capability list
			f.mu.Lock()
			f.listReads++
			f.mu.Unlock()
			// A valid single-value list ending in the zero terminator.
			f.respond(idx, fnByte, 0x00, 0x03, 0x20, 0x00, 0x00)
		case idx == 0x01 && fnByte>>4 == 0x02: // classic DPI: get current
			f.mu.Lock()
			f.dpiGets++
			f.mu.Unlock()
			// CurrentDPI reads the big-endian word at payload offset 1: 800.
			f.respond(idx, fnByte, 0x00, 0x03, 0x20, 0x00, 0x00)
		default:
			f.respond(idx, fnByte, 0x00)
		}
	}
}

func (f *dpiPollFake) respond(idx, fnByte byte, params ...byte) {
	resp := []byte{0x11, 0xFF, idx, fnByte}
	resp = append(resp, params...)
	if _, err := f.w.Write(resp); err != nil {
		f.t.Errorf("dpi poll fake write: %v", err)
	}
}

// TestRefreshLiveUsesLightweightDPIRead pins review L2 at the poll: the
// periodic refresh reads the current DPI with a single get and touches no
// capability-list page, and the value still lands in the live cache.
func TestRefreshLiveUsesLightweightDPIRead(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	devSide := os.NewFile(uintptr(fds[0]), "dpi-poll-dev")
	fakeSide := os.NewFile(uintptr(fds[1]), "dpi-poll-test")
	f := &dpiPollFake{t: t, w: fakeSide}
	dev := hidpp.NewDevice(devSide, "/dev/fake-hidraw", 0xFF)
	dev.Timeout = 5 * 1e9 // 5 s: a missed reply must fail the test, not hang it
	go f.serve()
	defer func() {
		dev.Close()
		fakeSide.Close()
	}()

	// New does not start the loops (Start does), so no background health
	// check races the fake; injection follows the rapidoff_test pattern.
	d := silentDaemon(t)
	d.devMu.Lock()
	d.dev = dev
	d.devMu.Unlock()
	d.mu.Lock()
	d.connected = true
	d.mu.Unlock()

	if err := d.refreshLive(); err != nil {
		t.Fatalf("refreshLive: %v", err)
	}

	f.mu.Lock()
	list, gets := f.listReads, f.dpiGets
	f.mu.Unlock()
	if list != 0 {
		t.Errorf("refreshLive issued %d DPI capability-list reads, want 0 (use CurrentDPI, not DPI)", list)
	}
	if gets != 1 {
		t.Errorf("refreshLive issued %d current-DPI gets, want 1", gets)
	}

	d.mu.Lock()
	live := d.liveDPI
	d.mu.Unlock()
	if live != 800 {
		t.Errorf("liveDPI = %d, want 800 from the fake's current-DPI reply", live)
	}
}
