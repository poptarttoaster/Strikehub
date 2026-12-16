package hidpp

import (
	"fmt"
	"time"
)

// Lift-off distance (LOD) for the PRO X 2 SUPERSTRIKE. The wire format was
// decoded from G HUB captures and probed against the live device (og.md):
// live control rides the extended DPI feature's set function (0x2202 fn6,
// [sensor, Xhi, Xlo, Yhi, Ylo, lod]) with lod 1 = Low, 2 = Medium, 3 =
// High; the setting is only available while the Gaming Surface is Auto or
// On; and the fn5 getter's LOD byte is documented stale, so a getter
// mismatch is never a write failure. Onboard profiles carry the same
// Low/Medium/High byte per DPI stage (profile.go WriteProfileLOD).

// LOD wire values (0x2202 fn6 byte 5 and the onboard record byte).
const (
	LODLow    = 1
	LODMedium = 2
	LODHigh   = 3
)

// LODName renders a lift-off-distance setting for display.
func LODName(lod int) string {
	switch lod {
	case LODLow:
		return "Low"
	case LODMedium:
		return "Medium"
	case LODHigh:
		return "High"
	default:
		return fmt.Sprintf("reserved(%d)", lod)
	}
}

// LODStatus reports whether sensor 0 exposes lift-off-distance control and
// the value the fn5 getter currently reports. The getter's LOD byte is
// documented stale (og.md: "The getter can still report stale state"), so a
// mismatch between this value and a requested LOD is never a write failure
// — the write's confirmation is the fn6 acknowledgement plus the DPI
// read-back (see SetLOD). A positive match is meaningful confirmation;
// capability absence (the sensor's LOD bit clear, or the classic-only DPI
// feature) is the "nothing to confirm" signal. Lookup failures propagate
// as-is (review M-transient-lookup-errors): a failed lookup says nothing
// about whether the capability exists.
func (d *Device) LODStatus() (capable bool, lod int, err error) {
	idx, ext, derr := d.dpiFeature()
	if derr != nil {
		return false, 0, derr
	}
	if !ext {
		return false, 0, nil // the classic feature carries no LOD byte
	}
	_, lodCap, cerr := d.sensorCaps(idx)
	if cerr != nil {
		return false, 0, cerr
	}
	p, err := d.Call(idx, 0x05, 0x00)
	if err != nil {
		return false, 0, err
	}
	if len(p) < 10 {
		return false, 0, ErrShortRead
	}
	return lodCap, int(p[9]), nil
}

// SetLOD sets sensor 0's lift-off distance (LODLow/Medium/High). The write
// is the same fn6 long request as SetDPI — [sensor, Xhi, Xlo, Yhi, Ylo, lod]
// — so the sensor's current DPI is read first and carried through unchanged:
// changing LOD never changes DPI (the DPI words are the write's confirmation
// read-back). The firmware silently drops writes whose LOD byte contradicts
// the sensor's capabilities, so a device without the LOD capability bit
// fails with ErrUnsupported before anything is written. The Gaming Surface
// gating (LOD only applies while the surface is Auto or On) is the caller's
// job: the daemon defers the write while the surface is Off.
func (d *Device) SetLOD(lod int) error {
	if lod < LODLow || lod > LODHigh {
		return fmt.Errorf("hidpp: LOD %d out of range (1 = Low, 2 = Medium, 3 = High)", lod)
	}
	idx, ext, err := d.dpiFeature()
	if err != nil {
		return err
	}
	if !ext {
		return fmt.Errorf("lift-off distance requires the extended DPI feature (0x2202): %w", ErrUnsupported)
	}
	_, lodCap, err := d.sensorCaps(idx)
	if err != nil {
		return err
	}
	if !lodCap {
		return fmt.Errorf("sensor does not expose lift-off-distance control: %w", ErrUnsupported)
	}
	// Carry the sensor's current DPI through the fn6 write: LOD changes must
	// not disturb it. A read failure here aborts before any write.
	x, y, hasY, err := d.CurrentDPIXY()
	if err != nil {
		return fmt.Errorf("read current DPI for the LOD write: %w", err)
	}
	yArg := 0
	if hasY {
		yArg = y
	}
	if _, err := d.Call(idx, 0x06, 0x00, byte(x>>8), byte(x&0xFF), byte(yArg>>8), byte(yArg&0xFF), byte(lod)); err != nil {
		return fmt.Errorf("LOD write rejected: %w", err)
	}
	// Confirmation: the LOD byte itself is stale in the getter, so the
	// acknowledged write is confirmed by the DPI words the same fn6
	// transaction carries — read back (bounded, like SetDPI) and retried
	// once on mismatch. Y is only compared where the sensor exposes it
	// (same gating as SetDPI). A read-back that fails after the ack is
	// treated as applied: the link may briefly resynchronise.
	time.Sleep(150 * time.Millisecond)
	var gotX, gotY int
	for attempt := 0; attempt < 2; attempt++ {
		p, err := d.Call(idx, 0x05, 0x00)
		if err != nil {
			return nil // acknowledged; readback unavailable — treat as applied
		}
		if len(p) < 7 {
			return ErrShortRead
		}
		gotX, gotY = be16(p[1:3]), be16(p[5:7])
		if gotX == x && (!hasY || gotY == yArg) {
			return nil
		}
	}
	return fmt.Errorf("LOD %d acknowledged but the DPI read-back of the same write did not confirm (device reports %d/%d)",
		lod, gotX, gotY)
}
