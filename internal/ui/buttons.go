// This file is derived from linux-superstrike's monolithic internal/ui/ui.go
// (https://github.com/k4z-1337/linux-superstrike), Copyright (c) 2026 mclol0,
// MIT License - see the repository LICENSE and README credits.

package ui

import (
	"fmt"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"strikehub/internal/hidpp"
)

// physicalButtonName maps an onboard button slot to its physical location.
var physicalButtonNames = []string{
	"Left Click", "Right Click", "Middle / Wheel", "Back (side)", "Forward (side)",
}

func physicalButtonName(i int) string {
	if i < len(physicalButtonNames) {
		return physicalButtonNames[i]
	}
	return fmt.Sprintf("Button %d", i+1)
}

func (a *App) buildButtons() fyne.CanvasObject {
	a.updaters = append(a.updaters, a.updateButtons)

	a.assignHint = wrapText(widget.NewLabel(""))
	a.assignHint.TextStyle = fyne.TextStyle{Italic: true}
	a.assignBox = container.NewVBox()
	assignSection := panel("Button assignments — onboard profile", "",
		container.NewVBox(a.assignHint, a.assignBox))

	note := wrapText(widget.NewLabel("Wheel tilt and lift-off distance are not exposed by this device's firmware, so they are intentionally not shown here. Gaming surface and bunny hop live on the Gaming tab."))
	note.TextStyle = fyne.TextStyle{Italic: true}
	note.Wrapping = fyne.TextWrapWord

	return container.NewVScroll(container.NewPadded(container.NewVBox(assignSection, note)))
}

func (a *App) updateButtons(s stateSnapshot) {
	if s.Mode != 1 {
		a.assignHint.SetText("Button assignments live in onboard memory — switch to Onboard mode on the Dashboard to edit them.")
	}
	if s.Connected && s.ActiveSlot != a.assignSlot {
		a.loadAssignments()
	}
}

// ---------------------------------------------------------------------------
// Assignments
// ---------------------------------------------------------------------------

func (a *App) loadAssignments() {
	a.snapMu.Lock()
	s := a.snap
	a.snapMu.Unlock()
	if !s.Connected || s.ActiveSlot == 0 {
		return
	}
	slot := s.ActiveSlot
	var rp struct {
		Buttons []buttonView `json:"buttons"`
	}
	a.query("ReadProfile", map[string]any{"slot": slot}, &rp, func() {
		a.snapMu.Lock()
		cur := a.snap.ActiveSlot
		a.snapMu.Unlock()
		if slot != cur {
			return // slot changed while the read was in flight
		}
		a.buttons = rp.Buttons
		a.assignSlot = slot
		a.renderAssignRows()
	})
}

