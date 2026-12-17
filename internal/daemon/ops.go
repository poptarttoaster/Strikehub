package daemon

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"strikehub/internal/hidpp"
	"strikehub/internal/hits"
	"strikehub/internal/store"

	"github.com/godbus/dbus/v5"
)

// ---------------------------------------------------------------------------
// View types returned by the API
// ---------------------------------------------------------------------------

// DeviceView describes the connected mouse.
type DeviceView struct {
	Name     string `json:"name"`
	Firmware string `json:"firmware"`
}

// BatteryView is the charge state.
type BatteryView struct {
	Percent   int  `json:"percent"`
	Charging  bool `json:"charging"`
	Available bool `json:"available"`
}

// ProfileView is one onboard profile as shown in the UI.
type ProfileView struct {
	Slot    int    `json:"slot"`
	Sector  int    `json:"sector"`
	Enabled bool   `json:"enabled"`
	Name    string `json:"name"`
	DPIX    int    `json:"dpiX"`
	DPIY    int    `json:"dpiY"`
	RateHz  int    `json:"rateHz"`
	// LOD is the lift-off distance stored for the profile's edited DPI
	// stage (1 = Low, 2 = Medium, 3 = High), decoded from the sector's
	// extended-DPI record when the layout evidence holds; nil when the
	// layout is not established or the stage carries no LOD. Unlike the
	// live fn5 getter, the onboard byte is stored state, so a decoded
	// value is meaningful.
	LOD *int `json:"lod,omitempty"`
}

// LiveView is the device's currently reported state (may lag the truth on
// this firmware — getters occasionally return stale values).
type LiveView struct {
	DPI           int   `json:"dpi"`
	RateHz        int   `json:"rateHz"`
	RateSupported []int `json:"rateSupported"`
	// Surface is the gaming-surface mode the device reports (0 = Auto,
	// 1 = On, 2 = Off); omitted when the read failed or the feature is
	// absent. Polled with the other live fields — the mode can change
	// outside StrikeHub (e.g. G HUB) — and refreshed right after a
	// verified write. Bunny hop has no getter and is not shown here.
	Surface *int `json:"surface,omitempty"`
}

// AnalogSetView is one button's analog settings in logical units.
type AnalogSetView struct {
	Actuation int  `json:"actuation"`
	Rapid     int  `json:"rapid"`
	RapidOff  bool `json:"rapidOff"`
	Haptics   int  `json:"haptics"`
}

// AnalogView bundles caps and per-button state.
type AnalogView struct {
	Caps struct {
		Buttons         int `json:"buttons"`
		MaxActuation    int `json:"maxActuation"`
		MaxRapidTrigger int `json:"maxRapidTrigger"`
		MaxHaptics      int `json:"maxHaptics"`
	} `json:"caps"`
	L AnalogSetView `json:"L"`
	R AnalogSetView `json:"R"`
}

// Snapshot is the full state document served by GetState (and most mutations).
type Snapshot struct {
	Connected        bool                  `json:"connected"`
	Device           *DeviceView           `json:"device,omitempty"`
	Battery          *BatteryView          `json:"battery,omitempty"`
	Mode             int                   `json:"mode"`
	ModeName         string                `json:"modeName"`
	ActiveSlot       int                   `json:"activeSlot"`
	ActiveSector     int                   `json:"activeSector"`
	DefaultSlot      int                   `json:"defaultSlot"`
	Locked           lockView              `json:"locked"`
	SoftwareProfiles []softwareProfileView `json:"softwareProfiles"`
	Profiles         []ProfileView         `json:"profiles"`
	Live             *LiveView             `json:"live,omitempty"`
	Analog           *AnalogView           `json:"analog,omitempty"`
	Software         store.Software        `json:"software"`
	// Pending reports that the stored (desired) settings are not confirmed
	// on the device yet — an apply failed, only partially succeeded, or the
	// device is offline. PendingWhy explains what is outstanding; the
	// monitor loop retries with bounded backoff until it clears.
	Pending      bool   `json:"pending,omitempty"`
	PendingWhy   string `json:"pendingWhy,omitempty"`
	PendingAfter int    `json:"pendingAttempts,omitempty"` // consecutive failed confirmations
	LastError    string `json:"lastError,omitempty"`
	Warning      string `json:"warning,omitempty"`
	Autostart    bool   `json:"autostart"`
	Tray         bool   `json:"tray"`
	UptimeSec    int64  `json:"uptimeSec"`
}

// Snapshot renders the current daemon state.
func (d *Daemon) Snapshot() Snapshot {
	d.mu.Lock()
	defer d.mu.Unlock()

	s := Snapshot{
		Connected:        d.connected,
		Mode:             d.cfg.Mode,
		ModeName:         modeName(d.cfg.Mode),
		ActiveSlot:       d.activeSlot,
		ActiveSector:     d.activeSector,
		DefaultSlot:      d.cfg.DefaultSlot,
		Locked:           lockView{Enabled: d.cfg.Locked, Slot: d.cfg.LockedSlot},
		SoftwareProfiles: d.softwareProfileViews(), // caller holds mu
		Software:         d.cfg.Software,
		Pending:          d.pending,
		PendingWhy:       d.pendingWhy,
		PendingAfter:     d.pendingAttempts,
		LastError:        d.lastErr,
		Autostart:        d.cfg.Autostart,
		Tray:             d.trayOK,
		UptimeSec:        int64(time.Since(d.started).Seconds()),
	}
	if d.connected {
		s.Device = &DeviceView{Name: d.name, Firmware: d.firmware}
	}
	if d.batteryOK {
		s.Battery = &BatteryView{Percent: d.battery.Percent, Charging: d.battery.Charging, Available: d.battery.Available}
	}
	for _, p := range d.profiles {
		v := ProfileView{
			Slot: p.Index, Sector: p.Sector, Enabled: p.Enabled, Name: p.Name,
			DPIX: p.DPIX, DPIY: p.DPIY, RateHz: p.ReportRateHz,
		}
		if lod, ok := hidpp.ProfileStageLOD(p.Raw); ok {
			v.LOD = &lod
		}
		s.Profiles = append(s.Profiles, v)
	}
	if d.connected {
		lv := &LiveView{DPI: d.liveDPI, RateHz: d.liveRate, RateSupported: d.rateSupport}
		if d.surfaceOK {
			sv := d.liveSurface
			lv.Surface = &sv
		}
		s.Live = lv
	}
	if d.capsOK || d.analogOK[0] || d.analogOK[1] {
		av := &AnalogView{}
		av.Caps.Buttons = d.caps.Buttons
		av.Caps.MaxActuation = d.caps.MaxActuation
		av.Caps.MaxRapidTrigger = d.caps.MaxRapidTrigger
		av.Caps.MaxHaptics = d.caps.MaxHaptics
		av.L = analogView(d.analog[0], d.analogOK[0])
		av.R = analogView(d.analog[1], d.analogOK[1])
		s.Analog = av
	}
	return s
}

// analogView maps a device read-back to the logical view used by the UI.
//
// The level-0 → RapidOff mapping is kept for display: this firmware has no
// verified "off" encoding (review M6), so applyAnalogSet never writes level
// 0 and the device does not report it through the analog feature — a 0
// read-back can only come from state set outside StrikeHub. Mapping it keeps
// such a state renderable (and the checkbox consistent with it) instead of
// showing a bogus level.
func analogView(a hidpp.AnalogConfig, ok bool) AnalogSetView {
	if !ok {
		return AnalogSetView{}
	}
	return AnalogSetView{Actuation: a.Actuation, Rapid: a.RapidTrigger, RapidOff: a.RapidTrigger == 0, Haptics: a.Haptics}
}

// ---------------------------------------------------------------------------
// Device state reading
// ---------------------------------------------------------------------------

type devState struct {
	name          string
	firmware      string
	battery       hidpp.Battery
	caps          hidpp.AnalogCaps
	analog        [2]hidpp.AnalogConfig
	analogOK      [2]bool
	dpi           hidpp.DPIInfo
	rate          int
	rateSupported []int
	surface       int
	surfaceOK     bool
	profiles      []hidpp.Profile
	pinfo         hidpp.ProfileInfo
	activeSector  int
	activeSlot    int
	mode          byte
}

// readState populates everything we know about a device. Partial failures are
// collected as warnings rather than aborting the connect.
func (d *Daemon) readState(dev *hidpp.Device) (devState, []string) {
	var st devState
	var warns []string
	warnf := func(format string, args ...any) {
		warns = append(warns, fmt.Sprintf(format, args...))
	}

	if n, err := dev.DeviceName(); err == nil && n != "" {
		st.name = n
	} else {
		st.name = dev.Name
	}

	if f, err := dev.FeatureIndex(hidpp.FeatFwInfo); err == nil {
		if r, err := dev.Call(f.Index, 0x02); err == nil {
			s := string(r)
			if i := strings.IndexByte(s, 0); i >= 0 {
				s = s[:i]
			}
			st.firmware = strings.TrimSpace(s)
		} else {
			warnf("firmware read: %v", err)
		}
	} else {
		warnf("firmware feature missing: %v", err)
	}

	if b, err := dev.Battery(); err == nil {
		st.battery = b
	} else {
		warnf("battery: %v", err)
	}

	if c, err := dev.AnalogCaps(); err == nil {
		st.caps = c
	} else {
		warnf("analog caps: %v", err)
	}
	for b := 0; b < 2; b++ {
		if a, err := dev.AnalogConfig(b); err == nil {
			st.analog[b] = a
			st.analogOK[b] = true
		} else {
			warnf("analog button %d: %v", b, err)
		}
	}

	if di, err := dev.DPI(); err == nil {
		st.dpi = di
	} else if cur, err2 := dev.CurrentDPI(); err2 == nil {
		st.dpi = hidpp.DPIInfo{Current: cur}
	} else {
		warnf("dpi: %v", err)
	}

	if cur, sup, err := dev.ReportRate(); err == nil {
		st.rate, st.rateSupported = cur, sup
	} else {
		warnf("report rate: %v", err)
	}

	if s, err := dev.GamingSurface(); err == nil {
		st.surface, st.surfaceOK = s, true
	} else if !errors.Is(err, hidpp.ErrUnsupported) {
		// A genuinely absent feature is not a connect warning: the UI just
		// shows no live surface value (transient failures still warn).
		warnf("gaming surface: %v", err)
	}

	if m, err := dev.OnboardMode(); err == nil {
		st.mode = m
	} else {
		warnf("onboard mode: %v", err)
		st.mode = hidpp.OnboardModeOnboard
	}

	if ps, err := dev.Profiles(); err == nil {
		st.profiles = ps
	} else {
		warnf("profiles: %v", err)
	}
	if pi, err := dev.ProfileInfo(); err == nil {
		st.pinfo = pi
	}

	if sec, err := dev.CurrentProfileSector(); err == nil {
		st.activeSector = sec
		for _, p := range st.profiles {
			if p.Sector == sec {
				st.activeSlot = p.Index
			}
		}
	} else {
		warnf("active sector: %v", err)
	}

	return st, warns
}

