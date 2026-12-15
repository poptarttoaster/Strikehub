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
}

// LiveView is the device's currently reported state (may lag the truth on
// this firmware — getters occasionally return stale values).
type LiveView struct {
	DPI           int   `json:"dpi"`
	RateHz        int   `json:"rateHz"`
	RateSupported []int `json:"rateSupported"`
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
	LastError        string                `json:"lastError,omitempty"`
	Warning          string                `json:"warning,omitempty"`
	Autostart        bool                  `json:"autostart"`
	Tray             bool                  `json:"tray"`
	UptimeSec        int64                 `json:"uptimeSec"`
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
		s.Profiles = append(s.Profiles, ProfileView{
			Slot: p.Index, Sector: p.Sector, Enabled: p.Enabled, Name: p.Name,
			DPIX: p.DPIX, DPIY: p.DPIY, RateHz: p.ReportRateHz,
		})
	}
	if d.connected {
		s.Live = &LiveView{DPI: d.liveDPI, RateHz: d.liveRate, RateSupported: d.rateSupport}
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

func analogView(a hidpp.AnalogConfig, ok bool) AnalogSetView {
	if !ok {
		return AnalogSetView{}
	}
	return AnalogSetView{Actuation: a.Actuation, Rapid: a.RapidTrigger, Haptics: a.Haptics}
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
// software settings or default-profile activation.
func (d *Daemon) applyPolicy() error {
	d.mu.Lock()
	cfgMode, defSlot, sw := d.cfg.Mode, d.cfg.DefaultSlot, d.cfg.Software
	locked, lockedSlot := d.cfg.Locked, d.cfg.LockedSlot
	profiles := append([]hidpp.Profile(nil), d.profiles...)
	d.mu.Unlock()

	d.devMu.Lock()
	defer d.devMu.Unlock()
	dev := d.dev
	if dev == nil {
		return ErrNotConnected
	}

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
			d.mu.Lock()
			cur := d.activeSector
			d.mu.Unlock()
			if sector != cur {
				if err := dev.SetCurrentProfileSector(sector); err != nil {
					return fmt.Errorf("activate profile slot %d: %w", target, err)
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
	}
	return nil
}

// applySoftware writes the software-mode settings to the device. Device must
// be in host mode (applyPolicy ensures it). Warnings are joined into a
// *warningsError; hard failures (rate/DPI rejected) are returned plainly.
func (d *Daemon) applySoftware(dev *hidpp.Device, sw store.Software) error {
	var warns []string

	if err := dev.SetReportRate(sw.RateHz); err != nil {
		warns = append(warns, fmt.Sprintf("report rate %d Hz: %v", sw.RateHz, err))
	}
	if err := dev.SetDPI(sw.DPIX, sw.DPIY); err != nil {
		warns = append(warns, fmt.Sprintf("DPI %d: %v", sw.DPIX, err))
	}
	for b, s := range [2]store.AnalogSet{sw.AnalogL, sw.AnalogR} {
		warns = append(warns, applyAnalogSet(dev, b, s)...)
	}
	if len(warns) == 0 {
		return nil
	}
	return &warningsError{warns}
}

// applyAnalogSet writes one button's analog settings, returning warnings for
// encodings the firmware has not confirmed (rapid-off, haptics-off).
func applyAnalogSet(dev *hidpp.Device, b int, s store.AnalogSet) []string {
	var warns []string
	if err := dev.SetActuation(b, s.Actuation); err != nil {
		warns = append(warns, fmt.Sprintf("button %d actuation: %v", b, err))
	}
	if s.RapidOff {
		// "Rapid trigger off" has no confirmed wire encoding on this
		// firmware; try logical 0 and fall back to leaving it unchanged.
		if err := dev.SetRapidTrigger(b, 0); err != nil {
			warns = append(warns, fmt.Sprintf("button %d rapid-off encoding unverified (%v); unchanged", b, err))
		}
	} else if err := dev.SetRapidTrigger(b, s.Rapid); err != nil {
		warns = append(warns, fmt.Sprintf("button %d rapid trigger: %v", b, err))
	}
	if err := dev.SetHaptics(b, s.Haptics); err != nil {
		warns = append(warns, fmt.Sprintf("button %d haptics: %v", b, err))
	}
	return warns
}

// refreshLive re-reads values the mouse can change on its own (DPI button,
// profile switch button, charging state).
func (d *Daemon) refreshLive() error {
	d.devMu.Lock()
	dev := d.dev
	d.devMu.Unlock()
	if dev == nil {
		return ErrNotConnected
	}

	changed := false
	if di, err := dev.DPI(); err == nil {
		d.mu.Lock()
		d.liveDPI = di.Current
		d.mu.Unlock()
	}
	if cur, sup, err := dev.ReportRate(); err == nil {
		d.mu.Lock()
		d.liveRate, d.rateSupport = cur, sup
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
	if perr := d.applyPolicy(); perr != nil {
		switch {
		case errors.Is(perr, ErrNotConnected):
			// Stored; the policy applies automatically on connect.
		case asWarning(perr) != "":
			d.setLastError(asWarning(perr))
		default:
			d.setLastError("apply after mode switch: " + perr.Error())
			return perr
		}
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
	if mode == store.ModeSoftware {
		if aerr := d.applyPolicy(); aerr != nil {
			switch {
			case errors.Is(aerr, ErrNotConnected):
				// Stored; applies on connect.
			case asWarning(aerr) != "":
				d.setLastError(asWarning(aerr))
			default:
				return aerr
			}
		}
	}
	d.trayUpdate()
	return nil
}

// setAnalog stores and (in software mode) applies one button's settings.
// Returns a warning string when the change could only be stored.
func (d *Daemon) setAnalog(button int, s analogSetP) (string, error) {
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

	d.devMu.Lock()
	dev := d.dev
	d.devMu.Unlock()
	if dev == nil || !d.connectedSnapshot() {
		return "stored (mouse offline — will apply on connect)", nil
	}
	if mode != store.ModeSoftware {
		return "stored in software config; onboard-mode sector writes for analog settings are not firmware-verified yet", nil
	}

	d.devMu.Lock()
	warns := applyAnalogSet(dev, button, set)
	if a, err := dev.AnalogConfig(button); err == nil {
		d.mu.Lock()
		d.analog[button], d.analogOK[button] = a, true
		d.mu.Unlock()
	}
	d.devMu.Unlock()
	if len(warns) > 0 {
		return strings.Join(warns, "; "), nil
	}
	return "", nil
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
	err := store.SaveConfig(d.cfg)
	d.mu.Unlock()
	if err != nil {
		return err
	}

	d.devMu.Lock()
	dev := d.dev
	d.devMu.Unlock()
	if dev == nil {
		return nil // stored; the live setter runs on connect
	}
	if err := dev.SetDPI(x, y); err != nil {
		return err
	}
	if di, err := dev.DPI(); err == nil {
		d.mu.Lock()
		d.liveDPI = di.Current
		d.mu.Unlock()
	}
	d.trayUpdate()
	return nil
}

func (d *Daemon) setRate(hz int) error {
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

	d.devMu.Lock()
	dev := d.dev
	d.devMu.Unlock()
	if dev == nil {
		return nil // stored; the live setter runs on connect
	}
	if err := dev.SetReportRate(hz); err != nil {
		return err
	}
	if cur, sup, err := dev.ReportRate(); err == nil {
		d.mu.Lock()
		d.liveRate, d.rateSupport = cur, sup
		d.mu.Unlock()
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
	if ls := d.lockedSlot(); ls != 0 && slot != ls {
		return fmt.Errorf("profile lock is on (pinned to slot %d) — unlock it in StrikeHub to switch", ls)
	}
	if err := d.validateSlot(slot); err != nil {
		return err
	}
	d.devMu.Lock()
	dev := d.dev
	d.devMu.Unlock()
	if dev == nil {
		return ErrNotConnected
	}
	sector, err := d.slotSector(slot)
	if err != nil {
		return err
	}
	if err := dev.SetCurrentProfileSector(sector); err != nil {
		return err
	}
	d.mu.Lock()
	d.activeSector, d.activeSlot = sector, slot
	d.cfg.LastActiveSlot = slot
	_ = store.SaveConfig(d.cfg)
	d.mu.Unlock()
	_ = d.refreshLive() // profile switch changes analog + rate; re-read
	d.trayUpdate()
	return nil
}

func (d *Daemon) readProfile(slot int) (any, error) {
	if err := d.validateSlot(slot); err != nil {
		return nil, err
	}
	d.devMu.Lock()
	dev := d.dev
	d.devMu.Unlock()
	if dev == nil {
		return nil, ErrNotConnected
	}
	sector, err := d.slotSector(slot)
	if err != nil {
		return nil, err
	}
	raw, err := dev.ReadSector(sector)
	if err != nil {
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
	d.devMu.Lock()
	dev := d.dev
	d.devMu.Unlock()
	if dev == nil {
		return ErrNotConnected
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

	if patch.Name != nil {
		if r := []rune(*patch.Name); len(r) > 24 {
			return fmt.Errorf("profile name too long (%d runes, max 24)", len(r))
		}
		if err := dev.SetProfileName(sector, *patch.Name); err != nil {
			return fmt.Errorf("set name: %w", err)
		}
	}
	if patch.Enabled != nil {
		if err := dev.SetProfileEnabled(slot, *patch.Enabled); err != nil {
			return fmt.Errorf("set enabled: %w", err)
		}
	}
	if patch.DPIX != nil || patch.DPIY != nil {
		d.mu.Lock()
		var cur ProfileView
		for _, p := range d.profiles {
			if p.Index == slot {
				cur = ProfileView{DPIX: p.DPIX, DPIY: p.DPIY}
			}
		}
		d.mu.Unlock()
		x, y := cur.DPIX, cur.DPIY
		if patch.DPIX != nil {
			x = *patch.DPIX
		}
		if patch.DPIY != nil {
			y = *patch.DPIY
		}
		if x < 100 || x > hidpp.MaxDPI || y < 100 || y > hidpp.MaxDPI {
			return fmt.Errorf("DPI out of range 100..%d", hidpp.MaxDPI)
		}
		if err := dev.WriteProfileResolution(sector, x, y); err != nil {
			return fmt.Errorf("set resolution: %w", err)
		}
	}
	if patch.RateHz != nil {
		if err := dev.SetProfileReportRateHz(sector, *patch.RateHz); err != nil {
			return fmt.Errorf("set report rate: %w", err)
		}
	}

	// Refresh the cached profile list (names/rates/enabled flags changed).
	if ps, err := dev.Profiles(); err == nil {
		d.mu.Lock()
		d.profiles = ps
		d.mu.Unlock()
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
		d.devMu.Lock()
		dev := d.dev
		d.devMu.Unlock()
		if dev != nil {
			if ps, err := dev.Profiles(); err == nil {
				d.mu.Lock()
				d.profiles = ps
				d.mu.Unlock()
			}
		}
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

	applied := false
	warning := ""
	d.mu.Lock()
	swL, swR := d.cfg.Software.AnalogL, d.cfg.Software.AnalogR
	d.mu.Unlock()
	d.devMu.Lock()
	dev := d.dev
	d.devMu.Unlock()
	if dev != nil && d.connectedSnapshot() && mode == store.ModeSoftware {
		d.devMu.Lock()
		var warns []string
		warns = append(warns, applyAnalogSet(dev, 0, swL)...)
		warns = append(warns, applyAnalogSet(dev, 1, swR)...)
		d.devMu.Unlock()
		applied = true
		if len(warns) > 0 {
			warning = strings.Join(warns, "; ")
		}
	} else if dev != nil && d.connectedSnapshot() {
		warning = "stored; onboard-mode sector writes for analog settings are not firmware-verified yet"
	} else {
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
		d.devMu.Lock()
		dev := d.dev
		d.devMu.Unlock()
		if dev == nil {
			return "", ErrNotConnected
		}
		for _, p := range profiles {
			raw, err := dev.ReadSector(p.Sector)
			if err != nil {
				return "", fmt.Errorf("read sector %d (slot %d): %w", p.Sector, p.Index, err)
			}
			sectors = append(sectors, store.ProfileSector{
				Slot: p.Index, Sector: p.Sector, Enabled: p.Enabled, Name: p.Name,
				RawB64: base64.StdEncoding.EncodeToString(raw),
			})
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

func (d *Daemon) restore(name string) error {
	bf, err := store.LoadBackup(name)
	if err != nil {
		return err
	}

	d.mu.Lock()
	d.cfg = &bf.Config
	err = store.SaveConfig(d.cfg)
	d.mu.Unlock()
	if err != nil {
		return err
	}

	if len(bf.Profiles) > 0 {
		d.devMu.Lock()
		dev := d.dev
		d.devMu.Unlock()
		if dev == nil {
			return ErrNotConnected // config restored, but sectors need the mouse
		}
		d.mu.Lock()
		count := d.pinfo.Count
		d.mu.Unlock()
		for _, ps := range bf.Profiles {
			if ps.Sector < 1 || (count > 0 && ps.Sector > count) {
				return fmt.Errorf("backup sector %d out of range (device has %d)", ps.Sector, count)
			}
			raw, err := base64.StdEncoding.DecodeString(ps.RawB64)
			if err != nil {
				return fmt.Errorf("backup sector %d: bad base64: %w", ps.Sector, err)
			}
			d.devMu.Lock()
			err = dev.WriteSectorRaw(ps.Sector, raw)
			d.devMu.Unlock()
			if err != nil {
				return fmt.Errorf("restore sector %d: %w", ps.Sector, err)
			}
		}
		// Re-read profiles and re-apply policy.
		d.devMu.Lock()
		dev = d.dev
		d.devMu.Unlock()
		if ps, err := dev.Profiles(); err == nil {
			d.mu.Lock()
			d.profiles = ps
			d.mu.Unlock()
		}
	}

	if perr := d.applyPolicy(); perr != nil && !errors.Is(perr, ErrNotConnected) {
		if w := asWarning(perr); w != "" {
			d.setLastError(w)
		} else {
			d.setLastError("apply after restore: " + perr.Error())
		}
	}
	d.trayUpdate()
	return nil
}

// ---------------------------------------------------------------------------
// Autostart
// ---------------------------------------------------------------------------

func (d *Daemon) setAutostart(enabled bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, ".config", "autostart")
	path := filepath.Join(dir, "strikehub.desktop")

	if enabled {
		content := fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=StrikeHub
Comment=StrikeHub daemon for the Logitech PRO X2 SUPERSTRIKE
Exec=%s
Terminal=false
X-GNOME-Autostart-enabled=true
`, exe)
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