func (a *App) renderAssignRows() {
	a.assignBox.Objects = nil
	if len(a.buttons) == 0 {
		a.assignBox.Add(widget.NewLabel("No button data — connect the mouse (onboard mode) to edit assignments."))
		a.assignBox.Refresh()
		return
	}
	count := len(physicalButtonNames)
	if len(a.buttons) < count {
		count = len(a.buttons)
	}
	for i := 0; i < count; i++ {
		b := a.buttons[i]
		i := i
		name := physicalButtonName(i)
		nameLbl := widget.NewLabelWithStyle(name, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
		if a.focusedAssign == i {
			nameLbl.SetText("▸ " + name)
		}
		cur := widget.NewLabelWithStyle(b.Text, fyne.TextAlignTrailing, fyne.TextStyle{})
		change := widget.NewButtonWithIcon("Change", theme.DocumentCreateIcon(), func() {
			a.openAssignDialog(i, b)
		})
		row := container.NewBorder(nil, nil, nameLbl, change, cur)
		a.assignBox.Add(panel("", "", container.NewPadded(row)))
	}
	a.assignBox.Refresh()
}

// assignButton writes the assignment and reloads the rows.
func (a *App) assignButton(index int, kind string, code, mods int) {
	slot := a.assignSlot
	go func() {
		var s stateSnapshot
		err := a.client.Call("SetProfileButton", map[string]any{
			"slot": slot, "index": index, "kind": kind, "code": code, "mods": mods,
		}, &s)
		if err != nil {
			fyne.Do(func() { a.showError(err) })
			return
		}
		var rp struct {
			Buttons []buttonView `json:"buttons"`
		}
		rerr := a.client.Call("ReadProfile", map[string]any{"slot": slot}, &rp)
		fyne.Do(func() {
			a.applySnapshot(&s)
			if rerr == nil {
				a.buttons = rp.Buttons
				a.renderAssignRows()
			}
		})
	}()
}

// openAssignDialog is the guided "what should this button do?" picker.
func (a *App) openAssignDialog(index int, cur buttonView) {
	const (
		catMouse = "Mouse Button"
		catKey   = "Keyboard Key"
		catMedia = "Media Key"
		catFunc  = "Mouse Function"
		catOff   = "Disabled (do nothing)"
	)
	cats := []string{catMouse, catKey, catMedia, catFunc, catOff}

	catSel := widget.NewSelect(cats, nil)
	valSel := widget.NewSelect(nil, nil)
	ctrl := widget.NewCheck("Ctrl", nil)
	shift := widget.NewCheck("Shift", nil)
	alt := widget.NewCheck("Alt", nil)
	super := widget.NewCheck("Super", nil)
	modRow := container.NewHBox(ctrl, shift, alt, super)

	var curList []hidpp.NamedCode
	body := container.NewVBox()

	listFor := func(cat string) []hidpp.NamedCode {
		switch cat {
		case catMouse:
			return hidpp.MouseButtonChoices
		case catKey:
			return hidpp.KeyChoices
		case catMedia:
			return hidpp.MediaChoices
		case catFunc:
			return hidpp.FunctionChoices
		}
		return nil
	}
	rebuild := func() {
		curList = listFor(catSel.Selected)
		opts := make([]string, len(curList))
		for i, c := range curList {
			opts[i] = c.Name
		}
		valSel.Options = opts
		valSel.Refresh()
		body.Objects = nil
		if catSel.Selected == catOff {
			body.Add(widget.NewLabel("This button will do nothing when pressed."))
		} else {
			body.Add(widget.NewLabel("Action:"))
			body.Add(valSel)
			if catSel.Selected == catKey {
				body.Add(widget.NewLabel("Hold with (optional):"))
				body.Add(modRow)
			}
		}
		body.Refresh()
	}
	catSel.OnChanged = func(string) { rebuild() }

	// Preselect the current assignment.
	initCat := catOff
	switch cur.Kind {
	case "mouse":
		initCat = catMouse
	case "key":
		initCat = catKey
	case "media":
		initCat = catMedia
	case "function":
		initCat = catFunc
	case "disabled":
		initCat = catOff
	}
	catSel.SetSelected(initCat) // fires rebuild
	if cur.Kind != "disabled" && cur.Kind != "raw" {
		for i, c := range curList {
			if int(c.Code) == cur.Code {
				valSel.SetSelectedIndex(i)
				break
			}
		}
	}
	if cur.Kind == "key" {
		ctrl.SetChecked(cur.Mods&0x01 != 0)
		shift.SetChecked(cur.Mods&0x02 != 0)
		alt.SetChecked(cur.Mods&0x04 != 0)
		super.SetChecked(cur.Mods&0x08 != 0)
	}

	content := container.NewVBox(
		container.NewBorder(nil, nil, widget.NewLabel("Type"), nil, catSel),
		body,
	)
	name := physicalButtonName(index)
	dialog.ShowCustomConfirm("Assign — "+name, "Save", "Cancel", content, func(ok bool) {
		if !ok {
			return
		}
		kind := "disabled"
		code, mods := 0, 0
		if catSel.Selected != catOff {
			i := valSel.SelectedIndex()
			if i < 0 || i >= len(curList) {
				a.showError(fmt.Errorf("pick an action first"))
				return
			}
			nc := curList[i]
			switch catSel.Selected {
			case catMouse:
				kind, code = "mouse", int(nc.Code)
			case catKey:
				kind, code = "key", int(nc.Code)
				if ctrl.Checked {
					mods |= 0x01
				}
				if shift.Checked {
					mods |= 0x02
				}
				if alt.Checked {
					mods |= 0x04
				}
				if super.Checked {
					mods |= 0x08
				}
			case catMedia:
				kind, code = "media", int(nc.Code)
			case catFunc:
				kind, code = "function", int(nc.Code)
			}
		}
		a.assignButton(index, kind, code, mods)
	}, a.win)
}
