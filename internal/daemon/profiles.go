package daemon

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"strikehub/internal/hidpp"
	"strikehub/internal/store"
)

// ---------------------------------------------------------------------------
// Default slot / persistent lock
// ---------------------------------------------------------------------------

// onboardSlots is the fixed number of onboard profile slots on this device
// (verified: ProfileInfo reports 5, sectors 0x01..0x05). Used to validate
// slot references while the mouse is offline and no profile cache exists.
const onboardSlots = 5

// validateSlot checks a slot reference. Online it must match the cached
// profile list; offline the fixed onboard count is accepted (the write or
// activation itself still requires a connection).
func (d *Daemon) validateSlot(slot int) error {
	if slot < 1 || slot > onboardSlots {
		return fmt.Errorf("slot %d out of range (device has %d onboard slots)", slot, onboardSlots)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.connected {
		return nil
	}
	for _, p := range d.profiles {
		if p.Index == slot {
			return nil
		}
	}
	return fmt.Errorf("no profile slot %d", slot)
}

// setDefaultSlot changes which onboard profile is activated on connect.
func (d *Daemon) setDefaultSlot(slot int) error {
	if err := d.validateSlot(slot); err != nil {
		return err
	}
	d.mu.Lock()
	d.cfg.DefaultSlot = slot
	if d.cfg.Locked {
		d.cfg.LockedSlot = slot
	}
	err := store.SaveConfig(d.cfg)
	d.mu.Unlock()
	return err
}

// setLock pins (or unpins) the device to a profile slot. While locked,
// profile switches are refused and reconnects re-activate the locked slot.
func (d *Daemon) setLock(enabled bool, slot int) error {
	d.txnMu.Lock() // one settings transaction: persist + activate (review M1)
	defer d.txnMu.Unlock()
	if enabled {
		if slot < 1 {
			slot = d.cfg.DefaultSlot
		}
		if err := d.validateSlot(slot); err != nil {
			return err
		}
	}
	d.mu.Lock()
	if enabled {
		d.cfg.Locked = true
		d.cfg.LockedSlot = slot
	} else {
		d.cfg.Locked = false
		d.cfg.LockedSlot = 0
	}
	err := store.SaveConfig(d.cfg)
	d.mu.Unlock()
	if err != nil {
		return err
	}
	if enabled {
		// Apply the lock immediately: activate the pinned slot now.
		if perr := d.applyPolicy(); perr != nil && !errors.Is(perr, ErrNotConnected) {
			if w := asWarning(perr); w != "" {
				d.setLastError(w)
			}
		}
	}
	d.trayUpdate()
	return nil
}

// lockedSlot returns the pinned slot, or 0 when unlocked.
func (d *Daemon) lockedSlot() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.cfg.Locked {
		return 0
	}
	return d.cfg.LockedSlot
}

// ---------------------------------------------------------------------------
// Onboard profile duplication / import / export
// ---------------------------------------------------------------------------

// DuplicateProfile copies the raw sector of src into dst (which must exist
// and differ from src). The device's 5-slot memory means "create a new
// profile" = duplicate into a spare slot, then edit it.
func (d *Daemon) DuplicateProfile(src, dst int) error {
	if src == dst {
		return errors.New("source and target slot are the same")
	}
	if err := d.validateSlot(src); err != nil {
		return err
	}
	if err := d.validateSlot(dst); err != nil {
		return err
	}
	d.mu.Lock()
	mode := d.cfg.Mode
	d.mu.Unlock()
	if mode != store.ModeOnboard {
		return errors.New("profile duplication writes onboard memory; switch to onboard mode first")
	}
	srcSector, err := d.slotSector(src)
	if err != nil {
		return err
	}
	dstSector, err := d.slotSector(dst)
	if err != nil {
		return err
	}

	// Read + write + rename + enable in one device session so the copy
	// cannot be left half-done and the handle cannot vanish mid-transaction.
	err = d.withDevice(func(dev *hidpp.Device) error {
		raw, err := dev.ReadSector(srcSector)
		if err != nil {
			return fmt.Errorf("read source sector: %w", err)
		}
		if err := dev.WriteSectorRaw(dstSector, raw); err != nil {
			return fmt.Errorf("write target sector: %w", err)
		}
		// Rename the copy so slots stay distinguishable.
		d.mu.Lock()
		var srcName string
		for _, p := range d.profiles {
			if p.Index == src {
				srcName = p.Name
			}
		}
		d.mu.Unlock()
		copyName := "Copy of " + srcName
		if copyName == "Copy of " {
			copyName = fmt.Sprintf("Copy of slot %d", src)
		}
		if r := []rune(copyName); len(r) > 24 {
			copyName = string(r[:24])
		}
		if err := dev.SetProfileName(dstSector, copyName); err != nil {
			return fmt.Errorf("rename copy: %w", err)
		}
		if err := dev.SetProfileEnabled(dst, true); err != nil {
			return fmt.Errorf("enable copy: %w", err)
		}
		if ps, err := dev.Profiles(); err == nil {
			d.mu.Lock()
			d.profiles = ps
			d.mu.Unlock()
		}
		return nil
	})
	if err != nil {
		return err
	}
	d.trayUpdate()
	return nil
}

