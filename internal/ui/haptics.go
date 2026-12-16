package ui

import (
	"fmt"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
)

// Click-settings view states (Gaming tab). In onboard mode the analog
// settings cannot reach the mouse (review #15), so the sliders are replaced
// by an explanation rather than offered as a no-op.
const (
	hapticsViewSoftware = iota // slider cards + capability footnote
	hapticsViewOnboard         // explanation pointing at the mode selector
)

// buildClickSettings is the Click-settings section of the Gaming tab (the
// former Haptics tab): actuation point, rapid trigger and click haptics for
// the left and right Superstrike buttons. The two buttons sit side by side;
// each card stacks the three settings as parallel groups — an uppercase
// caption with a large accent readout on the right, slider body underneath —
// separated by thin rules. The body swaps between the cards (software mode)
// and an explanation (onboard mode); fyne layouts do not skip hidden
// widgets, so hiding would leave dead space. The Gaming tab scrolls as a
// whole, so this section is not itself scroll-wrapped.
func (a *App) buildClickSettings() fyne.CanvasObject {
	a.updaters = append(a.updaters, a.updateHaptics)

	a.anaHint = wrapText(widget.NewLabel(""))
	a.anaHint.TextStyle = fyne.TextStyle{Italic: true}
	a.anaDe[0] = newDebouncer(debounceDelay)
	a.anaDe[1] = newDebouncer(debounceDelay)
	a.anaL = a.buildAnalogCtrls(0)
	a.anaR = a.buildAnalogCtrls(1)

	a.capsNote = wrapText(widget.NewLabel(
		"Ranges are read from the device's analog-button feature (0x1B0C): " +
			"actuation 1–10, rapid trigger 1–5, click haptics 0–6 (0 = Off). " +
			"Changes apply live and persist in StrikeHub's software config."))
	a.capsNote.TextStyle = fyne.TextStyle{Italic: true}

	a.hapCards = container.NewVBox(
		container.NewGridWithColumns(2,
			container.NewPadded(a.analogCard(a.anaL, "Left click")),
			container.NewPadded(a.analogCard(a.anaR, "Right click")),
		),
		layoutGap(14),
		a.capsNote,
	)

	a.hapExplain = wrapText(widget.NewLabel(
		"Haptics settings cannot be changed while the mouse runs in Onboard mode: " +
			"the onboard profiles do not carry actuation, rapid trigger or click-haptics " +
			"settings that StrikeHub can verify writing, so the sliders stay in Software " +
			"mode. Your values are kept in StrikeHub's config either way — switch the mode " +
			"selector on the Dashboard to Software, and the sliders appear here and apply " +
			"to the mouse live."))
	a.hapExplain.TextStyle = fyne.TextStyle{Italic: true}

	a.hapBody = container.NewVBox(a.hapExplain) // placeholder; updateHaptics swaps
	a.hapView = hapticsViewOnboard

	// Bare section heading (panel-title style, no card surface): the two
	// click cards below are themselves panels, so a wrapping card would
	// nest cards inside cards.
	heading := canvas.NewText(strings.ToUpper("Click settings"), rgb(textMuted))
	heading.TextSize = 11
	heading.TextStyle = fyne.TextStyle{Bold: true}
	return container.NewVBox(
		heading,
		layoutGap(6),
		a.anaHint,
		layoutGap(10),
		a.hapBody,
	)
}

func (a *App) buildAnalogCtrls(side int) *analogCtrls {
	c := &analogCtrls{side: side}

	c.actVal = newValueReadout()
	c.actSlider = newAccentSlider(1, 10)
	c.actSlider.Step = 1
	c.actSlider.SetValue(5)
	c.actSlider.OnChanged = func(v float64) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		setText(c.actVal, fmt.Sprintf("%d", int(v)))
		a.scheduleAnalog(c)
	}

	c.rtVal = newValueReadout()
	c.rtSlider = newAccentSlider(1, 5)
	c.rtSlider.Step = 1
	c.rtSlider.SetValue(2)
	c.rtSlider.OnChanged = func(v float64) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		setText(c.rtVal, fmt.Sprintf("%d", int(v)))
		a.scheduleAnalog(c)
	}

	c.hapVal = newValueReadout()
	c.hapSlider = newAccentSlider(0, 6)
	c.hapSlider.Step = 1
	c.hapSlider.SetValue(3)
	c.hapSlider.OnChanged = func(v float64) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		setHapVal(c.hapVal, int(v))
		a.scheduleAnalog(c)
	}
	return c
}

// newValueReadout is the large accent-colored value shown at the right end of
// a setting-group caption row.
func newValueReadout() *canvas.Text {
	t := canvas.NewText("—", rgb(accent))
	t.TextSize = 18
	t.TextStyle = fyne.TextStyle{Bold: true}
	return t
}

// setHapVal updates the haptics readout: "Off" in muted gray at level 0, the
// level number in accent otherwise.
func setHapVal(t *canvas.Text, v int) {
	if v <= 0 {
		t.Color = rgb(textMuted)
		setText(t, "Off")
		return
	}
	t.Color = rgb(accent)
	setText(t, fmt.Sprintf("%d", v))
}

