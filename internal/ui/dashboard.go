// This file is derived from linux-superstrike's monolithic internal/ui/ui.go
// (https://github.com/k4z-1337/linux-superstrike), Copyright (c) 2026 mclol0,
// MIT License - see the repository LICENSE and README credits.

package ui

import (
	"errors"
	"fmt"
	"image"
	"strconv"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
)

// illustration display size keeps the 480:760 viewBox aspect.
const (
	artW = 190.0
	artH = 301.0
)

func (a *App) buildDashboard() fyne.CanvasObject {
	a.updaters = append(a.updaters, a.updateDashboard)

	// --- header: status dot, title, device, firmware ---
	a.connDot = canvas.NewCircle(rgb(0xE5484D))
	dot := container.NewGridWrap(fyne.NewSize(13, 13), a.connDot)

	title := canvas.NewText("PRO X 2  SUPERSTRIKE", rgb(textMain))
	title.TextSize = 22
	title.TextStyle = fyne.TextStyle{Bold: true}
	subtitle := canvas.NewText("StrikeHub · daemon-managed", rgb(accent))
	subtitle.TextSize = 12
	subtitle.TextStyle = fyne.TextStyle{Italic: true}

	a.dName = widget.NewLabelWithStyle("—", fyne.TextAlignTrailing, fyne.TextStyle{Bold: true})
	a.dFw = widget.NewLabelWithStyle("—", fyne.TextAlignTrailing, fyne.TextStyle{})

	header := container.NewVBox(
		container.NewBorder(nil, nil,
			container.NewHBox(dot, layoutGap(8), container.NewVBox(title, subtitle)),
			container.NewVBox(a.dName, a.dFw)),
	)

	// --- mode + active profile row ---
	modeOpts := []string{"Onboard — settings live on the mouse", "Software — settings managed by StrikeHub"}
	a.modeSel = widget.NewSelect(modeOpts, func(sel string) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		mode := 1 // onboard
		if a.modeSel.SelectedIndex() == 1 {
			mode = 2
		}
		a.mutate("SetMode", map[string]any{"mode": mode})
	})
	profTile, profVal := metricTile("Active profile", "")
	a.profVal = profVal

	// --- battery ---
	a.batt = newBatteryGauge()
	battCap := canvas.NewText("BATTERY", rgb(textMuted))
	battCap.TextSize = 10
	battCap.TextStyle = fyne.TextStyle{Bold: true}
	a.dBattPct = widget.NewLabelWithStyle("—", fyne.TextAlignCenter, fyne.TextStyle{Bold: true})
	a.dBattTxt = widget.NewLabelWithStyle("—", fyne.TextAlignCenter, fyne.TextStyle{})
	battInner := container.NewBorder(nil, nil, nil, nil,
		container.NewVBox(battCap, layoutGap(2), a.batt, layoutGap(2), a.dBattPct, a.dBattTxt))
	battTile := container.NewStack(tileBG(), container.NewPadded(battInner))

	// --- DPI entry fields (typed input; applied debounced or on Enter) ---
	a.dpiXEntry = a.newDPIEntry()
	a.dpiYEntry = a.newDPIEntry()
	a.dpiDeb = newDebouncer(debounceDelay)

	a.dpiHint = wrapText(widget.NewLabel("Loading…"))
	a.dpiHint.TextStyle = fyne.TextStyle{Italic: true}

	dpiCard := panel("DPI", "", container.NewVBox(
		container.NewBorder(nil, nil, widget.NewLabel("X"), nil, a.dpiXEntry),
		container.NewBorder(nil, nil, widget.NewLabel("Y"), nil, a.dpiYEntry),
		a.dpiHint,
	))

	// --- polling rate ---
	a.rateSel = widget.NewSelect(nil, func(sel string) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		i := a.rateSel.SelectedIndex()
		if i < 0 {
			return
		}
		rates := a.currentRateOptions()
		if i >= len(rates) {
			return
		}
		a.mutate("SetRate", map[string]any{"hz": rates[i]})
	})
	a.rateHint = wrapText(widget.NewLabel("—"))
	a.rateHint.TextStyle = fyne.TextStyle{Italic: true}
	rateCard := panel("Polling rate", "", container.NewVBox(a.rateSel, a.rateHint))

	dpiTile, dpiXText := metricTile("DPI", "")
	a.dpiXTile = canvas.NewText("—", rgb(accent))
	a.dpiXTile.TextSize = 15
	a.dpiXTile.TextStyle = fyne.TextStyle{Bold: true}
	a.dpiYTile = canvas.NewText("—", rgb(accent))
	a.dpiYTile.TextSize = 15
	a.dpiYTile.TextStyle = fyne.TextStyle{Bold: true}
	dpiBox := dpiTile.Objects[1].(*fyne.Container).Objects[0].(*fyne.Container)
	dpiBox.Objects = []fyne.CanvasObject{
		dpiBox.Objects[0],
		container.NewHBox(a.dpiXTile, canvas.NewText(" × ", rgb(textFaint)), a.dpiYTile),
	}
	_ = dpiXText
	dpiBox.Refresh()

	rateTile, _ := metricTile("Polling", "")
	a.rateTile = canvas.NewText("—", rgb(accent))
	a.rateTile.TextSize = 20
	a.rateTile.TextStyle = fyne.TextStyle{Bold: true}
	rateBox := rateTile.Objects[1].(*fyne.Container).Objects[0].(*fyne.Container)
	rateBox.Objects = []fyne.CanvasObject{rateBox.Objects[0], a.rateTile}
	rateBox.Refresh()

	tiles := container.NewGridWithColumns(2, profTile, dpiTile, rateTile, battTile)

	// --- illustration with hotspots ---
	art := a.buildIllustration()
	hint := wrapText(widget.NewLabelWithStyle(
		"Click a part of the mouse to jump to its settings.",
		fyne.TextAlignCenter, fyne.TextStyle{Italic: true}))

	left := container.NewVBox(art, hint)
	right := container.NewVBox(
		container.NewBorder(nil, nil, caption("Mode"), nil, a.modeSel),
		tiles,
		container.NewGridWithColumns(2, dpiCard, rateCard),
	)

	return container.NewPadded(container.NewVBox(
		header,
		container.NewGridWithColumns(2, left, right),
	))
}

