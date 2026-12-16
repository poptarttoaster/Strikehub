// Command baseline is a READ-ONLY diagnostic for the StrikeHub feature
// research: it reads current device state for Gaming Surface (0x8090),
// sensor/LOD capabilities (0x2202), battery (0x1004), BunnyHopping payload
// (0x80E0 fn0 only — never fn2), and dumps the active onboard profile sector
// around the candidate bhop offset 0x25. It performs no writes of any kind.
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
	best := -1 << 30
	for _, cand := range devs {
		up := strings.ToUpper(cand.Name)
		score := 0
		if strings.Contains(up, "SUPERSTRIKE") {
			score += 6
		}
		if strings.Contains(up, "RECEIVER") {
			score -= 4
		}
		if cand.Has(hidpp.FeatOnboardProfile) {
			score += 4
		}
		if score > best {
			best, d = score, cand
		}
	}
	if d == nil {
		fmt.Fprintln(os.Stderr, "no SUPERSTRIKE device found")
		os.Exit(1)
	}
	defer d.Close()
	fmt.Printf("device: %s at %s idx=0x%02x\n\n", d.Name, d.Path, d.Index)

	feat := func(id uint16, name string) (byte, bool) {
		f, err := d.FeatureIndex(id)
		if err != nil || f.Index == 0 {
			fmt.Printf("%s 0x%04X: ABSENT (%v)\n", name, id, err)
			return 0, false
		}
		return f.Index, true
	}

	// --- 0x8090 ModeStatus: gaming surface lives in status1 bits 1-2 ---
	if idx, ok := feat(0x8090, "ModeStatus"); ok {
		if resp, err := d.Call(idx, 0x00); err == nil && len(resp) >= 2 {
			s0, s1 := resp[0], resp[1]
			mode := []string{"Auto", "On", "Off", "unknown(3)"}[(s1>>1)&0b11]
			fmt.Printf("ModeStatus fn0 : status0=0x%02x status1=0x%02x -> gaming surface = %s (raw payload % x)\n", s0, s1, mode, resp)
		} else {
			fmt.Printf("ModeStatus fn0 : ERR %v\n", err)
		}
		if resp, err := d.Call(idx, 0x02); err == nil && len(resp) >= 2 {
			caps := uint16(resp[0])<<8 | uint16(resp[1])
			fmt.Printf("ModeStatus fn2 : caps=0x%04x hwSwitch=%v swSwitch=%v (raw % x)\n", caps, caps&1 != 0, caps&2 != 0, resp)
		} else {
			fmt.Printf("ModeStatus fn2 : ERR %v\n", err)
		}
	}

	// --- 0x2202 ExtendedDPI: sensor count, capabilities (LOD bit), params ---
	if idx, ok := feat(0x2202, "ExtDPI"); ok {
		if resp, err := d.Call(idx, 0x00); err == nil {
			count := resp[0]
			fmt.Printf("\nExtDPI fn0     : sensor count = %d\n", count)
			for s := 0; s < int(count) && s < 4; s++ {
				if r2, err := d.Call(idx, 0x01, byte(s)); err == nil && len(r2) >= 3 {
					caps := r2[2]
					fmt.Printf("  sensor %d fn1    : echoed=%d levels=%d caps=0x%02x (DPI_Y=%v LOD=%v CALIB=%v PROFILE=%v)\n",
						s, r2[0], r2[1], caps, caps&1 != 0, caps&2 != 0, caps&4 != 0, caps&8 != 0)
				} else {
					fmt.Printf("  sensor %d fn1    : ERR %v\n", s, err)
				}
				if r5, err := d.Call(idx, 0x05, byte(s)); err == nil && len(r5) >= 10 {
					dpiX := uint16(r5[1])<<8 | uint16(r5[2])
					defX := uint16(r5[3])<<8 | uint16(r5[4])
					dpiY := uint16(r5[5])<<8 | uint16(r5[6])
					defY := uint16(r5[7])<<8 | uint16(r5[8])
					fmt.Printf("  sensor %d fn5    : dpiX=%d defX=%d dpiY=%d defY=%d lod=%d (raw % x)\n",
						s, dpiX, defX, dpiY, defY, r5[9], r5)
				} else {
					fmt.Printf("  sensor %d fn5    : ERR %v\n", s, err)
				}
			}
		} else {
			fmt.Printf("ExtDPI fn0     : ERR %v\n", err)
		}
	}

	// --- 0x1004 UnifiedBattery: caps + info ---
	if idx, ok := feat(0x1004, "Battery"); ok {
		if resp, err := d.Call(idx, 0x00); err == nil && len(resp) >= 2 {
			fmt.Printf("\nBattery fn0     : levels=0x%02x byte1=0x%02x (rechargeable=%v percentageGauge=%v)\n",
				resp[0], resp[1], resp[1]&1 != 0, resp[1]&2 != 0)
		} else {
			fmt.Printf("Battery fn0     : ERR %v\n", err)
		}
		if resp, err := d.Call(idx, 0x01); err == nil && len(resp) >= 3 {
			fmt.Printf("Battery fn1     : pct=%d level=%d status=%d (raw % x)\n", resp[0], resp[1], resp[2], resp)
		} else {
			fmt.Printf("Battery fn1     : ERR %v\n", err)
		}
	}

	// --- 0x80E0 BunnyHopping: fn0 ONLY (fn2 is the setter — never call it) ---
	if idx, ok := feat(0x80E0, "BunnyHopping"); ok {
		if resp, err := d.Call(idx, 0x00); err == nil {
			fmt.Printf("\nBunnyHop fn0    : raw % x\n", resp)
		} else {
			fmt.Printf("BunnyHop fn0    : ERR %v\n", err)
		}
	}

	// --- Active profile sector: hexdump around candidate bhop offset 0x25 ---
	if sec, err := d.CurrentProfileSector(); err == nil {
		if raw, err := d.ReadSector(sec); err == nil {
			fmt.Printf("\nProfile sector %d (len %d), CRC: ", sec, len(raw))
			if err := hidpp.VerifySectorCRC(raw); err != nil {
				fmt.Printf("INVALID (%v)\n", err)
			} else {
				fmt.Println("valid")
			}
			lo, hi := 0x18, 0x38
			if len(raw) < hi {
				hi = len(raw)
			}
			for off := lo; off < hi; off += 8 {
				end := off + 8
				if end > hi {
					end = hi
				}
				fmt.Printf("  %04x:", off)
				for _, b := range raw[off:end] {
					fmt.Printf(" %02x", b)
				}
				mark := ""
				if off <= 0x25 && 0x25 < end {
					mark = "   <- 0x25 bhop candidate"
				}
				fmt.Println(mark)
			}
			fmt.Printf("  byte[0x25] = 0x%02x\n", raw[0x25])
		} else {
			fmt.Printf("Profile sector %d: read ERR %v\n", sec, err)
		}
	} else {
		fmt.Printf("CurrentProfileSector: ERR %v\n", err)
	}
}