// profileExportVersion is the format version stamped into exported profile
// documents. ImportProfile accepts exactly this version: a document from any
// other format describes sector bytes this build cannot vouch for (review
// H2 — the old import ignored the version entirely).
const profileExportVersion = 1

// ExportProfile renders one onboard profile as a portable JSON document
// (base64 sector + metadata). The GUI saves it to a user-chosen file.
func (d *Daemon) ExportProfile(slot int) (any, error) {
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
	return map[string]any{
		"kind":    "strikehub-profile",
		"version": profileExportVersion,
		"profile": view,
		"raw":     base64.StdEncoding.EncodeToString(raw),
	}, nil
}

// ImportProfile writes a previously exported sector document into a slot.
func (d *Daemon) ImportProfile(doc map[string]any, target int) error {
	kind, _ := doc["kind"].(string)
	if kind != "strikehub-profile" {
		return errors.New("not a StrikeHub profile export")
	}
	// Version gate (review H2): the export stamps its format version, and
	// the import used to ignore it. A missing or unknown version means the
	// sector layout cannot be vouched for, so refuse before anything is
	// written. Valid v1 documents pass.
	ver, ok := doc["version"].(float64)
	if !ok {
		return errors.New("profile export has no version field — refusing to import an unversioned document")
	}
	if ver != profileExportVersion {
		return fmt.Errorf("unsupported profile export version %v (this build writes v%d)", ver, profileExportVersion)
	}
	rawB64, _ := doc["raw"].(string)
	raw, err := base64.StdEncoding.DecodeString(rawB64)
	if err != nil {
		return fmt.Errorf("bad sector data: %w", err)
	}
	if err := d.validateSlot(target); err != nil {
		return err
	}
	d.mu.Lock()
	mode := d.cfg.Mode
	d.mu.Unlock()
	if mode != store.ModeOnboard {
		return errors.New("profile import writes onboard memory; switch to onboard mode first")
	}
	sector, err := d.slotSector(target)
	if err != nil {
		return err
	}
	// Write + enable + cache refresh in one device session. The payload gets
	// the same preflight discipline as a backup restore (review H2): readable
	// layout metadata, exact size against the device's SectorSize and the
	// original CRC verified before the first flash write — writeSector
	// recomputes the checksum over whatever bytes it is handed, so without
	// this check a corrupt payload would be "repaired" into flash.
	if err := d.withDevice(func(dev *hidpp.Device) error {
		info, err := dev.ProfileInfo()
		if err != nil {
			return fmt.Errorf("unreadable onboard layout metadata: %w", err)
		}
		if info.SectorSize < 64 {
			return fmt.Errorf("implausible sector size %d in layout metadata", info.SectorSize)
		}
		if sector < 1 || sector > info.Count {
			return fmt.Errorf("slot %d maps to sector %d, outside the device's %d onboard sectors", target, sector, info.Count)
		}
		if len(raw) != info.SectorSize {
			return fmt.Errorf("sector data is %d bytes, device sector size is %d", len(raw), info.SectorSize)
		}
		if err := hidpp.VerifySectorCRC(raw); err != nil {
			return err
		}
		if err := dev.WriteSectorRaw(sector, raw); err != nil {
			return err
		}
		if err := dev.SetProfileEnabled(target, true); err != nil {
			return fmt.Errorf("enable target: %w", err)
		}
		if ps, err := dev.Profiles(); err == nil {
			d.mu.Lock()
			d.profiles = ps
			d.mu.Unlock()
		}
		return nil
	}); err != nil {
		return err
	}
	d.trayUpdate()
	return nil
}

// ---------------------------------------------------------------------------
// Software profiles (named presets, unlimited count)
// ---------------------------------------------------------------------------

type softwareProfileView struct {
	Name     string         `json:"name"`
	Active   bool           `json:"active"`
	Software store.Software `json:"software"`
}

// softwareProfileViews renders the preset list. Caller must hold d.mu.
func (d *Daemon) softwareProfileViews() []softwareProfileView {
	out := make([]softwareProfileView, 0, len(d.cfg.SoftwareProfiles))
	for i, p := range d.cfg.SoftwareProfiles {
		out = append(out, softwareProfileView{Name: p.Name, Active: i == d.cfg.ActiveSoftware, Software: p.Software})
	}
	return out
}

func (d *Daemon) listSoftwareProfiles() []softwareProfileView {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.softwareProfileViews()
}