// newDPIEntry builds one of the two numeric DPI entry fields. Typing schedules
// a debounced SetDPI; pressing Enter applies immediately. Values outside the
// sensor's verified limits are flagged inline by the validator.
func (a *App) newDPIEntry() *widget.Entry {
	e := widget.NewEntry()
	e.SetPlaceHolder(fmt.Sprintf("%d–%d", dpiMin, dpiMax))
	e.Validator = func(text string) error {
		text = strings.TrimSpace(text)
		if text == "" {
			return errors.New("enter a value")
		}
		n, err := strconv.Atoi(text)
		if err != nil {
			return errors.New("whole numbers only")
		}
		if n < dpiMin || n > dpiMax {
			return fmt.Errorf("must be %d–%d", dpiMin, dpiMax)
		}
		if n%dpiStep != 0 {
			return fmt.Errorf("must be a multiple of %d", dpiStep)
		}
		return nil
	}
	e.OnChanged = func(string) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		a.scheduleDPI()
	}
	e.OnSubmitted = func(string) {
		if a.syncingActive() {
			return
		}
		a.userTouch()
		a.applyDPIImmediate()
	}
	return e
}

// scheduleDPI fires a debounced SetDPI with the current entry values. Values
// are captured on the UI thread; if either field is invalid (mid-typing) the
// schedule is skipped, so the last valid pair stays pending until the user
// fixes it.
func (a *App) scheduleDPI() {
	x, okX := dpiValue(a.dpiXEntry.Text)
	y, okY := dpiValue(a.dpiYEntry.Text)
	if !okX || !okY {
		return
	}
	a.dpiDeb.triggerWith(func() {
		a.mutate("SetDPI", map[string]any{"dpiX": x, "dpiY": y})
	})
}

// applyDPIImmediate commits both fields right away (Enter press): it cancels
// the pending debounce and applies when both values are valid, otherwise it
// surfaces the validation errors.
func (a *App) applyDPIImmediate() {
	a.dpiDeb.cancel()
	x, okX := dpiValue(a.dpiXEntry.Text)
	y, okY := dpiValue(a.dpiYEntry.Text)
	if !okX || !okY {
		a.dpiXEntry.Validate()
		a.dpiYEntry.Validate()
		return
	}
	a.mutate("SetDPI", map[string]any{"dpiX": x, "dpiY": y})
}

