package daemon

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"strikehub/internal/hidpp"
	"strikehub/internal/store"
)

// The tests in this file are hermetic (review M1): a socket pair stands in
// for the hidraw node and a responder goroutine speaks the classic-DPI wire
// protocol, so two concurrent settings transactions can be interleaved
// deterministically without hardware. The invariant under test: persisting
// the desired state, writing the device, and verifying the write happen as
// one transaction (txnMu) — a second setter can never persist or write
// underneath an in-flight transaction, and an older operation can never
// leave pending bookkeeping that contradicts a newer one.

// fakeMouse is the test-side of the socket pair. It answers the calls the
// classic-DPI path makes (IRoot feature lookup, fn3 set, fn2 get) and
// tracks the "hardware" DPI so read-backs observe what was written.
type fakeMouse struct {
	t *testing.T
	w *os.File

	mu       sync.Mutex
	hwDPI    int
	sets     []int         // DPI values observed on the wire, in order
	holdSet  bool          // block before acking the first fn3 set
	holdSeen chan struct{} // closed when the held set arrives
	hold     chan struct{} // closed by the test to release the ack
	holdUsed bool
	staleGet bool // when true, fn2 get reports a stale value
	staleVal int  // the value a stale get reports
}

func (f *fakeMouse) serve() {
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
		feature, fn, params := req[2], req[3]>>4, req[4:]
		switch {
		case feature == 0x00 && fn == 0 && len(params) >= 2: // IRoot: feature lookup
			id := uint16(params[0])<<8 | uint16(params[1])
			switch id {
			case 0x2201: // classic adjustable DPI: present at index 1
				f.respond(feature, req[3], 0x01, 0x00)
			default: // 0x2202 extended and everything else: absent
				f.respond(feature, req[3], 0x00, 0x00)
			}
		case feature == 0x01 && fn == 0x03 && len(params) >= 3: // classic set
			x := int(params[1])<<8 | int(params[2])
			f.mu.Lock()
			f.hwDPI = x
			f.sets = append(f.sets, x)
			gate := f.holdSet && !f.holdUsed
			if gate {
				f.holdUsed = true
			}
			f.mu.Unlock()
			if gate {
				close(f.holdSeen)
				<-f.hold // the test decides when the ack lands
			}
			f.respond(feature, req[3])
		case feature == 0x01 && fn == 0x02: // classic get
			f.mu.Lock()
			x, stale := f.hwDPI, f.staleGet
			sv := f.staleVal
			f.mu.Unlock()
			if stale {
				x = sv
			}
			f.respond(feature, req[3], 0x00, byte(x>>8), byte(x&0xFF), byte(x>>8), byte(x&0xFF))
		default:
			// Unknown call: a well-formed empty success keeps the daemon
			// from stalling on a timeout.
			f.respond(feature, req[3])
		}
	}
}

// respond writes one long-report success: report id, wildcard device index
// (accepted by Call), the requested feature, the requested function byte
// (echoed, so the software-id nibble matches), then the params.
func (f *fakeMouse) respond(feature, fnByte byte, params ...byte) {
	resp := []byte{0x11, 0xFF, feature, fnByte}
	resp = append(resp, params...)
	if _, err := f.w.Write(resp); err != nil {
		f.t.Errorf("fake mouse write: %v", err)
	}
}

// newFakeDaemon builds a daemon that believes it is connected to a fake
// mouse speaking the classic-DPI protocol, with the config directory
// redirected to a temp dir so persistence is observable and isolated.
func newFakeDaemon(t *testing.T) (*Daemon, *fakeMouse, func()) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	devSide := os.NewFile(uintptr(fds[0]), "strikehub-fake-dev")
	testSide := os.NewFile(uintptr(fds[1]), "strikehub-fake-test")

	fm := &fakeMouse{t: t, w: testSide, holdSeen: make(chan struct{}), hold: make(chan struct{})}
	dev := hidpp.NewDevice(devSide, "/dev/fake-hidraw", 0xFF)
	dev.Timeout = 10 * time.Second

	go fm.serve()

	d := silentDaemon(t)
	d.devMu.Lock()
	d.dev = dev
	d.devMu.Unlock()
	d.mu.Lock()
	d.cfg.Mode = store.ModeSoftware
	d.cfg.Software.DPIX, d.cfg.Software.DPIY = 400, 400
	d.cfg.Software.RateHz = 500
	d.connected = true
	d.mu.Unlock()

	return d, fm, func() {
		dev.Close()
		testSide.Close()
	}
}

