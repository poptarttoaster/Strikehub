// Package daemon implements the StrikeHub background daemon: it owns the
// device connection, applies configuration, serves the local API and drives
// the tray icon. It is toolkit-independent (no GTK) and event-driven: a
// monitor loop watches the device with bounded backoff, and every device
// interaction is verified by read-back where the firmware supports it.
package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"strikehub/internal/hidpp"
	"strikehub/internal/polltest"
	"strikehub/internal/store"
	"strikehub/internal/tray"
)

// Errors surfaced to API callers.
var (
	ErrNotConnected = errors.New("mouse not connected")
)

// Logf is the daemon's log function.
type Logf func(format string, args ...any)

// Daemon is the core object. All exported methods are safe for concurrent
// use; device IO is serialised by devMu, cached state by mu.
//
// Lock discipline (one order, no exceptions): devMu before mu. devMu is
// held across every device transaction — the withDevice helper takes it for
// the whole callback body, so a device can never be closed or swapped while
// an operation is in flight. mu may be taken alone, and may be taken while
// holding devMu; it must never be taken before devMu in the same call
// chain. Cached-state readers (Snapshot, trayUpdate) only take mu.
type Daemon struct {
	mu  sync.Mutex
	cfg *store.Config
	log Logf
	// discover is the device-discovery hook used by findMouse: hidpp.Discover
	// in production, a fake lineup in tests (review H1 acceptance). A field
	// rather than a package var so tests inject it without global state.
	discover func() ([]*hidpp.Device, bool, error)
	stop     chan struct{}
	done     chan struct{} // closed when Shutdown completes

	// device (guarded by devMu)
	devMu sync.Mutex
	dev   *hidpp.Device

	// txnMu serializes whole settings transactions: persisting the desired
	// state, writing the device, and verifying the write happen as one unit
	// (review M1). Without it, two concurrent setters could persist in one
	// order and write in the other — leaving disk and hardware disagreeing
	// — or an older operation could reset/clear pending work a newer
	// operation had already established. Lock order: txnMu → devMu → mu,
	// never the reverse. No path acquires txnMu while holding devMu or mu;
	// every caller of a settings mutator releases those first.
	txnMu sync.Mutex

	// pending tracks desired settings that have not been confirmed on the
	// device yet (guarded by mu). The monitor loop retries applyPolicy with
	// bounded backoff while pending stays set; a successful, verified apply
	// clears it. Reconnects and config changes start a fresh retry cycle.
	// pendingDeferred marks a reason outside the daemon's control (e.g. the
	// desired polling rate exceeds the current connection's ceiling): those
	// retry on a slow schedule and never count toward the attempt ceiling.
	pending         bool
	pendingWhy      string
	pendingAttempts int
	pendingNext     time.Time
	pendingDeferred bool

	// cached device state (guarded by mu)
	connected    bool
	connecting   bool
	lastErr      string
	attempts     int
	lastAttempt  time.Time
	started      time.Time
	name         string
	firmware     string
	battery      hidpp.Battery
	batteryOK    bool
	charging     bool
	caps         hidpp.AnalogCaps
	capsOK       bool
	analog       [2]hidpp.AnalogConfig
	analogOK     [2]bool
	liveDPI      int
	liveRate     int
	rateSupport  []int
	liveSurface  int // gaming-surface mode (hidpp.Surface*), cached
	surfaceOK    bool
	profiles     []hidpp.Profile
	pinfo        hidpp.ProfileInfo
	activeSector int
	activeSlot   int
	devMode      byte

	// tray
	tr     *tray.Tray
	trayOK bool

	// guiPid is the pid of the running GUI window process (0 = none). The
	// GUI registers it over the API; openGUI signals it instead of spawning
	// a duplicate. Guarded by mu.
	guiPid int

	// poll runs the on-demand polling-rate diagnostic (read-only evdev).
	// It is deliberately independent of the HID++ path above: it never
	// takes devMu, txnMu, or mu, so a measurement can run while the mouse
	// is disconnected from hidraw or a settings transaction is in flight.
	// A field rather than inline construction so tests inject a fake sysfs
	// root (same pattern as discover) without touching real devices.
	poll *polltest.Runner

	shutdownOnce sync.Once
}

// New creates a daemon around a loaded config.
func New(cfg *store.Config, logf Logf) *Daemon {
	if logf == nil {
		logf = func(format string, args ...any) { log.Printf(format, args...) }
	}
	return &Daemon{
		cfg:      cfg,
		log:      logf,
		discover: hidpp.Discover,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		started:  time.Now(),
		devMode:  byte(cfg.Mode),
		poll:     polltest.NewRunner(),
	}
}

