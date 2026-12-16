// This file is derived from linux-superstrike's monolithic internal/ui/ui.go
// (https://github.com/k4z-1337/linux-superstrike), Copyright (c) 2026 mclol0,
// MIT License - see the repository LICENSE and README credits.

package ui

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"strikehub/internal/hidpp"
)

var slotLabels = []string{"Slot 1", "Slot 2", "Slot 3", "Slot 4", "Slot 5"}

// profileLOD renders an optional lift-off distance for list signatures:
// 0 = not established / never configured, 1..3 = Low/Medium/High.
func profileLOD(lod *int) int {
	if lod == nil {
		return 0
	}
	return *lod
}

func (a *App) buildProfiles() fyne.CanvasObject {
	a.updaters = append(a.updaters, a.updateProfiles)
	a.onboardBox = container.NewVBox(widget.NewLabel("Loading profiles…"))
	a.softBox = container.NewVBox(widget.NewLabel("Loading presets…"))
	a.softStatus = wrapText(widget.NewLabel(""))

	// --- profile lock ---
	a.lockCheck = widget.NewCheck("Lock profile — refuse switches, re-apply on reconnect", nil)
	a.lockCheck.OnChanged = func(on bool) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		a.mutate("SetLock", map[string]any{"enabled": on, "slot": a.lockSlotValue()})
	}
	a.lockSlot = widget.NewSelect(slotLabels, func(string) {
		if a.syncingActive() {
			return
		}
		if a.lockCheck.Checked {
			a.mutate("SetLock", map[string]any{"enabled": true, "slot": a.lockSlotValue()})
		}
	})
	a.lockSlot.SetSelectedIndex(0)
	lockCard := panel("Profile lock", "",
		container.NewBorder(nil, nil, a.lockCheck, a.lockSlot))

	// --- onboard section ---
	importBtn := widget.NewButtonWithIcon("Import…", theme.ContentAddIcon(), a.openImportDialog)
	onboardHeader := container.NewBorder(nil, nil, caption("Onboard profiles — stored on the mouse"), importBtn)
	onboardSection := panel("", "", container.NewVBox(onboardHeader, a.onboardBox))

	// --- software section ---
	newSoftBtn := widget.NewButtonWithIcon("Save current settings as preset…", theme.ContentAddIcon(), a.openNewPresetDialog)
	softSection := panel("", "", container.NewVBox(
		container.NewBorder(nil, nil, caption("Software presets — stored by StrikeHub"), newSoftBtn),
		a.softBox,
		a.softStatus,
		wrapText(widget.NewLabel("Presets apply manually (Apply). Automatic game detection is not available under Wayland, so StrikeHub never switches profiles on its own.")),
	))

	return container.NewVScroll(container.NewPadded(container.NewVBox(onboardSection, lockCard, softSection)))
}

func (a *App) lockSlotValue() int {
	i := a.lockSlot.SelectedIndex()
	if i < 0 {
		return 1
	}
	return i + 1
}

// ---------------------------------------------------------------------------
// Snapshot → widgets
// ---------------------------------------------------------------------------

func (a *App) updateProfiles(s stateSnapshot) {
	// onboard list
	sig := fmt.Sprintf("%d|%d|%d|%v|%d", s.ActiveSlot, s.DefaultSlot, s.Locked.Slot, s.Locked.Enabled, s.Mode)
	for _, p := range s.Profiles {
		sig += fmt.Sprintf("|%d:%v:%s:%d:%d:%d:%d", p.Slot, p.Enabled, p.Name, p.DPIX, p.DPIY, p.RateHz, profileLOD(p.LOD))
	}
	if sig != a.onboardSig {
		a.onboardSig = sig
		a.renderOnboard(s)
	}

	// lock controls
	if a.lockCheck.Checked != s.Locked.Enabled && !a.syncingActive() {
		a.withSync(func() { a.lockCheck.SetChecked(s.Locked.Enabled) })
	}
	wantIdx := s.Locked.Slot - 1
	if wantIdx < 0 {
		wantIdx = 0
	}
	if a.lockSlot.SelectedIndex() != wantIdx && !a.syncingActive() && !a.recentEdit() {
		a.withSync(func() { a.lockSlot.SetSelectedIndex(wantIdx) })
	}

	// software presets
	ssig := fmt.Sprintf("%d", s.ActiveSlot)
	for _, sp := range s.SoftwareProfiles {
		ssig += fmt.Sprintf("|%s:%v:%d:%d:%d:%d", sp.Name, sp.Active, sp.Software.DPIX, sp.Software.RateHz, sp.Software.AnalogL.Actuation, profileLOD(sp.Software.LOD))
	}
	if ssig != a.softSig {
		a.softSig = ssig
		a.renderSoftware(s)
	}
}