// ---------------------------------------------------------------------------
// Apply engine
// ---------------------------------------------------------------------------

// warningsError marks a partially-applied state: the operation "succeeded"
// with complaints. Callers surface it as Snapshot.Warning instead of a
// hard API failure.
type warningsError struct{ msgs []string }

func (e *warningsError) Error() string { return strings.Join(e.msgs, "; ") }

func asWarnings(err error) (string, bool) {
	var we *warningsError
	if errors.As(err, &we) {
		return we.Error(), true
	}
	return "", false
}

// applyPolicy pushes the configured state to the device: mode first, then
// software settings or default-profile activation. devMu is held across the
// whole transaction (withDevice), so the device can never be closed or
// swapped mid-apply — the old fetch-then-release pattern could close the
// HID device underneath an in-flight transaction.
func (d *Daemon) applyPolicy() error {
	return d.withDevice(func(dev *hidpp.Device) error {
		return d.applyPolicyDev(dev)
	})
}

// applyPolicyDev is the apply body; the caller (applyPolicy) holds devMu.
func (d *Daemon) applyPolicyDev(dev *hidpp.Device) error {
	d.mu.Lock()
	cfgMode, defSlot, sw := d.cfg.Mode, d.cfg.DefaultSlot, d.cfg.Software
	locked, lockedSlot := d.cfg.Locked, d.cfg.LockedSlot
	profiles := append([]hidpp.Profile(nil), d.profiles...)
	d.mu.Unlock()

	if cur, err := dev.OnboardMode(); err == nil && int(cur) != cfgMode {
		if err := dev.SetOnboardMode(byte(cfgMode)); err != nil {
			return fmt.Errorf("switch to %s mode: %w", modeName(cfgMode), err)
		}
		d.mu.Lock()
		d.devMode = byte(cfgMode)
		d.mu.Unlock()
	}

	if cfgMode == store.ModeSoftware {
		return d.applySoftware(dev, sw)
	}

	// Onboard mode: activate the default ("desktop") profile if configured;
	// a persistent lock overrides the default with the pinned slot.
	target := defSlot
	if locked && lockedSlot >= 1 {
		target = lockedSlot
	}
	if target >= 1 {
		sector := 0
		for _, p := range profiles {
			if p.Index == target && p.Enabled {
				sector = p.Sector
				break
			}
		}
		if sector != 0 {
			// Compare against the device's actual sector, not the cache: a
			// stale cache must not suppress a needed activation (and would
			// make verification retry forever against the same no-op).
			if cur, err := dev.CurrentProfileSector(); err == nil && cur != sector {
				if err := dev.SetCurrentProfileSector(sector); err != nil {
					return fmt.Errorf("activate profile slot %d: %w", target, err)
				}
			}
			d.mu.Lock()
			d.activeSector = sector
			for _, p := range profiles {
				if p.Sector == sector {
					d.activeSlot = p.Index
				}
			}
			d.mu.Unlock()
		}
	}
	return nil
}

// applyPolicyTracked runs applyPolicy and maintains the pending
// bookkeeping: a fully applied, verified policy clears pending; a warning,
// a verification mismatch, or a hard error marks the desired state as not
// yet confirmed so the monitor loop retries with bounded backoff. Returns
// the warning text (for display) and the hard error (nil when the apply
// "succeeded with complaints" or was deferred).
//
// The apply, its verification and the pending update run as one settings
// transaction (review M1): no other persist-and-write path can interleave
// between them, so an older operation can never clear or overwrite the
// pending state a newer one established.
func (d *Daemon) applyPolicyTracked() (string, error) {
	d.txnMu.Lock()
	defer d.txnMu.Unlock()
	return d.applyPolicyTrackedHeld()
}

// applyPolicyTrackedHeld is the body of applyPolicyTracked. Callers must
// already hold txnMu — the settings mutators (setMode, setSoftware,
// restore) run it inside their own transaction.
func (d *Daemon) applyPolicyTrackedHeld() (string, error) {
	err := d.applyPolicy()
	if err != nil {
		if errors.Is(err, ErrNotConnected) {
			// Nothing to confirm while offline; connectAsync re-applies on
			// the next connection. Do not consume retry attempts.
			return "", err
		}
		var de *deferredError
		if errors.As(err, &de) {
			// Condition outside the daemon's control (e.g. rate above the
			// wired ceiling): slow re-check, no attempt-ceiling burnout.
			d.notePendingDeferred(de.Error())
			return de.Error(), nil
		}
		if w := asWarning(err); w != "" {
			d.notePending(w)
			return w, nil
		}
		d.notePending(err.Error())
		return "", err
	}
	// Clean apply: read the device back before calling it confirmed. A
	// failed read leaves the settings unconfirmed instead of silently
	// passing (review M2); unsupported fields are logged only — a device
	// that lacks a feature never blocks confirmation.
	v := d.verifyApplied()
	if len(v.Unsupported) > 0 {
		d.log("verification: %s", strings.Join(v.Unsupported, "; "))
	}
	if !v.confirmed() {
		why := v.reason()
		d.notePending(why)
		return why, nil
	}
	d.clearPending()
	return "", nil
}

// verifyDevice is the read-only slice of the device the verification step
// needs. *hidpp.Device satisfies it; tests substitute a fake so the
// compare logic is exercisable without hardware.
type verifyDevice interface {
	OnboardMode() (byte, error)
	CurrentDPIXY() (int, int, bool, error)
	ReportRate() (int, []int, error)
	AnalogConfig(button int) (hidpp.AnalogConfig, error)
	CurrentProfileSector() (int, error)
	GamingSurface() (int, error)
	LODStatus() (bool, int, error)
}

// verifyVerdict buckets one verification pass. Every checked field lands in
// exactly one bucket:
//
//   - Mismatched: the device reported a different value than desired.
//   - Unreadable: the getter failed; the field cannot be confirmed now.
//   - Unsupported: the device lacks the feature entirely; there is nothing
//     to confirm (e.g. DPI Y on a single-axis device).
//
// A failed read is never a silent pass (review M2): unreadable fields keep
// the settings unconfirmed.
type verifyVerdict struct {
	Mismatched  []string
	Unreadable  []string
	Unsupported []string
}

// confirmed reports whether every verifiable field matched. Mismatches and
// unreadable fields keep the settings unconfirmed; unsupported fields never
// block confirmation.
func (v verifyVerdict) confirmed() bool {
	return len(v.Mismatched) == 0 && len(v.Unreadable) == 0
}

// reason joins the blocking problems into one pending reason.
func (v verifyVerdict) reason() string {
	all := append(append([]string{}, v.Mismatched...), v.Unreadable...)
	return strings.Join(all, "; ")
}

// addReadProblem buckets a getter failure: an explicitly unsupported
// feature never blocks confirmation; any other failure leaves the field
// unconfirmed (review M2).
func (v *verifyVerdict) addReadProblem(field string, err error) {
	if errors.Is(err, hidpp.ErrUnsupported) {
		v.Unsupported = append(v.Unsupported, field+" not exposed by this device")
		return
	}
	v.Unreadable = append(v.Unreadable, field+" read-back failed: "+err.Error())
}

// verifyApplied reads the device state back after an apply and compares it
// with the desired configuration. A failed getter leaves the field
// unconfirmed instead of silently passing (review M2); unsupported features
// are reported separately and never block confirmation.
func (d *Daemon) verifyApplied() verifyVerdict {
	d.mu.Lock()
	mode := d.cfg.Mode
	sw := d.cfg.Software
	defSlot, locked, lockedSlot := d.cfg.DefaultSlot, d.cfg.Locked, d.cfg.LockedSlot
	profiles := append([]hidpp.Profile(nil), d.profiles...)
	d.mu.Unlock()

	var v verifyVerdict
	if err := d.withDevice(func(dev *hidpp.Device) error {
		v = verifyAppliedOn(dev, mode, sw, defSlot, locked, lockedSlot, profiles)
		return nil
	}); err != nil {
		// The device went away mid-verification: nothing is confirmed.
		return verifyVerdict{Unreadable: []string{"device read failed: " + err.Error()}}
	}
	return v
}