// diskDPI reads the persisted config straight from disk.
func diskDPI(t *testing.T) int {
	t.Helper()
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return cfg.Software.DPIX
}

func diskRate(t *testing.T) int {
	t.Helper()
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return cfg.Software.RateHz
}

// TestTxnSerializesDPIWrites pins review M1's core invariant with a
// deterministic interleaving: the first setter is gated at the wire ack
// (mid-transaction, past its persist), and the second setter must not be
// able to persist or write underneath it. When the gate opens, both
// transactions complete in order and disk, wire and hardware agree.
func TestTxnSerializesDPIWrites(t *testing.T) {
	d, fm, done := newFakeDaemon(t)
	defer done()
	fm.mu.Lock()
	fm.holdSet = true
	fm.mu.Unlock()

	err1 := make(chan error, 1)
	go func() { err1 <- d.setDPI(800, 800) }()

	<-fm.holdSeen // op1 is inside its transaction, at the wire ack
	if got := diskDPI(t); got != 800 {
		t.Fatalf("first transaction persisted %d, want 800", got)
	}

	err2 := make(chan error, 1)
	go func() { err2 <- d.setDPI(1600, 1600) }()

	select {
	case <-err2:
		t.Fatal("second setter completed while the first transaction was in flight (review M1)")
	case <-time.After(250 * time.Millisecond):
	}
	// The blocked setter must not have persisted or reached the wire.
	if got := diskDPI(t); got != 800 {
		t.Errorf("disk changed under the in-flight transaction: %d, want 800", got)
	}
	fm.mu.Lock()
	nsets := len(fm.sets)
	fm.mu.Unlock()
	if nsets != 1 {
		t.Errorf("second setter reached the wire: %d sets so far, want 1", nsets)
	}

	close(fm.hold) // let the first ack land
	if err := <-err1; err != nil {
		t.Fatalf("first setDPI: %v", err)
	}
	d.mu.Lock()
	pending := d.pending
	d.mu.Unlock()
	if pending {
		t.Error("first transaction left settings pending despite a confirmed read-back")
	}

	if err := <-err2; err != nil {
		t.Fatalf("second setDPI: %v", err)
	}
	if got := diskDPI(t); got != 1600 {
		t.Errorf("final disk DPI = %d, want 1600", got)
	}
	fm.mu.Lock()
	sets := append([]int(nil), fm.sets...)
	hw := fm.hwDPI
	fm.mu.Unlock()
	if len(sets) != 2 || sets[0] != 800 || sets[1] != 1600 {
		t.Errorf("wire write order = %v, want [800 1600]", sets)
	}
	if hw != 1600 {
		t.Errorf("hardware DPI = %d, want 1600", hw)
	}
	d.mu.Lock()
	if d.pending {
		t.Errorf("pending left set after confirmed writes: %s", d.pendingWhy)
	}
	d.mu.Unlock()
}