// Start launches the monitor and poll loops. The API server is started
// separately by the caller (api.Serve with d.Handle).
func (d *Daemon) Start() {
	go d.monitorLoop()
	go d.pollLoop()
}

// Shutdown stops all loops and releases the device.
func (d *Daemon) Shutdown() {
	d.shutdownOnce.Do(func() {
		close(d.stop)
		d.devMu.Lock()
		if d.dev != nil {
			d.dev.Close()
			d.dev = nil
		}
		d.devMu.Unlock()
		// Stop any in-flight polling-rate test before the process exits so
		// its evdev handle is never left open. Shutdown never blocks: the
		// read loop notices within one slice period.
		d.poll.Shutdown()
		d.mu.Lock()
		if d.tr != nil {
			d.tr.Stop()
		}
		d.mu.Unlock()
		close(d.done)
	})
}

// Done returns a channel closed when Shutdown completes.
func (d *Daemon) Done() <-chan struct{} { return d.done }

// ShutdownRequested lets the API's Quit method signal main to exit.
func (d *Daemon) ShutdownRequested() { d.Shutdown() }

// withDevice runs fn against the current device with devMu held for the
// whole call, so the device can never be closed or replaced mid-transaction
// (the old fetch-then-release pattern allowed exactly that race). fn may
// take d.mu — the global lock order is txnMu (settings transactions) →
// devMu → mu, never the reverse.
func (d *Daemon) withDevice(fn func(dev *hidpp.Device) error) error {
	d.devMu.Lock()
	defer d.devMu.Unlock()
	dev := d.dev
	if dev == nil {
		return ErrNotConnected
	}
	return fn(dev)
}

// ---------------------------------------------------------------------------
// Pending-settings bookkeeping (all guarded by mu)
// ---------------------------------------------------------------------------

// maxPendingAttempts bounds the automatic retry cycle: after this many
// consecutive failures at the backoff ceiling the daemon stops hammering the
// device and waits for the next config change or reconnect to try again.
const maxPendingAttempts = 20

// notePending records that the desired settings are not confirmed on the
// device. The first failure schedules an immediate retry on the next monitor
// tick; later failures are spaced by bounded backoff (see pendingDelay).
func (d *Daemon) notePending(why string) {
	d.mu.Lock()
	d.pending = true
	d.pendingWhy = why
	if d.pendingAttempts == 0 {
		d.pendingNext = time.Now()
	}
	d.mu.Unlock()
	d.log("settings not confirmed (%s) — retry scheduled", why)
}

// notePendingFailure records a failed live-setter write on the normal retry
// schedule. Single-field setters (rate, gaming surface, bunny hop) use it
// instead of resetPending+notePending: resetting the cycle would drop an
// unrelated setting's unconfirmed state and its attempt budget, letting a
// persistently failing setting retry forever. The deferred flag is
// superseded — a fresh hard failure deserves prompt retries, not the slow
// schedule parked for a condition outside the daemon's control — and if
// that condition still holds, the next apply re-establishes the deferral
// through notePendingDeferred.
func (d *Daemon) notePendingFailure(why string) {
	d.notePending(why)
	d.mu.Lock()
	d.pendingDeferred = false
	d.mu.Unlock()
}

// clearPending marks the desired settings confirmed on the device.
func (d *Daemon) clearPending() {
	d.mu.Lock()
	was := d.pending
	d.pending = false
	d.pendingWhy = ""
	d.pendingAttempts = 0
	d.pendingNext = time.Time{}
	d.pendingDeferred = false
	d.mu.Unlock()
	if was {
		d.log("pending settings confirmed on device")
	}
}

// resetPending starts a fresh retry cycle (config change or reconnect).
func (d *Daemon) resetPending() {
	d.mu.Lock()
	d.pending = false
	d.pendingWhy = ""
	d.pendingAttempts = 0
	d.pendingNext = time.Time{}
	d.pendingDeferred = false
	d.mu.Unlock()
}

// deferredRetry is how long a deferred apply waits before re-checking.
// Deferrals are conditions the daemon cannot fix by retrying harder — the
// desired polling rate above the current connection's ceiling, for example
// — so the check rides a slow schedule instead of the attempt backoff and
// a wireless/wired reconnect re-applies sooner anyway.
const deferredRetry = 5 * time.Minute

// deferredError marks an apply that cannot proceed until a condition
// outside the daemon changes. It is reported like a warning (the stored
// config stays the desired state) but schedules a deferred re-check.
type deferredError struct{ msg string }

func (e *deferredError) Error() string { return e.msg }