// saveSoftwareProfile creates or updates (by name) a software preset.
func (d *Daemon) saveSoftwareProfile(name string, sw store.Software) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("profile name is required")
	}
	if len([]rune(name)) > 48 {
		return errors.New("profile name too long (max 48)")
	}
	d.mu.Lock()
	idx := -1
	for i, p := range d.cfg.SoftwareProfiles {
		if strings.EqualFold(p.Name, name) {
			idx = i
			break
		}
	}
	if idx >= 0 {
		d.cfg.SoftwareProfiles[idx].Software = sw
	} else {
		d.cfg.SoftwareProfiles = append(d.cfg.SoftwareProfiles, store.SoftwareProfile{Name: name, Software: sw})
	}
	err := store.SaveConfig(d.cfg)
	d.mu.Unlock()
	return err
}

func (d *Daemon) deleteSoftwareProfile(name string) error {
	d.mu.Lock()
	idx := -1
	for i, p := range d.cfg.SoftwareProfiles {
		if strings.EqualFold(p.Name, name) {
			idx = i
			break
		}
	}
	if idx < 0 {
		d.mu.Unlock()
		return fmt.Errorf("no software profile %q", name)
	}
	d.cfg.SoftwareProfiles = append(d.cfg.SoftwareProfiles[:idx], d.cfg.SoftwareProfiles[idx+1:]...)
	if d.cfg.ActiveSoftware == idx {
		d.cfg.ActiveSoftware = -1
	} else if d.cfg.ActiveSoftware > idx {
		d.cfg.ActiveSoftware--
	}
	err := store.SaveConfig(d.cfg)
	d.mu.Unlock()
	return err
}

// applySoftwareProfile makes a preset the active software settings and
// pushes them to the device (software mode only).
func (d *Daemon) applySoftwareProfile(name string) error {
	d.txnMu.Lock() // one settings transaction: persist + apply (review M1)
	defer d.txnMu.Unlock()
	d.mu.Lock()
	idx := -1
	for i, p := range d.cfg.SoftwareProfiles {
		if strings.EqualFold(p.Name, name) {
			idx = i
			break
		}
	}
	if idx < 0 {
		d.mu.Unlock()
		return fmt.Errorf("no software profile %q", name)
	}
	d.cfg.Software = d.cfg.SoftwareProfiles[idx].Software
	d.cfg.ActiveSoftware = idx
	err := store.SaveConfig(d.cfg)
	mode := d.cfg.Mode
	d.mu.Unlock()
	if err != nil {
		return err
	}
	if mode == store.ModeSoftware {
		if aerr := d.applyPolicy(); aerr != nil {
			switch {
			case errors.Is(aerr, ErrNotConnected):
				// applies on connect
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

// ---------------------------------------------------------------------------
// Button assignment (onboard profile sectors)
// ---------------------------------------------------------------------------

// setProfileButton reassigns one onboard button slot. kind is one of
// mouse/key/media/function/disabled; code and mods carry the wire values.
func (d *Daemon) setProfileButton(slot, index int, kind string, code, mods int) error {
	if index < 0 || index > 15 {
		return fmt.Errorf("button index %d out of range (0..15)", index)
	}
	if err := d.validateSlot(slot); err != nil {
		return err
	}
	d.mu.Lock()
	mode := d.cfg.Mode
	d.mu.Unlock()
	if mode != store.ModeOnboard {
		return errors.New("button assignment writes onboard memory; switch to onboard mode first")
	}
	sector, err := d.slotSector(slot)
	if err != nil {
		return err
	}

	var a hidpp.ButtonAction
	switch kind {
	case "mouse":
		a.Kind, a.Code = hidpp.ButtonMouse, uint16(code)
	case "key":
		a.Kind, a.Mods, a.Code = hidpp.ButtonKey, byte(mods), uint16(code)
	case "media":
		a.Kind, a.Code = hidpp.ButtonConsumer, uint16(code)
	case "function":
		a.Kind, a.Code = hidpp.ButtonFunction, uint16(code)
	case "disabled":
		a.Kind = hidpp.ButtonDisabled
	default:
		return fmt.Errorf("unknown button kind %q", kind)
	}
	// Write + cache refresh in one device session.
	if err := d.withDevice(func(dev *hidpp.Device) error {
		if err := dev.SetProfileButton(sector, index, a); err != nil {
			return err
		}
		if ps, perr := dev.Profiles(); perr == nil {
			d.mu.Lock()
			d.profiles = ps
			d.mu.Unlock()
		}
		return nil
	}); err != nil {
		return err
	}
	d.trayUpdate()
	return nil
}

// ---------------------------------------------------------------------------
// Snapshot extras
// ---------------------------------------------------------------------------

// lockView is the lock state as served by the API.
type lockView struct {
	Enabled bool `json:"enabled"`
	Slot    int  `json:"slot"`
}

func (d *Daemon) lockState() lockView {
	d.mu.Lock()
	defer d.mu.Unlock()
	return lockView{Enabled: d.cfg.Locked, Slot: d.cfg.LockedSlot}
}

// slotSectorLocked avoids the slotSector lock recursion when called from
// lockedSlot's callers; kept for clarity — slotSector already takes mu.
