// Package daemon implements the StrikeHub background daemon: it owns the
// device connection, applies configuration, serves the local API and drives
// the tray icon. It is toolkit-independent (no GTK) and event-driven: a
// monitor loop watches the device with bounded backoff, and every device
// interaction is verified by read-back where the firmware supports it.
package daemon

import (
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
// Lock discipline: devMu is never held while acquiring mu is forbidden only
// in one direction — mu may be taken alone, devMu may be taken alone, but
// never mu → devMu (the monitor takes mu only; device ops take devMu only;
// applyPolicy copies its inputs under mu, releases, then does IO under
// devMu).
type Daemon struct {
	mu   sync.Mutex
	cfg  *store.Config
	log  Logf
	stop chan struct{}
	done chan struct{} // closed when Shutdown completes

	// device (guarded by devMu)
	devMu sync.Mutex
	dev   *hidpp.Device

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

	shutdownOnce sync.Once
}

// New creates a daemon around a loaded config.
func New(cfg *store.Config, logf Logf) *Daemon {
	if logf == nil {
		logf = func(format string, args ...any) { log.Printf(format, args...) }
	}
	return &Daemon{
		cfg:     cfg,
		log:     logf,
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
		started: time.Now(),
		devMode: byte(cfg.Mode),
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
			d.mu.Lock()
			d.connecting = true
			d.lastAttempt = time.Now()
			d.mu.Unlock()
			go d.connectAsync()
			continue
		}
		if tick%3 == 0 { // ~6s health check
			if err := d.health(); err != nil {
				d.markOffline(err)
			}
		}
	}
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
	d.devMu.Lock()
	dev := d.dev
	d.devMu.Unlock()
	if dev == nil {
		return ErrNotConnected
	}
	_, err := dev.Ping()
	return err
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
	dev, err := findMouse()
	if err != nil {
		d.mu.Lock()
		d.connecting = false
		d.attempts++
		d.lastErr = err.Error()
		d.mu.Unlock()
		d.log("discover: %v", err)
		return
	}

	st, warns := d.readState(dev)

	d.devMu.Lock()
	old := d.dev
	d.dev = dev
	d.devMu.Unlock()
	if old != nil {
		old.Close()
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
	d.profiles, d.pinfo = st.profiles, st.pinfo
	d.activeSector, d.activeSlot = st.activeSector, st.activeSlot
	d.devMode = st.mode
	d.mu.Unlock()

	d.log("connected: %s (fw %s, %d profiles, mode %s)", st.name, st.firmware, len(st.profiles), hidpp.OnboardModeName(st.mode))
	for _, w := range warns {
		d.log("connect warning: %s", w)
	}

	if perr := d.applyPolicy(); perr != nil {
		d.setLastError("apply policy: " + perr.Error())
		d.log("apply policy failed: %v", perr)
	}
	// applyPolicy may have changed what the device reports; refresh the live
	// cache so GetState doesn't serve pre-apply values until the next poll.
	if rerr := d.refreshLive(); rerr != nil {
		d.log("live refresh after apply: %v", rerr)
	}
	d.trayUpdate()
}

// findMouse scans for the Superstrike among Logitech hidraw devices.
func findMouse() (*hidpp.Device, error) {
	devs, permDenied, err := hidpp.Discover()
	if err != nil {
		return nil, err
	}
	if len(devs) == 0 {
		if permDenied {
			return nil, errors.New("no hidraw permission — check udev rules (see README)")
		}
		return nil, errors.New("no Logitech HID++ device answered")
	}
	// Score candidates: the mouse itself wins over the receiver; the analog
	// feature identifies the Superstrike definitively.
	best, bestScore := (*hidpp.Device)(nil), 1<<30
	for _, dev := range devs {
		up := strings.ToUpper(dev.Name)
		score := 0
		if strings.Contains(up, "SUPERSTRIK") { // firmware typo: SUPERSTRIKE/SUPERSTRIIKE
			score += 6
		}
		if strings.Contains(up, "RECEIVER") {
			score -= 4
		}
		if dev.Has(hidpp.FeatAnalogButtons) {
			score += 8
		}
		if dev.Has(hidpp.FeatOnboardProfile) {
			score += 4
		}
		if score > 0 && score < bestScore {
			best, bestScore = dev, score
		}
	}
	if best == nil {
		return nil, errors.New("no PRO X2 SUPERSTRIKE found among " + fmt.Sprint(len(devs)) + " Logitech device(s)")
	}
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

	case "RegisterGUI":
		var p struct {
			Pid int `json:"pid"`
		}
		decode(params, &p)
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
		decode(params, &p)
		if err := d.switchProfile(p.Slot); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "ReadProfile":
		var p struct {
			Slot int `json:"slot"`
		}
		decode(params, &p)
		return d.readProfile(p.Slot)

	case "WriteProfile":
		var p struct {
			Slot  int           `json:"slot"`
			Patch profilePatch  `json:"patch"`
		}
		decode(params, &p)
		if err := d.writeProfile(p.Slot, p.Patch); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetMode":
		var p struct {
			Mode int `json:"mode"`
		}
		decode(params, &p)
		if err := d.setMode(p.Mode); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetSoftware":
		var p struct {
			Software store.Software `json:"software"`
		}
		decode(params, &p)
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
			Button int         `json:"button"`
			Set    analogSetP  `json:"set"`
		}
		decode(params, &p)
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
		decode(params, &p)
		if err := d.setDPI(p.X, p.Y); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetRate":
		var p struct {
			Hz int `json:"hz"`
		}
		decode(params, &p)
		if err := d.setRate(p.Hz); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "ImportHits":
		var p struct {
			Code string `json:"code"`
		}
		decode(params, &p)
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
		decode(params, &p)
		if err := d.restore(p.Name); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetAutostart":
		var p struct {
			Enabled bool `json:"enabled"`
		}
		decode(params, &p)
		if err := d.setAutostart(p.Enabled); err != nil {
			return nil, err
		}
		return map[string]any{"enabled": p.Enabled}, nil

	case "SetDefaultSlot":
		var p struct {
			Slot int `json:"slot"`
		}
		decode(params, &p)
		if err := d.setDefaultSlot(p.Slot); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "SetLock":
		var p struct {
			Enabled bool `json:"enabled"`
			Slot    int  `json:"slot"`
		}
		decode(params, &p)
		if err := d.setLock(p.Enabled, p.Slot); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "DuplicateProfile":
		var p struct {
			Source int `json:"source"`
			Target int `json:"target"`
		}
		decode(params, &p)
		if err := d.DuplicateProfile(p.Source, p.Target); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "ExportProfile":
		var p struct {
			Slot int `json:"slot"`
		}
		decode(params, &p)
		return d.ExportProfile(p.Slot)

	case "ImportProfile":
		var p struct {
			Doc    map[string]any `json:"doc"`
			Target int            `json:"target"`
		}
		decode(params, &p)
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
		decode(params, &p)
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
		decode(params, &p)
		if err := d.saveSoftwareProfile(p.Name, p.Software); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "DeleteSoftwareProfile":
		var p struct {
			Name string `json:"name"`
		}
		decode(params, &p)
		if err := d.deleteSoftwareProfile(p.Name); err != nil {
			return nil, err
		}
		return d.Snapshot(), nil

	case "ApplySoftwareProfile":
		var p struct {
			Name string `json:"name"`
		}
		decode(params, &p)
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

func decode(params json.RawMessage, v any) {
	if len(params) == 0 {
		return
	}
	_ = json.Unmarshal(params, v)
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
	if pid > 0 && processAlive(pid) {
		err := syscall.Kill(pid, syscall.SIGUSR1)
		if err == nil {
			d.log("gui running (pid %d) — signalled to open window", pid)
			return
		}
		d.log("signalling GUI pid %d failed: %v — launching a new one", pid, err)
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

// spawnGUI launches the StrikeHub GUI next to the daemon binary (or on PATH),
// detached from the daemon's process group, with STRIKEHUB_SHOW=1 so it shows
// its window straight away.
func (d *Daemon) spawnGUI() {
	exe, err := os.Executable()
	if err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "strikehub-gui")
		if _, err := os.Stat(candidate); err == nil {
			exe = candidate
		}
	}
	bin, err := exec.LookPath(exe)
	if err != nil {
		d.setLastError("GUI binary not found (build strikehub-gui next to the daemon)")
		d.log("gui launch failed: %v", err)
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