// notePendingDeferred records a deferred reason with the slow schedule.
func (d *Daemon) notePendingDeferred(why string) {
	d.mu.Lock()
	d.pending = true
	d.pendingWhy = why
	d.pendingAttempts = 0
	d.pendingDeferred = true
	d.pendingNext = time.Now().Add(deferredRetry)
	d.mu.Unlock()
	d.log("settings deferred (%s) — re-checking in %v", why, deferredRetry)
}

// pendingDelay returns the bounded backoff for the given attempt count:
// 500ms doubling up to 15s, matching the connect backoff curve.
func pendingDelay(attempts int) time.Duration {
	return backoffFor(attempts)
}

// pendingDue reports whether a retry is scheduled and due now.
func (d *Daemon) pendingDue() (bool, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.pending || d.pendingAttempts >= maxPendingAttempts {
		return false, ""
	}
	if time.Now().Before(d.pendingNext) {
		return false, ""
	}
	return true, d.pendingWhy
}

// retryPending runs one scheduled retry of the apply engine. Success clears
// the pending state; a deferral reschedules on the slow schedule; a hard
// failure spaces out the next attempt and, once the attempt ceiling is
// reached, logs that automatic retries are paused. Going offline does not
// consume attempts — connectAsync re-applies on the next connection.
func (d *Daemon) retryPending() {
	warn, err := d.applyPolicyTracked()
	if err == nil && warn == "" {
		return // applyPolicyTracked cleared pending on success
	}
	if errors.Is(err, ErrNotConnected) {
		return // deferred to reconnect; nothing to burn attempts on
	}

	d.mu.Lock()
	deferred := d.pendingDeferred
	d.mu.Unlock()
	if deferred {
		// The condition is unchanged (e.g. still wired): keep the slow
		// schedule. applyPolicyTracked re-armed pendingNext via
		// notePendingDeferred; make sure it stays armed even if the latest
		// apply produced a plain warning instead.
		d.mu.Lock()
		if d.pendingNext.Before(time.Now()) {
			d.pendingNext = time.Now().Add(deferredRetry)
		}
		d.mu.Unlock()
		d.log("settings still deferred (%s) — next check in %v", warn, deferredRetry)
		return
	}

	d.mu.Lock()
	d.pendingAttempts++
	attempts := d.pendingAttempts
	d.mu.Unlock()
	if attempts >= maxPendingAttempts {
		d.mu.Lock()
		d.pendingNext = time.Now().Add(24 * time.Hour) // effectively paused
		d.mu.Unlock()
		d.log("settings still not confirmed after %d attempts — automatic retry paused until the next change or reconnect", attempts)
		return
	}
	d.mu.Lock()
	d.pendingNext = time.Now().Add(pendingDelay(attempts))
	d.mu.Unlock()
	why := err
	if why == nil {
		why = errors.New(warn)
	}
	d.log("pending retry %d/%d failed: %v", attempts, maxPendingAttempts, why)
}

// ---------------------------------------------------------------------------
// Monitor loop: connect with bounded backoff, health-check, recover.
// ---------------------------------------------------------------------------

const (
	scanTick    = 2 * time.Second
	backoffBase = 500 * time.Millisecond
	backoffMax  = 15 * time.Second
)

func backoffFor(attempts int) time.Duration {
	b := backoffBase
	for i := 0; i < attempts && b < backoffMax; i++ {
		b *= 2
	}
	if b > backoffMax {
		b = backoffMax
	}
	return b
}

func (d *Daemon) monitorLoop() {
	t := time.NewTicker(scanTick)
	defer t.Stop()
	tick := 0
	for {
		select {
		case <-d.stop:
			return
		case <-t.C:
		}
		tick++

		d.mu.Lock()
		connected, connecting := d.connected, d.connecting
		due := time.Since(d.lastAttempt) >= backoffFor(d.attempts)
		d.mu.Unlock()

		if connecting {
			continue
		}
		if !connected {
			if !due {
				continue
			}
			// Review M4: the gate is check-and-set in one critical
			// section (beginConnect), so the scheduled retry here and a
			// forced rescan can never both start discovery.
			if d.beginConnect() {
				go d.connectAsync()
			}
			continue
		}
		if tick%3 == 0 { // ~6s health check
			if err := d.health(); err != nil {
				d.markOffline(err)
				continue
			}
		}
		// Retry unconfirmed settings with bounded backoff while connected.
		if due, _ := d.pendingDue(); due {
			d.retryPending()
		}
	}
}

// beginConnect atomically checks and sets the connect gate (review M4):
// monitorLoop's scheduled retry and a forced rescan share the gate, and
// exactly one of them can win the right to start discovery — the old
// split check-then-set let both launch a connectAsync against the same
// offline state. The caller must launch connectAsync only when this
// returns true. The due check applies the same backoff curve the caller
// pre-read, so a tick that is not yet due starts nothing; a caller that
// reset lastAttempt (rescan) wins immediately.
func (d *Daemon) beginConnect() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.connected || d.connecting {
		return false
	}
	if time.Since(d.lastAttempt) < backoffFor(d.attempts) {
		return false
	}
	d.connecting = true
	d.lastAttempt = time.Now()
	return true
}