func (a *App) renderOnboard(s stateSnapshot) {
	a.onboardBox.Objects = nil
	if s.Mode != 1 {
		a.onboardBox.Add(wrapText(widget.NewLabel("⚠ Profile edits write onboard memory — switch to Onboard mode on the Dashboard first.")))
	}
	profs := append([]profileView(nil), s.Profiles...)
	sort.Slice(profs, func(i, j int) bool { return profs[i].Slot < profs[j].Slot })
	if len(profs) == 0 {
		a.onboardBox.Add(wrapText(widget.NewLabel("No profiles reported — the mouse is offline or has none enabled.")))
	}
	for _, p := range profs {
		a.onboardBox.Add(a.onboardCard(p, s))
	}
	a.onboardBox.Refresh()
}

func (a *App) onboardCard(p profileView, s stateSnapshot) fyne.CanvasObject {
	name := p.Name
	if name == "" {
		name = "(unnamed)"
	}
	badges := []string{}
	if p.Slot == s.ActiveSlot {
		badges = append(badges, "● ACTIVE")
	}
	if p.Slot == s.DefaultSlot {
		badges = append(badges, "default on connect")
	}
	if s.Locked.Enabled && p.Slot == s.Locked.Slot {
		badges = append(badges, "pinned")
	}
	if !p.Enabled {
		badges = append(badges, "disabled")
	}
	// The lift-off distance belongs to the edited DPI stage (the one the
	// DPI fields address); it is only shown when the sector's layout
	// evidence holds and the stage carries a level.
	infoText := fmt.Sprintf("%d × %d DPI · %d Hz", p.DPIX, p.DPIY, p.RateHz)
	if p.LOD != nil {
		infoText += " · LOD " + strings.ToLower(hidpp.LODName(*p.LOD))
	}
	info := wrapText(widget.NewLabel(infoText + " · " + strings.Join(badges, " · ")))
	info.TextStyle = fyne.TextStyle{Italic: true}

	enabled := widget.NewCheck("Enabled", nil)
	enabled.SetChecked(p.Enabled)
	enabled.OnChanged = func(on bool) {
		a.mutate("WriteProfile", map[string]any{
			"slot":  p.Slot,
			"patch": map[string]any{"enabled": on},
		})
	}

	activate := widget.NewButtonWithIcon("Activate", theme.MediaPlayIcon(), func() {
		a.mutate("SwitchProfile", map[string]any{"slot": p.Slot})
	})
	if p.Slot == s.ActiveSlot || (s.Locked.Enabled && s.Locked.Slot != p.Slot) {
		activate.Disable()
	}

	defBtn := widget.NewButton("Default", func() {
		a.mutate("SetDefaultSlot", map[string]any{"slot": p.Slot})
	})
	editBtn := widget.NewButtonWithIcon("Edit", theme.DocumentCreateIcon(), func() {
		a.openEditProfileDialog(p)
	})
	dupBtn := widget.NewButtonWithIcon("Duplicate", theme.ContentCopyIcon(), func() {
		a.openDuplicateDialog(p)
	})
	exportBtn := widget.NewButtonWithIcon("Export", theme.DownloadIcon(), func() {
		a.exportProfile(p)
	})

	row := container.NewBorder(nil, nil,
		container.NewVBox(caption(name), info),
		container.NewHBox(enabled, activate, defBtn, editBtn, dupBtn, exportBtn))
	return panel(fmt.Sprintf("Slot %d", p.Slot), "", container.NewPadded(row))
}

// ---------------------------------------------------------------------------
// Onboard dialogs
// ---------------------------------------------------------------------------