// verifyAppliedOn is the pure comparison; split out so it can be tested
// against a fake device without touching real hardware.
func verifyAppliedOn(dev verifyDevice, mode int, sw store.Software, defSlot int, locked bool, lockedSlot int, profiles []hidpp.Profile) verifyVerdict {
	var v verifyVerdict

	// The mode read-back applies in both onboard and software mode.
	if cur, err := dev.OnboardMode(); err != nil {
		v.addReadProblem("device mode", err)
	} else if int(cur) != mode {
		v.Mismatched = append(v.Mismatched, fmt.Sprintf("device is in %s mode, wanted %s", hidpp.OnboardModeName(cur), modeName(mode)))
	}

	if mode == store.ModeSoftware {
		x, y, hasY, err := dev.CurrentDPIXY()
		if err != nil {
			v.addReadProblem("DPI", err)
		} else {
			if x != sw.DPIX {
				v.Mismatched = append(v.Mismatched, fmt.Sprintf("DPI is %d, wanted %d", x, sw.DPIX))
			}
			switch {
			case !hasY:
				// The device exposes no independent Y axis: nothing to
				// compare, and nothing to confirm for Y.
				v.Unsupported = append(v.Unsupported, "DPI Y not exposed by this device")
			case y != sw.DPIY:
				v.Mismatched = append(v.Mismatched, fmt.Sprintf("DPI Y is %d, wanted %d", y, sw.DPIY))
			}
		}
		if rate, _, err := dev.ReportRate(); err != nil {
			v.addReadProblem("report rate", err)
		} else if rate != sw.RateHz {
			v.Mismatched = append(v.Mismatched, fmt.Sprintf("report rate is %d Hz, wanted %d Hz", rate, sw.RateHz))
		}
		// Gaming surface: verified only when the config carries a mode
		// (nil = never configured — nothing desired to compare). Bunny hop
		// is not verified here: the device has no getter for it, so the
		// write's acknowledgement is the only confirmation available.
		if sw.SurfaceMode != nil {
			s, err := dev.GamingSurface()
			if err != nil {
				v.addReadProblem("gaming surface", err)
			} else if s != *sw.SurfaceMode {
				v.Mismatched = append(v.Mismatched, fmt.Sprintf("gaming surface is %s, wanted %s", hidpp.SurfaceName(s), hidpp.SurfaceName(*sw.SurfaceMode)))
			}
		}
		// Lift-off distance: verified only when the config carries a
		// setting (nil = never configured — nothing desired to compare).
		// The fn5 LOD byte is documented stale (og.md: "The getter can
		// still report stale state"), so a getter mismatch is never a
		// failure: a positive match is meaningful confirmation, while the
		// fn6 acknowledgement plus the DPI read-back inside SetLOD is the
		// write's confirmation. Capability absence is bucketed unsupported
		// (never blocks); a failed read stays unconfirmed like every other
		// field (review M2).
		if sw.LOD != nil {
			capable, lod, err := dev.LODStatus()
			switch {
			case err != nil:
				v.addReadProblem("lift-off distance", err)
			case !capable:
				v.Unsupported = append(v.Unsupported, "lift-off distance not exposed by this device")
			case lod != *sw.LOD:
				// Stale getter (og.md): not evidence of a failed write.
			}
		}
		for b, s := range [2]store.AnalogSet{sw.AnalogL, sw.AnalogR} {
			a, err := dev.AnalogConfig(b)
			if err != nil {
				v.addReadProblem(fmt.Sprintf("button %d analog", b), err)
				continue
			}
			if a.Actuation != s.Actuation {
				v.Mismatched = append(v.Mismatched, fmt.Sprintf("button %d actuation is %d, wanted %d", b, a.Actuation, s.Actuation))
			}
			if s.RapidOff {
				// Rapid trigger Off has no verified wire encoding on this
				// firmware (review M6): the device cannot express "off"
				// through the analog feature, so there is nothing to
				// compare — bucketed unsupported (logged, never blocks
				// confirmation, never retried) whatever level it reports.
				v.Unsupported = append(v.Unsupported, fmt.Sprintf("button %d rapid-off not supported by this firmware", b))
			} else if a.RapidTrigger != s.Rapid {
				v.Mismatched = append(v.Mismatched, fmt.Sprintf("button %d rapid trigger is %d, wanted %d", b, a.RapidTrigger, s.Rapid))
			}
			if a.Haptics != s.Haptics {
				v.Mismatched = append(v.Mismatched, fmt.Sprintf("button %d haptics is %d, wanted %d", b, a.Haptics, s.Haptics))
			}
		}
		return v
	}

	// Onboard mode: the pinned/default slot must be the active sector.
	target := defSlot
	if locked && lockedSlot >= 1 {
		target = lockedSlot
	}
	if target < 1 {
		return v
	}
	sector := 0
	for _, p := range profiles {
		if p.Index == target && p.Enabled {
			sector = p.Sector
			break
		}
	}
	if sector == 0 {
		return v // nothing configured to activate
	}
	if cur, err := dev.CurrentProfileSector(); err != nil {
		v.addReadProblem("active profile sector", err)
	} else if cur != sector {
		v.Mismatched = append(v.Mismatched, fmt.Sprintf("active profile sector is %d, wanted %d (slot %d)", cur, sector, target))
	}
	return v
}

// applySoftware writes the software-mode settings to the device. Device must
// be in host mode (applyPolicy ensures it). Warnings are joined into a
// *warningsError; hard failures (rate/DPI rejected) are returned plainly.
// A desired polling rate the current connection cannot reach is reported as
// a *deferredError instead: retrying the same write on the same connection
// cannot succeed, and the rest of the settings still get written first.
func (d *Daemon) applySoftware(dev *hidpp.Device, sw store.Software) error {
	var warns []string

	// Desired rate above the current connection's ceiling (8000 Hz wanted
	// while USB-wired, which caps at 1000 Hz): defer rather than fail. The
	// wireless attach re-applies automatically; the slow deferred re-check
	// covers the case where no reconnect happens.
	rateDeferred, ceiling := false, 0
	if _, sup, err := dev.ReportRate(); err == nil && len(sup) > 0 && !rateInList(sup, sw.RateHz) {
		rateDeferred = true
		ceiling = sup[len(sup)-1]
	}
	if !rateDeferred {
		if err := dev.SetReportRate(sw.RateHz); err != nil {
			warns = append(warns, fmt.Sprintf("report rate %d Hz: %v", sw.RateHz, err))
		}
	}
	// The effective gaming surface for the LOD decisions below: the mode the
	// config carries (the write further down caches exactly this value), else
	// the cached live surface when a 0x8090 read landed, else unknown. A
	// device without 0x8090 — or a cache that never filled — stays unknown
	// and still attempts the LOD write: a sensor without the LOD capability
	// fails with ErrUnsupported, which stays silent.
	lodSurface := -1
	if sw.SurfaceMode != nil {
		lodSurface = *sw.SurfaceMode
	} else {
		d.mu.Lock()
		if d.surfaceOK {
			lodSurface = d.liveSurface
		}
		d.mu.Unlock()
	}
	// The saved LOD rides the DPI fn6 request in the same transaction when the
	// surface permits it (LOD only applies with Auto or On); Off keeps the
	// wire layer's carry-the-sensor's-current-value behaviour.
	var lodRide *int
	if sw.LOD != nil && lodSurface != hidpp.SurfaceOff {
		lodRide = sw.LOD
	}
	if err := dev.SetDPI(sw.DPIX, sw.DPIY, lodRide); err != nil {
		warns = append(warns, fmt.Sprintf("DPI %d: %v", sw.DPIX, err))
	}
	for b, s := range [2]store.AnalogSet{sw.AnalogL, sw.AnalogR} {
		warns = append(warns, applyAnalogSet(dev, b, s)...)
	}
	// Gaming surface: only written when the config actually carries a mode
	// (nil = never configured — leave the device's current mode alone). The
	// write is a verified read-modify-write and skips unchanged modes, so
	// re-applying on every connect never churns the feature.
	if sw.SurfaceMode != nil {
		if err := dev.SetGamingSurface(*sw.SurfaceMode); err != nil {
			if !errors.Is(err, hidpp.ErrUnsupported) {
				warns = append(warns, fmt.Sprintf("gaming surface %s: %v", hidpp.SurfaceName(*sw.SurfaceMode), err))
			}
		} else {
			// SetGamingSurface verified the mode by read-back; cache it so
			// the snapshot is honest before the next live poll.
			d.mu.Lock()
			d.liveSurface, d.surfaceOK = *sw.SurfaceMode, true
			d.mu.Unlock()
		}
	}
	// Lift-off distance: only written when the config actually carries a
	// setting (nil = never configured — leave the device's current LOD
	// alone). The LOD write is only available while the gaming surface is
	// Auto or On (og.md), so with the effective surface Off the write is
	// deferred like the rate ceiling: retrying the same write on the same
	// connection cannot succeed, and the rest of the settings still get
	// written first. The effective surface (lodSurface, computed above)
	// decides; when it permits, the verified write below applies the LOD on
	// top of the fn6 ride the DPI write already carried.
	lodDeferred := false
	if sw.LOD != nil {
		if lodSurface == hidpp.SurfaceOff {
			lodDeferred = true
		} else if err := dev.SetLOD(*sw.LOD); err != nil {
			if !errors.Is(err, hidpp.ErrUnsupported) {
				warns = append(warns, fmt.Sprintf("lift-off distance %s: %v", hidpp.LODName(*sw.LOD), err))
			}
		}
	}
	// Bunny hop is volatile on the device (fn0 has no getter), so the
	// configured value is re-issued on every apply: 0 = off keeps the wire
	// and the config in agreement even after a power cycle or a G HUB
	// write. nil = never configured — leave the device's window alone
	// instead of writing an off the user never asked for. The setter's
	// acknowledgement is the only confirmation the protocol offers — the
	// encoding itself was verified behaviorally on the live device (docs:
	// internal/hidpp/surface.go header).
	if sw.BunnyHopMs != nil {
		if err := dev.SetHostBunnyHopMs(*sw.BunnyHopMs); err != nil {
			if !errors.Is(err, hidpp.ErrUnsupported) {
				warns = append(warns, fmt.Sprintf("bunny hop %d ms: %v", *sw.BunnyHopMs, err))
			}
		}
	}
	if rateDeferred || lodDeferred {
		var reasons []string
		if rateDeferred {
			reasons = append(reasons, fmt.Sprintf("report rate %d Hz deferred: current connection supports up to %d Hz (8000 Hz needs LIGHTSPEED wireless)", sw.RateHz, ceiling))
		}
		if lodDeferred {
			reasons = append(reasons, "lift-off distance deferred: gaming surface is Off (LOD only applies with Auto or On)")
		}
		msg := strings.Join(reasons, "; ")
		if len(warns) > 0 {
			msg = strings.Join(warns, "; ") + "; " + msg
		}
		return &deferredError{msg}
	}
	if len(warns) == 0 {
		return nil
	}
	return &warningsError{warns}
}

// rateInList reports whether hz appears in the device's supported-rate list.
func rateInList(list []int, hz int) bool {
	for _, r := range list {
		if r == hz {
			return true
		}
	}
	return false
}

// applyAnalogSet writes one button's analog settings, returning warnings for
// encodings the firmware has not confirmed. Rapid trigger Off has no verified
// wire encoding on this firmware — the level-0 write is rejected by the
// device (hardware evidence: docs/reliability-pass.md section 6) — so the
// rapid write is skipped entirely rather than sent and retried (review M6).
// Older saved settings with RapidOff load and apply fine: the off request is
// ignored, and the other analog settings still apply.
func applyAnalogSet(dev *hidpp.Device, b int, s store.AnalogSet) []string {
	var warns []string
	if err := dev.SetActuation(b, s.Actuation); err != nil {
		warns = append(warns, fmt.Sprintf("button %d actuation: %v", b, err))
	}
	if !s.RapidOff {
		if err := dev.SetRapidTrigger(b, s.Rapid); err != nil {
			warns = append(warns, fmt.Sprintf("button %d rapid trigger: %v", b, err))
		}
	}
	if err := dev.SetHaptics(b, s.Haptics); err != nil {
		warns = append(warns, fmt.Sprintf("button %d haptics: %v", b, err))
	}
	return warns
}