// dpiValue parses DPI entry text, reporting whether it is a valid sensor value.
func dpiValue(text string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || n < dpiMin || n > dpiMax || n%dpiStep != 0 {
		return 0, false
	}
	return n, true
}

func (a *App) currentRateOptions() []int {
	a.snapMu.Lock()
	s := a.snap
	a.snapMu.Unlock()
	if s.Live != nil && len(s.Live.RateSupported) > 0 {
		return s.Live.RateSupported
	}
	return defaultRates
}

// buildIllustration renders the device artwork with invisible tap hotspots
// over the clickable regions.
func (a *App) buildIllustration() fyne.CanvasObject {
	art := canvas.NewImageFromResource(mouseRes)
	art.FillMode = canvas.ImageFillContain
	art.Resize(fyne.NewSize(artW, artH))

	// frac maps viewBox coordinates (480x760) to display pixels.
	frac := func(x0, y0, x1, y1 float64) image.Rectangle {
		return image.Rectangle{
			Min: image.Pt(int(x0/480*artW), int(y0/760*artH)),
			Max: image.Pt(int(x1/480*artW), int(y1/760*artH)),
		}
	}
	zones := []struct {
		hint string
		r    image.Rectangle
		tap  func()
	}{
		// Rects measured on the 480x760 top-view photo: black button plate
		// y 14-345 split at the centre seam, wheel housing centred on it,
		// both side buttons as the left-edge nubs (front nub y 244-356 =
		// Forward, rear nub y 360-464 = Back, x 54-82 hugging the nubs),
		// palm centre for the sensor/DPI hotspot.
		{"Left click", frac(94, 20, 234, 342), func() { a.focusAnalog(0) }},
		{"Right click", frac(246, 20, 400, 342), func() { a.focusAnalog(1) }},
		{"Scroll wheel", frac(204, 86, 276, 230), func() { a.focusWheel() }},
		{"Forward button", frac(54, 244, 80, 356), func() { a.focusAssign(4) }},
		{"Back button", frac(54, 360, 82, 464), func() { a.focusAssign(3) }},
		{"Sensor / DPI", frac(140, 440, 340, 620), func() { a.focusDPI() }},
	}
	objs := []fyne.CanvasObject{art}
	rects := []image.Rectangle{{Max: image.Pt(int(artW), int(artH))}}
	for _, z := range zones {
		objs = append(objs, newHotspot(z.hint, z.tap))
		rects = append(rects, z.r)
	}
	c := container.New(&absLayout{rects}, objs...)
	c.Resize(fyne.NewSize(artW, artH))
	return c
}

// focus helpers invoked by the illustration hotspots.
func (a *App) focusAnalog(side int) {
	a.tabs.SelectIndex(3) // Gaming
	name := "LEFT CLICK"
	if side == 1 {
		name = "RIGHT CLICK"
	}
	if a.hapView == hapticsViewOnboard {
		a.anaHint.SetText("Onboard mode — actuation, rapid trigger and haptics are adjusted in Software mode (Dashboard mode selector); see the Gaming tab.")
	} else {
		a.anaHint.SetText("Adjusting " + name + " — actuation, rapid trigger and haptics below.")
	}
}

func (a *App) focusWheel() {
	a.tabs.SelectIndex(2) // Buttons
	a.assignHint.SetText("Scroll wheel — assign its click below. Wheel tilt is not exposed by this device's firmware.")
}

func (a *App) focusAssign(i int) {
	a.tabs.SelectIndex(2) // Buttons
	a.focusedAssign = i
	a.assignHint.SetText("Assigning " + physicalButtonName(i) + " — pick a new action below.")
	a.renderAssignRows()
}

func (a *App) focusDPI() {
	a.tabs.SelectIndex(0)
	a.dpiHint.SetText("Sensor zone — type the DPI values for X and Y, then press Enter.")
	a.dpiHint.Refresh()
}

// ---------------------------------------------------------------------------
// Snapshot → widgets
// ---------------------------------------------------------------------------