func (a *App) openEditProfileDialog(p profileView) {
	nameEntry := widget.NewEntry()
	nameEntry.SetText(p.Name)

	xEntry := numEntry(p.DPIX)
	yEntry := numEntry(p.DPIY)
	dpiEntry := numEntry(p.DPIX)
	link := widget.NewCheck("Link X and Y", nil)
	link.SetChecked(p.DPIX == p.DPIY)

	fields := container.NewVBox()
	rebuild := func() {
		fields.Objects = nil
		if link.Checked {
			fields.Add(container.NewBorder(nil, nil, widget.NewLabel("DPI"), nil, dpiEntry))
		} else {
			fields.Add(container.NewBorder(nil, nil, widget.NewLabel("DPI X"), nil, xEntry))
			fields.Add(container.NewBorder(nil, nil, widget.NewLabel("DPI Y"), nil, yEntry))
		}
		fields.Refresh()
	}
	link.OnChanged = func(bool) { rebuild() }
	rebuild()

	rates := capabilityRates
	rateOpts := make([]string, len(rates))
	for i, r := range rates {
		rateOpts[i] = fmt.Sprintf("%d Hz", r)
	}
	rateSel := widget.NewSelect(rateOpts, nil)
	for i, r := range rates {
		if r == p.RateHz {
			rateSel.SetSelectedIndex(i)
			break
		}
	}
	if rateSel.Selected == "" && len(rateOpts) > 0 {
		rateSel.SetSelectedIndex(0)
	}

	// Lift-off distance for the edited DPI stage — beside the DPI fields,
	// because the stored LOD byte belongs to the stage they address. The
	// daemon decodes it from the sector only when the extended-DPI layout
	// evidence holds (ProfileView.LOD); empty means unknown or not set,
	// and saving without a selection leaves the stored value alone.
	lodSel := widget.NewSelect([]string{"Low", "Medium", "High"}, nil)
	if lod := profileLOD(p.LOD); lod >= 1 && lod <= 3 {
		lodSel.SetSelectedIndex(lod - 1)
	}
	lodHint := wrapText(widget.NewLabel("Stored lift-off distance for the DPI stage above. Empty = not established or not set; saving without a selection does not change it. The write is refused unless the sector exhibits the established extended-DPI stage layout."))
	lodHint.TextStyle = fyne.TextStyle{Italic: true}

	enabled := widget.NewCheck("Profile enabled", nil)
	enabled.SetChecked(p.Enabled)

	content := container.NewVBox(
		container.NewBorder(nil, nil, widget.NewLabel("Name"), nil, nameEntry),
		fields,
		container.NewBorder(nil, nil, widget.NewLabel("Lift-off distance"), nil, lodSel),
		lodHint,
		container.NewBorder(nil, nil, widget.NewLabel("Rate"), nil, rateSel),
		enabled,
	)
	dialog.ShowCustomConfirm("Edit profile — slot "+fmt.Sprint(p.Slot), "Save", "Cancel", content,
		func(ok bool) {
			if !ok {
				return
			}
			rate := 0
			if i := rateSel.SelectedIndex(); i >= 0 && i < len(rates) {
				rate = rates[i]
			}
			patch := map[string]any{
				"name":    strings.TrimSpace(nameEntry.Text),
				"enabled": enabled.Checked,
				"rateHz":  rate,
			}
			if i := lodSel.SelectedIndex(); i >= 0 {
				patch["lod"] = i + 1 // selector 0..2 = wire 1..3 (Low/Medium/High)
			}
			if link.Checked {
				x := entryInt(dpiEntry, p.DPIX)
				patch["dpiX"] = x
				patch["dpiY"] = x
			} else {
				patch["dpiX"] = entryInt(xEntry, p.DPIX)
				patch["dpiY"] = entryInt(yEntry, p.DPIY)
			}
			a.mutate("WriteProfile", map[string]any{"slot": p.Slot, "patch": patch})
		}, a.win)
}

func (a *App) openDuplicateDialog(p profileView) {
	targets := []int{}
	for i := 1; i <= 5; i++ {
		if i != p.Slot {
			targets = append(targets, i)
		}
	}
	opts := make([]string, len(targets))
	for i, t := range targets {
		opts[i] = fmt.Sprintf("Slot %d", t)
	}
	sel := widget.NewSelect(opts, nil)
	sel.SetSelectedIndex(0)
	content := container.NewVBox(
		wrapText(widget.NewLabel(fmt.Sprintf("Duplicate slot %d into another slot.", p.Slot))),
		wrapText(widget.NewLabel("⚠ This overwrites the target slot's settings.")),
		sel,
	)
	dialog.ShowCustomConfirm("Duplicate profile", "Duplicate", "Cancel", content,
		func(ok bool) {
			if !ok {
				return
			}
			i := sel.SelectedIndex()
			if i < 0 || i >= len(targets) {
				return
			}
			a.mutate("DuplicateProfile", map[string]any{"source": p.Slot, "target": targets[i]})
		}, a.win)
}

