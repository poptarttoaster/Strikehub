package ui

import (
	"fmt"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
)

// buildHaptics is the analog-click editor: actuation point, rapid trigger and
// click haptics for the left and right Superstrike buttons. The two buttons
// sit side by side; each card stacks the three settings as parallel groups —
// an uppercase caption with a large accent readout on the right, slider
// body underneath — separated by thin rules.
func (a *App) buildHaptics() fyne.CanvasObject {
	a.updaters = append(a.updaters, a.updateHaptics)

	a.anaHint = wrapText(widget.NewLabel(""))
	a.anaHint.TextStyle = fyne.TextStyle{Italic: true}
	a.anaDe[0] = newDebouncer(debounceDelay)
	a.anaDe[1] = newDebouncer(debounceDelay)
	a.anaL = a.buildAnalogCtrls(0)
	a.anaR = a.buildAnalogCtrls(1)

	capsNote := wrapText(widget.NewLabel(
		"Ranges are read from the device's analog-button feature (0x1B0C): " +
			"actuation 1–10, rapid trigger 1–5, click haptics 0–6 (0 = Off). " +
			"Changes apply live and persist in the active onboard profile."))
	capsNote.TextStyle = fyne.TextStyle{Italic: true}

	return container.NewVScroll(container.NewPadded(container.NewVBox(
		a.anaHint,
		layoutGap(10),
		container.NewGridWithColumns(2,
			container.NewPadded(a.analogCard(a.anaL, "Left click")),
			container.NewPadded(a.analogCard(a.anaR, "Right click")),
		),
		layoutGap(14),
		capsNote,
	)))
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
	// The rapid-trigger toggle is display-only: "Rapid trigger Off" has no
	// verified wire encoding on this firmware (review M6 — the level-0
	// write is rejected by the device), so the checkbox cannot be operated
	// and the rejected command can never be sent, not even from a stale
	// widget state. The snapshot sync (applyAnalogSet) keeps the checkbox
	// reflecting the device state; scheduleAnalog therefore reports
	// rapid-on. A visible note in the rapid-trigger group explains why.
	c.rtCheck = widget.NewCheck("", nil)
	c.rtCheck.SetChecked(true)
	c.rtCheck.Disable()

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
	rtRow := container.NewBorder(nil, nil, c.rtCheck, nil, c.rtSlider)
	// Review M6: rapid trigger Off has no verified wire encoding on this
	// firmware, so the toggle is display-only — say so visibly instead of
	// offering a control that cannot work.
	rtOffNote := wrapText(widget.NewLabel(
		"Rapid trigger Off is not supported by this firmware — the level stays at the selected value."))
	rtOffNote.TextStyle = fyne.TextStyle{Italic: true}
	rtBody := container.NewVBox(rtRow, layoutGap(2), rtOffNote)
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
	rtOff := !c.rtCheck.Checked
	a.anaDe[side].triggerWith(func() {
		a.mutate("SetAnalog", map[string]any{
			"button": side,
			"set": map[string]any{
				"actuation": act,
				"rapid":     rapid,
				"rapidOff":  rtOff,
				"haptics":   hap,
			},
		})
	})
}

// ---------------------------------------------------------------------------
// Snapshot → widgets
// ---------------------------------------------------------------------------

func (a *App) updateHaptics(s stateSnapshot) {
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
		if c.rtCheck.Checked == set.RapidOff {
			a.withSync(func() { c.rtCheck.SetChecked(!set.RapidOff) })
		}
	}
	if set.RapidOff {
		c.rtSlider.Disable()
		c.rtVal.Color = rgb(textMuted)
	} else {
		c.rtSlider.Enable()
		c.rtVal.Color = rgb(accent)
	}
	setText(c.actVal, fmt.Sprintf("%d", set.Actuation))
	setText(c.rtVal, fmt.Sprintf("%d", set.Rapid))
	setHapVal(c.hapVal, set.Haptics)
}