// settingGroup lays out one analog setting: an uppercase caption with a
// right-aligned readout or toggle, and the slider body underneath.
func settingGroup(captionText string, right fyne.CanvasObject, body fyne.CanvasObject) fyne.CanvasObject {
	cap := canvas.NewText(strings.ToUpper(captionText), rgb(textMuted))
	cap.TextSize = 10
	cap.TextStyle = fyne.TextStyle{Bold: true}
	head := container.NewBorder(nil, nil, cap, right)
	return container.NewVBox(layoutGap(4), head, layoutGap(8), body)
}

func (a *App) analogCard(c *analogCtrls, title string) fyne.CanvasObject {
	// Rapid trigger is slider-only: "Off" has no verified wire encoding on
	// this firmware (review M6 — the level-0 write is rejected by the
	// device), so no Off control is offered at all; the settings tab still
	// lists the gap under unsupported features.
	rtBody := c.rtSlider
	return panel(title, "", container.NewVBox(
		settingGroup("Actuation point", c.actVal, c.actSlider),
		layoutGap(4),
		widget.NewSeparator(),
		layoutGap(4),
		settingGroup("Rapid trigger", c.rtVal, rtBody),
		layoutGap(4),
		widget.NewSeparator(),
		layoutGap(4),
		settingGroup("Click haptics", c.hapVal, c.hapSlider),
	))
}

// scheduleAnalog fires a debounced SetAnalog capturing the current widget
// values on the UI thread.
func (a *App) scheduleAnalog(c *analogCtrls) {
	side := c.side
	act := int(c.actSlider.Value)
	rapid := int(c.rtSlider.Value)
	hap := int(c.hapSlider.Value)
	a.anaDe[side].triggerWith(func() {
		a.mutate("SetAnalog", map[string]any{
			"button": side,
			"set": map[string]any{
				"actuation": act,
				"rapid":     rapid,
				"haptics":   hap,
			},
		})
	})
}

// ---------------------------------------------------------------------------
// Snapshot → widgets
// ---------------------------------------------------------------------------

func (a *App) updateHaptics(s stateSnapshot) {
	a.setHapticsView(s.Mode)
	if s.Analog == nil {
		return
	}
	caps := s.Analog.Caps
	maxAct, maxRt, maxHap := 10, 5, 6
	if caps.MaxActuation > 0 {
		maxAct = caps.MaxActuation
	}
	if caps.MaxRapidTrigger > 0 {
		maxRt = caps.MaxRapidTrigger
	}
	if caps.MaxHaptics > 0 {
		maxHap = caps.MaxHaptics
	}
	a.applyAnalogCaps(a.anaL, maxAct, maxRt, maxHap)
	a.applyAnalogCaps(a.anaR, maxAct, maxRt, maxHap)
	a.applyAnalogSet(a.anaL, s.Analog.L)
	a.applyAnalogSet(a.anaR, s.Analog.R)
}

// setHapticsView swaps the tab body between the slider cards and the
// onboard-mode explanation. The slider values stay in sync underneath (the
// update path still runs), so switching back to software mode shows the
// stored values immediately.
func (a *App) setHapticsView(mode int) {
	view := hapticsViewOnboard
	if mode == 2 { // store.ModeSoftware; the ui package mirrors the daemon constants
		view = hapticsViewSoftware
	}
	if view == a.hapView {
		return
	}
	a.hapView = view
	if view == hapticsViewSoftware {
		a.hapBody.Objects = []fyne.CanvasObject{a.hapCards}
	} else {
		a.hapBody.Objects = []fyne.CanvasObject{a.hapExplain}
	}
	a.hapBody.Refresh()
}

func (a *App) applyAnalogCaps(c *analogCtrls, maxAct, maxRt, maxHap int) {
	a.withSync(func() {
		if int(c.actSlider.Max) != maxAct {
			c.actSlider.Max = float64(maxAct)
			c.actSlider.Refresh()
		}
		if int(c.rtSlider.Max) != maxRt {
			c.rtSlider.Max = float64(maxRt)
			c.rtSlider.Refresh()
		}
		if int(c.hapSlider.Max) != maxHap {
			c.hapSlider.Max = float64(maxHap)
			c.hapSlider.Refresh()
		}
	})
}

func (a *App) applyAnalogSet(c *analogCtrls, set analogSetView) {
	if !a.recentEdit() && !a.syncingActive() {
		if set.Actuation > 0 && int(c.actSlider.Value) != set.Actuation {
			a.withSync(func() { c.actSlider.SetValue(float64(set.Actuation)) })
		}
		if set.Rapid > 0 && int(c.rtSlider.Value) != set.Rapid {
			a.withSync(func() { c.rtSlider.SetValue(float64(set.Rapid)) })
		}
		if int(c.hapSlider.Value) != set.Haptics {
			a.withSync(func() { c.hapSlider.SetValue(float64(set.Haptics)) })
		}
	}
	setText(c.actVal, fmt.Sprintf("%d", set.Actuation))
	setText(c.rtVal, fmt.Sprintf("%d", set.Rapid))
	setHapVal(c.hapVal, set.Haptics)
}