// pollLoop refreshes battery and live values while connected (the mouse can
// change DPI/rate/profile via its own buttons, so cached state drifts).
func (d *Daemon) pollLoop() {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-d.stop:
			return
		case <-t.C:
		}
		d.mu.Lock()
		connected := d.connected
		d.mu.Unlock()
		if !connected {
			continue
		}
		if err := d.refreshLive(); err != nil {
			d.log("live refresh failed: %v", err)
		}
	}
}

func (d *Daemon) health() error {
	if err := d.withDevice(func(dev *hidpp.Device) error {
		_, err := dev.Ping()
		return err
	}); err != nil {
		return err
	}
	d.detectPolicyReset()
	return nil
}

// detectPolicyReset looks for a firmware configuration reset while the
// daemon believes it is connected. The device is known to fall back to
// Onboard mode when it re-enumerates over USB, and a mode change mid-
// connection means the device no longer carries the desired configuration,
// so the daemon corrects it by re-applying the policy with a fresh retry
// cycle.
//
// Live values (DPI, report rate, analog settings, active sector) are
// deliberately NOT compared here: the mouse changes those with its own
// buttons, and re-applying the policy would fight the user — the 30 s
// refreshLive poll keeps the caches honest instead. The mode is not
// switchable from the mouse, so drift there can only be a reset.
func (d *Daemon) detectPolicyReset() {
	d.mu.Lock()
	mode, connected := d.cfg.Mode, d.connected
	d.mu.Unlock()
	if !connected {
		return
	}
	var cur byte
	readErr := d.withDevice(func(dev *hidpp.Device) error {
		c, err := dev.OnboardMode()
		cur = c
		return err
	})
	if readErr != nil {
		return // transient read failure; the next health check retries
	}
	if int(cur) == mode {
		return
	}
	d.log("firmware reset detected (device in %s mode, desired %s) — re-applying",
		hidpp.OnboardModeName(cur), modeName(mode))
	d.resetPending()
	if warn, perr := d.applyPolicyTracked(); perr != nil {
		if !errors.Is(perr, ErrNotConnected) {
			d.setLastError("re-apply after reset: " + perr.Error())
		}
	} else if warn != "" {
		d.setLastError(warn)
	}
}

func (d *Daemon) markOffline(err error) {
	d.devMu.Lock()
	if d.dev != nil {
		d.dev.Close()
		d.dev = nil
	}
	d.devMu.Unlock()

	d.mu.Lock()
	wasConnected := d.connected
	d.connected = false
	d.attempts = 0
	d.lastAttempt = time.Now()
	d.lastErr = err.Error()
	d.batteryOK = false
	d.capsOK = false
	d.analogOK = [2]bool{}
	d.liveDPI, d.liveRate = 0, 0
	d.rateSupport = nil
	d.mu.Unlock()

	if wasConnected {
		d.log("device lost: %v", err)
		d.trayUpdate()
	}
}

