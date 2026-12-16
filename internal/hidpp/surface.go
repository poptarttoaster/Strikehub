package hidpp

import "fmt"

// Gaming Surface (ModeStatus 0x8090) and host Bunny Hop (0x80E0) for the PRO
// X 2 SUPERSTRIKE. Both wire formats were decoded from open sources (OpenMouse
// hidpp drivers, linux-superstrike REVERSE_ENGINEERING.md, SignalRGB G HUB
// captures) and verified against the live device on 2026-12-16:
//
//   - 0x8090 ModeStatus v3, fn0 get → [version, status1, …]; the gaming
//     surface lives in status1 bits 1-2 (0 = Auto, 1 = On, 2 = Off).
//     fn1 set → [0x00, status1, 0x00, 0x06]: a full status1 write whose mask
//     byte selects bits 1-2, so the write must carry every other bit of the
//     current status1 through (read-modify-write). Hardware-confirmed: On→Off
//     and Off→On round trips with correct read-back.
//   - 0x80E0 BunnyHopping, fn2 set → [ms/10]: 0 = off, otherwise 100..1000 ms
//     in steps of 10 (the wire byte is milliseconds ÷ 10). fn0 has no getter
//     (it reads zeros), so the setting is only verifiable behaviorally: a
//     1000 ms window was confirmed to drop the first isolated wheel tick (the
//     scroll-wheel-filter signature from the RE doc), and 0 restored normal
//     ticks. The setting is volatile — StrikeHub re-applies it on connect.
//
// Feature IDs are declared here rather than in features.go, which is a
// verbatim copy of the upstream linux-superstrike file.

const (
	FeatModeStatus = 0x8090
	FeatBunnyHop   = 0x80E0
)

// Gaming-surface modes (ModeStatus status1 bits 1-2).
const (
	SurfaceAuto = 0
	SurfaceOn   = 1
	SurfaceOff  = 2
)

const (
	surfaceMask  = byte(0b110)
	surfaceShift = 1
)

// Bunny-hop window limits in milliseconds. The wire byte is ms/10, so values
// outside 100..1000 or not a multiple of 10 cannot be encoded.
const (
	BunnyHopMinMs  = 100
	BunnyHopMaxMs  = 1000
	BunnyHopStepMs = 10
)

// SurfaceName renders a gaming-surface mode for display.
func SurfaceName(mode int) string {
	switch mode {
	case SurfaceAuto:
		return "Auto"
	case SurfaceOn:
		return "On"
	case SurfaceOff:
		return "Off"
	default:
		return fmt.Sprintf("reserved(%d)", mode)
	}
}

// modeStatusIndex resolves the ModeStatus (0x8090) feature index. A lookup
// failure is transient, not absence (review M-transient-lookup-errors); only
// a successful lookup reporting index 0 wraps ErrUnsupported.
func (d *Device) modeStatusIndex() (byte, error) {
	f, err := d.FeatureIndex(FeatModeStatus)
	if err != nil {
		return 0, err
	}
	if f.Index == 0 {
		return 0, fmt.Errorf("ModeStatus (0x8090) unavailable: %w", ErrUnsupported)
	}
	return f.Index, nil
}

// bunnyHopIndex resolves the BunnyHopping (0x80E0) feature index (see
// modeStatusIndex for the transient-vs-absent discipline).
func (d *Device) bunnyHopIndex() (byte, error) {
	f, err := d.FeatureIndex(FeatBunnyHop)
	if err != nil {
		return 0, err
	}
	if f.Index == 0 {
		return 0, fmt.Errorf("BunnyHopping (0x80E0) unavailable: %w", ErrUnsupported)
	}
	return f.Index, nil
}

// readSurfaceStatus1 reads ModeStatus fn0 and returns status1 (byte 1 of the
// response; byte 0 is the feature version).
func (d *Device) readSurfaceStatus1(idx byte) (byte, error) {
	r, err := d.Call(idx, 0x00)
	if err != nil {
		return 0, err
	}
	if len(r) < 2 {
		return 0, ErrShortRead
	}
	return r[1], nil
}

// GamingSurface returns the current gaming-surface mode: bits 1-2 of the
// ModeStatus status1 byte (0 = Auto, 1 = On, 2 = Off).
func (d *Device) GamingSurface() (int, error) {
	idx, err := d.modeStatusIndex()
	if err != nil {
		return 0, err
	}
	s1, err := d.readSurfaceStatus1(idx)
	if err != nil {
		return 0, err
	}
	return int((s1 >> surfaceShift) & 0b11), nil
}

// SetGamingSurface switches the gaming-surface mode (SurfaceAuto/On/Off).
// The fn1 write replaces the whole status1 byte, so every bit of the current
// value is carried through and only bits 1-2 change (read-modify-write —
// OpenMouse's buildModeStatusWriteMany does the same). A write is skipped
// when the device already reports the requested mode, so re-applying on
// reconnect never churns the feature. The write is verified by read-back.
func (d *Device) SetGamingSurface(mode int) error {
	if mode < SurfaceAuto || mode > SurfaceOff {
		return fmt.Errorf("hidpp: gaming surface mode %d out of range 0..2", mode)
	}
	idx, err := d.modeStatusIndex()
	if err != nil {
		return err
	}
	cur, err := d.readSurfaceStatus1(idx)
	if err != nil {
		return fmt.Errorf("read status: %w", err)
	}
	value := (cur & ^surfaceMask) | (byte(mode) << surfaceShift & surfaceMask)
	if value == cur {
		return nil // already in the requested mode
	}
	if _, err := d.Call(idx, 0x01, 0x00, value, 0x00, 0x06); err != nil {
		return fmt.Errorf("write rejected: %w", err)
	}
	back, err := d.readSurfaceStatus1(idx)
	if err != nil {
		return fmt.Errorf("read-back failed: %w", err)
	}
	if (back & surfaceMask) != (value & surfaceMask) {
		return fmt.Errorf("read-back mismatch: wrote 0x%02x, device reports 0x%02x", value, back)
	}
	return nil
}

// SetHostBunnyHopMs sets the host bunny-hop (scroll-wheel filter) window:
// 0 = off, otherwise 100..1000 ms in steps of 10 (the wire byte is ms/10).
// With a window set, the mouse drops the first wheel tick of each burst —
// verified behaviorally on the live device. There is no getter, so the
// setter's acknowledgement is the only confirmation; the setting is volatile
// and callers should re-apply it on reconnect.
func (d *Device) SetHostBunnyHopMs(ms int) error {
	var b byte
	if ms != 0 {
		if ms < BunnyHopMinMs || ms > BunnyHopMaxMs || ms%BunnyHopStepMs != 0 {
			return fmt.Errorf("hidpp: bunny hop %d ms out of range %d..%d in steps of %d (0 = off)",
				ms, BunnyHopMinMs, BunnyHopMaxMs, BunnyHopStepMs)
		}
		b = byte(ms / BunnyHopStepMs)
	}
	idx, err := d.bunnyHopIndex()
	if err != nil {
		return err
	}
	if _, err := d.Call(idx, 0x02, b); err != nil {
		return fmt.Errorf("bunny hop write rejected: %w", err)
	}
	return nil
}