// refreshLive re-reads values the mouse can change on its own (DPI button,
// profile switch button, charging state). devMu is held across the whole
// read session so the device cannot vanish mid-refresh.
func (d *Daemon) refreshLive() error {
	return d.withDevice(func(dev *hidpp.Device) error {
		changed := false
		// Review L2: the periodic poll consumes only the current DPI, so use
		// the lightweight single-get read. The full DPI() also pages the
		// capability list (up to 16 requests on the extended feature) every
		// poll for Min/Max/Step values nothing here reads; the snapshot gets
		// those from the one-shot readState at connect instead.
		if cur, err := dev.CurrentDPI(); err == nil {
			d.mu.Lock()
			d.liveDPI = cur
			d.mu.Unlock()
		}
		if cur, sup, err := dev.ReportRate(); err == nil {
			d.mu.Lock()
			d.liveRate, d.rateSupport = cur, sup
			d.mu.Unlock()
		}
		if s, err := dev.GamingSurface(); err == nil {
			d.mu.Lock()
			d.liveSurface, d.surfaceOK = s, true
			d.mu.Unlock()
		}
		if b, err := dev.Battery(); err == nil {
			d.mu.Lock()
			d.battery, d.batteryOK, d.charging = b, true, b.Charging
			d.mu.Unlock()
		}
		if sec, err := dev.CurrentProfileSector(); err == nil {
			d.mu.Lock()
			if sec != d.activeSector {
				d.activeSector = sec
				d.activeSlot = 0
				for _, p := range d.profiles {
					if p.Sector == sec {
						d.activeSlot = p.Index
					}
				}
				changed = true
			}
			d.mu.Unlock()
		}
		// A profile switch changes actuation/haptics too.
		for b := 0; b < 2; b++ {
			if a, err := dev.AnalogConfig(b); err == nil {
				d.mu.Lock()
				d.analog[b], d.analogOK[b] = a, true
				d.mu.Unlock()
			}
		}
		if changed {
			d.trayUpdate()
		}
		return nil
	})
}

// ---------------------------------------------------------------------------
// API operations
// ---------------------------------------------------------------------------

func (d *Daemon) reapply() error { return d.applyPolicy() }

func (d *Daemon) reapplyErr() (any, error) {
	err := d.reapply()
	if w, ok := asWarnings(err); ok {
		snap := d.Snapshot()
		snap.Warning = w
		return snap, nil
	}
	if err != nil {
		return nil, err
	}
	return d.Snapshot(), nil
}

func (d *Daemon) setMode(mode int) error {
	d.txnMu.Lock() // one settings transaction: persist + apply + verify (review M1)
	defer d.txnMu.Unlock()
	if mode != store.ModeOnboard && mode != store.ModeSoftware {
		return fmt.Errorf("invalid mode %d (want %d onboard or %d software)", mode, store.ModeOnboard, store.ModeSoftware)
	}
	d.mu.Lock()
	d.cfg.Mode = mode
	err := store.SaveConfig(d.cfg)
	d.mu.Unlock()
	if err != nil {
		return err
	}
	d.resetPending() // config change → fresh retry cycle
	if warn, perr := d.applyPolicyTrackedHeld(); perr != nil {
		if errors.Is(perr, ErrNotConnected) {
			// Stored; the policy applies automatically on connect.
		} else {
			d.setLastError("apply after mode switch: " + perr.Error())
			return perr
		}
	} else if warn != "" {
		d.setLastError(warn)
	}
	// A mode switch changes what the device reports (onboard profiles vs
	// software settings); refresh the live cache immediately.
	if rerr := d.refreshLive(); rerr != nil && !errors.Is(rerr, ErrNotConnected) {
		d.log("live refresh after mode switch: %v", rerr)
	}
	d.trayUpdate()
	return nil
}

// asWarning extracts the warning text from a *warningsError, if any.
func asWarning(err error) string {
	if w, ok := asWarnings(err); ok {
		return w
	}
	return ""
}

func (d *Daemon) setModeErr(mode int) (any, error) {
	err := d.setMode(mode)
	if err != nil {
		return nil, err
	}
	return d.Snapshot(), nil
}

func (d *Daemon) setSoftware(sw store.Software) error {
	d.txnMu.Lock() // one settings transaction: persist + apply + verify (review M1)
	defer d.txnMu.Unlock()
	d.mu.Lock()
	d.cfg.Software = sw
	err := store.SaveConfig(d.cfg)
	d.mu.Unlock()
	if err != nil {
		return err
	}
	d.mu.Lock()
	mode := d.cfg.Mode
	d.mu.Unlock()
	d.resetPending() // config change → fresh retry cycle
	if mode == store.ModeSoftware {
		if warn, aerr := d.applyPolicyTrackedHeld(); aerr != nil {
			if !errors.Is(aerr, ErrNotConnected) {
				return aerr
			}
			// Stored; applies on connect.
		} else if warn != "" {
			d.setLastError(warn)
		}
	}
	d.trayUpdate()
	return nil
}

// setAnalog stores and (in software mode) applies one button's settings.
// Returns a warning string when the change could only be stored.
func (d *Daemon) setAnalog(button int, s analogSetP) (string, error) {
	d.txnMu.Lock() // one settings transaction: persist + write + read-back (review M1)
	defer d.txnMu.Unlock()
	if button != 0 && button != 1 {
		return "", fmt.Errorf("button must be 0 (left) or 1 (right)")
	}
	set := store.AnalogSet{Actuation: s.Actuation, Rapid: s.Rapid, RapidOff: s.RapidOff, Haptics: s.Haptics}
	if set.Actuation < hits.MinActuation || set.Actuation > hits.MaxActuation {
		return "", fmt.Errorf("actuation %d out of range %d..%d", set.Actuation, hits.MinActuation, hits.MaxActuation)
	}
	if !set.RapidOff && (set.Rapid < hits.MinRapid || set.Rapid > hits.MaxRapid) {
		return "", fmt.Errorf("rapid trigger %d out of range %d..%d", set.Rapid, hits.MinRapid, hits.MaxRapid)
	}
	if set.Haptics < hits.MinHaptics || set.Haptics > hits.MaxHaptics {
		return "", fmt.Errorf("haptics %d out of range %d..%d (0=Off)", set.Haptics, hits.MinHaptics, hits.MaxHaptics)
	}

	d.mu.Lock()
	if button == 0 {
		d.cfg.Software.AnalogL = set
	} else {
		d.cfg.Software.AnalogR = set
	}
	err := store.SaveConfig(d.cfg)
	mode := d.cfg.Mode
	d.mu.Unlock()
	if err != nil {
		return "", err
	}

	d.resetPending() // config change → fresh retry cycle
	if !d.connectedSnapshot() {
		return "stored (mouse offline — will apply on connect)", nil
	}
	if mode != store.ModeSoftware {
		return "stored in software config; onboard-mode sector writes for analog settings are not firmware-verified yet", nil
	}

	// One withDevice session covers the write and the read-back, so the
	// device cannot be closed between the two (the old code fetched dev,
	// released the lock, then used it — a use-after-close window).
	var warns []string
	var readback hidpp.AnalogConfig
	var haveReadback bool
	var readErr error
	aerr := d.withDevice(func(dev *hidpp.Device) error {
		warns = applyAnalogSet(dev, button, set)
		if a, err := dev.AnalogConfig(button); err == nil {
			readback, haveReadback = a, true
			d.mu.Lock()
			d.analog[button], d.analogOK[button] = a, true
			d.mu.Unlock()
		} else {
			readErr = err
		}
		return nil
	})
	if aerr != nil {
		if errors.Is(aerr, ErrNotConnected) {
			return "stored (mouse went offline — will apply on connect)", nil
		}
		return "", aerr
	}
	// Confirm the firmware took the values; a mismatch — or a read that
	// failed after a successful write — marks the change unconfirmed so
	// the retry engine re-applies it (review M2).
	if why := analogReadbackProblem(button, set, readback, haveReadback, readErr); why != "" {
		warns = append(warns, why)
	}
	if len(warns) > 0 {
		why := strings.Join(warns, "; ")
		d.notePending(why)
		return why, nil
	}
	return "", nil
}

// analogReadbackProblem reports the confirmation outcome for one button's
// analog write: read-back mismatches against the desired set, or a read
// that failed after a successful write — which leaves the acknowledged
// change unconfirmed instead of silently confirmed (review M2). It returns
// "" when the write is confirmed.
func analogReadbackProblem(button int, s store.AnalogSet, a hidpp.AnalogConfig, haveReadback bool, readErr error) string {
	if !haveReadback {
		return fmt.Sprintf("button %d read-back failed after set: %v", button, readErr)
	}
	return strings.Join(verifyAnalogSetOn(button, a, s), "; ")
}

// verifyAnalogSetOn compares one button's read-back against the desired set,
// using the same rapid-off convention as the writer: rapid trigger Off is not
// compared at all. This firmware has no verified encoding for off (review
// M6), so the writer never sends one and the read-back's rapid level never
// blocks confirmation — the off request stays ignored, like on the wire.
func verifyAnalogSetOn(b int, a hidpp.AnalogConfig, s store.AnalogSet) []string {
	var problems []string
	if a.Actuation != s.Actuation {
		problems = append(problems, fmt.Sprintf("button %d actuation read-back %d, wanted %d", b, a.Actuation, s.Actuation))
	}
	if !s.RapidOff && a.RapidTrigger != s.Rapid {
		problems = append(problems, fmt.Sprintf("button %d rapid trigger read-back %d, wanted %d", b, a.RapidTrigger, s.Rapid))
	}
	if a.Haptics != s.Haptics {
		problems = append(problems, fmt.Sprintf("button %d haptics read-back %d, wanted %d", b, a.Haptics, s.Haptics))
	}
	return problems
}

// dpiReader is the read-back slice the live DPI setter needs after a
// successful write; *hidpp.Device satisfies it and tests substitute a fake
// (review M2).
type dpiReader interface {
	CurrentDPIXY() (int, int, bool, error)
}

// verifyDPIAfterSet compares a post-set DPI read-back against the desired
// X/Y. It returns the pending reason, or "" when confirmed: a failed read
// leaves the acknowledged write unconfirmed, and Y is compared only where
// the protocol exposes it (review M2). The live X cache is refreshed on a
// successful read.
func (d *Daemon) verifyDPIAfterSet(x, y int, dev dpiReader) string {
	dx, dy, hasY, err := dev.CurrentDPIXY()
	if err != nil {
		return fmt.Sprintf("DPI %d/%d acknowledged but read-back failed: %v", x, y, err)
	}
	d.mu.Lock()
	d.liveDPI = dx
	d.mu.Unlock()
	if dx != x {
		return fmt.Sprintf("DPI read-back %d, wanted %d", dx, x)
	}
	if hasY && dy != y {
		return fmt.Sprintf("DPI Y read-back %d, wanted %d", dy, y)
	}
	return ""
}

// rateReader is the read-back slice the live report-rate setter needs after
// a successful write (review M2).
type rateReader interface {
	ReportRate() (int, []int, error)
}

// verifyRateAfterSet compares a post-set report-rate read-back against the
// desired rate; a failed read leaves the acknowledged write unconfirmed
// instead of silently confirmed (review M2). It returns the pending reason,
// or "" when confirmed.
func (d *Daemon) verifyRateAfterSet(hz int, dev rateReader) string {
	cur, sup, err := dev.ReportRate()
	if err != nil {
		return fmt.Sprintf("report rate %d Hz acknowledged but read-back failed: %v", hz, err)
	}
	d.mu.Lock()
	d.liveRate, d.rateSupport = cur, sup
	d.mu.Unlock()
	if cur != hz {
		return fmt.Sprintf("report rate read-back %d Hz, wanted %d Hz", cur, hz)
	}
	return ""
}

