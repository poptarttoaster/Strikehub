package ui

import (
	"fmt"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
)

// buildHaptics is the analog-click editor: actuation point, rapid trigger and
// click haptics for the left and right Superstrike buttons.
func (a *App) buildHaptics() fyne.CanvasObject {
	a.updaters = append(a.updaters, a.updateHaptics)

	a.anaHint = wrapText(widget.NewLabel(""))
	a.anaHint.TextStyle = fyne.TextStyle{Italic: true}
	a.anaDe[0] = newDebouncer(debounceDelay)
	a.anaDe[1] = newDebouncer(debounceDelay)
	a.anaL = a.buildAnalogCtrls(0)
	a.anaR = a.buildAnalogCtrls(1)
	a.anaBox = container.NewVBox(
		a.analogCard(a.anaL, "Left click"),
		a.analogCard(a.anaR, "Right click"),
	)

	capsNote := widget.NewLabel("Ranges are read from the device's analog-button feature (0x1B0C): " +
		"actuation 1–10, rapid trigger 1–5, click haptics 0–6 (0 = Off). " +
		"Changes apply live and persist in the active onboard profile.")
	capsNote.TextStyle = fyne.TextStyle{Italic: true}
	capsNote.Wrapping = fyne.TextWrapWord

	section := panel("Superstrike analog click", "",
		container.NewVBox(a.anaHint, a.anaBox, capsNote))
	return container.NewVScroll(container.NewPadded(section))
}

func (a *App) buildAnalogCtrls(side int) *analogCtrls {
	c := &analogCtrls{side: side}

	c.actVal = canvas.NewText("—", rgb(accent))
	c.actVal.TextSize = 15
	c.actSlider = widget.NewSlider(1, 10)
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

	c.rtVal = canvas.NewText("—", rgb(accent))
	c.rtVal.TextSize = 15
	c.rtSlider = widget.NewSlider(1, 5)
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
	c.rtCheck = widget.NewCheck("Rapid trigger", nil)
	c.rtCheck.SetChecked(true)
	c.rtCheck.OnChanged = func(on bool) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		if on {
			c.rtSlider.Enable()
		} else {
			c.rtSlider.Disable()
		}
		a.scheduleAnalog(c)
	}

	c.hapVal = canvas.NewText("—", rgb(accent))
	c.hapVal.TextSize = 15
	c.hapSlider = widget.NewSlider(0, 6)
	c.hapSlider.Step = 1
	c.hapSlider.SetValue(3)
	c.hapSlider.OnChanged = func(v float64) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		setText(c.hapVal, hapText(int(v)))
		a.scheduleAnalog(c)
	}
	return c
}

func hapText(v int) string {
	if v <= 0 {
		return "Off"
	}
	return fmt.Sprintf("Level %d", v)
}

func (a *App) analogCard(c *analogCtrls, title string) fyne.CanvasObject {
	return panel(title, "", container.NewVBox(
		container.NewBorder(nil, nil, widget.NewLabel("Actuation point"), nil,
			container.NewVBox(c.actSlider, c.actVal)),
		c.rtCheck,
		container.NewBorder(nil, nil, widget.NewLabel("Min rapid trigger"), nil,
			container.NewVBox(c.rtSlider, c.rtVal)),
		container.NewBorder(nil, nil, widget.NewLabel("Click haptics"), nil,
			container.NewVBox(c.hapSlider, c.hapVal)),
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
	} else {
		c.rtSlider.Enable()
	}
	setText(c.actVal, fmt.Sprintf("%d", set.Actuation))
	setText(c.rtVal, fmt.Sprintf("%d", set.Rapid))
	setText(c.hapVal, hapText(set.Haptics))
}