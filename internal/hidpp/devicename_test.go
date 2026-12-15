package hidpp

import (
	"os"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

// The tests in this file are hermetic (review #16): a socketpair stands in
// for the hidraw node and serves the device-name feature (0x0005) — IRoot
// getFeature, the count get, and 16-byte pages at string offsets. Invariant
// under test: pages are consumed in whole 16-byte steps, so consecutive
// pages never overlap and no byte is duplicated at a page boundary (the
// old 15-byte step smeared the hardware's "PRO X2 SUPERSTRIKE" as
// "SUPERSTRIIKE": the page at offset 15 re-sent index 15, the last byte of
// the page at offset 0).

// nameFake is the test side of one socketpair acting as feature 0x0005.
type nameFake struct {
	t *testing.T
	w *os.File

	mu      sync.Mutex
	name    string // the string the fake serves
	offsets []byte // offsets requested via getDeviceName, in order
	calls   int    // total getDeviceName calls
}

func newNameFake(t *testing.T, name string) (*Device, *nameFake, func()) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	devSide := os.NewFile(uintptr(fds[0]), "name-fake-dev")
	fakeSide := os.NewFile(uintptr(fds[1]), "name-fake-test")
	f := &nameFake{t: t, w: fakeSide, name: name}
	dev := NewDevice(devSide, "/dev/fake-hidraw", 0xFF)
	go f.serve()
	return dev, f, func() {
		dev.Close()
		fakeSide.Close()
	}
}

func (f *nameFake) serve() {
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
		// The wire function byte carries (function << 4) | softwareID; the
		// low nibble must be echoed back for Call's reply matching.
		fn := fnRaw >> 4
		switch {
		case idx == 0x00 && fn == 0x00:
			// IRoot getFeature: serve 0x0005 at index 0x03.
			if len(params) >= 2 && uint16(params[0])<<8|uint16(params[1]) == FeatDeviceName {
				f.respond(idx, fnRaw, 0x03, 0x00)
			} else {
				f.respond(idx, fnRaw, 0x00, 0x00) // absent
			}
		case idx == 0x03 && fn == 0x00:
			// getDeviceNameCount: total length.
			f.respond(idx, fnRaw, byte(len(f.name)))
		case idx == 0x03 && fn == 0x01:
			// getDeviceName(offset): a 16-byte page, NUL-padded.
			f.mu.Lock()
			f.calls++
			off := 0
			if len(params) >= 1 {
				off = int(params[0])
				f.offsets = append(f.offsets, params[0])
			}
			page := make([]byte, 16)
			for i := range page {
				if off+i < len(f.name) {
					page[i] = f.name[off+i]
				}
			}
			f.mu.Unlock()
			f.respond(idx, fnRaw, page...)
		default:
			// Unsupported function: a v2.0 error, which Call fails fast on.
			f.write([]byte{ReportLong, 0xFF, errMarkerV20, idx, fnRaw, 0x09})
		}
	}
}

func (f *nameFake) respond(idx, fnByte byte, params ...byte) {
	resp := []byte{ReportLong, 0xFF, idx, fnByte}
	resp = append(resp, params...)
	f.write(resp)
}

func (f *nameFake) write(resp []byte) {
	if _, err := f.w.Write(resp); err != nil {
		f.t.Errorf("name fake write: %v", err)
	}
}

// TestDeviceNameRealCase pins the exact hardware scenario that exposed
// #16: an 18-byte name whose last byte falls mid-page. The assembly must
// reproduce it byte-for-byte and must request pages at offsets 0 and 16 —
// never 15, which overlaps the previous page's final byte.
func TestDeviceNameRealCase(t *testing.T) {
	want := "PRO X2 SUPERSTRIKE"
	dev, f, done := newNameFake(t, want)
	defer done()

	got, err := dev.DeviceName()
	if err != nil {
		t.Fatalf("DeviceName: %v", err)
	}
	if got != want {
		t.Errorf("DeviceName = %q, want %q", got, want)
	}

	f.mu.Lock()
	offsets := append([]byte(nil), f.offsets...)
	f.mu.Unlock()
	if len(offsets) != 2 || offsets[0] != 0 || offsets[1] != 16 {
		t.Errorf("page offsets = %v, want [0 16] (16-byte pages; the old 15-byte step overlapped)", offsets)
	}
}

// TestDeviceNameMultiBoundary drives a name spanning three pages with
// boundaries at both 16 and 32: every boundary byte must appear exactly
// once. The old step duplicated a byte at each boundary.
func TestDeviceNameMultiBoundary(t *testing.T) {
	want := "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789ABCD" // 40 bytes
	if len(want) != 40 {
		t.Fatalf("test name is %d bytes, want 40", len(want))
	}
	dev, f, done := newNameFake(t, want)
	defer done()

	got, err := dev.DeviceName()
	if err != nil {
		t.Fatalf("DeviceName: %v", err)
	}
	if got != want {
		t.Errorf("DeviceName = %q, want %q", got, want)
	}

	f.mu.Lock()
	offsets := append([]byte(nil), f.offsets...)
	f.mu.Unlock()
	if len(offsets) != 3 || offsets[0] != 0 || offsets[1] != 16 || offsets[2] != 32 {
		t.Errorf("page offsets = %v, want [0 16 32]", offsets)
	}
}

// TestDeviceNameExactPage pins the boundary case where the name length is
// an exact multiple of the page size: no extra page may be fetched beyond
// the last full one, and the string must not be truncated.
func TestDeviceNameExactPage(t *testing.T) {
	want := "0123456789ABCDEFGHIJ" // 20 bytes: page 0 full, page 1 partial
	dev, f, done := newNameFake(t, want)
	defer done()

	got, err := dev.DeviceName()
	if err != nil {
		t.Fatalf("DeviceName: %v", err)
	}
	if got != want {
		t.Errorf("DeviceName = %q, want %q", got, want)
	}

	f.mu.Lock()
	offsets := append([]byte(nil), f.offsets...)
	f.mu.Unlock()
	if len(offsets) != 2 || offsets[1] != 16 {
		t.Errorf("page offsets = %v, want [0 16]", offsets)
	}
}