type analogSetP struct {
	Actuation int  `json:"actuation"`
	Rapid     int  `json:"rapid"`
	RapidOff  bool `json:"rapidOff"`
	Haptics   int  `json:"haptics"`
}

func (d *Daemon) connectedSnapshot() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.connected
}

func (d *Daemon) setDPI(x, y int) error {
	d.txnMu.Lock() // one settings transaction: persist + write + read-back (review M1)
	defer d.txnMu.Unlock()
	d.mu.Lock()
	mode := d.cfg.Mode
	d.mu.Unlock()
	if mode != store.ModeSoftware {
		return errors.New("live DPI setting requires software mode; in onboard mode edit the profile's resolution instead")
	}
	if x < 100 || x > hidpp.MaxDPI {
		return fmt.Errorf("DPI %d out of range 100..%d", x, hidpp.MaxDPI)
	}
	if y < 100 || y > hidpp.MaxDPI {
		return fmt.Errorf("DPI Y %d out of range 100..%d", y, hidpp.MaxDPI)
	}
	d.mu.Lock()
	d.cfg.Software.DPIX, d.cfg.Software.DPIY = x, y
	// The saved LOD rides the same fn6 request when set and the surface is
	// not known to be Off (LOD only applies with Auto or On — the same gate
	// as setLOD). An unknown surface still rides: the sensor's LOD
	// capability check lives in the wire layer. nil keeps the wire layer's
	// carry-the-sensor's-current-value behaviour.
	var lodRide *int
	if l := d.cfg.Software.LOD; l != nil && !(d.connected && d.surfaceOK && d.liveSurface == hidpp.SurfaceOff) {
		v := *l
		lodRide = &v
	}
	err := store.SaveConfig(d.cfg)
	d.mu.Unlock()
	if err != nil {
		return err
	}

	d.resetPending()
	err = d.withDevice(func(dev *hidpp.Device) error {
		if err := dev.SetDPI(x, y, lodRide); err != nil {
			return err
		}
		// A setter acknowledgement alone is not confirmation: compare the
		// read-back on both axes where the protocol exposes them, and
		// leave the change unconfirmed when the read fails (review M2).
		if why := d.verifyDPIAfterSet(x, y, dev); why != "" {
			d.notePending(why)
		}
		return nil
	})
	if errors.Is(err, ErrNotConnected) {
		return nil // stored; the live setter runs on connect
	}
	if err != nil {
		d.notePending(fmt.Sprintf("DPI %d/%d: %v", x, y, err))
		return err
	}
	d.trayUpdate()
	return nil
}

func (d *Daemon) setRate(hz int) error {
	d.txnMu.Lock() // one settings transaction: persist + write + read-back (review M1)
	defer d.txnMu.Unlock()
	d.mu.Lock()
	mode := d.cfg.Mode
	d.mu.Unlock()
	if mode != store.ModeSoftware {
		return errors.New("live report-rate setting requires software mode; in onboard mode edit the profile's report rate instead")
	}
	valid := false
	for _, r := range []int{125, 250, 500, 1000, 2000, 4000, 8000} {
		if hz == r {
			valid = true
		}
	}
	if !valid {
		return fmt.Errorf("unsupported polling rate %d Hz", hz)
	}
	// Respect the device's current hardware ceiling: USB-wired is capped at
	// 1000 Hz; 8000 Hz is only reachable on LIGHTSPEED wireless. The live
	// dashboard only offers the device's currently-supported rates, so this
	// guard turns a misleading timeout into a clear message for direct API
	// calls — and avoids persisting a rate the current connection can't reach.
	d.mu.Lock()
	sup := append([]int(nil), d.rateSupport...)
	d.mu.Unlock()
	if len(sup) > 0 {
		reachable := false
		for _, r := range sup {
			if r == hz {
				reachable = true
				break
			}
		}
		if !reachable {
			return fmt.Errorf("%d Hz not reachable on the current connection (device supports up to %d Hz now; USB-wired caps at 1000 Hz, 8000 Hz needs LIGHTSPEED wireless)", hz, sup[len(sup)-1])
		}
	}
	d.mu.Lock()
	d.cfg.Software.RateHz = hz
	err := store.SaveConfig(d.cfg)
	d.mu.Unlock()
	if err != nil {
		return err
	}

	err = d.withDevice(func(dev *hidpp.Device) error {
		if err := dev.SetReportRate(hz); err != nil {
			return err
		}
		// As with DPI: the acknowledgement is not confirmation — a failed
		// read leaves the change unconfirmed (review M2).
		if why := d.verifyRateAfterSet(hz, dev); why != "" {
			d.notePendingFailure(why)
		}
		return nil
	})
	if errors.Is(err, ErrNotConnected) {
		return nil // stored; the live setter runs on connect
	}
	if err != nil {
		d.notePendingFailure(fmt.Sprintf("report rate %d Hz: %v", hz, err))
		return err
	}
	d.trayUpdate()
	return nil
}

// setGamingSurface stores and applies the gaming-surface mode (software
// mode only). The write is the verified read-modify-write of ModeStatus
// 0x8090 fn1 — the hidpp layer reads back the mode itself and skips the
// write when the device already reports it — so there is no separate
// confirmation step: the setter's success is the confirmation.
func (d *Daemon) setGamingSurface(mode int) error {
	d.txnMu.Lock() // one settings transaction: persist + write + read-back (review M1)
	defer d.txnMu.Unlock()
	if mode < hidpp.SurfaceAuto || mode > hidpp.SurfaceOff {
		return fmt.Errorf("gaming surface mode %d out of range (0 = Auto, 1 = On, 2 = Off)", mode)
	}
	d.mu.Lock()
	if d.cfg.Mode != store.ModeSoftware {
		d.mu.Unlock()
		return errors.New("gaming surface setting requires software mode; the mode is a host-mode feature")
	}
	// Respect known feature availability, like setRate's ceiling guard: a
	// connected device that does not expose 0x8090 fails clearly instead of
	// persisting a setting that can never apply. Offline the availability
	// is unknown — store it and let connect re-check.
	if d.connected && !d.surfaceOK {
		d.mu.Unlock()
		return errors.New("gaming surface is not exposed by this device")
	}
	d.cfg.Software.SurfaceMode = &mode
	err := store.SaveConfig(d.cfg)
	d.mu.Unlock()
	if err != nil {
		return err
	}

	err = d.withDevice(func(dev *hidpp.Device) error {
		if err := dev.SetGamingSurface(mode); err != nil {
			return err
		}
		// SetGamingSurface verified the mode by read-back; cache it so the
		// snapshot is honest immediately, before the next live poll.
		d.mu.Lock()
		d.liveSurface, d.surfaceOK = mode, true
		lod := d.cfg.Software.LOD
		d.mu.Unlock()
		// Re-apply the saved lift-off distance in the same session: the LOD
		// write only takes effect while the gaming surface is Auto or On, so
		// a preference stored while the surface was Off (setLOD defers it)
		// would otherwise sit unapplied until the next connect. Re-issue it
		// here whenever the new mode permits. A failed LOD write is recorded
		// for retry but never fails the surface change, which landed and
		// verified; an absent LOD capability stays silent (ErrUnsupported
		// discipline, like every other setter). This runs inline — routing
		// through d.setLOD would reacquire txnMu recursively.
		if mode != hidpp.SurfaceOff && lod != nil {
			if err := dev.SetLOD(*lod); err != nil && !errors.Is(err, hidpp.ErrUnsupported) {
				d.notePendingFailure(fmt.Sprintf("lift-off distance %s: %v", hidpp.LODName(*lod), err))
			}
		}
		return nil
	})
	if errors.Is(err, ErrNotConnected) {
		return nil // stored; the live setter runs on connect
	}
	if err != nil {
		if !errors.Is(err, hidpp.ErrUnsupported) {
			d.notePendingFailure(fmt.Sprintf("gaming surface %s: %v", hidpp.SurfaceName(mode), err))
		}
		return err
	}
	d.trayUpdate()
	return nil
}

// setBunnyHopMs stores and applies the host bunny-hop (scroll-wheel filter)
// window: 0 = off, otherwise 100..1000 ms in steps of 10. The device has no
// getter for this setting (fn0 reads zeros), so the write's acknowledgement
// is the only confirmation the protocol offers — the encoding itself was
// verified behaviorally on the live device (internal/hidpp/surface.go
// header). The setting is volatile: applySoftware re-issues it on connect.
func (d *Daemon) setBunnyHopMs(ms int) error {
	d.txnMu.Lock() // one settings transaction: persist + write (review M1)
	defer d.txnMu.Unlock()
	if ms != 0 && (ms < hidpp.BunnyHopMinMs || ms > hidpp.BunnyHopMaxMs || ms%hidpp.BunnyHopStepMs != 0) {
		return fmt.Errorf("bunny hop %d ms out of range: 0 (off) or %d..%d ms in steps of %d",
			ms, hidpp.BunnyHopMinMs, hidpp.BunnyHopMaxMs, hidpp.BunnyHopStepMs)
	}
	d.mu.Lock()
	if d.cfg.Mode != store.ModeSoftware {
		d.mu.Unlock()
		return errors.New("bunny hop setting requires software mode; it is a host-mode feature")
	}
	// Store a pointer so "never configured" (nil) stays distinct from an
	// explicit off (0) in the persisted config.
	bhop := ms
	d.cfg.Software.BunnyHopMs = &bhop
	err := store.SaveConfig(d.cfg)
	d.mu.Unlock()
	if err != nil {
		return err
	}

	err = d.withDevice(func(dev *hidpp.Device) error {
		return dev.SetHostBunnyHopMs(ms)
	})
	if errors.Is(err, ErrNotConnected) {
		return nil // stored; the live setter runs on connect
	}
	if err != nil {
		if !errors.Is(err, hidpp.ErrUnsupported) {
			d.notePendingFailure(fmt.Sprintf("bunny hop %d ms: %v", ms, err))
		}
		return err
	}
	d.trayUpdate()
	return nil
}

