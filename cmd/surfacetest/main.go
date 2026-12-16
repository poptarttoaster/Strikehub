// Command surfacetest is an interactive test harness for the feature
// research on a live PRO X 2 SUPERSTRIKE. It exercises the two write
// paths under test, one subcommand at a time:
//
//	restore        host bunny hop OFF (0x80E0 fn2 [0x00]) — clears any
//	             residue left by earlier probes that sent fn2 params.
//	surface      0x8090 round trip: read status, write Off, read back,
//	             write On (the mouse's original state), read back.
//	             Stops and reports on the first failure; never forces.
//	bhop <ms>    host bunny hop interval, 100..1000 in steps of 10
//	             (0x80E0 fn2, byte = ms/10). No getter exists, so this
//	             is only verifiable behaviorally.
//	bhop off     host bunny hop off (fn2 [0x00]).
//
// Usage: go run ./cmd/surfacetest <subcommand> [args]
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"strikehub/internal/hidpp"
)

const (
	featModeStatus = 0x8090
	featBunnyHop   = 0x80E0

	// gamingSurface lives in status1 bits 1-2 (OpenMouse MODE_STATUS).
	surfaceMask  = byte(0b110)
	surfaceShift = 1
)

func surfaceName(v byte) string {
	switch (v >> surfaceShift) & 0b11 {
	case 0:
		return "Auto"
	case 1:
		return "On"
	case 2:
		return "Off"
	default:
		return fmt.Sprintf("reserved(0b%02b)", (v>>surfaceShift)&0b11)
	}
}

func open() *hidpp.Device {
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
	fmt.Printf("device: %s at %s idx=0x%02x\n\n", d.Name, d.Path, d.Index)
	return d
}

func featureIdx(d *hidpp.Device, id uint16) (byte, error) {
	f, err := d.FeatureIndex(id)
	if err != nil {
		return 0, err
	}
	if f.Index == 0 {
		return 0, fmt.Errorf("feature 0x%04X absent on this device", id)
	}
	return f.Index, nil
}

// readSurface returns status1 from 0x8090 fn0.
func readSurface(d *hidpp.Device) (byte, error) {
	idx, err := featureIdx(d, featModeStatus)
	if err != nil {
		return 0, err
	}
	resp, err := d.Call(idx, 0x00)
	if err != nil {
		return 0, err
	}
	if len(resp) < 2 {
		return 0, hidpp.ErrShortRead
	}
	return resp[1], nil
}

// writeSurface does OpenMouse's read-modify-write: carry every bit of the
// current status1 through, change only bits 1-2, then read back and verify.
func writeSurface(d *hidpp.Device, mode string) error {
	idx, err := featureIdx(d, featModeStatus)
	if err != nil {
		return err
	}
	var v byte
	switch mode {
	case "Auto":
		v = 0
	case "On":
		v = 1
	case "Off":
		v = 2
	default:
		return fmt.Errorf("unknown mode %q", mode)
	}
	cur, err := readSurface(d)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	value := (cur & ^surfaceMask) | (v << surfaceShift & surfaceMask)
	fmt.Printf("  current status1=0x%02x (%s) -> want %s; sending fn1 [00 %02x 00 06]\n",
		cur, surfaceName(cur), mode, value)
	if value == cur {
		fmt.Printf("  already %s — no write needed\n", mode)
		return nil
	}
	if _, err := d.Call(idx, 0x01, 0x00, value, 0x00, 0x06); err != nil {
		return fmt.Errorf("fn1 write rejected: %w", err)
	}
	back, err := readSurface(d)
	if err != nil {
		return fmt.Errorf("read-back failed: %w", err)
	}
	if (back & surfaceMask) != (value & surfaceMask) {
		return fmt.Errorf("read-back mismatch: wrote 0x%02x, device reports 0x%02x (%s)",
			value, back, surfaceName(back))
	}
	fmt.Printf("  PASS: read-back status1=0x%02x -> %s\n", back, surfaceName(back))
	return nil
}

// bhopWrite sends 0x80E0 fn2 with ms/10. Off is byte 0x00.
func bhopWrite(d *hidpp.Device, ms int) error {
	idx, err := featureIdx(d, featBunnyHop)
	if err != nil {
		return err
	}
	var b byte
	if ms != 0 {
		if ms < 100 || ms > 1000 || ms%10 != 0 {
			return fmt.Errorf("invalid %d ms (valid: 100..1000, step 10)", ms)
		}
		b = byte(ms / 10)
	}
	if _, err := d.Call(idx, 0x02, b); err != nil {
		return fmt.Errorf("fn2 write rejected: %w", err)
	}
	fmt.Printf("  sent fn2 [0x%02x] (%s) — no getter exists; verify behaviorally\n",
		b, map[bool]string{true: fmt.Sprintf("%d ms", ms), false: "OFF"}[ms != 0])
	return nil
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: surfacetest <restore|surface|bhop> [args]")
		os.Exit(2)
	}
	d := open()
	defer d.Close()

	switch os.Args[1] {
	case "restore":
		fmt.Println("restore: host bunny hop OFF")
		if err := bhopWrite(d, 0); err != nil {
			fmt.Println("FAIL:", err)
			os.Exit(1)
		}
		fmt.Println("done")

	case "surface":
		cur, err := readSurface(d)
		if err != nil {
			fmt.Println("FAIL read:", err)
			os.Exit(1)
		}
		fmt.Printf("current: status1=0x%02x -> surface=%s\n", cur, surfaceName(cur))
		fmt.Println("step 1: write Off")
		if err := writeSurface(d, "Off"); err != nil {
			fmt.Println("FAIL:", err)
			fmt.Println("stopping — not forcing; device left in the state shown above")
			os.Exit(1)
		}
		fmt.Println("step 2: restore On (original state)")
		if err := writeSurface(d, "On"); err != nil {
			fmt.Println("FAIL:", err)
			fmt.Println("NOTE: surface may be left OFF — re-run 'surface' or set manually")
			os.Exit(1)
		}
		fmt.Println("surface round-trip complete: Off accepted and reverted to On")

	case "bhop":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: surfacetest bhop <100..1000|off>")
			os.Exit(2)
		}
		arg := os.Args[2]
		ms := 0
		if strings.ToLower(arg) != "off" {
			n, err := strconv.Atoi(arg)
			if err != nil {
				fmt.Fprintln(os.Stderr, "invalid ms:", arg)
				os.Exit(2)
			}
			ms = n
		}
		if err := bhopWrite(d, ms); err != nil {
			fmt.Println("FAIL:", err)
			os.Exit(1)
		}

	default:
		fmt.Fprintln(os.Stderr, "unknown subcommand:", os.Args[1])
		os.Exit(2)
	}
}
