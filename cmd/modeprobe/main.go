// Command modeprobe is a READ-ONLY diagnostic for the StrikeHub feature
// research: it reports the device's current onboard/host mode, the raw
// onboard-profile getInfo bytes (including the profile format id that gates
// the 0x25 bhop offset), the raw getFeatureID bytes for 0x8090/0x80E0
// (version-byte check), and re-reads the 0x8090 mode status and 0x80E0 fn0.
// It performs no writes of any kind.
//
// Usage: go run ./cmd/modeprobe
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

	// --- 0x8100: current mode + raw getInfo (profile format id) ---
	if f, err := d.FeatureIndex(hidpp.FeatOnboardProfile); err == nil && f.Index != 0 {
		if resp, err := d.Call(f.Index, 0x02); err == nil && len(resp) >= 1 {
			name := "unknown"
			switch resp[0] {
			case 0x01:
				name = "Onboard (hardware profiles)"
			case 0x02:
				name = "Host/Software"
			}
			fmt.Printf("0x8100 fn2 getMode : 0x%02x = %s (raw % x)\n", resp[0], name, resp)
		} else {
			fmt.Printf("0x8100 fn2 getMode : ERR %v\n", err)
		}
		if resp, err := d.Call(f.Index, 0x00); err == nil {
			fmt.Printf("0x8100 fn0 getInfo : raw (%d bytes): % x\n", len(resp), resp)
			if len(resp) >= 9 {
				fmt.Printf("  memoryModel=0x%02x profileFmt=%d(0x%02x) macro=0x%02x count=%d oob=0x%02x buttons=%d size=0x%02x%02x(%d) shift=0x%02x\n",
					resp[0], resp[1], resp[1], resp[2], resp[3], resp[4], resp[5],
					resp[6], resp[7], uint16(resp[7])<<8|uint16(resp[8]), resp[8])
				if resp[1] >= 7 {
					fmt.Printf("  => profile format >= 7: OpenMouse places onboard bhop byte at 0x25\n")
				} else {
					fmt.Printf("  => profile format < 7: OpenMouse places NO onboard bhop byte\n")
				}
			}
		} else {
			fmt.Printf("0x8100 fn0 getInfo : ERR %v\n", err)
		}
	} else {
		fmt.Printf("0x8100 OnboardProfiles: absent (%v)\n", err)
	}

	// --- raw getFeatureID bytes (version-byte check) via IFeatureSet 0x0001 fn1 ---
	if fs, err := d.FeatureIndex(hidpp.FeatIFeatureSet); err == nil && fs.Index != 0 {
		for _, i := range []byte{0x0A, 0x0B} { // 0x8090 ModeStatus, 0x80E0 BunnyHopping
			if resp, err := d.Call(fs.Index, 0x01, i); err == nil {
				fmt.Printf("getFeatureID(0x%02x) : raw (%d bytes): % x\n", i, len(resp), resp)
			} else {
				fmt.Printf("getFeatureID(0x%02x) : ERR %v\n", i, err)
			}
		}
	}

	// --- re-read 0x8090 status + 0x80E0 fn0 (read-only) ---
	if f, err := d.FeatureIndex(0x8090); err == nil && f.Index != 0 {
		if resp, err := d.Call(f.Index, 0x00); err == nil && len(resp) >= 2 {
			s1 := resp[1]
			modes := []string{"Auto", "On", "Off", "unknown(3)"}
			fmt.Printf("0x8090 fn0         : status0=0x%02x status1=0x%02x -> surface=%s lightforceBit0=%d\n",
				resp[0], s1, modes[(s1>>1)&0b11], s1&1)
		} else {
			fmt.Printf("0x8090 fn0         : ERR %v\n", err)
		}
	}
	if f, err := d.FeatureIndex(0x80E0); err == nil && f.Index != 0 {
		if resp, err := d.Call(f.Index, 0x00); err == nil {
			fmt.Printf("0x80E0 fn0         : raw % x\n", resp)
		} else {
			fmt.Printf("0x80E0 fn0         : ERR %v\n", err)
		}
	}
}