// setLOD stores and applies the lift-off distance (LOD): 1 = Low, 2 =
// Medium, 3 = High; 0 removes the setting ("do not set" — the device
// keeps its current lift-off distance and apply stops re-issuing one,
// like bunny hop's 0 = off). The device has no reliable getter for this
// setting — the fn5 LOD byte is documented stale (og.md) — so the
// confirmation is the fn6 acknowledgement plus the DPI read-back of the
// same transaction (hidpp.Device.SetLOD), and the setting is volatile:
// applySoftware re-issues it on every connect. The LOD write is only
// available while the gaming surface is Auto or On (og.md): with the
// surface known to be Off the write is deferred like the rate ceiling —
// retrying the same write on the same connection cannot succeed — while
// an unknown surface (offline, or a device that never confirmed 0x8090)
// still attempts the write: a sensor without the LOD capability fails
// with ErrUnsupported.
func (d *Daemon) setLOD(lod int) error {
	d.txnMu.Lock() // one settings transaction: persist + write (review M1)
	defer d.txnMu.Unlock()
	if lod < 0 || lod > hidpp.LODHigh {
		return fmt.Errorf("lift-off distance %d out of range (1 = Low, 2 = Medium, 3 = High, 0 = do not set)", lod)
	}
	d.mu.Lock()
	if d.cfg.Mode != store.ModeSoftware {
		d.mu.Unlock()
		return errors.New("lift-off distance requires software mode; it is a host-mode feature")
	}
	if lod == 0 {
		// Remove the preference: config-only — the device keeps its
		// current lift-off distance, so nothing is written and no
		// pending retry is created (apply skips a nil LOD).
		d.cfg.Software.LOD = nil
		d.mu.Unlock()
		if err := store.SaveConfig(d.cfg); err != nil {
			return err
		}
		d.trayUpdate()
		return nil
	}
	// Surface Off defers the write (the gate above); the surface state is
	// only known once the device confirmed 0x8090 and a read landed, so
	// an unknown surface attempts the write instead.
	surfaceOff := d.connected && d.surfaceOK && d.liveSurface == hidpp.SurfaceOff
	// Store a pointer so "never configured" (nil) stays distinct from an
	// explicit level in the persisted config.
	l := lod
	d.cfg.Software.LOD = &l
	d.mu.Unlock()
	if err := store.SaveConfig(d.cfg); err != nil {
		return err
	}
	if surfaceOff {
		why := "lift-off distance deferred: gaming surface is Off (LOD only applies with Auto or On)"
		d.notePendingDeferred(why)
		return &deferredError{msg: why}
	}

	err := d.withDevice(func(dev *hidpp.Device) error {
		return dev.SetLOD(lod)
	})
	if errors.Is(err, ErrNotConnected) {
		return nil // stored; the live setter runs on connect
	}
	if err != nil {
		if !errors.Is(err, hidpp.ErrUnsupported) {
			d.notePendingFailure(fmt.Sprintf("lift-off distance %s: %v", hidpp.LODName(lod), err))
		}
		return err
	}
	d.trayUpdate()
	return nil
}

// ---------------------------------------------------------------------------
// Profile management
// ---------------------------------------------------------------------------

type profilePatch struct {
	Name    *string `json:"name"`
	Enabled *bool   `json:"enabled"`
	DPIX    *int    `json:"dpiX"`
	DPIY    *int    `json:"dpiY"`
	RateHz  *int    `json:"rateHz"`
	LOD     *int    `json:"lod"`
}

func (d *Daemon) slotSector(slot int) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, p := range d.profiles {
		if p.Index == slot {
			return p.Sector, nil
		}
	}
	return 0, fmt.Errorf("no profile slot %d", slot)
}

func (d *Daemon) switchProfile(slot int) error {
	d.txnMu.Lock() // one settings transaction: device switch + persist (review M1)
	defer d.txnMu.Unlock()
	if ls := d.lockedSlot(); ls != 0 && slot != ls {
		return fmt.Errorf("profile lock is on (pinned to slot %d) — unlock it in StrikeHub to switch", ls)
	}
	if err := d.validateSlot(slot); err != nil {
		return err
	}
	sector, err := d.slotSector(slot)
	if err != nil {
		return err
	}
	if err := d.withDevice(func(dev *hidpp.Device) error {
		return dev.SetCurrentProfileSector(sector)
	}); err != nil {
		return err
	}
	d.mu.Lock()
	d.activeSector, d.activeSlot = sector, slot
	d.cfg.LastActiveSlot = slot
	if serr := store.SaveConfig(d.cfg); serr != nil {
		// The device switch succeeded; only persistence failed. Keep the
		// operation successful but make the loss visible.
		d.log("persist LastActiveSlot after profile switch: %v", serr)
	}
	d.mu.Unlock()
	_ = d.refreshLive() // profile switch changes analog + rate; re-read
	d.trayUpdate()
	return nil
}

func (d *Daemon) readProfile(slot int) (any, error) {
	if err := d.validateSlot(slot); err != nil {
		return nil, err
	}
	sector, err := d.slotSector(slot)
	if err != nil {
		return nil, err
	}
	var raw []byte
	if err := d.withDevice(func(dev *hidpp.Device) error {
		r, rerr := dev.ReadSector(sector)
		raw = r
		return rerr
	}); err != nil {
		return nil, err
	}
	d.mu.Lock()
	var view ProfileView
	for _, p := range d.profiles {
		if p.Index == slot {
			view = ProfileView{Slot: p.Index, Sector: p.Sector, Enabled: p.Enabled, Name: p.Name, DPIX: p.DPIX, DPIY: p.DPIY, RateHz: p.ReportRateHz}
		}
	}
	d.mu.Unlock()
	prof := hidpp.DecodeProfile(sector, raw)
	buttons := make([]buttonView, 0, 16)
	for i := 0; i < 16; i++ {
		a := prof.Buttons[i]
		buttons = append(buttons, buttonView{
			Index: i, Kind: kindName(a.Kind), Code: int(a.Code), Mods: int(a.Mods), Text: a.Describe(),
		})
	}
	return map[string]any{
		"profile": view,
		"buttons": buttons,
		"raw":     base64.StdEncoding.EncodeToString(raw),
	}, nil
}

// buttonView is one decoded onboard button slot as served by ReadProfile.
type buttonView struct {
	Index int    `json:"index"`
	Kind  string `json:"kind"`
	Code  int    `json:"code"`
	Mods  int    `json:"mods"`
	Text  string `json:"text"`
}

func kindName(k hidpp.ButtonKind) string {
	switch k {
	case hidpp.ButtonMouse:
		return "mouse"
	case hidpp.ButtonKey:
		return "key"
	case hidpp.ButtonConsumer:
		return "media"
	case hidpp.ButtonFunction:
		return "function"
	case hidpp.ButtonDisabled:
		return "disabled"
	default:
		return "raw"
	}
}

func (d *Daemon) writeProfile(slot int, patch profilePatch) error {
	if err := d.validateSlot(slot); err != nil {
		return err
	}
	d.mu.Lock()
	mode := d.cfg.Mode
	d.mu.Unlock()
	if mode != store.ModeOnboard {
		return errors.New("profile edits write onboard memory; switch to onboard mode first")
	}
	sector, err := d.slotSector(slot)
	if err != nil {
		return err
	}

	// Pure validation that does not need the device: only explicitly
	// patched fields are checked (an unpatched axis keeps the sector's
	// stored value, valid from when it was stored).
	if patch.Name != nil {
		if r := []rune(*patch.Name); len(r) > 24 {
			return fmt.Errorf("profile name too long (%d runes, max 24)", len(r))
		}
	}
	if patch.DPIX != nil && (*patch.DPIX < 100 || *patch.DPIX > hidpp.MaxDPI) {
		return fmt.Errorf("DPI out of range 100..%d", hidpp.MaxDPI)
	}
	if patch.DPIY != nil && (*patch.DPIY < 100 || *patch.DPIY > hidpp.MaxDPI) {
		return fmt.Errorf("DPI out of range 100..%d", hidpp.MaxDPI)
	}
	if patch.LOD != nil {
		if *patch.LOD < hidpp.LODLow || *patch.LOD > hidpp.LODHigh {
			return fmt.Errorf("lift-off distance must be %d (Low), %d (Medium) or %d (High)", hidpp.LODLow, hidpp.LODMedium, hidpp.LODHigh)
		}
	}
	if patch.RateHz != nil && !hidpp.ProfileRateSupported(*patch.RateHz) {
		return fmt.Errorf("unsupported polling rate %d Hz", *patch.RateHz)
	}

	// All writes in one device session: the profile cannot be left
	// half-written by a device swap, and the cached-list refresh rides the
	// same handle. Order matters: the LOD evidence gate runs before any
	// device write — the control-sector enabled flag included — so a sector
	// that cannot take the requested LOD is refused with zero writes.
	if err := d.withDevice(func(dev *hidpp.Device) error {
		if patch.LOD != nil {
			if err := dev.VerifyProfileLOD(sector, *patch.LOD); err != nil {
				return fmt.Errorf("set lift-off distance: %w", err)
			}
		}
		enabledDone := false
		if patch.Enabled != nil {
			if err := dev.SetProfileEnabled(slot, *patch.Enabled); err != nil {
				return fmt.Errorf("set enabled: %w", err)
			}
			enabledDone = true
		}
		// Every same-sector field in one read-modify-write: one flash
		// transaction instead of one per field.
		var editErr error
		if patch.Name != nil || patch.DPIX != nil || patch.DPIY != nil || patch.LOD != nil || patch.RateHz != nil {
			edit := hidpp.ProfileEdit{
				Name:   patch.Name,
				DPIX:   patch.DPIX,
				DPIY:   patch.DPIY,
				LOD:    patch.LOD,
				RateHz: patch.RateHz,
			}
			if err := dev.WriteProfileEdit(sector, edit); err != nil {
				if enabledDone {
					// The enabled flag lives in the control sector and
					// already landed: report the partial outcome
					// precisely instead of pretending nothing changed.
					editErr = fmt.Errorf("profile edit failed after the enabled flag was set: %w", err)
				} else {
					editErr = err
				}
			}
		}
		// A rate edit bounces the profile through another enabled slot so
		// the firmware reloads its rate. The bounce runs whenever a rate
		// was requested — even when the rate byte itself did not change,
		// because the switch is what makes the rate take effect — but only
		// after the sector edit landed.
		if patch.RateHz != nil && editErr == nil {
			if err := dev.ReloadProfile(sector); err != nil {
				editErr = fmt.Errorf("reload profile after rate edit: %w", err)
			}
		}
		// Refresh the cached profile list (names/rates/enabled flags may
		// have changed) — even when a write in this session failed: the
		// enabled flag may have landed before the sector edit failed, and
		// the cache must reflect what the device actually holds.
		if ps, err := dev.Profiles(); err == nil {
			d.mu.Lock()
			d.profiles = ps
			d.mu.Unlock()
		}
		return editErr
	}); err != nil {
		return err
	}
	// A rate edit reloads the profile, which can change actuation/haptics and
	// the active sector; re-read the live state so the cache stays honest.
	if rerr := d.refreshLive(); rerr != nil {
		d.log("live refresh after profile write: %v", rerr)
	}
	d.trayUpdate()
	return nil
}

