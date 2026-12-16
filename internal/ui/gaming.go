package ui

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
)

// The Gaming tab merges the former Haptics tab with the host-mode gaming
// features verified on this device: the click-settings cards (analog
// buttons, feature 0x1B0C), the scroll-wheel bunny-hop filter (0x80E0),
// the gaming-surface mode (ModeStatus 0x8090) and the lift-off distance
// (sensor feature 0x2202 fn6). It is one scrollable tab ordered Click
// settings → Scroll wheel (BHOP) → Sensor (lift-off distance + gaming
// surface mode). The bunny hop, surface and LOD settings are
// software-mode features — in onboard mode the daemon refuses the write
// (host features with no verified onboard encoding), so the hints point at
// the mode selector.
//
// The surface selector shows the configured mode when StrikeHub has one,
// falling back to the mode the device reports; the bunny-hop field is a
// typed entry like the DPI fields (debounced, Enter applies immediately)
// because the device has no getter for it — only the configured value is
// known. The LOD selector shows the configured level only: the fn5 LOD
// getter byte is stale on this firmware (og.md), so the device's current
// LOD is not readable — never show it as if it were live.

// surfaceModeNames maps the selector index to the ModeStatus status1 bits
// 1-2 encoding (0 = Auto, 1 = On, 2 = Off), matching hidpp.Surface*.
var surfaceModeNames = []string{"Auto", "On", "Off"}

// lodNames maps the selector index to the SetLOD encoding: 0 = "do not
// set" (the daemon removes the preference; the device keeps its current
// lift-off distance), 1..3 = the wire levels matching hidpp.LOD*.
var lodNames = []string{"Do not set", "Low", "Medium", "High"}

// featureLabel is a control-row label carrying a feature's real name: high
// importance renders it in the accent colour (ColorNamePrimary) so the row
// stands out from the muted hint text instead of blending into the card.
func featureLabel(s string) *widget.Label {
	l := widget.NewLabel(s)
	l.Importance = widget.HighImportance
	return l
}

func (a *App) buildGaming() fyne.CanvasObject {
	a.updaters = append(a.updaters, a.updateGaming)

	// --- click settings (the former Haptics tab) ---
	clickSettings := a.buildClickSettings()

	// --- scroll wheel (bunny hop) ---
	a.bhopEntry = widget.NewEntry()
	a.bhopEntry.SetPlaceHolder(fmt.Sprintf("0 or %d–%d", bhopMinMs, bhopMaxMs))
	a.bhopEntry.Validator = func(text string) error {
		text = strings.TrimSpace(text)
		if text == "" {
			return errors.New("enter a value")
		}
		n, err := strconv.Atoi(text)
		if err != nil {
			return errors.New("whole numbers only")
		}
		if n == 0 {
			return nil // off
		}
		if n < bhopMinMs || n > bhopMaxMs {
			return fmt.Errorf("must be 0 (off) or %d–%d ms", bhopMinMs, bhopMaxMs)
		}
		if n%bhopStepMs != 0 {
			return fmt.Errorf("must be a multiple of %d ms", bhopStepMs)
		}
		return nil
	}
	a.bhopEntry.OnChanged = func(string) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		a.scheduleBhop()
	}
	a.bhopEntry.OnSubmitted = func(string) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		a.applyBhopImmediate()
	}
	a.bhopDeb = newDebouncer(debounceDelay)
	a.bhopHint = wrapText(widget.NewLabel("Loading…"))
	a.bhopHint.TextStyle = fyne.TextStyle{Italic: true}
	bhopCard := panel("Scroll wheel — bunny hop", "", container.NewVBox(
		container.NewBorder(nil, nil, widget.NewLabel("Window"), nil, a.bhopEntry),
		a.bhopHint,
	))

	// --- sensor (gaming surface + lift-off distance) ---
	a.surfaceSel = widget.NewSelect(surfaceModeNames, func(sel string) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		i := a.surfaceSel.SelectedIndex()
		if i < 0 {
			return
		}
		a.mutate("SetGamingSurface", map[string]any{"mode": i})
	})
	a.surfaceHint = wrapText(widget.NewLabel("Loading…"))
	a.surfaceHint.TextStyle = fyne.TextStyle{Italic: true}
	a.lodSel = widget.NewSelect(lodNames, func(sel string) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		i := a.lodSel.SelectedIndex()
		if i < 0 {
			return
		}
		a.mutate("SetLOD", map[string]any{"lod": i})
	})
	a.lodHint = wrapText(widget.NewLabel("Loading…"))
	a.lodHint.TextStyle = fyne.TextStyle{Italic: true}
	sensorCard := panel("Sensor", "", container.NewVBox(
		container.NewBorder(nil, nil, featureLabel("Lift-Off Distance"), nil, a.lodSel),
		a.lodHint,
		container.NewBorder(nil, nil, featureLabel("Gaming Surface Mode"), nil, a.surfaceSel),
		a.surfaceHint,
	))

	return container.NewVScroll(container.NewPadded(container.NewVBox(
		clickSettings,
		layoutGap(14),
		bhopCard,
		layoutGap(10),
		sensorCard,
	)))
}

