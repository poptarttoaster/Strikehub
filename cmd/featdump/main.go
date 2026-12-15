// Command featdump is a READ-ONLY diagnostic: it enumerates the full HID++
// feature table of the Logitech G PRO X2 SUPERSTRIKE and probes the
// rate/DPI/memory features with getter functions only (never setters), so it
// can safely run next to a live session.
//
// Usage: go run ./cmd/featdump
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
	var d *hidpp.Device
	for _, cand := range devs {
		if f, err := cand.FeatureIndex(0x1B0C); err == nil && f.Index != 0 {
			d = cand
			break
		}
	}
	if d == nil {
		for _, cand := range devs {
			if strings.Contains(strings.ToUpper(cand.Name), "SUPERSTRIKE") {
				d = cand
				break
			}
		}
	}
	if d == nil {
		fmt.Fprintln(os.Stderr, "no SUPERSTRIKE device found")
		os.Exit(1)
	}
	defer d.Close()

	ver, _ := d.Ping()
	fmt.Printf("=== %s idx=0x%02X  HID++ %s  name=%q ===\n", d.Path, d.Index, ver, d.Name)

	feats, err := d.EnumerateFeatures()
	if err != nil {
		fmt.Fprintln(os.Stderr, "enumerate:", err)
		os.Exit(1)
	}
	fmt.Printf("--- %d features ---\n", len(feats))
	for _, f := range feats {
		fmt.Printf("%04X idx=0x%02X obs=%v hid=%v eng=%v %s\n",
			f.ID, f.Index, f.Obsolete, f.Hidden, f.Engineering, hidpp.FeatureName(f.ID))
	}

	// Rate features: getters only (0x8060: fn0 list, fn1 get; 0x8061: fn1 list, fn2 get).
	for _, id := range []uint16{0x8060, 0x8061} {
		f, err := d.FeatureIndex(id)
		if err != nil || f.Index == 0 {
			fmt.Printf("--- %04X : ABSENT (%v)\n", id, err)
			continue
		}
		fmt.Printf("--- %04X idx=0x%02X ---\n", id, f.Index)
		call(d, f.Index, 0x00)
		call(d, f.Index, 0x01)
		call(d, f.Index, 0x02)
	}

	// Wireless link status: getters only (does the device know wired vs LIGHTSPEED?).
	if f, err := d.FeatureIndex(0x1D4B); err == nil && f.Index != 0 {
		fmt.Printf("--- 1D4B WirelessDeviceStatus idx=0x%02X ---\n", f.Index)
		call(d, f.Index, 0x00)
		call(d, f.Index, 0x01)
		call(d, f.Index, 0x02)
	}

	// DPI: typed getter only.
	if di, err := d.DPI(); err == nil {
		fmt.Printf("--- DPI: current=%d min=%d max=%d step=%d default=%d\n",
			di.Current, di.Min, di.Max, di.Step, di.Default)
	} else {
		fmt.Println("--- DPI: ERR", err)
	}

	// Onboard memory model (getter).
	if pi, err := d.ProfileInfo(); err == nil {
		fmt.Printf("--- ProfileInfo: size=%d count=%d buttons=%d\n",
			pi.SectorSize, pi.Count, pi.Buttons)
	} else {
		fmt.Println("--- ProfileInfo: ERR", err)
	}
	if sec, err := d.CurrentProfileSector(); err == nil {
		fmt.Printf("--- current sector: 0x%04X\n", sec)
	}
}

func call(d *hidpp.Device, idx, fn byte) {
	resp, err := d.Call(idx, fn)
	if err != nil {
		fmt.Printf("  fn%02X: ERR %v\n", fn, err)
		return
	}
	fmt.Printf("  fn%02X: % X\n", fn, resp)
}