// rescan forces an immediate refresh (connected) or connect attempt (offline).
func (d *Daemon) rescan() (any, error) {
	d.mu.Lock()
	connected, connecting := d.connected, d.connecting
	if !connected && !connecting {
		d.connecting = true
		d.attempts = 0
		d.lastAttempt = time.Time{} // due immediately
	}
	d.mu.Unlock()

	if connected {
		if err := d.refreshLive(); err != nil {
			return nil, err
		}
		_ = d.withDevice(func(dev *hidpp.Device) error {
			if ps, err := dev.Profiles(); err == nil {
				d.mu.Lock()
				d.profiles = ps
				d.mu.Unlock()
			}
			return nil
		})
	} else if !connecting {
		go d.connectAsync()
	}
	d.trayUpdate()
	return d.Snapshot(), nil
}

// ---------------------------------------------------------------------------
// HITS codes
// ---------------------------------------------------------------------------

func (d *Daemon) importHits(code string) (any, error) {
	d.txnMu.Lock() // one settings transaction: persist + write + read-back (review M1)
	defer d.txnMu.Unlock()
	s, err := hits.Decode(code)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.cfg.Software.AnalogL = store.AnalogSet{Actuation: s.ActuationL, Rapid: s.RapidL, Haptics: s.HapticsL}
	d.cfg.Software.AnalogR = store.AnalogSet{Actuation: s.ActuationR, Rapid: s.RapidR, RapidOff: s.RapidROff, Haptics: s.HapticsR}
	if d.cfg.Software.AnalogR.RapidOff {
		d.cfg.Software.AnalogR.Rapid = hits.MinRapid
	}
	err = store.SaveConfig(d.cfg)
	mode := d.cfg.Mode
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	swL, swR := d.cfg.Software.AnalogL, d.cfg.Software.AnalogR
	d.mu.Unlock()

	applied := false
	warning := ""
	d.resetPending() // config change → fresh retry cycle
	connected := d.connectedSnapshot()
	switch {
	case connected && mode == store.ModeSoftware:
		var warns []string
		aerr := d.withDevice(func(dev *hidpp.Device) error {
			warns = append(warns, applyAnalogSet(dev, 0, swL)...)
			warns = append(warns, applyAnalogSet(dev, 1, swR)...)
			return nil
		})
		switch {
		case errors.Is(aerr, ErrNotConnected):
			warning = "stored; will apply on connect"
		case aerr != nil:
			return nil, aerr
		default:
			applied = true
			if len(warns) > 0 {
				warning = strings.Join(warns, "; ")
				d.notePending(warning)
			}
		}
	case connected:
		warning = "stored; onboard-mode sector writes for analog settings are not firmware-verified yet"
	default:
		warning = "stored; will apply on connect"
	}

	canon, err := hits.Encode(s)
	if err != nil {
		canon = code
	}
	return map[string]any{
		"code":     canon,
		"settings": s,
		"applied":  applied,
		"warning":  warning,
	}, nil
}

func (d *Daemon) exportHits() (any, error) {
	d.mu.Lock()
	sw := d.cfg.Software
	d.mu.Unlock()
	hs := hits.Settings{
		ActuationL: sw.AnalogL.Actuation,
		ActuationR: sw.AnalogR.Actuation,
		RapidL:     sw.AnalogL.Rapid,
		RapidR:     sw.AnalogR.Rapid,
		RapidROff:  sw.AnalogR.RapidOff,
		HapticsL:   sw.AnalogL.Haptics,
		HapticsR:   sw.AnalogR.Haptics,
	}
	if hs.RapidROff {
		hs.RapidR = hits.MinRapid
	}
	code, err := hits.Encode(hs)
	if err != nil {
		return nil, err
	}
	return map[string]any{"code": code, "settings": hs}, nil
}

// ---------------------------------------------------------------------------
// Backup / restore
// ---------------------------------------------------------------------------

func (d *Daemon) backup() (string, error) {
	d.mu.Lock()
	connected := d.connected
	profiles := append([]hidpp.Profile(nil), d.profiles...)
	d.mu.Unlock()

	var sectors []store.ProfileSector
	warning := ""
	if connected {
		// Read every sector in one device session so the backup is a
		// consistent snapshot and the handle cannot vanish mid-read.
		aerr := d.withDevice(func(dev *hidpp.Device) error {
			for _, p := range profiles {
				raw, err := dev.ReadSector(p.Sector)
				if err != nil {
					return fmt.Errorf("read sector %d (slot %d): %w", p.Sector, p.Index, err)
				}
				sectors = append(sectors, store.ProfileSector{
					Slot: p.Index, Sector: p.Sector, Enabled: p.Enabled, Name: p.Name,
					RawB64: base64.StdEncoding.EncodeToString(raw),
				})
			}
			return nil
		})
		if aerr != nil {
			return "", aerr // ErrNotConnected included
		}
	} else {
		warning = "mouse offline — backup contains config only, no onboard sectors"
	}

	d.mu.Lock()
	path, err := store.SaveBackup(d.cfg, sectors)
	d.mu.Unlock()
	if err != nil {
		return "", err
	}
	if warning != "" {
		d.setLastError(warning)
	}
	return path, nil
}

// sectorDevice is the slice of device IO a restore needs. It exists so the
// restore pipeline can run against a fake device in tests (review H2);
// *hidpp.Device satisfies it. restore always passes the single handle taken
// under devMu, so the recovery snapshot and every write are tied to the same
// device — the old two-session pattern could snapshot one device and write
// another if the mouse re-enumerated in between.
type sectorDevice interface {
	ProfileInfo() (hidpp.ProfileInfo, error)
	Profiles() ([]hidpp.Profile, error)
	WriteSectorRaw(sector int, data []byte) error
	SetProfileEnabled(index int, enabled bool) error
}

// preflightRestore validates an entire backup document against the device
// layout before the first flash write (review H2): slot and sector ranges
// against the device's own count, unique slot/sector mappings, exact payload
// sizes against SectorSize, and each payload's original CRC. It returns the
// decoded payloads in backup order. Any failure means the caller must perform
// zero writes — a corrupt sector late in the list cannot slip through after
// earlier sectors were already flashed.
func preflightRestore(bf *store.BackupFile, info hidpp.ProfileInfo) ([][]byte, error) {
	if info.Count < 1 {
		return nil, fmt.Errorf("layout metadata reports %d onboard slots", info.Count)
	}
	if info.SectorSize < 64 {
		return nil, fmt.Errorf("implausible sector size %d in layout metadata", info.SectorSize)
	}
	seenSlot := make(map[int]int, len(bf.Profiles))
	seenSector := make(map[int]int, len(bf.Profiles))
	raws := make([][]byte, len(bf.Profiles))
	for i, ps := range bf.Profiles {
		if ps.Slot < 1 || ps.Slot > info.Count {
			return nil, fmt.Errorf("profiles[%d]: slot %d out of range 1..%d", i, ps.Slot, info.Count)
		}
		if ps.Sector < 1 || ps.Sector > info.Count {
			return nil, fmt.Errorf("profiles[%d] (slot %d): sector %d out of range 1..%d", i, ps.Slot, ps.Sector, info.Count)
		}
		if first, dup := seenSlot[ps.Slot]; dup {
			return nil, fmt.Errorf("profiles[%d] and profiles[%d]: duplicate slot %d — slot/sector mapping must be unique", first, i, ps.Slot)
		}
		seenSlot[ps.Slot] = i
		if first, dup := seenSector[ps.Sector]; dup {
			return nil, fmt.Errorf("profiles[%d] and profiles[%d]: duplicate sector %d — slot/sector mapping must be unique", first, i, ps.Sector)
		}
		seenSector[ps.Sector] = i
		raw, err := base64.StdEncoding.DecodeString(ps.RawB64)
		if err != nil {
			return nil, fmt.Errorf("profiles[%d] (slot %d): %w", i, ps.Slot, err)
		}
		if len(raw) != info.SectorSize {
			return nil, fmt.Errorf("profiles[%d] (slot %d): sector payload is %d bytes, device sector size is %d", i, ps.Slot, len(raw), info.SectorSize)
		}
		if err := hidpp.VerifySectorCRC(raw); err != nil {
			return nil, fmt.Errorf("profiles[%d] (slot %d): %w", i, ps.Slot, err)
		}
		raws[i] = raw
	}
	return raws, nil
}

// restoreSectors validates the whole backup and writes it to the device, all
// in the one session the caller holds. Order inside the session:
//
//  1. layout metadata (ProfileInfo) — required, never optional;
//  2. full preflight — any invalid sector anywhere means zero writes;
//  3. recovery snapshot of the current state (CRC-checked reads via
//     Profiles);
//  4. coverage gate — every target sector must be covered by a readable,
//     CRC-valid copy of the current state before anything is written
//     (review H-restore-coverage); a miss refuses the restore with zero
//     writes and no recovery file;
//  5. the snapshot is written to a backup file only once the document is
//     known good and fully covered, so a refused restore touches nothing;
//  6. data-sector writes;
//  7. enabled flags — they live in the control sector, not in the data
//     sectors, so SetProfileEnabled writes them separately, and only where
//     they differ (flash wear);
//  8. profile-cache refresh from the device.
//
// Errors after the recovery backup exists carry its path, so the caller can
// report exactly where the pre-restore state can be rolled back to.
func (d *Daemon) restoreSectors(dev sectorDevice, bf *store.BackupFile) (string, error) {
	info, err := dev.ProfileInfo()
	if err != nil {
		return "", fmt.Errorf("restore refused: unreadable onboard layout metadata: %w", err)
	}
	raws, err := preflightRestore(bf, info)
	if err != nil {
		return "", fmt.Errorf("restore refused: %w — zero writes performed", err)
	}

	current, err := dev.Profiles()
	if err != nil {
		return "", fmt.Errorf("restore refused: could not read current sectors for the recovery backup: %w", err)
	}
	enabledBySlot := make(map[int]bool, len(current))
	for _, p := range current {
		enabledBySlot[p.Index] = p.Enabled
	}

	// Coverage gate (review H-restore-coverage): the recovery snapshot must
	// hold the original, CRC-valid contents of every sector the restore is
	// about to overwrite, and the snapshot's slot-to-sector mapping must
	// agree with the document's. Profiles() silently skips a slot it cannot
	// read, so a miss means the pre-restore state of that sector is not
	// recoverable — refuse before the first hardware write, naming the slot
	// and sector, with zero writes and no recovery file.
	for _, ps := range bf.Profiles {
		var snap *hidpp.Profile
		for i := range current {
			if current[i].Sector == ps.Sector {
				snap = &current[i]
				break
			}
		}
		if snap == nil {
			return "", fmt.Errorf("restore refused: recovery snapshot has no readable copy of sector %d (slot %d) — its pre-restore state cannot be recovered; zero writes performed",
				ps.Sector, ps.Slot)
		}
		if snap.Index != ps.Slot {
			return "", fmt.Errorf("restore refused: slot-to-sector mapping mismatch — the document maps slot %d to sector %d, but the device maps sector %d to slot %d; zero writes performed",
				ps.Slot, ps.Sector, ps.Sector, snap.Index)
		}
		if len(snap.Raw) != info.SectorSize {
			return "", fmt.Errorf("restore refused: sector %d (slot %d) of the recovery snapshot is %d bytes, device sector size is %d — zero writes performed",
				ps.Sector, ps.Slot, len(snap.Raw), info.SectorSize)
		}
		if verr := hidpp.VerifySectorCRC(snap.Raw); verr != nil {
			return "", fmt.Errorf("restore refused: sector %d (slot %d) of the recovery snapshot failed CRC verification (%v) — zero writes performed",
				ps.Sector, ps.Slot, verr)
		}
	}

	d.mu.Lock()
	sectors := make([]store.ProfileSector, 0, len(current))
	for _, p := range current {
		sectors = append(sectors, store.ProfileSector{
			Slot: p.Index, Sector: p.Sector, Enabled: p.Enabled, Name: p.Name,
			RawB64: base64.StdEncoding.EncodeToString(p.Raw),
		})
	}
	recPath, serr := store.SaveBackup(d.cfg, sectors)
	d.mu.Unlock()
	if serr != nil {
		return "", fmt.Errorf("restore refused: could not create recovery backup (%v)", serr)
	}
	d.log("recovery backup before restore: %s", recPath)

	for i, ps := range bf.Profiles {
		if err := dev.WriteSectorRaw(ps.Sector, raws[i]); err != nil {
			return recPath, fmt.Errorf("restore sector %d (slot %d) failed after %d earlier sector(s) were written: %w; recovery backup of the pre-restore state: %s",
				ps.Sector, ps.Slot, i, err, recPath)
		}
	}

	for _, ps := range bf.Profiles {
		if cur, ok := enabledBySlot[ps.Slot]; ok && cur == ps.Enabled {
			continue
		}
		if err := dev.SetProfileEnabled(ps.Slot, ps.Enabled); err != nil {
			return recPath, fmt.Errorf("restore enabled flag for slot %d failed after all data sectors were written: %w; recovery backup of the pre-restore state: %s",
				ps.Slot, err, recPath)
		}
	}

	// Refresh the cache from the device so the daemon reflects the restored
	// state (same session: the handle cannot vanish mid-refresh).
	if ps, perr := dev.Profiles(); perr == nil {
		d.mu.Lock()
		d.profiles = ps
		d.mu.Unlock()
	}
	return recPath, nil
}