// connectAsync performs discovery + initial state read outside the main
// locks. On success it publishes state and applies the configured policy.
func (d *Daemon) connectAsync() {
	dev, err := d.findMouse()
	if err != nil {
		d.mu.Lock()
		d.connecting = false
		d.attempts++
		d.lastErr = err.Error()
		d.mu.Unlock()
		d.log("discover: %v", err)
		return
	}

	// Review M4: Shutdown can land while discovery is in flight. Check
	// before any device IO and again under devMu before publishing: a
	// discovered device must never be touched or published after shutdown
	// owns the slot. Shutdown closes stop before it takes devMu, so a
	// publish that happened while stop was still open is guaranteed to be
	// closed by Shutdown afterwards — no handle can survive, and nothing
	// can be left "connected" behind the daemon's back.
	select {
	case <-d.stop:
		dev.Close()
		return
	default:
	}

	st, warns := d.readState(dev)

	d.devMu.Lock()
	select {
	case <-d.stop:
		d.devMu.Unlock()
		dev.Close()
		return
	default:
	}
	old := d.dev
	d.dev = dev
	d.devMu.Unlock()
	if old != nil {
		old.Close()
	}

	// Last gate before the cached-state publish: if shutdown landed during
	// the read or the swap, the device above is already owned (and will be
	// closed) by Shutdown — publishing connected-state now would only
	// confuse a daemon that is on its way out.
	select {
	case <-d.stop:
		return
	default:
	}

	d.mu.Lock()
	d.connected = true
	d.connecting = false
	d.attempts = 0
	d.lastErr = ""
	if len(warns) > 0 {
		d.lastErr = strings.Join(warns, "; ")
	}
	d.name = st.name
	d.firmware = st.firmware
	d.battery, d.batteryOK, d.charging = st.battery, true, st.battery.Charging
	d.caps, d.capsOK = st.caps, true
	d.analog, d.analogOK = st.analog, st.analogOK
	d.liveDPI, d.liveRate, d.rateSupport = st.dpi.Current, st.rate, st.rateSupported
	d.liveSurface, d.surfaceOK = st.surface, st.surfaceOK
	d.profiles, d.pinfo = st.profiles, st.pinfo
	d.activeSector, d.activeSlot = st.activeSector, st.activeSlot
	d.devMode = st.mode
	d.mu.Unlock()

	d.log("connected: %s (fw %s, %d profiles, mode %s)", st.name, st.firmware, len(st.profiles), hidpp.OnboardModeName(st.mode))
	for _, w := range warns {
		d.log("connect warning: %s", w)
	}

	// A fresh connection starts a fresh retry cycle for the pending state.
	d.resetPending()
	if warn, perr := d.applyPolicyTracked(); perr != nil {
		if !errors.Is(perr, ErrNotConnected) {
			d.setLastError("apply policy: " + perr.Error())
			d.log("apply policy failed: %v", perr)
		}
	} else if warn != "" {
		d.setLastError(warn)
	}
	// applyPolicy may have changed what the device reports; refresh the live
	// cache so GetState doesn't serve pre-apply values until the next poll.
	if rerr := d.refreshLive(); rerr != nil {
		d.log("live refresh after apply: %v", rerr)
	}
	d.trayUpdate()
}

// supportedIDentities lists the USB identities verified for the PRO X2
// SUPERSTRIKE, taken from the node's sysfs HID_ID — never from the marketing
// name or the feature set. Evidence (docs/reliability-pass.md, second pass
// H1):
//
//   - 046d:40bd — wireless through the LIGHTSPEED receiver: the
//     hid-logitech-dj child node, kernel name "Logitech X2 SUPERSTRIKE",
//     HID++ 4.2 at device index 0x01 (kernel journal capture 2026-12-15;
//     k4z-1337/linux-superstrike REVERSE_ENGINEERING.md notes).
//   - 046d:c0a8 — wired USB, kernel name "Logitech PRO X2 SUPERSTRIKE"
//     (kernel journal capture 2026-12-15 01:35:50).
//
// 046d:c54d is the LIGHTSPEED receiver itself — a transport, not the mouse —
// and is deliberately not listed: it must never qualify.
var supportedIDentities = []struct {
	vid, pid uint16
	what     string
}{
	{0x046D, 0x40BD, "wireless (LIGHTSPEED dj child)"},
	{0x046D, 0xC0A8, "wired USB"},
}

// identitySupported reports whether a sysfs USB identity is one of the
// verified PRO X2 SUPERSTRIKE identities. Unknown identities (0:0, e.g. an
// unreadable sysfs) are never supported: discovery fails closed.
func identitySupported(vid, pid uint16) bool {
	for _, s := range supportedIDentities {
		if vid == s.vid && pid == s.pid {
			return true
		}
	}
	return false
}

// describeDevs renders discovery candidates for diagnostics, e.g.
// 046d:40bd "Logitech X2 SUPERSTRIKE".
func describeDevs(devs []*hidpp.Device) string {
	parts := make([]string, 0, len(devs))
	for _, dev := range devs {
		name := dev.Name
		if name == "" {
			name = "?"
		}
		parts = append(parts, fmt.Sprintf("%04x:%04x @0x%02X %q", dev.VendorID, dev.ProductID, dev.Index, name))
	}
	return strings.Join(parts, ", ")
}

