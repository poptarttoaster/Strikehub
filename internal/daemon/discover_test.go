package daemon

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"strikehub/internal/hidpp"
)

// The tests in this file are hermetic (review M4): socket-pair-backed
// devices stand in for discovered handles, so handle ownership — which
// descriptors findMouse and connectAsync close — is directly observable,
// and the discover hook blocks mid-scan so Shutdown can be interleaved with
// discovery deterministically. No hardware, no /dev access.

// fdClosed reports whether a file descriptor number is no longer open. Dup
// fails with EBADF on a closed descriptor; a successful Dup is closed again
// immediately so the check itself leaks nothing.
func fdClosed(fd int) bool {
	newFD, err := unix.Dup(fd)
	if err == nil {
		unix.Close(newFD)
	}
	return err != nil
}

// newPairDevice builds a discovery candidate with a real descriptor on an
// in-process socket pair, carrying the sysfs identity Discover would attach.
// It returns the device, the test side of the pair (anything the daemon
// writes to the device shows up as pending data there), and the device-side
// descriptor number so the test can observe closure once findMouse or
// connectAsync is done with the device.
func newPairDevice(t *testing.T, path string, index byte, vid, pid uint16) (*hidpp.Device, *os.File, int) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	devSide := os.NewFile(uintptr(fds[0]), "discover-dev")
	testSide := os.NewFile(uintptr(fds[1]), "discover-test")
	t.Cleanup(func() { testSide.Close() })
	dev := hidpp.NewDevice(devSide, path, index)
	dev.VendorID, dev.ProductID = vid, pid
	dev.Name = "Logitech X2 SUPERSTRIKE"
	return dev, testSide, int(devSide.Fd())
}

// TestFindMouseSameNodeDuplicateNotAmbiguous pins review M4: one node that
// answers at two indices (wildcard firmware replying to both the device
// index and 0xFF) is one physical device, not two candidates. findMouse
// keeps the ProbeIndexOrder-preferred endpoint (0x01 before 0xFF), closes
// the duplicate, and does not fail closed with "ambiguous".
func TestFindMouseSameNodeDuplicateNotAmbiguous(t *testing.T) {
	d := silentDaemon(t)
	slot, _, slotFD := newPairDevice(t, "/dev/hidraw9", 0x01, 0x046D, 0x40BD)
	wild, _, wildFD := newPairDevice(t, "/dev/hidraw9", 0xFF, 0x046D, 0x40BD)
	d.discover = func() ([]*hidpp.Device, bool, error) {
		return []*hidpp.Device{slot, wild}, false, nil
	}

	dev, err := d.findMouse()
	if err != nil {
		t.Fatalf("same-node duplicate must not be ambiguous: %v", err)
	}
	if dev != slot {
		t.Errorf("findMouse kept index %#02X, want the ProbeIndexOrder-preferred %#02X endpoint", dev.Index, 0x01)
	}
	if fdClosed(slotFD) {
		t.Error("the kept device's handle was closed — ownership must transfer to the caller")
	}
	if !fdClosed(wildFD) {
		t.Error("duplicate handle leaked (review M4: close every discarded handle)")
	}
	dev.Close()
}

// TestFindMouseDistinctNodesStillAmbiguous pins that the same-node dedupe
// does not weaken H1's tie rule: two identity-verified devices on distinct
// nodes are still ambiguous, and both handles are closed.
func TestFindMouseDistinctNodesStillAmbiguous(t *testing.T) {
	d := silentDaemon(t)
	wireless, _, wirelessFD := newPairDevice(t, "/dev/hidraw3", 0x01, 0x046D, 0x40BD)
	wired, _, wiredFD := newPairDevice(t, "/dev/hidraw4", 0xFF, 0x046D, 0xC0A8)
	d.discover = func() ([]*hidpp.Device, bool, error) {
		return []*hidpp.Device{wireless, wired}, false, nil
	}

	dev, err := d.findMouse()
	if err == nil {
		t.Fatalf("findMouse guessed between two distinct nodes (%v)", dev)
	}
	if dev != nil {
		t.Errorf("findMouse returned a device alongside the ambiguity error: %v", dev)
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("error should say ambiguous, got: %v", err)
	}
	if !fdClosed(wirelessFD) || !fdClosed(wiredFD) {
		t.Error("ambiguous discovery leaked handles (review M4)")
	}
}