func (d *Daemon) restore(name string) error {
	d.txnMu.Lock() // one settings transaction: sector writes + config save + apply (review M1)
	defer d.txnMu.Unlock()
	bf, err := store.LoadBackup(name)
	if err != nil {
		return err
	}

	// Config-only backup (no onboard sectors): nothing touches the device,
	// so snapshot the current state first and save the config after.
	if len(bf.Profiles) == 0 {
		recPath, recErr := d.recoveryBackup()
		if recErr != nil {
			return fmt.Errorf("restore refused: could not create recovery backup of the current state (%v)", recErr)
		}
		return d.applyRestoredConfig(bf, recPath, false)
	}

	// Onboard restore: one device session holds the preflight, the recovery
	// snapshot and every write, so the backup and the mutation are tied to
	// the same device handle. The preflight validates the whole document
	// before the first flash write: an invalid sector anywhere means zero
	// writes and nothing changed on the device or on disk.
	var recPath string
	aerr := d.withDevice(func(dev *hidpp.Device) error {
		var rerr error
		recPath, rerr = d.restoreSectors(dev, bf)
		return rerr
	})
	if aerr != nil {
		if errors.Is(aerr, ErrNotConnected) {
			// Nothing was modified: the device is needed for the sector
			// writes, and the config is only saved after they succeed.
			return errors.New("restore needs the mouse for onboard sectors — reconnect and retry")
		}
		// Write and enable failures already carry the recovery backup
		// location; a preflight refusal changed nothing and needs no suffix.
		d.setLastError(aerr.Error())
		return aerr
	}

	return d.applyRestoredConfig(bf, recPath, true)
}

// applyRestoredConfig saves the backup's config once the sectors are restored
// (or when the backup carried none). recPath names the recovery backup taken
// before any mutation; it is reported on config-save failure so the user can
// roll the config back.
func (d *Daemon) applyRestoredConfig(bf *store.BackupFile, recPath string, sectorsWritten bool) error {
	d.mu.Lock()
	d.cfg = &bf.Config
	err := store.SaveConfig(d.cfg)
	d.mu.Unlock()
	if err != nil {
		// The device state is already restored (or never needed touching);
		// the recovery backup holds the previous config for rollback.
		msg := "restore: config save failed"
		if sectorsWritten {
			msg = "restore: sectors written but config save failed"
		}
		msg += ": " + err.Error() + fmt.Sprintf("; recovery backup: %s", recPath)
		d.setLastError(msg)
		return errors.New(msg)
	}

	d.resetPending()
	if warn, perr := d.applyPolicyTrackedHeld(); perr != nil {
		if !errors.Is(perr, ErrNotConnected) {
			d.setLastError("apply after restore: " + perr.Error())
		}
	} else if warn != "" {
		d.setLastError(warn)
	}
	d.trayUpdate()
	return nil
}

// recoveryBackup snapshots the current config plus, when the device is
// reachable, every onboard profile sector into a backup file. It is called
// before a config-only restore mutates anything so an interrupted restore can
// be rolled back. Sector reads go through Profiles(), which verifies each
// sector's CRC, so the snapshot can never bake in a glitched read. With the
// device offline the snapshot is config-only (no sectors can be read), which
// still covers the config part of a restore.
func (d *Daemon) recoveryBackup() (string, error) {
	d.mu.Lock()
	connected := d.connected
	d.mu.Unlock()

	var sectors []store.ProfileSector
	if connected {
		// Read every sector in one device session so the snapshot is a
		// consistent picture and the handle cannot vanish mid-read.
		aerr := d.withDevice(func(dev *hidpp.Device) error {
			ps, err := dev.Profiles()
			if err != nil {
				return fmt.Errorf("read current profiles: %w", err)
			}
			for _, p := range ps {
				sectors = append(sectors, store.ProfileSector{
					Slot: p.Index, Sector: p.Sector, Enabled: p.Enabled, Name: p.Name,
					RawB64: base64.StdEncoding.EncodeToString(p.Raw),
				})
			}
			return nil
		})
		if aerr != nil {
			return "", aerr
		}
	}

	d.mu.Lock()
	path, err := store.SaveBackup(d.cfg, sectors)
	d.mu.Unlock()
	if err != nil {
		return "", err
	}
	d.log("recovery backup before restore: %s", path)
	return path, nil
}

// ---------------------------------------------------------------------------
// Autostart
// ---------------------------------------------------------------------------

// desktopExecArg escapes one argument for a desktop-entry Exec value
// (review L1). The encoding must satisfy every consumer of the file, so it
// was verified layer by layer against GLib 2.90 (g_key_file_load_from_file,
// g_shell_parse_argv, g_desktop_app_info launch) and desktop-file-validate
// 0.29 with real files and real launches:
//
//   - GKeyFile's file parser unescapes only \s \n \t \r and \\; any other
//     backslash sequence (\$ \" \`) is an invalid escape that makes it drop
//     the whole Exec key, and the entry then fails to load. A literal
//     backslash, quote, dollar or backtick is therefore written as two
//     backslashes plus the character: the key-file layer reduces that to
//     one backslash plus the character …
//   - … which g_shell_parse_argv then collapses (inside the double quotes)
//     to the literal character in the launched argv.
//   - desktop-file-validate rejects raw control bytes in the file, so
//     newline, tab and carriage return are written as the two-byte
//     key-file escapes \n \t \r; GLib recovers the real control character
//     and the shell parser keeps it inside quotes.
//   - Percent signs are doubled (% -> %%) unconditionally, quoted or not:
//     GLib expands field codes before shell-parsing and silently drops a
//     percent followed by an unknown character. The spec lists percent as
//     a field-code introducer, not a reserved character, so it does not
//     force quoting by itself.
//
// An argument containing a reserved character (space, tab, newline, ", ',
// \, >, <, ~, |, &, ;, $, *, ?, #, (, ), `) or any other control character
// is quoted as a whole. An unquoted reserved character makes the entry
// invalid — GLib refuses to load an Exec value with an unquoted space,
// which is how the old unquoted template failed under a directory whose
// name contains one. Reserved characters that need no escape form stay raw
// inside the quotes, where both the validator and the shell parser accept
// them.
func desktopExecArg(arg string) string {
	const reserved = " \t\n'\\><~|&;$*?#()\"`"
	needsQuote := false
	for i := 0; i < len(arg); i++ {
		if c := arg[i]; c < 0x20 || c == 0x7f || strings.IndexByte(reserved, c) >= 0 {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return strings.ReplaceAll(arg, "%", "%%")
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(arg); i++ {
		switch c := arg[i]; c {
		case '\\':
			// Four file-level backslashes: the key-file layer turns each
			// \\ pair into one (yielding \\), and the shell layer turns
			// that \\ into a single literal backslash.
			b.WriteString(`\\\\`)
		case '"':
			// Two file-level backslashes plus the quote: key-file yields
			// \" and the shell layer yields the literal quote.
			b.WriteString(`\\"`)
		case '$':
			b.WriteString(`\\$`)
		case '`':
			b.WriteString(`\\` + "`")
		case '%':
			b.WriteString("%%")
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// autostartContent renders the autostart desktop entry for the executable
// at exe. The Exec argument goes through desktopExecArg so a path with
// reserved characters (a directory containing a space, say) stays loadable.
func autostartContent(exe string) string {
	return fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=StrikeHub
Comment=StrikeHub daemon for the Logitech PRO X2 SUPERSTRIKE
Exec=%s
Terminal=false
X-GNOME-Autostart-enabled=true
`, desktopExecArg(exe))
}

// setAutostart writes or removes the user autostart entry. The entry lives
// in $XDG_CONFIG_HOME/autostart (default ~/.config/autostart), following the
// same XDG_CONFIG_HOME override the config directory honors (review L1 —
// the old code hardcoded ~/.config while store.Dir honored the override).
func (d *Daemon) setAutostart(enabled bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	base, err := store.Base()
	if err != nil {
		return err
	}
	dir := filepath.Join(base, "autostart")
	path := filepath.Join(dir, "strikehub.desktop")

	if enabled {
		content := autostartContent(exe)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
	} else if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}

	d.mu.Lock()
	d.cfg.Autostart = enabled
	err = store.SaveConfig(d.cfg)
	d.mu.Unlock()
	return err
}

// ---------------------------------------------------------------------------
// Misc
// ---------------------------------------------------------------------------

func sessionBusAvailable() bool {
	conn, err := dbus.SessionBus()
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