func (a *App) updateDashboard(s stateSnapshot) {
	a.updateBanner(s)

	// connection dot
	if s.Connected {
		a.connDot.FillColor = rgb(0x3DDC84)
	} else {
		a.connDot.FillColor = rgb(0xE5484D)
	}
	a.connDot.Refresh()

	// device identity
	if s.Device != nil {
		a.dName.SetText(s.Device.Name)
		a.dFw.SetText("fw " + s.Device.Firmware)
	} else {
		a.dName.SetText("Logitech G PRO X2 SUPERSTRIKE")
		a.dFw.SetText("—")
	}

	// battery
	if s.Battery != nil && s.Battery.Available {
		a.batt.set(s.Battery.Percent, s.Battery.Charging, true)
		a.dBattPct.SetText(fmt.Sprintf("%d%%", s.Battery.Percent))
		state := "on battery"
		if s.Battery.Charging {
			state = "charging"
		}
		a.dBattTxt.SetText(state)
		a.dBattTxt.Show()
	} else {
		a.batt.set(0, false, false)
		a.dBattPct.SetText("n/a")
		a.dBattTxt.SetText("no battery data")
	}

	// mode select (daemon mode: 1=onboard, 2=software)
	wantIdx := 0
	if s.Mode == 2 {
		wantIdx = 1
	}
	if a.modeSel.SelectedIndex() != wantIdx && !a.syncingActive() && !a.recentEdit() {
		a.withSync(func() { a.modeSel.SetSelectedIndex(wantIdx) })
	}

	// active profile tile
	profName := "—"
	for _, p := range s.Profiles {
		if p.Slot == s.ActiveSlot {
			profName = p.Name
			if profName == "" {
				profName = fmt.Sprintf("Slot %d", p.Slot)
			}
			break
		}
	}
	setText(a.profVal, profName)

	// DPI target: onboard → active profile; software → stored software config.
	var targetX, targetY, targetRate int
	found := false
	for _, p := range s.Profiles {
		if p.Slot == s.ActiveSlot {
			targetX, targetY, targetRate = p.DPIX, p.DPIY, p.RateHz
			found = true
			break
		}
	}
	if s.Mode == 2 || !found {
		targetX, targetY = s.Software.DPIX, s.Software.DPIY
		if s.Mode == 2 {
			targetRate = s.Software.RateHz
		}
	}
	if targetX > 0 && !a.recentEdit() && !a.syncingActive() {
		if txt := fmt.Sprintf("%d", targetX); a.dpiXEntry.Text != txt {
			a.withSync(func() { a.dpiXEntry.SetText(txt) })
		}
	}
	if targetY > 0 && !a.recentEdit() && !a.syncingActive() {
		if txt := fmt.Sprintf("%d", targetY); a.dpiYEntry.Text != txt {
			a.withSync(func() { a.dpiYEntry.SetText(txt) })
		}
	}
	setText(a.dpiXTile, fmt.Sprintf("%d", targetX))
	setText(a.dpiYTile, fmt.Sprintf("%d", targetY))

	if s.Mode == 2 {
		a.dpiHint.SetText("Software mode: applied live to the mouse and stored by StrikeHub.")
	} else {
		a.dpiHint.SetText("Onboard mode: edits write the active profile — they persist on the mouse.")
	}

	// polling rate select
	rates := a.currentRateOptions()
	opts := make([]string, len(rates))
	for i, r := range rates {
		opts[i] = fmt.Sprintf("%d Hz", r)
	}
	selStr := ""
	if targetRate > 0 {
		for i, r := range rates {
			if r == targetRate {
				selStr = opts[i]
				break
			}
		}
	}
	if len(a.rateSel.Options) != len(opts) {
		a.withSync(func() { a.rateSel.SetOptions(opts) })
	}
	if selStr != "" && a.rateSel.Selected != selStr && !a.recentEdit() && !a.syncingActive() {
		a.withSync(func() { a.rateSel.SetSelected(selStr) })
	}
	setText(a.rateTile, rateText(targetRate))
	var hint string
	if len(rates) > 0 {
		maxR := rates[len(rates)-1]
		if maxR < 8000 {
			hint = fmt.Sprintf("Currently limited to %d Hz — a USB-wired connection caps at 1000 Hz. Switch to the LIGHTSPEED receiver for up to 8000 Hz.", maxR)
		} else {
			hint = "Up to 8000 Hz on LIGHTSPEED wireless (a USB-wired connection caps at 1000 Hz)."
		}
	} else {
		hint = "Polling rate: up to 8000 Hz on wireless / 1000 Hz USB-wired."
	}
	a.rateHint.SetText(hint)
}

// rateText renders the polling-rate tile value.
func rateText(hz int) string {
	if hz <= 0 {
		return "—"
	}
	return fmt.Sprintf("%d", hz)
}