func (a *App) exportProfile(p profileView) {
	slot := p.Slot
	var doc map[string]any
	a.query("ExportProfile", map[string]any{"slot": slot}, &doc, func() {
		b, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			a.showError(err)
			return
		}
		dialog.ShowFileSave(func(w fyne.URIWriteCloser, err error) {
			if err != nil {
				a.showError(err)
				return
			}
			if w == nil {
				return
			}
			defer w.Close()
			if _, werr := w.Write(b); werr != nil {
				a.showError(werr)
			}
		}, a.win)
	})
}

func (a *App) openImportDialog() {
	dialog.ShowFileOpen(func(rc fyne.URIReadCloser, err error) {
		if err != nil {
			a.showError(err)
			return
		}
		if rc == nil {
			return
		}
		defer rc.Close()
		data, rerr := io.ReadAll(rc)
		if rerr != nil {
			a.showError(rerr)
			return
		}
		var doc map[string]any
		if uerr := json.Unmarshal(data, &doc); uerr != nil {
			a.showError(fmt.Errorf("not a StrikeHub profile file: %w", uerr))
			return
		}
		sel := widget.NewSelect(slotLabels, nil)
		sel.SetSelectedIndex(0)
		content := container.NewVBox(
			wrapText(widget.NewLabel("Import into which slot? The target slot is overwritten.")),
			sel,
		)
		dialog.ShowCustomConfirm("Import profile", "Import", "Cancel", content,
			func(ok bool) {
				if !ok {
					return
				}
				i := sel.SelectedIndex()
				if i < 0 {
					i = 0
				}
				a.mutate("ImportProfile", map[string]any{"doc": doc, "target": i + 1})
			}, a.win)
	}, a.win)
}

// ---------------------------------------------------------------------------
// Software presets
// ---------------------------------------------------------------------------

func (a *App) renderSoftware(s stateSnapshot) {
	a.softBox.Objects = nil
	if len(s.SoftwareProfiles) == 0 {
		a.softBox.Add(wrapText(widget.NewLabel("No presets yet — tweak settings in Software mode, then “Save current settings as preset…”.")))
	}
	for _, sp := range s.SoftwareProfiles {
		sp := sp
		name := sp.Name
		if sp.Active {
			name += "  ● active"
		}
		sw := sp.Software
		summaryText := fmt.Sprintf(
			"%d × %d DPI · %d Hz · L: act %d, rt %d, hap %d · R: act %d, rt %d, hap %d",
			sw.DPIX, sw.DPIY, sw.RateHz,
			sw.AnalogL.Actuation, sw.AnalogL.Rapid, sw.AnalogL.Haptics,
			sw.AnalogR.Actuation, sw.AnalogR.Rapid, sw.AnalogR.Haptics)
		// The dialog does not edit these, but they are carried through on
		// save — list them so the carry-over is visible in the preset row.
		if sw.SurfaceMode != nil {
			summaryText += " · surface " + strings.ToLower(hidpp.SurfaceName(*sw.SurfaceMode))
		}
		if sw.BunnyHopMs != nil && *sw.BunnyHopMs > 0 {
			summaryText += fmt.Sprintf(" · bhop %d ms", *sw.BunnyHopMs)
		}
		if lod := profileLOD(sw.LOD); lod >= 1 && lod <= 3 {
			summaryText += " · LOD " + strings.ToLower(hidpp.LODName(lod))
		}
		summary := wrapText(widget.NewLabel(summaryText))
		summary.TextStyle = fyne.TextStyle{Italic: true}

		applyBtn := widget.NewButtonWithIcon("Apply", theme.MediaPlayIcon(), func() {
			a.mutate("ApplySoftwareProfile", map[string]any{"name": sp.Name})
			a.softStatus.SetText("Applied preset " + sp.Name)
		})
		if sp.Active {
			applyBtn.Disable()
		}
		editBtn := widget.NewButtonWithIcon("Edit", theme.DocumentCreateIcon(), func() {
			a.openEditPresetDialog(sp)
		})
		delBtn := widget.NewButtonWithIcon("Delete", theme.DeleteIcon(), func() {
			dialog.ShowConfirm("Delete preset", "Delete preset "+sp.Name+"?", func(ok bool) {
				if !ok {
					return
				}
				a.mutate("DeleteSoftwareProfile", map[string]any{"name": sp.Name})
				a.softStatus.SetText("Deleted preset " + sp.Name)
			}, a.win)
		})

		row := container.NewBorder(nil, nil,
			container.NewVBox(caption(sp.Name), summary),
			container.NewHBox(applyBtn, editBtn, delBtn))
		a.softBox.Add(panel("", "", container.NewPadded(row)))
	}
	a.softBox.Refresh()
}

