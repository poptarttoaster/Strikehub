// Command strikehub-probe is a READ-ONLY diagnostic tool for the Logitech G
// PRO X2 SUPERSTRIKE (046d:c54d receiver, device index 0x01).
//
// It never writes to the device. For well-understood features it uses the
// typed APIs in internal/hidpp (all reads). For features whose semantics are
// not yet documented it issues only fn0 (getInfo/caps) and fn2 (get) calls,
// following the HID++ convention that fn1 is "set" and fn2 is "get"; any
// INVALID_FUNCTION response simply tells us which functions exist.
//
// Purpose: map the unexplored feature surface (ModeStatus 0x8090, MouseTuning
// 0x2250, WheelStats 0x2251, BunnyHopping 0x80E0, ConfigurableDeviceProperties
// 0x1806, PowerModes 0x1830, ...) so StrikeHub can verify each G HUB feature
// against the hardware protocol before exposing it.
package main

import (
	"fmt"
	"os"
	"strings"

	"strikehub/internal/hidpp"
)

func main() {
	devs, perm, err := hidpp.Discover()
	if err != nil || len(devs) == 0 {
		fmt.Fprintln(os.Stderr, "discover error:", err, "(permDenied:", perm, ")")
		os.Exit(1)
	}
	d := pick(devs)
	if d == nil {
		fmt.Fprintln(os.Stderr, "no SUPERSTRIKE device found")
		os.Exit(1)
	}
	defer d.Close()

	ver, _ := d.Ping()
	name, _ := d.DeviceName()
	fmt.Printf("=== device %s idx 0x%02X  HID++ %s  hid-name=%q  marketing=%q ===\n",
		d.Path, d.Index, ver, d.Name, name)

	// --- mode / persistence state (the reconnection puzzle) ---
	if mode, err := d.OnboardMode(); err == nil {
		fmt.Printf("onboard mode   : 0x%02X (%s)\n", mode, hidpp.OnboardModeName(mode))
	} else {
		fmt.Printf("onboard mode   : ERR %v\n", err)
	}
	if sec, err := d.CurrentProfileSector(); err == nil {
		fmt.Printf("active profile : sector 0x%04X\n", sec)
	} else {
		fmt.Printf("active profile : ERR %v\n", err)
	}

	// --- known-good typed reads ---
	if b, err := d.Battery(); err == nil && b.Available {
		fmt.Printf("battery        : %d%% charging=%v (%s)\n", b.Percent, b.Charging, b.Source)
	}
	if dpi, err := d.DPI(); err == nil {
		fmt.Printf("dpi            : current=%d range=%d-%d step=%d\n", dpi.Current, dpi.Min, dpi.Max, dpi.Step)
	}
	if cur, sup, err := d.ReportRate(); err == nil {
		fmt.Printf("report rate    : current=%dHz supported=%v\n", cur, sup)
	}
	if caps, err := d.AnalogCaps(); err == nil {
		fmt.Printf("analog caps    : flags=0x%02X buttons=%d actMax=%d rtMax=%d hapMax=%d\n",
			caps.Flags, caps.Buttons, caps.MaxActuation, caps.MaxRapidTrigger, caps.MaxHaptics)
	}
	for _, b := range []int{0, 1} {
		if c, err := d.AnalogConfig(b); err == nil {
			fmt.Printf("analog btn %d   : actuation=%d rapidTrigger=%d haptics=%d rtFlag=0x%02X\n",
				b, c.Actuation, c.RapidTrigger, c.Haptics, c.RtFlag())
		} else {
			fmt.Printf("analog btn %d   : ERR %v\n", b, err)
		}
	}

	// --- unexplored features: fn0 / fn2 only (read-only by convention) ---
	type target struct {
		id   uint16
		name string
	}
	targets := []target{
		{0x0003, "DeviceFwInfo"},
		{0x1D4B, "WirelessDeviceStatus"},
		{0x0020, "ConfigChange"},
		{0x8090, "ModeStatus"},
		{0x2250, "MouseTuning"},
		{0x2251, "WheelStats"},
		{0x80E0, "BunnyHopping"},
		{0x1806, "ConfigurableDeviceProperties"},
		{0x1830, "PowerModes"},
		{0x8110, "MouseButtonSpy"},
		{0x1B0C, "AnalogButtons"},
	}
	for _, t := range targets {
		f, err := d.FeatureIndex(t.id)
		if err != nil || f.Index == 0 {
			fmt.Printf("\n--- %04X %-28s : ABSENT (%v)\n", t.id, t.name, err)
			continue
		}
		fmt.Printf("\n--- %04X %-28s idx=0x%02X obsolete=%v hidden=%v eng=%v\n",
			t.id, t.name, f.Index, f.Obsolete, f.Hidden, f.Engineering)
		probeFn(d, f.Index, 0x00, nil)
		probeFn(d, f.Index, 0x02, []byte{0x00})
		probeFn(d, f.Index, 0x02, []byte{0x01})
		if t.id == 0x2250 || t.id == 0x80E0 || t.id == 0x2251 {
			probeFn(d, f.Index, 0x02, []byte{0x02})
			probeFn(d, f.Index, 0x02, []byte{0x03})
		}
	}
}

func probeFn(d *hidpp.Device, idx, fn byte, params []byte) {
	resp, err := d.Call(idx, fn, params...)
	if err != nil {
		fmt.Printf("  fn%02X(%s): ERR %v\n", fn, paramStr(params), err)
		return
	}
	fmt.Printf("  fn%02X(%s): % X\n", fn, paramStr(params), resp)
}

func paramStr(p []byte) string {
	if len(p) == 0 {
		return ""
	}
	parts := make([]string, len(p))
	for i, b := range p {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, " ")
}

// pick selects the configurable Superstrike among discovered Logitech devices,
// preferring the matching name and avoiding the bare receiver.
func pick(devs []*hidpp.Device) *hidpp.Device {
	var bestDev *hidpp.Device
	best := -1 << 30
	for _, d := range devs {
		up := strings.ToUpper(d.Name)
		score := 0
		if strings.Contains(up, "SUPERSTRIKE") {
			score += 6
		}
		if strings.Contains(up, "RECEIVER") {
			score -= 4
		}
		if d.Has(hidpp.FeatOnboardProfile) {
			score += 4
		}
		if score > best {
			best, bestDev = score, d
		}
	}
	return bestDev
}