// scheduleBhop fires a debounced SetBunnyHop with the current entry value.
// The value is captured on the UI thread; while the text is invalid
// (mid-typing or cleared) any pending schedule is cancelled, so a stale
// value never fires after the user has moved on to edit it — the write
// only happens once the entry holds a value the daemon accepts.
func (a *App) scheduleBhop() {
	ms, ok := bhopValue(a.bhopEntry.Text)
	if !ok {
		a.bhopDeb.cancel()
		return
	}
	a.bhopDeb.triggerWith(func() {
		a.mutate("SetBunnyHop", map[string]any{"ms": ms})
	})
}

// applyBhopImmediate commits the field right away (Enter press): it cancels
// the pending debounce and applies when the value is valid, otherwise it
// surfaces the validation error.
func (a *App) applyBhopImmediate() {
	a.bhopDeb.cancel()
	ms, ok := bhopValue(a.bhopEntry.Text)
	if !ok {
		a.bhopEntry.Validate()
		return
	}
	a.mutate("SetBunnyHop", map[string]any{"ms": ms})
}

// bhopValue parses bunny-hop entry text, reporting whether it is a valid
// window: 0 (off) or 100..1000 ms in steps of 10 (the wire byte is ms/10).
func bhopValue(text string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil {
		return 0, false
	}
	if n == 0 {
		return 0, true
	}
	if n < bhopMinMs || n > bhopMaxMs || n%bhopStepMs != 0 {
		return 0, false
	}
	return n, true
}

// ---------------------------------------------------------------------------
// Snapshot → widgets
// ---------------------------------------------------------------------------

func (a *App) updateGaming(s stateSnapshot) {
	// Surface selector: the configured mode when StrikeHub has one, else the
	// mode the device reports, else no selection. The daemon refuses writes
	// in onboard mode, so the hint explains instead of offering a no-op.
	want := -1
	if s.Software.SurfaceMode != nil {
		want = *s.Software.SurfaceMode
	} else if s.Live != nil && s.Live.Surface != nil {
		want = *s.Live.Surface
	}
	if want >= 0 && a.surfaceSel.SelectedIndex() != want && !a.recentEdit() && !a.syncingActive() {
		a.withSync(func() { a.surfaceSel.SetSelectedIndex(want) })
	}
	if s.Mode == 2 {
		a.surfaceHint.SetText("G HUB's “Gaming surface” setting: Auto lets the mouse decide, On/Off force the mode. Every write is verified by reading the mode back (ModeStatus 0x8090).")
	} else {
		a.surfaceHint.SetText("Gaming surface is a host-mode setting — switch the mode selector on the Dashboard to Software to change it.")
	}

	// Lift-off distance: the fn5 LOD getter byte is stale on this firmware
	// (og.md), so the selector shows the configured preference only — nil
	// (never configured) shows “Do not set”. There is no live fallback:
	// the device's current LOD cannot be read reliably.
	want = 0
	if s.Software.LOD != nil {
		want = *s.Software.LOD
	}
	if want != a.lodSel.SelectedIndex() && !a.recentEdit() && !a.syncingActive() {
		a.withSync(func() { a.lodSel.SetSelectedIndex(want) })
	}
	if s.Mode == 2 {
		a.lodHint.SetText("Lift-off distance: how high above the surface the sensor still tracks. The write is confirmed by the 0x2202 fn6 acknowledgement plus a DPI read-back of the same transaction — the LOD getter byte is stale, so the device's current level is not shown. Only applies while the gaming surface is Auto or On; volatile — StrikeHub re-applies it on every connect. “Do not set” leaves the device's current lift-off distance alone.")
	} else {
		a.lodHint.SetText("Lift-off distance is a host-mode setting — switch the mode selector on the Dashboard to Software to change it.")
	}

	// Bunny hop: the device has no getter, so only the configured value is
	// shown; nil (never configured) shows an empty entry. Volatile on the
	// device — the daemon re-applies it on connect.
	if !a.recentEdit() && !a.syncingActive() {
		txt := ""
		if s.Software.BunnyHopMs != nil {
			txt = fmt.Sprintf("%d", *s.Software.BunnyHopMs)
		}
		if a.bhopEntry.Text != txt {
			a.withSync(func() { a.bhopEntry.SetText(txt) })
		}
	}
	if s.Mode == 2 {
		a.bhopHint.SetText("Scroll-wheel filter: with a window set, the mouse drops the first wheel tick of each burst unless a second tick follows within the window. 0 = off; 100–1000 ms in steps of 10; empty leaves the setting unchanged. The setting is volatile — StrikeHub re-applies it on every connect.")
	} else {
		a.bhopHint.SetText("Bunny hop is a host-mode setting — switch the mode selector on the Dashboard to Software to change it.")
	}
}
