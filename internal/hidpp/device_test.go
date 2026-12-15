package hidpp

import (
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The tests in this file are hermetic (review M4): a socket pair stands in
// for one hidraw node at one candidate index, so probeNode can be driven
// without /dev access or hardware. The invariants under test: every candidate
// index on a node is evaluated (an early responder must not stop the scan),
// every responding index is returned, and every handle that is not returned
// is closed before probeNode returns.

// probeHarness is the test side of one node/index socket pair. It answers
// the discovery ping for indices in the responder set and replies with a
// well-formed HID++ 2.0 error otherwise, so the non-answering path of
// probeNode fails fast instead of waiting out the probe timeout.
type probeHarness struct {
	t         *testing.T
	w         *os.File
	responder bool
}

func (h *probeHarness) serve() {
	buf := make([]byte, 64)
	for {
		n, err := h.w.Read(buf)
		if err != nil {
			return // device side closed: the probe is over
		}
		req := buf[:n]
		if len(req) < 4 || req[0] != ReportLong {
			continue
		}
		if h.responder && req[2] == 0x00 && req[3]>>4 == 0x01 { // discovery ping
			h.write([]byte{ReportLong, 0xFF, 0x00, req[3], 0x04, 0x02, 0x5A})
			continue
		}
		// Anything else — including the ping on a non-responder: a v2.0
		// unsupported error referencing the request, which Call fails fast on.
		h.write([]byte{ReportLong, 0xFF, errMarkerV20, req[2], req[3], 0x09})
	}
}

func (h *probeHarness) write(resp []byte) {
	if _, err := h.w.Write(resp); err != nil {
		h.t.Errorf("probe harness write: %v", err)
	}
}

// peerClosed reports whether the other end of f's socket pair is closed.
// Closure is observed through the peer, not through descriptor numbers:
// probeNode closes non-responding handles while it keeps opening later
// candidates, and the kernel immediately reuses those numbers — a captured
// descriptor would be meaningless by check time. The test side polls clean
// while its peer is open and idle (every response has been consumed by
// check time), so any reported event — POLLHUP, or POLLIN at EOF — means
// the peer is gone.
func peerClosed(f *os.File) bool {
	fds := []unix.PollFd{{Fd: int32(f.Fd()), Events: unix.POLLIN | unix.POLLHUP | unix.POLLERR}}
	n, err := unix.Poll(fds, 0)
	if err != nil || n <= 0 {
		return false
	}
	return fds[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0
}

// TestProbeNodeEvaluatesEveryIndex pins review M4: probeNode opens and pings
// every candidate index on the node — an early responder does not hide a
// device at a later index — returns one Device per responding index in
// ProbeIndexOrder with the sysfs identity attached, and closes every handle
// that does not answer (no leaked descriptors).
func TestProbeNodeEvaluatesEveryIndex(t *testing.T) {
	respond := map[byte]bool{0x01: true, 0x03: true}

	var mu sync.Mutex
	testSides := map[byte]*os.File{} // peer (test side) per index

	openFn := func(path string, index byte) (*Device, error) {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
		if err != nil {
			t.Fatalf("socketpair: %v", err)
		}
		devSide := os.NewFile(uintptr(fds[0]), "probe-dev")
		testSide := os.NewFile(uintptr(fds[1]), "probe-test")
		t.Cleanup(func() { testSide.Close() })
		mu.Lock()
		testSides[index] = testSide
		mu.Unlock()
		go (&probeHarness{t: t, w: testSide, responder: respond[index]}).serve()
		return NewDevice(devSide, path, index), nil
	}

	const (
		vid  = 0x046D
		pid  = 0x40BD
		name = "Logitech X2 SUPERSTRIKE"
	)
	devs, permDenied := probeNode("/dev/hidraw-test", vid, pid, name, openFn)
	if permDenied {
		t.Error("probeNode reported a permission denial for a fully openable node")
	}

	// Every candidate index was evaluated.
	if len(testSides) != len(ProbeIndexOrder) {
		t.Fatalf("probeNode opened %d index(es), want all %d of ProbeIndexOrder", len(testSides), len(ProbeIndexOrder))
	}
	for _, idx := range ProbeIndexOrder {
		if _, ok := testSides[idx]; !ok {
			t.Errorf("index %#02X was never opened — candidates must all be evaluated", idx)
		}
	}

	// Only the responding indices are returned, in probe order, tagged with
	// the sysfs identity.
	if len(devs) != len(respond) {
		t.Fatalf("probeNode returned %d device(s), want %d responders", len(devs), len(respond))
	}
	wantOrder := []byte{0x01, 0x03}
	for i, want := range wantOrder {
		if devs[i].Index != want {
			t.Errorf("devs[%d].Index = %#02X, want %#02X (ProbeIndexOrder)", i, devs[i].Index, want)
		}
	}
	for _, dev := range devs {
		if dev.VendorID != vid || dev.ProductID != pid || dev.Name != name {
			t.Errorf("responder at index %#02X lost its sysfs identity: %04x:%04x %q", dev.Index, dev.VendorID, dev.ProductID, dev.Name)
		}
		if dev.Timeout != 4*time.Second {
			// normal-operations timeout restored for the caller
			t.Errorf("responder at index %#02X kept the probe timeout (%v)", dev.Index, dev.Timeout)
		}
	}

	// Ownership: returned handles stay open for the caller; every handle
	// that did not answer is closed before returning.
	for idx, side := range testSides {
		closed := peerClosed(side)
		if respond[idx] && closed {
			t.Errorf("returned device at index %#02X was closed — ownership must transfer to the caller", idx)
		}
		if !respond[idx] && !closed {
			t.Errorf("non-responding handle at index %#02X leaked (review M4: close every discarded handle)", idx)
		}
	}

	for _, dev := range devs {
		dev.Close()
	}
}