// findMouse scans for the Superstrike among Logitech hidraw devices and
// returns the single identity-verified candidate. Selection is gated on the
// sysfs USB identity (review H1): the receiver (046d:c54d) and every
// unrelated mouse are ineligible no matter what their name or features
// suggest, so an unrelated device can never win the comparison and receive
// policy writes. Every handle that is not returned is closed before
// returning (review M4): a rejected or ambiguous discovery must not leak
// file descriptors. Several indices answering on one node are one device,
// not a tie (review M4): the preferred endpoint wins and the duplicates
// are closed. Ambiguity fails closed — with more than one verified
// candidate on distinct nodes the daemon refuses to guess which device to
// configure.
func (d *Daemon) findMouse() (*hidpp.Device, error) {
	devs, permDenied, err := d.discover()
	if err != nil {
		return nil, err
	}
	if len(devs) == 0 {
		if permDenied {
			return nil, errors.New("no hidraw permission — check udev rules (see README)")
		}
		return nil, errors.New("no Logitech HID++ device answered")
	}

	var eligible []*hidpp.Device
	for _, dev := range devs {
		if identitySupported(dev.VendorID, dev.ProductID) {
			eligible = append(eligible, dev)
		}
	}

	// Review M4: one node can answer at several indices — wildcard firmware
	// replies to both the device index and 0xFF — and those answers are the
	// same physical device, not ambiguity. Discovery returns them in
	// ProbeIndexOrder, so the first per node is the preferred endpoint; the
	// rest are duplicates and closeAll releases them below. Devices with no
	// known node path (test lineups) are never deduped, so H1's tie rule
	// for genuinely distinct devices still fails closed.
	if len(eligible) > 1 {
		kept := eligible[:0]
		seen := make(map[string]bool, len(eligible))
		for _, dev := range eligible {
			if dev.Path != "" {
				if seen[dev.Path] {
					continue
				}
				seen[dev.Path] = true
			}
			kept = append(kept, dev)
		}
		eligible = kept
	}

	// closeAll releases every opened handle except keep (nil closes all).
	closeAll := func(keep *hidpp.Device) {
		for _, dev := range devs {
			if dev != keep {
				dev.Close()
			}
		}
	}

	if len(eligible) == 0 {
		closeAll(nil)
		return nil, fmt.Errorf("no identity-verified PRO X2 SUPERSTRIKE among %d Logitech HID++ device(s) — supported identities: 046d:40bd (wireless), 046d:c0a8 (wired); found: %s",
			len(devs), describeDevs(devs))
	}
	if len(eligible) > 1 {
		closeAll(nil)
		return nil, fmt.Errorf("ambiguous identity: %d identity-verified SUPERSTRIKE candidates (%s) — refusing to guess which device to configure",
			len(eligible), describeDevs(eligible))
	}

	best := eligible[0]
	closeAll(best)
	return best, nil
}

// ---------------------------------------------------------------------------
// API surface
// ---------------------------------------------------------------------------