// TestTxnStaleOpCannotClearNewerPending: when the newer operation's
// read-back does not confirm, its pending reason must be the final state —
// the older operation completed first and cannot leave contradictory
// bookkeeping behind (review M1).
func TestTxnStaleOpCannotClearNewerPending(t *testing.T) {
	d, fm, done := newFakeDaemon(t)
	defer done()

	if err := d.setDPI(800, 800); err != nil {
		t.Fatalf("first setDPI: %v", err)
	}
	d.mu.Lock()
	if d.pending {
		t.Error("confirmed first write left pending set")
	}
	d.mu.Unlock()

	// The second write is acknowledged, but the device's read-back reports
	// a stale value: the change must stay unconfirmed.
	fm.mu.Lock()
	fm.staleGet, fm.staleVal = true, 800
	fm.mu.Unlock()

	if err := d.setDPI(1600, 1600); err != nil {
		t.Fatalf("second setDPI: %v", err)
	}
	d.mu.Lock()
	pending, why := d.pending, d.pendingWhy
	d.mu.Unlock()
	if !pending {
		t.Fatal("unconfirmed second write was marked confirmed (review M1/M2)")
	}
	if !strings.Contains(why, "1600") {
		t.Errorf("pending reason %q does not name the newer operation's value", why)
	}
	if got := diskDPI(t); got != 1600 {
		t.Errorf("disk DPI = %d, want 1600 (persisted even though unconfirmed)", got)
	}
	fm.mu.Lock()
	sets := append([]int(nil), fm.sets...)
	fm.mu.Unlock()
	if len(sets) != 2 || sets[0] != 800 || sets[1] != 1600 {
		t.Errorf("wire write order = %v, want [800 1600]", sets)
	}
}

// TestTxnOfflinePathsPreserved: the transaction wrap must not change the
// offline behaviour — changes are stored for the connect-time apply, and
// the human-readable warnings stay as they were.
func TestTxnOfflinePathsPreserved(t *testing.T) {
	d, _, done := newFakeDaemon(t)
	defer done()
	d.devMu.Lock()
	d.dev = nil
	d.devMu.Unlock()
	d.mu.Lock()
	d.connected = false
	d.mu.Unlock()

	if err := d.setDPI(1600, 1600); err != nil {
		t.Fatalf("offline setDPI: %v", err)
	}
	if got := diskDPI(t); got != 1600 {
		t.Errorf("offline setDPI did not persist: disk = %d, want 1600", got)
	}

	warn, err := d.setAnalog(0, analogSetP{Actuation: 5, Rapid: 2, Haptics: 3})
	if err != nil {
		t.Fatalf("offline setAnalog: %v", err)
	}
	if !strings.Contains(warn, "offline") {
		t.Errorf("offline setAnalog warning = %q, want the stored-offline message", warn)
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Software.AnalogL.Actuation != 5 {
		t.Errorf("offline setAnalog did not persist: actuation = %d, want 5", cfg.Software.AnalogL.Actuation)
	}

	if err := d.setRate(1000); err != nil {
		t.Fatalf("offline setRate: %v", err)
	}
	if got := diskRate(t); got != 1000 {
		t.Errorf("offline setRate did not persist: disk = %d, want 1000", got)
	}
}

// TestTxnRateCeilingGuardPreserved: the wired-ceiling guard still refuses
// before anything is persisted or sent (review M1 — deferred/ceiling
// handling must survive the transaction wrap).
func TestTxnRateCeilingGuardPreserved(t *testing.T) {
	d, fm, done := newFakeDaemon(t)
	defer done()
	d.mu.Lock()
	d.rateSupport = []int{125, 250, 500, 1000} // USB-wired ceiling
	d.mu.Unlock()
	before := diskRate(t) // whatever is on disk before the refused call

	err := d.setRate(8000)
	if err == nil || !strings.Contains(err.Error(), "not reachable") {
		t.Fatalf("setRate(8000) on a wired ceiling: err = %v, want a reachability refusal", err)
	}
	if got := diskRate(t); got != before {
		t.Errorf("refused rate was persisted: disk = %d, want the pre-call baseline %d", got, before)
	}
	fm.mu.Lock()
	nsets := len(fm.sets)
	fm.mu.Unlock()
	if nsets != 0 {
		t.Errorf("refused rate reached the wire: %d sets", nsets)
	}
}