// TestConnectAsyncShutdownDuringDiscovery pins review M4's lifecycle rule:
// a Shutdown that lands while discovery is in flight must not publish the
// discovered device or touch it afterwards — the handle is closed and no
// state is published.
func TestConnectAsyncShutdownDuringDiscovery(t *testing.T) {
	d := silentDaemon(t)
	dev, devTestSide, devFD := newPairDevice(t, "/dev/hidraw9", 0x01, 0x046D, 0x40BD)

	started := make(chan struct{})
	release := make(chan struct{})
	d.discover = func() ([]*hidpp.Device, bool, error) {
		close(started)
		<-release // discovery blocks until the test shuts the daemon down
		return []*hidpp.Device{dev}, false, nil
	}

	done := make(chan struct{})
	go func() {
		d.connectAsync()
		close(done)
	}()

	<-started
	d.Shutdown() // lands while discovery is still in flight
	close(release)
	<-done

	d.mu.Lock()
	connected, published := d.connected, d.dev
	d.mu.Unlock()
	if connected || published != nil {
		t.Errorf("device published after shutdown (connected=%v, dev=%v)", connected, published)
	}
	if !fdClosed(devFD) {
		t.Error("discovered handle leaked after shutdown (review M4)")
	}
	// Nothing may touch the device after shutdown either: any request
	// connectAsync wrote (read-back, policy apply) would be pending on the
	// test side of the pair. Peek non-blocking: a positive read means data
	// was written; EOF (0) with the peer closed and no data is the expected
	// state after the guard closed the handle; EAGAIN means the peer is
	// open and idle.
	peek := make([]byte, 1)
	if n, _, err := unix.Recvfrom(int(devTestSide.Fd()), peek, unix.MSG_DONTWAIT|unix.MSG_PEEK); err == nil && n > 0 {
		t.Error("device was touched after shutdown — discovery results must not reach a daemon that is going down")
	}
}

// TestBeginConnectAtomic pins review M4's scheduling fix: monitorLoop's
// scheduled retry and a forced rescan share the connect gate, and the
// check-and-set happens in one critical section — exactly one racer can
// win the right to start discovery, and the gate stays shut while an
// attempt is in flight or the backoff window has not passed.
func TestBeginConnectAtomic(t *testing.T) {
	d := silentDaemon(t)

	const racers = 64
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if d.beginConnect() {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	if wins != 1 {
		t.Errorf("%d of %d racers won the connect gate, want exactly 1", wins, racers)
	}

	// The gate stays shut while a connection attempt is in flight...
	if d.beginConnect() {
		t.Error("beginConnect fired while connecting is already set")
	}
	// ...and re-opens only once the attempt failed and the backoff window
	// has passed (rescan semantics: a zeroed lastAttempt is due at once).
	d.mu.Lock()
	d.connecting = false
	d.attempts = 1
	d.lastAttempt = time.Now()
	d.mu.Unlock()
	if d.beginConnect() {
		t.Error("beginConnect fired inside the backoff window")
	}
	d.mu.Lock()
	d.lastAttempt = time.Time{}
	d.mu.Unlock()
	if !d.beginConnect() {
		t.Error("beginConnect refused once the retry was due again")
	}
	d.mu.Lock()
	connecting := d.connecting
	d.mu.Unlock()
	if !connecting {
		t.Error("a won beginConnect must leave connecting set for connectAsync to clear")
	}
}