// Handle dispatches one API call. It satisfies api.Handler.
func (d *Daemon) Handle(method string, params json.RawMessage) (any, error) {
	switch method {
	case "Ping":
		return map[string]any{"pong": true}, nil

	case "GetState":
		return d.Snapshot(), nil

	case "StartPollTest":
		// On-demand polling-rate diagnostic. Start does discovery and open
		// synchronously so errors (no device, ambiguity, permission) reach
		// the caller verbatim; a second concurrent test is refused.
		if err := d.poll.Start(); err != nil {
			return nil, err
		}
		return d.poll.Status(), nil

	case "CancelPollTest":
		// Cancel names the run to stop: the daemon checks the ID under
		// the runner lock, so a delayed or duplicated cancel (tab exit
		// and hide-to-tray both fire) can never stop a newer test.
		var p struct {
			RunID int64 `json:"runId"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.poll.Cancel(p.RunID); err != nil {
			return nil, err
		}
		return d.poll.Status(), nil

	case "PollTestStatus":
		return d.poll.Status(), nil

	case "RegisterGUI":
		var p struct {
			Pid int `json:"pid"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if p.Pid <= 0 {
			return nil, errors.New("RegisterGUI: missing pid")
		}
		d.mu.Lock()
		d.guiPid = p.Pid
		d.mu.Unlock()
		return map[string]any{"registered": true}, nil

	case "Rescan":
		return d.rescan()

	case "SwitchProfile":
		var p struct {
			Slot int `json:"slot"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.switchProfile(p.Slot); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "ReadProfile":
		var p struct {
			Slot int `json:"slot"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		return d.readProfile(p.Slot)

	case "WriteProfile":
		var p struct {
			Slot  int          `json:"slot"`
			Patch profilePatch `json:"patch"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.writeProfile(p.Slot, p.Patch); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetMode":
		var p struct {
			Mode int `json:"mode"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.setMode(p.Mode); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetSoftware":
		var p struct {
			Software store.Software `json:"software"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.setSoftware(p.Software); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "Reapply":
		if err := d.reapply(); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetAnalog":
		var p struct {
			Button int        `json:"button"`
			Set    analogSetP `json:"set"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		warn, err := d.setAnalog(p.Button, p.Set)
		if err != nil {
			return nil, err
		}
		snap := d.Snapshot()
		snap.Warning = warn
		return snap, nil

	case "SetDPI":
		var p struct {
			X int `json:"dpiX"`
			Y int `json:"dpiY"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.setDPI(p.X, p.Y); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetRate":
		var p struct {
			Hz int `json:"hz"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.setRate(p.Hz); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetGamingSurface":
		var p struct {
			Mode int `json:"mode"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.setGamingSurface(p.Mode); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetBunnyHop":
		var p struct {
			Ms int `json:"ms"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.setBunnyHopMs(p.Ms); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetLOD":
		var p struct {
			Lod *int `json:"lod"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if p.Lod == nil {
			// A missing, null or empty lod is a malformed request, not the
			// explicit clear: the old plain-int decode silently turned it
			// into 0 = "do not set" and wiped the stored preference.
			return nil, fmt.Errorf("lod is required (1 = Low, 2 = Medium, 3 = High, 0 = do not set)")
		}
		if err := d.setLOD(*p.Lod); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "ImportHits":
		var p struct {
			Code string `json:"code"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		return d.importHits(p.Code)

	case "ExportHits":
		return d.exportHits()

	case "Backup":
		path, err := d.backup()
		if err != nil {
			return nil, err
		}
		return map[string]any{"path": path}, nil

	case "ListBackups":
		names, err := store.ListBackups()
		if err != nil {
			return nil, err
		}
		return map[string]any{"backups": names}, nil

	case "Restore":
		var p struct {
			Name string `json:"name"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.restore(p.Name); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetAutostart":
		var p struct {
			Enabled bool `json:"enabled"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.setAutostart(p.Enabled); err != nil {
			return nil, err
		}
		return map[string]any{"enabled": p.Enabled}, nil

	case "SetDefaultSlot":
		var p struct {
			Slot int `json:"slot"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.setDefaultSlot(p.Slot); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetLock":
		var p struct {
			Enabled bool `json:"enabled"`
			Slot    int  `json:"slot"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.setLock(p.Enabled, p.Slot); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "DuplicateProfile":
		var p struct {
			Source int `json:"source"`
			Target int `json:"target"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.DuplicateProfile(p.Source, p.Target); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "ExportProfile":
		var p struct {
			Slot int `json:"slot"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		return d.ExportProfile(p.Slot)

	case "ImportProfile":
		var p struct {
			Doc    map[string]any `json:"doc"`
			Target int            `json:"target"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.ImportProfile(p.Doc, p.Target); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetProfileButton":
		var p struct {
			Slot  int    `json:"slot"`
			Index int    `json:"index"`
			Kind  string `json:"kind"`
			Code  int    `json:"code"`
			Mods  int    `json:"mods"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.setProfileButton(p.Slot, p.Index, p.Kind, p.Code, p.Mods); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "ListSoftwareProfiles":
		return map[string]any{"profiles": d.listSoftwareProfiles()}, nil

	case "SaveSoftwareProfile":
		var p struct {
			Name     string         `json:"name"`
			Software store.Software `json:"software"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.saveSoftwareProfile(p.Name, p.Software); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "DeleteSoftwareProfile":
		var p struct {
			Name string `json:"name"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.deleteSoftwareProfile(p.Name); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "ApplySoftwareProfile":
		var p struct {
			Name string `json:"name"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		if err := d.applySoftwareProfile(p.Name); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "Quit":
		go d.ShutdownRequested()
		return map[string]any{"quitting": true}, nil

	default:
		return nil, fmt.Errorf("unknown method %q", method)
	}
}

// decode unmarshals API params into v. It is strict: malformed JSON, wrong
// field types, or trailing data after the top-level value are errors, so a
// bad request can never be silently treated as a zero-valued parameter (the
// old behaviour ignored unmarshal errors entirely and acted on defaults).
func decode(params json.RawMessage, v any) error {
	if len(params) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(params))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("bad params: %w", err)
	}
	if dec.More() {
		return errors.New("bad params: trailing data after JSON value")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Tray integration
// ---------------------------------------------------------------------------

// AttachTray creates and starts the tray icon with callbacks wired to the
// daemon. It is safe to call before Start. Without a session bus the icon is
// skipped entirely (systray's teardown would nil-deref a missing connection).
func (d *Daemon) AttachTray() {
	t := tray.New(tray.Callbacks{
		Open:    d.openGUI,
		Reapply: func() { _, _ = d.reapplyErr() },
		SetMode: func(mode int) { _, _ = d.setModeErr(mode) },
		Switch:  func(slot int) { _ = d.switchProfile(slot) },
		Refresh: func() { _, _ = d.rescan() },
		Exit:    func() { go d.ShutdownRequested() },
	})
	ok := sessionBusAvailable()
	d.mu.Lock()
	d.tr = t
	d.trayOK = ok
	d.mu.Unlock()
	if !ok {
		d.log("tray: no session bus available — tray icon disabled")
		return
	}
	t.Run()
	d.trayUpdate()
}

func (d *Daemon) trayUpdate() {
	d.mu.Lock()
	t, ok := d.tr, d.trayOK
	if !ok || t == nil {
		d.mu.Unlock()
		return
	}
	profiles := make([]tray.ProfileView, 0, len(d.profiles))
	for _, p := range d.profiles {
		profiles = append(profiles, tray.ProfileView{
			Slot:    p.Index,
			Name:    p.Name,
			Enabled: p.Enabled,
			Active:  p.Sector == d.activeSector,
		})
	}
	st := tray.State{
		Connected:      d.connected,
		DeviceName:     d.name,
		BatteryPercent: d.battery.Percent,
		BatteryOK:      d.batteryOK,
		Charging:       d.charging,
		Mode:           d.cfg.Mode,
		ModeName:       modeName(d.cfg.Mode),
		ActiveSlot:     d.activeSlot,
		Profiles:       profiles,
		LastError:      d.lastErr,
	}
	d.mu.Unlock()
	t.Update(st)
}

func modeName(mode int) string {
	if mode == store.ModeSoftware {
		return "Software"
	}
	return "Onboard"
}

// openGUI brings up the control window. When a GUI process is already
// running it is signalled (SIGUSR1) to pop its hidden window and focus it;
// otherwise one is spawned and asked to show itself immediately.
func (d *Daemon) openGUI() {
	d.mu.Lock()
	pid := d.guiPid
	d.mu.Unlock()
	if pid > 0 && processAlive(pid) && isStrikeHubGUI(pid) {
		err := syscall.Kill(pid, syscall.SIGUSR1)
		if err == nil {
			d.log("gui running (pid %d) — signalled to open window", pid)
			return
		}
		d.log("signalling GUI pid %d failed: %v — launching a new one", pid, err)
	} else if pid > 0 {
		// The registered pid is gone (or was recycled by another process):
		// forget it so a later spawn starts from a clean state.
		d.mu.Lock()
		if d.guiPid == pid {
			d.guiPid = 0
		}
		d.mu.Unlock()
	}
	d.spawnGUI()
}

// processAlive reports whether pid exists and accepts signals. spawnGUI
// reaps its child, so a zombie never passes this check for a daemon-spawned
// GUI; an externally-started one that died simply fails Signal(0).
func processAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}

// isStrikeHubGUI reports whether pid belongs to a strikehub-gui process.
// A liveness check alone is not enough: pids get recycled, and signalling a
// recycled pid with SIGUSR1 would hit an unrelated process. /proc/<pid>/comm
// holds the executable name (truncated to 15 chars; "strikehub-gui" fits).
func isStrikeHubGUI(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(data)) == "strikehub-gui"
}

// spawnGUI launches the StrikeHub GUI next to the daemon binary (or on PATH),
// detached from the daemon's process group, with STRIKEHUB_SHOW=1 so it shows
// its window straight away.
func (d *Daemon) spawnGUI() {
	// Prefer the GUI installed next to this daemon (typical layout: both in
	// ~/.local/bin or /usr/bin). If it is not there, search PATH. A
	// standalone daemon binary must never fall back to re-executing itself
	// — the old code called LookPath on its own executable path, which
	// always succeeded and launched a second daemon instead of the GUI.
	bin := ""
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "strikehub-gui")
		if _, err := os.Stat(candidate); err == nil {
			bin = candidate
		}
	}
	if bin == "" {
		if p, err := exec.LookPath("strikehub-gui"); err == nil {
			bin = p
		}
	}
	if bin == "" {
		d.setLastError("GUI binary not found (build strikehub-gui next to the daemon or in PATH)")
		d.log("gui launch failed: strikehub-gui not found next to daemon or in PATH")
		return
	}
	cmd := exec.Command(bin)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.Env = append(os.Environ(), "STRIKEHUB_SHOW=1")
	if err := cmd.Start(); err != nil {
		d.setLastError("GUI launch failed: " + err.Error())
		d.log("gui launch failed: %v", err)
		return
	}
	pid := cmd.Process.Pid
	d.mu.Lock()
	d.guiPid = pid
	d.mu.Unlock()
	// Reap the child so processAlive never sees a zombie, and forget its pid
	// once it goes away (the GUI may also re-register a different one).
	go func() {
		_ = cmd.Wait()
		d.mu.Lock()
		if d.guiPid == pid {
			d.guiPid = 0
		}
		d.mu.Unlock()
	}()
	d.log("launched GUI: %s (pid %d)", bin, pid)
}

func (d *Daemon) setLastError(msg string) {
	d.mu.Lock()
	d.lastErr = msg
	d.mu.Unlock()
	d.trayUpdate()
}