func (a *App) openNewPresetDialog() {
	a.snapMu.Lock()
	s := a.snap
	a.snapMu.Unlock()
	entry := widget.NewEntry()
	entry.SetPlaceHolder("Preset name, e.g. CS2")
	content := container.NewVBox(
		wrapText(widget.NewLabel("Store the current settings as a new preset:")),
		entry,
	)
	dialog.ShowCustomConfirm("New software preset", "Save", "Cancel", content, func(ok bool) {
		if !ok {
			return
		}
		name := strings.TrimSpace(entry.Text)
		if name == "" {
			a.showError(fmt.Errorf("preset name is required"))
			return
		}
		a.mutate("SaveSoftwareProfile", map[string]any{"name": name, "software": s.Software})
		a.softStatus.SetText("Saved preset " + name)
	}, a.win)
}

// presetSideWidgets holds the editable widgets of one preset side row.
type presetSideWidgets struct {
	act, rtl, hap *widget.Entry
}

func (a *App) openEditPresetDialog(sp softwareProfileView) {
	sw := sp.Software
	xEntry := numEntry(sw.DPIX)
	yEntry := numEntry(sw.DPIY)
	rates := capabilityRates
	rateOpts := make([]string, len(rates))
	for i, r := range rates {
		rateOpts[i] = fmt.Sprintf("%d Hz", r)
	}
	rateSel := widget.NewSelect(rateOpts, nil)
	for i, r := range rates {
		if r == sw.RateHz {
			rateSel.SetSelectedIndex(i)
			break
		}
	}

	Lw, Lrow := a.presetSide("Left click", sw.AnalogL)
	Rw, Rrow := a.presetSide("Right click", sw.AnalogR)

	content := container.NewVBox(
		container.NewBorder(nil, nil, widget.NewLabel("DPI X"), nil, xEntry),
		container.NewBorder(nil, nil, widget.NewLabel("DPI Y"), nil, yEntry),
		container.NewBorder(nil, nil, widget.NewLabel("Rate"), nil, rateSel),
		Lrow,
		Rrow,
	)
	dialog.ShowCustomConfirm("Edit preset — "+sp.Name, "Save", "Cancel", content, func(ok bool) {
		if !ok {
			return
		}
		rate := sw.RateHz
		if i := rateSel.SelectedIndex(); i >= 0 && i < len(rates) {
			rate = rates[i]
		}
		clamp := func(v, lo, hi int) int {
			if v < lo {
				return lo
			}
			if v > hi {
				return hi
			}
			return v
		}
		side := func(w *presetSideWidgets, base analogSetView) analogSetView {
			return analogSetView{
				Actuation: clamp(entryInt(w.act, base.Actuation), 1, 10),
				Rapid:     clamp(entryInt(w.rtl, base.Rapid), 1, 5),
				Haptics:   clamp(entryInt(w.hap, base.Haptics), 0, 6),
			}
		}
		newSW := softwareState{
			DPIX:    clamp(entryInt(xEntry, sw.DPIX), 100, 44000),
			DPIY:    clamp(entryInt(yEntry, sw.DPIY), 100, 44000),
			RateHz:  rate,
			AnalogL: side(Lw, sw.AnalogL),
			AnalogR: side(Rw, sw.AnalogR),
			// Device-level settings the dialog does not edit: carried
			// through so editing a preset never wipes them (the Gaming
			// tab is where they change live).
			SurfaceMode: sw.SurfaceMode,
			BunnyHopMs:  sw.BunnyHopMs,
			LOD:         sw.LOD,
		}
		a.mutate("SaveSoftwareProfile", map[string]any{"name": sp.Name, "software": newSW})
		a.softStatus.SetText("Updated preset " + sp.Name)
	}, a.win)
}

func (a *App) presetSide(label string, set analogSetView) (*presetSideWidgets, fyne.CanvasObject) {
	w := &presetSideWidgets{
		act: numEntry(set.Actuation),
		rtl: numEntry(set.Rapid),
		hap: numEntry(set.Haptics),
	}
	row := container.NewVBox(
		caption(label),
		container.NewBorder(nil, nil, widget.NewLabel("Actuation (1–10)"), nil, w.act),
		container.NewBorder(nil, nil, widget.NewLabel("Min rapid (1–5)"), nil, w.rtl),
		container.NewBorder(nil, nil, widget.NewLabel("Haptics (0=Off, 1–6)"), nil, w.hap),
	)
	return w, row
}
