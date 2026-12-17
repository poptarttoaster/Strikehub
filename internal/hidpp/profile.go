// This file is derived from an extended version of linux-superstrike
// (https://github.com/k4z-1337/linux-superstrike), Copyright (c) 2026 mclol0,
// MIT License - see the repository LICENSE and README credits.

package hidpp

import (
	"bytes"
	"fmt"
	"strings"
	"time"
)

// MaxDPI is a practical upper bound for this sensor; values above it in a
// profile slot mean the DPI stage is disabled.
const MaxDPI = 44000

// Onboard profile editing. On the Superstrike the live DPI/report-rate setters
// (0x2202 / 0x8061) are no-ops — the device runs entirely from its onboard
// profile sector. To actually change (and persist) DPI and report rate we read
// the active profile sector, patch the relevant bytes in place, recompute the
// trailing CRC-16 and write the sector back. Patching in place (rather than
// re-serialising) preserves every byte we don't understand.
//
// Memory protocol (feature 0x8100):
//
//	fn0 getInfo (0x00) -> memory, profile, macro, count, oob, buttons, sectors, size(BE16), shift
//	fn5 read   (0x50) : [secHi, secLo, offHi, offLo] -> 16 data bytes
//	fn6 begin  (0x60) : [secHi, secLo, 0,0, lenHi, lenLo]
//	fn7 write  (0x70) : 16 data bytes
//	fn8 commit (0x80)
//
// Profile sector layout (little-endian DPI words):
//
//	[0]      report rate
//	[1]      active resolution (DPI stage) index
//	[2]      shift resolution index
//	[3..12]  five DPI stages, uint16 LE each
//	[13..15] red, green, blue
//	[size-2..] CRC-16/CCITT

var crc16Table [256]uint16

func init() {
	for i := 0; i < 256; i++ {
		c := uint16(i) << 8
		for j := 0; j < 8; j++ {
			if c&0x8000 != 0 {
				c = (c << 1) ^ 0x1021
			} else {
				c <<= 1
			}
		}
		crc16Table[i] = c
	}
}

// crc16 is CRC-16/CCITT-FALSE (init 0xFFFF), matching the device's checksum.
func crc16(data []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, b := range data {
		crc = (crc << 8) ^ crc16Table[byte(crc>>8)^b]
	}
	return crc
}

// ProfileInfo summarises the onboard-profile memory model.
type ProfileInfo struct {
	SectorSize int
	Count      int
	Buttons    int
}

// Profile is the decoded, editable view of one profile sector.
//
// This mouse stores separate X and Y DPI for the active resolution. raw[1] is
// the resolution index, and it points at the X slot of the five uint16 DPI
// words (raw[3..12]); Y is the next word. The other slots hold disabled /
// placeholder resolutions (0xEE00, 0x2000, …), so we expose only the live X/Y.
type Profile struct {
	Index      int    // 1-based slot number
	Sector     int    // memory sector holding this profile
	Enabled    bool   // whether the slot is enabled in the control sector
	Name       string // UTF-16LE profile name
	Raw          []byte // the full sector, including CRC — patch this then write
	ReportRate   byte   // raw byte 0 (power-of-two rate code)
	ReportRateHz int    // decoded polling rate in Hz
	ResIndex     int    // raw[1]: resolution index
	DPIX       int    // active resolution X DPI
	DPIY       int    // active resolution Y DPI
	DPI        [5]int // raw resolution words (diagnostic)
	Red        byte
	Green      byte
	Blue       byte
	Buttons    [16]ButtonAction // decoded button slots (bytes 32..95)
}

// The active resolution's X and Y DPI are stored in the last two of the five
// DPI words — X at slot 3 (sector bytes 9..10), Y at slot 4 (bytes 11..12).
// (raw[1] is a resolution index that does NOT line up with these slots, so we
// address them directly.)
const (
	dpiXSlot = 3
	dpiYSlot = 4
)

// ReportRates lists the polling rates this scheme supports, high to low.
var ReportRates = []int{8000, 4000, 2000, 1000, 500, 250, 125}

// hzForRateByte decodes the profile rate byte: Hz = 125 << byte
// (byte 0=125Hz, 1=250, 2=500, 3=1000, 4=2000, 5=4000, 6=8000). Verified by
// measuring the actual report rate after writing each byte.
func hzForRateByte(b byte) int {
	if b > 9 {
		return 0
	}
	return 125 << b
}

// rateByteForHz encodes a polling rate (Hz) to its profile byte, if supported.
func rateByteForHz(hz int) (byte, bool) {
	for v := byte(0); v <= 9; v++ {
		if 125<<v == hz {
			return v, true
		}
	}
	return 0, false
}

// decodeProfile parses a sector into a Profile (without Index/Enabled, which
// come from the control sector).
func DecodeProfile(sector int, raw []byte) Profile {
	p := Profile{Sector: sector, Raw: raw, ReportRate: raw[0], ReportRateHz: hzForRateByte(raw[0]), ResIndex: int(raw[1])}
	for i := 0; i < 5; i++ {
		p.DPI[i] = int(raw[3+i*2]) | int(raw[4+i*2])<<8 // little-endian
	}
	p.DPIX, p.DPIY = p.DPI[dpiXSlot], p.DPI[dpiYSlot]
	p.Red, p.Green, p.Blue = raw[13], raw[14], raw[15]
	for i := 0; i < 16; i++ {
		off := profileButtonsOffset + i*4
		if off+4 <= len(raw) {
			p.Buttons[i] = decodeButton(raw[off : off+4])
		}
	}
	p.Name = decodeProfileName(raw)
	return p
}

// decodeProfileName reads the UTF-16LE name at bytes 160..208.
func decodeProfileName(raw []byte) string {
	if len(raw) < 208 {
		return ""
	}
	var sb strings.Builder
	for i := 160; i+1 < 208; i += 2 {
		c := uint16(raw[i]) | uint16(raw[i+1])<<8
		if c == 0x0000 || c == 0xFFFF {
			break
		}
		sb.WriteRune(rune(c))
	}
	return strings.TrimSpace(sb.String())
}

// ProfileInfo reads the onboard-profile memory model (sector size etc.).
func (d *Device) ProfileInfo() (ProfileInfo, error) {
	idx, err := d.onboardIndex()
	if err != nil {
		return ProfileInfo{}, err
	}
	p, err := d.Call(idx, 0x00)
	if err != nil {
		return ProfileInfo{}, err
	}
	if len(p) < 10 {
		return ProfileInfo{}, ErrShortRead
	}
	if p[0] != 0x01 {
		return ProfileInfo{}, fmt.Errorf("unsupported onboard memory model 0x%02x", p[0])
	}
	return ProfileInfo{
		SectorSize: int(p[7])<<8 | int(p[8]),
		Count:      int(p[3]),
		Buttons:    int(p[5]),
	}, nil
}

// profileHeaders reads the control sector and returns each profile's data
// sector and enabled flag. Falls back from RAM (page 0) to ROM (page 1) when
// the RAM control page is blank.
func (d *Device) profileHeaders(idx byte, count int) ([]struct {
	Sector  int
	Enabled bool
}, error) {
	if count < 1 || count > 8 {
		count = 5 // guard against a transient bad ProfileInfo read
	}
	page := byte(0x00)
	first, err := d.Call(idx, 0x05, 0x00, 0x00, 0x00, 0x00)
	if err != nil {
		return nil, err
	}
	if len(first) >= 4 && (allEq(first[:4], 0x00) || allEq(first[:4], 0xFF)) {
		page = 0x01
	}

	var raw []byte
	for off := 0; off < 64; off += 16 {
		chunk, err := d.Call(idx, 0x05, page, 0x00, byte(off>>8), byte(off&0xFF))
		if err != nil {
			break
		}
		raw = append(raw, chunk...)
	}

	var out []struct {
		Sector  int
		Enabled bool
	}
	for i := 0; i+2 < len(raw) && len(out) < count; i += 4 {
		if raw[i] == 0xFF && raw[i+1] == 0xFF {
			break
		}
		sector := int(raw[i])<<8 | int(raw[i+1])
		// On this device profile sectors are 1..count; anything else means we've
		// walked into garbage from a partial read — stop.
		if sector < 1 || sector > count {
			break
		}
		out = append(out, struct {
			Sector  int
			Enabled bool
		}{Sector: sector, Enabled: raw[i+2] == 0x01})
	}
	return out, nil
}

// readSectorChecked reads a sector and verifies its trailing CRC-16, retrying a
// few times — so a transient partial/garbage read is rejected rather than
// decoded into bogus values.
func (d *Device) readSectorChecked(idx byte, sector, size int) ([]byte, error) {
	var raw []byte
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		raw, err = d.readSector(idx, sector, size)
		if err == nil && len(raw) == size && size >= 2 {
			stored := uint16(raw[size-2])<<8 | uint16(raw[size-1])
			if crc16(raw[:size-2]) == stored {
				return raw, nil
			}
			err = fmt.Errorf("sector 0x%04X CRC mismatch (bad read)", sector)
		}
	}
	return nil, err
}

// readSectorEditable reads a sector for editing and reports whether the
// sector carries the factory-ROM 0xFFFF tail instead of a computed CRC.
// With tolerateFactory set, a 0xFFFF tail is accepted rather than treated
// as corruption (og.md: a factory sector "must not be rejected solely for
// that reason"); any other CRC mismatch is corruption and is refused. The
// flag tells callers the fallback was used so they can annotate the exact
// missing evidence when a later gate fails.
func (d *Device) readSectorEditable(idx byte, sector, size int, tolerateFactory bool) ([]byte, bool, error) {
	raw, err := d.readSectorChecked(idx, sector, size)
	if err == nil {
		return raw, false, nil
	}
	if !tolerateFactory {
		return nil, false, err
	}
	r, rerr := d.readSector(idx, sector, size)
	if rerr != nil {
		return nil, false, err
	}
	if len(r) < 2 || r[len(r)-2] != 0xFF || r[len(r)-1] != 0xFF {
		return nil, false, err // a genuine CRC mismatch: corruption, never patched
	}
	return r, true, nil
}

// VerifySectorCRC checks that a sector payload's trailing CRC-16 matches the
// payload itself — i.e. the bytes were not corrupted after the sector was
// read or exported. Restore and import verify a payload's original CRC
// before writing: writeSector recomputes the checksum over whatever bytes it
// is handed, so without this check a corrupt payload would be "repaired" into
// a valid CRC and baked into flash.
func VerifySectorCRC(raw []byte) error {
	if len(raw) < 4 {
		return fmt.Errorf("sector payload too small for a CRC (%d bytes)", len(raw))
	}
	n := len(raw)
	stored := uint16(raw[n-2])<<8 | uint16(raw[n-1])
	if got := crc16(raw[:n-2]); got != stored {
		return fmt.Errorf("sector CRC mismatch (payload corrupted: stored %04X, computed %04X)", stored, got)
	}
	return nil
}

func allEq(b []byte, v byte) bool {
	for _, x := range b {
		if x != v {
			return false
		}
	}
	return true
}

// readSector reads `size` bytes from a sector via 16-byte reads. The device
// rejects reads that run past the sector, so for a size that isn't a multiple
// of 16 the final read is aligned to (size-16) and its tail kept.
// readSector reads a sector by number in 16-byte pages, failing fast on the
// first read error.
func (d *Device) readSector(idx byte, sector, size int) ([]byte, error) {
	return d.readSectorBy(time.Time{}, idx, sector, size)
}

// readSectorBy reads like readSector but refuses to start a new page read
// once deadline has passed (a zero deadline reads without bound). Each
// in-flight page read still gets its full per-call timeout. writeSector
// passes the transaction deadline so the verification read-back shares the
// write budget (review L2); an expired budget surfaces as ErrWriteUncertain
// because the only caller with a deadline is a write transaction.
func (d *Device) readSectorBy(deadline time.Time, idx byte, sector, size int) ([]byte, error) {
	expired := func(off int) error {
		if deadline.IsZero() || time.Now().Before(deadline) {
			return nil
		}
		return fmt.Errorf("%w: write budget expired during read-back at offset %d of %d bytes", ErrWriteUncertain, off, size)
	}
	read16 := func(off int) ([]byte, error) {
		c, err := d.Call(idx, 0x05, byte(sector>>8), byte(sector&0xFF), byte(off>>8), byte(off&0xFF))
		if err != nil {
			return nil, err
		}
		if len(c) < 16 {
			return nil, ErrShortRead
		}
		return c[:16], nil
	}
	out := make([]byte, 0, size+16)
	off := 0
	for ; off+16 <= size; off += 16 {
		if err := expired(off); err != nil {
			return nil, err
		}
		c, err := read16(off)
		if err != nil {
			return nil, err
		}
		out = append(out, c...)
	}
	if off < size { // partial final chunk, read end-aligned
		if err := expired(off); err != nil {
			return nil, err
		}
		c, err := read16(size - 16)
		if err != nil {
			return nil, err
		}
		out = append(out, c[16-(size-off):]...)
	}
	return out[:size], nil
}

// ReadSector reads a full sector by number (sector-size from ProfileInfo). The
// RAM control sector is 0x0000 and the ROM control sector is 0x0100.
func (d *Device) ReadSector(sector int) ([]byte, error) {
	idx, err := d.onboardIndex()
	if err != nil {
		return nil, err
	}
	info, err := d.ProfileInfo()
	if err != nil {
		return nil, err
	}
	return d.readSector(idx, sector, info.SectorSize)
}

// CurrentProfileSector returns the sector of the profile the device is running
// (fn4 getCurrentProfile).
func (d *Device) CurrentProfileSector() (int, error) {
	idx, err := d.onboardIndex()
	if err != nil {
		return 0, err
	}
	r, err := d.Call(idx, 0x04)
	if err != nil {
		return 0, err
	}
	if len(r) < 2 {
		return 0, ErrShortRead
	}
	return int(r[0])<<8 | int(r[1]), nil
}

// SetCurrentProfileSector makes the given profile active (fn3 setCurrentProfile).
// Switching only takes effect in Onboard mode, so we ensure that first.
func (d *Device) SetCurrentProfileSector(sector int) error {
	idx, err := d.onboardIndex()
	if err != nil {
		return err
	}
	_ = d.SetOnboardMode(OnboardModeOnboard)
	_, err = d.Call(idx, 0x03, byte(sector>>8), byte(sector&0xFF))
	return err
}

// Profiles enumerates every onboard profile slot, reading and decoding each.
func (d *Device) Profiles() ([]Profile, error) {
	idx, err := d.onboardIndex()
	if err != nil {
		return nil, err
	}
	info, err := d.ProfileInfo()
	if err != nil {
		return nil, err
	}
	headers, err := d.profileHeaders(idx, info.Count)
	if err != nil {
		return nil, err
	}
	out := make([]Profile, 0, len(headers))
	for i, h := range headers {
		raw, rerr := d.readSectorChecked(idx, h.Sector, info.SectorSize)
		if rerr != nil {
			continue // skip a transiently-bad slot rather than show garbage
		}
		p := DecodeProfile(h.Sector, raw)
		p.Index = i + 1
		p.Enabled = h.Enabled
		out = append(out, p)
	}
	return out, nil
}

// ActiveProfile reads and decodes the profile the device is currently running,
// falling back to the first enabled slot if the current sector can't be read.
func (d *Device) ActiveProfile() (Profile, error) {
	idx, err := d.onboardIndex()
	if err != nil {
		return Profile{}, err
	}
	info, err := d.ProfileInfo()
	if err != nil {
		return Profile{}, err
	}
	sector, cerr := d.CurrentProfileSector()
	if cerr != nil || sector < 1 || sector > info.Count {
		headers, herr := d.profileHeaders(idx, info.Count)
		if herr != nil || len(headers) == 0 {
			return Profile{}, fmt.Errorf("no onboard profiles: %v", herr)
		}
		sector = headers[0].Sector
		for _, h := range headers {
			if h.Enabled {
				sector = h.Sector
				break
			}
		}
	}
	raw, err := d.readSectorChecked(idx, sector, info.SectorSize)
	if err != nil {
		return Profile{}, err
	}
	return DecodeProfile(sector, raw), nil
}

// defaultWriteBudget bounds one onboard sector write — every write step plus
// the verification read-back — so a device that stops acknowledging cannot
// hold the shared hardware transaction lock for minutes (review L2). A
// healthy write completes in well under a second (physically verified
// 2026-12-15); at the 4 s per-call timeout the budget still absorbs ~15
// full step timeouts, far more than the sporadic missing acknowledgements
// the writer tolerates. Device.WriteBudget overrides it.
const defaultWriteBudget = 60 * time.Second

// writeSector recomputes the CRC over a sector buffer and writes it back, then
// verifies by reading it again. The write step functions may not ack, so we
// tolerate read timeouts there and rely on the read-back for confirmation.
//
// Review L2: the whole transaction — begin, every chunk, commit and the
// verification read-back — shares one wall-clock budget. The per-step
// tolerance is unchanged: an isolated step that does not ack still gets its
// full per-call timeout. If the budget expires mid-write the outcome is
// unknown: writeSector stops without verifying and returns an
// ErrWriteUncertain error. It never retries the write itself, and callers
// must not automatically re-issue it.
func (d *Device) writeSector(idx byte, sector int, data []byte) error {
	n := len(data)
	crc := crc16(data[:n-2])
	data[n-2] = byte(crc >> 8)
	data[n-1] = byte(crc & 0xFF)

	budget := d.WriteBudget
	if budget <= 0 {
		budget = defaultWriteBudget
	}
	deadline := time.Now().Add(budget)
	// expired reports whether the budget ran out before this step began;
	// once it has, no new IO is started.
	expired := func(step string) error {
		if time.Now().Before(deadline) {
			return nil
		}
		return fmt.Errorf("%w: write budget %s expired before %s", ErrWriteUncertain, budget, step)
	}

	// begin write
	if err := expired("the begin-write step"); err != nil {
		return err
	}
	if _, err := d.Call(idx, 0x06, byte(sector>>8), byte(sector&0xFF), 0x00, 0x00, byte(n>>8), byte(n&0xFF)); err != nil && !isTimeout(err) {
		return err
	}
	// stream 16-byte chunks; the device knows the true length from begin, so a
	// short final chunk is fine.
	for off := 0; off < n; off += 16 {
		end := off + 16
		if end > n {
			end = n
		}
		if err := expired(fmt.Sprintf("streaming bytes %d..%d of %d", off, end, n)); err != nil {
			return err
		}
		if _, err := d.Call(idx, 0x07, data[off:end]...); err != nil && !isTimeout(err) {
			return err
		}
	}
	// commit
	if err := expired("the commit step"); err != nil {
		return err
	}
	if _, err := d.Call(idx, 0x08); err != nil && !isTimeout(err) {
		return err
	}

	// verify — the read-back shares the same deadline, so a slow device
	// cannot stretch the transaction past the budget either.
	got, err := d.readSectorBy(deadline, idx, sector, n)
	if err != nil {
		return err
	}
	if string(got) != string(data) {
		return fmt.Errorf("onboard profile write verification failed")
	}
	return nil
}

func isTimeout(err error) bool { return err == ErrTimeout }

// WriteProfileResolution sets the active resolution's X and Y DPI for a
// profile, touching only those two words (read from raw[1]) and leaving every
// other byte — including the disabled placeholder slots — intact. Pass equal x
// and y for a normal symmetric DPI.
func (d *Device) WriteProfileResolution(sector, x, y int) error {
	if x < 100 || x > MaxDPI || y < 100 || y > MaxDPI {
		return fmt.Errorf("DPI must be 100..%d", MaxDPI)
	}
	return d.patchProfileSector(sector, func(raw []byte) error {
		raw[3+dpiXSlot*2] = byte(x & 0xFF)
		raw[4+dpiXSlot*2] = byte(x >> 8)
		raw[3+dpiYSlot*2] = byte(y & 0xFF)
		raw[4+dpiYSlot*2] = byte(y >> 8)
		return nil
	})
}

// The Superstrike extended-DPI onboard layout stores five DPI-stage records
// of five bytes each starting at byte 3 — [LOD, Xlo, Xhi, Ylo, Yhi] —
// resolved unambiguously by the factory and "save DPI" captures (og.md) and
// confirmed by the live sector capture of 2026-12-15 (all five sectors
// CRC-valid, records at bytes 3, 8, 13, 18, 23). The stage the editor
// addresses — the one DecodeProfile exposes as DPIX/DPIY (the LE16 words at
// bytes 9..10 / 11..12) and WriteProfileResolution patches — is record 1, so
// its LOD byte is raw[8].
const (
	lodRecordBytes = 5 // one [LOD, Xlo, Xhi, Ylo, Yhi] record
	lodRecordFirst = 3 // byte offset of record 0
	lodRecordCount = 5 // DPI stages per profile sector
)

// lodStageWord reads one little-endian DPI word of stage record i's X or Y
// axis (axisOff is the record-relative offset of the word's low byte).
func lodStageWord(raw []byte, i, axisOff int) int {
	off := lodRecordFirst + i*lodRecordBytes + axisOff
	return int(raw[off]) | int(raw[off+1])<<8
}

// lodLayoutEvidence verifies the extended-DPI record layout over a sector
// payload: the sector holds all five records (bytes 3..27), every record's
// LOD byte is a known value (0x00 = no LOD set — observed on the unused
// first record of the live capture — or 0x01..0x03 = Low/Medium/High), and
// every record's X and Y word is either a plausible DPI (100..MaxDPI) or a
// disabled marker (>MaxDPI; og.md: a DPI word above the sensor maximum,
// normally 0xFFFF, marks an unused stage — LOD is not an enable flag). A
// sector that does not exhibit the layout returns the exact missing
// evidence; callers refuse to act on it rather than guess.
func lodLayoutEvidence(raw []byte) error {
	if len(raw) < lodRecordFirst+lodRecordCount*lodRecordBytes {
		return fmt.Errorf("sector is %d bytes — too small for the five %d-byte DPI stage records starting at byte 3; the extended-DPI layout is not established", len(raw), lodRecordBytes)
	}
	for i := 0; i < lodRecordCount; i++ {
		base := lodRecordFirst + i*lodRecordBytes
		if l := raw[base]; l > 3 {
			return fmt.Errorf("stage %d LOD byte is 0x%02X, outside the known values 0x00..0x03 (0 = no LOD set, 1 = Low, 2 = Medium, 3 = High); the extended-DPI layout [LOD,Xlo,Xhi,Ylo,Yhi] is not established for this sector", i, l)
		}
		for _, ax := range []struct {
			name string
			off  int
		}{{"X", 1}, {"Y", 3}} {
			w := lodStageWord(raw, i, ax.off)
			if w <= MaxDPI && w < 100 {
				return fmt.Errorf("stage %d %s word is %d, neither a plausible DPI (100..%d) nor a disabled marker (>%d); the stage mapping is ambiguous", i, ax.name, w, MaxDPI, MaxDPI)
			}
		}
	}
	return nil
}

// ProfileStageLOD reports the lift-off distance stored for record 1 — the
// stage the DPI editor addresses — when the sector exhibits the established
// extended-DPI layout evidence. ok is false when the layout is not
// established or the stage carries no LOD (byte 0x00): callers then have no
// value to show. Display-only — the gated write path is WriteProfileLOD,
// which additionally demands that record 1 is an enabled stage before
// touching flash.
func ProfileStageLOD(raw []byte) (lod int, ok bool) {
	if lodLayoutEvidence(raw) != nil {
		return 0, false
	}
	l := raw[lodRecordFirst+1*lodRecordBytes]
	if l < LODLow || l > LODHigh {
		return 0, false
	}
	return int(l), true
}

// lodPatchSector verifies the extended-DPI layout and stage mapping over a
// sector payload and returns the patched copy — record 1's LOD byte set to
// lod — or the exact missing evidence. Beyond the layout evidence (see
// lodLayoutEvidence) it checks that record 1 — the stage the DPI editor
// addresses — is an enabled stage, and that its X/Y agree with the sector's
// own decoded profile: the contract tying the extended record layout to the
// decoded view (a regression guard if either decoding ever drifts).
func lodPatchSector(raw []byte, lod int) ([]byte, error) {
	if err := lodLayoutEvidence(raw); err != nil {
		return nil, fmt.Errorf("%w; zero writes performed", err)
	}
	x1, y1 := lodStageWord(raw, 1, 1), lodStageWord(raw, 1, 3)
	if x1 > MaxDPI || y1 > MaxDPI || x1 < 100 || y1 < 100 {
		return nil, fmt.Errorf("stage 1 — the stage the DPI editor addresses — is not an enabled DPI stage (X=%d, Y=%d); the lift-off-distance target cannot be established, zero writes performed", x1, y1)
	}
	dec := DecodeProfile(0, raw)
	if dec.DPIX != x1 || dec.DPIY != y1 {
		return nil, fmt.Errorf("stage 1 X/Y (%d/%d) disagrees with the decoded profile (%d/%d); the stage mapping is not established, zero writes performed", x1, y1, dec.DPIX, dec.DPIY)
	}
	cp := append([]byte(nil), raw...)
	cp[lodRecordFirst+1*lodRecordBytes] = byte(lod)
	return cp, nil
}

// WriteProfileLOD sets the lift-off distance of the profile's edited DPI
// stage (record 1 — the stage WriteProfileResolution addresses; its LOD byte
// is raw[8]). The write is gated on layout and stage-mapping evidence (see
// lodPatchSector): without it the sector is refused with the exact missing
// evidence and zero writes are performed. On success only record 1's LOD
// byte changes; writeSector recomputes the trailing CRC-16 and verifies by
// full read-back, so every other byte is preserved. An unchanged LOD skips
// the flash write (onboard memory has finite wear cycles), matching
// patchProfileSector.
//
// Recovery: the original sector is held as a recoverable copy before the
// overwrite. If the write or its verification fails, the copy is written
// back so the profile returns to its pre-edit state, and the error says
// precisely whether that recovery succeeded. A factory ROM sector whose
// stored tail is 0xFFFF rather than a CCITT CRC is tolerated per og.md
// ("must not be rejected solely for that reason") — but only that exact
// tail, and only with the layout gate still passing; every other CRC
// mismatch is corruption and is refused.
func (d *Device) WriteProfileLOD(sector int, lod int) error {
	if lod < LODLow || lod > LODHigh {
		return fmt.Errorf("lift-off distance must be %d (Low), %d (Medium) or %d (High)", LODLow, LODMedium, LODHigh)
	}
	idx, err := d.onboardIndex()
	if err != nil {
		return err
	}
	info, err := d.ProfileInfo()
	if err != nil {
		return err
	}
	if info.SectorSize < 64 {
		return fmt.Errorf("implausible sector size %d (device busy?) — retry", info.SectorSize)
	}
	orig, factoryTail, err := d.readSectorEditable(idx, sector, info.SectorSize, true)
	if err != nil {
		return err
	}
	cp, err := lodPatchSector(orig, lod)
	if err != nil {
		if factoryTail {
			return fmt.Errorf("%w (sector carries the factory-ROM 0xFFFF tail; og.md tolerates it, but the layout evidence above is still required)", err)
		}
		return err
	}
	if bytes.Equal(cp, orig) {
		return nil // already the requested LOD: skip the flash write (wear)
	}
	if err := d.writeSector(idx, sector, cp); err != nil {
		// The overwrite failed or its verification did not confirm. The
		// recoverable copy held before the overwrite is written back so
		// the profile returns to its pre-edit state; the outcome is
		// reported precisely. (A factory-tail sector recovers with a
		// computed CRC tail — writeSector always recomputes — so the
		// restored sector carries valid data under a fresh checksum.)
		if rerr := d.writeSector(idx, sector, append([]byte(nil), orig...)); rerr != nil {
			return fmt.Errorf("write lift-off distance: %v; recovery write of the original sector also failed (%v) — the sector may be inconsistent, restore it from a backup", err, rerr)
		}
		return fmt.Errorf("write lift-off distance: %v; original sector restored from the recoverable copy", err)
	}
	return nil
}

// VerifyProfileLOD checks that the requested lift-off distance is applicable
// to a profile sector before any device write happens: the range gate, the
// sector read with the factory-ROM tail tolerance, and the layout /
// stage-mapping evidence gate (lodPatchSector) — exactly the checks
// WriteProfileLOD performs before touching flash. It performs zero writes,
// so a caller may run it ahead of unrelated sector writes (e.g. the
// control-sector enabled flag) and have a whole edit refused before the
// device changes anything.
func (d *Device) VerifyProfileLOD(sector, lod int) error {
	if lod < LODLow || lod > LODHigh {
		return fmt.Errorf("lift-off distance must be %d (Low), %d (Medium) or %d (High)", LODLow, LODMedium, LODHigh)
	}
	idx, err := d.onboardIndex()
	if err != nil {
		return err
	}
	info, err := d.ProfileInfo()
	if err != nil {
		return err
	}
	if info.SectorSize < 64 {
		return fmt.Errorf("implausible sector size %d (device busy?) — retry", info.SectorSize)
	}
	orig, factoryTail, err := d.readSectorEditable(idx, sector, info.SectorSize, true)
	if err != nil {
		return err
	}
	if _, err := lodPatchSector(orig, lod); err != nil {
		if factoryTail {
			return fmt.Errorf("%w (sector carries the factory-ROM 0xFFFF tail; og.md tolerates it, but the layout evidence above is still required)", err)
		}
		return err
	}
	return nil
}

// ProfileEdit is one combined onboard-profile edit of a single sector: every
// field is a pointer, nil meaning "leave this field alone". The same-sector
// fields (name, per-axis DPI, lift-off distance, report rate) are applied in
// one read-modify-write; the enabled flag lives in the control sector and is
// the caller's business (SetProfileEnabled).
type ProfileEdit struct {
	Name   *string
	DPIX   *int
	DPIY   *int
	LOD    *int
	RateHz *int
}

// ProfileRateSupported reports whether hz is one of the polling rates the
// profile sector layout can encode (rateByteForHz). Pure — for callers that
// validate before touching the device.
func ProfileRateSupported(hz int) bool {
	_, ok := rateByteForHz(hz)
	return ok
}

// WriteProfileEdit applies every present field of edit to one profile sector
// in a single read-modify-write: the name (UTF-16LE at bytes 160..207), the
// per-axis DPI words of record 1 (the stage DecodeProfile exposes as
// DPIX/DPIY), record 1's lift-off-distance byte, and the report-rate byte at
// raw[0]. Unset fields keep the sector's stored values, and a patch that
// changes nothing skips the flash write (onboard memory has finite wear
// cycles), matching patchProfileSector and WriteProfileLOD.
//
// The lift-off-distance field runs the same evidence gates as
// WriteProfileLOD (layout, stage mapping, decoded-profile consistency) on
// the DPI-patched copy, so a combined edit is refused — with the exact
// missing evidence and zero writes — when the sector does not exhibit the
// established extended-DPI layout. A factory-ROM sector whose stored tail is
// 0xFFFF is tolerated per og.md, but only when the LOD field is present and
// only with the layout gate still passing; every other CRC mismatch is
// corruption and is refused. Recovery works like WriteProfileLOD: the
// original sector is held as a recoverable copy before the overwrite and
// written back if the write or its verification fails, and the error says
// precisely whether that recovery succeeded.
func (d *Device) WriteProfileEdit(sector int, edit ProfileEdit) error {
	// Pure validation first: refuse before any IO.
	if edit.Name != nil {
		if r := []rune(*edit.Name); len(r) > 24 {
			return fmt.Errorf("profile name too long (%d runes, max 24)", len(r))
		}
	}
	if edit.DPIX != nil && (*edit.DPIX < 100 || *edit.DPIX > MaxDPI) {
		return fmt.Errorf("DPI must be 100..%d", MaxDPI)
	}
	if edit.DPIY != nil && (*edit.DPIY < 100 || *edit.DPIY > MaxDPI) {
		return fmt.Errorf("DPI must be 100..%d", MaxDPI)
	}
	if edit.LOD != nil && (*edit.LOD < LODLow || *edit.LOD > LODHigh) {
		return fmt.Errorf("lift-off distance must be %d (Low), %d (Medium) or %d (High)", LODLow, LODMedium, LODHigh)
	}
	rateByte := byte(0)
	if edit.RateHz != nil {
		v, ok := rateByteForHz(*edit.RateHz)
		if !ok {
			return fmt.Errorf("unsupported polling rate %d Hz", *edit.RateHz)
		}
		rateByte = v
	}

	idx, err := d.onboardIndex()
	if err != nil {
		return err
	}
	info, err := d.ProfileInfo()
	if err != nil {
		return err
	}
	if info.SectorSize < 64 {
		return fmt.Errorf("implausible sector size %d (device busy?) — retry", info.SectorSize)
	}
	// The factory-tail tolerance applies only when the LOD field is present:
	// the LOD evidence gate is the only check that runs on the raw sector
	// bytes; the other fields do not need the layout established.
	orig, factoryTail, err := d.readSectorEditable(idx, sector, info.SectorSize, edit.LOD != nil)
	if err != nil {
		return err
	}
	cp := append([]byte(nil), orig...)
	if edit.Name != nil {
		if len(cp) < 208 {
			return fmt.Errorf("sector too small for name field")
		}
		region := cp[160:208] // 48 bytes = 24 UTF-16LE code units
		for i := range region {
			region[i] = 0x00
		}
		for i, r := range []rune(*edit.Name) {
			if i >= 24 {
				break
			}
			region[i*2] = byte(r)
			region[i*2+1] = byte(r >> 8)
		}
	}
	// Per-axis DPI words: an unset axis keeps the sector's stored value.
	if edit.DPIX != nil {
		x := *edit.DPIX
		cp[3+dpiXSlot*2] = byte(x & 0xFF)
		cp[4+dpiXSlot*2] = byte(x >> 8)
	}
	if edit.DPIY != nil {
		y := *edit.DPIY
		cp[3+dpiYSlot*2] = byte(y & 0xFF)
		cp[4+dpiYSlot*2] = byte(y >> 8)
	}
	// The LOD gate runs on the DPI-patched copy: record 1's X/Y words and
	// the decoded profile must agree after the DPI patch, which is exactly
	// the state the write will commit.
	if edit.LOD != nil {
		patched, err := lodPatchSector(cp, *edit.LOD)
		if err != nil {
			if factoryTail {
				return fmt.Errorf("%w (sector carries the factory-ROM 0xFFFF tail; og.md tolerates it, but the layout evidence above is still required)", err)
			}
			return err
		}
		cp = patched
	}
	if edit.RateHz != nil {
		cp[0] = rateByte
	}
	if bytes.Equal(cp, orig) {
		return nil // nothing changed: skip the flash write (wear)
	}
	if err := d.writeSector(idx, sector, cp); err != nil {
		// The overwrite failed or its verification did not confirm. The
		// recoverable copy held before the overwrite is written back so
		// the profile returns to its pre-edit state; the outcome is
		// reported precisely.
		if rerr := d.writeSector(idx, sector, append([]byte(nil), orig...)); rerr != nil {
			return fmt.Errorf("write profile edit: %v; recovery write of the original sector also failed (%v) — the sector may be inconsistent, restore it from a backup", err, rerr)
		}
		return fmt.Errorf("write profile edit: %v; original sector restored from the recoverable copy", err)
	}
	return nil
}

// SetProfileEnabled flips the enabled flag for the profile at the given 1-based
// slot index in the RAM control sector (0x0000). The flag lives at byte
// slot*4+2 of the 4-byte-per-slot header table; everything else is preserved
// and the CRC recomputed.
func (d *Device) SetProfileEnabled(index int, enabled bool) error {
	idx, err := d.onboardIndex()
	if err != nil {
		return err
	}
	info, err := d.ProfileInfo()
	if err != nil {
		return err
	}
	ctrl, err := d.readSector(idx, 0x0000, info.SectorSize)
	if err != nil {
		return err
	}
	pos := (index-1)*4 + 2
	if pos >= len(ctrl)-2 {
		return fmt.Errorf("profile slot %d out of range", index)
	}
	cp := append([]byte(nil), ctrl...)
	if enabled {
		cp[pos] = 0x01
	} else {
		cp[pos] = 0x00
	}
	return d.writeSector(idx, 0x0000, cp)
}

// SetProfileName writes the profile's name (UTF-16LE, max 24 chars) into bytes
// 160..207 of the sector, zero-padded, then re-CRCs and writes.
func (d *Device) SetProfileName(sector int, name string) error {
	return d.patchProfileSector(sector, func(raw []byte) error {
		if len(raw) < 208 {
			return fmt.Errorf("sector too small for name field")
		}
		region := raw[160:208] // 48 bytes = 24 UTF-16LE code units
		for i := range region {
			region[i] = 0x00
		}
		runes := []rune(name)
		for i, r := range runes {
			if i >= 24 {
				break
			}
			region[i*2] = byte(r)
			region[i*2+1] = byte(r >> 8)
		}
		return nil
	})
}

// SetProfileReportRate writes the raw report-rate byte of a profile sector.
func (d *Device) SetProfileReportRate(sector int, rateByte byte) error {
	return d.patchProfileSector(sector, func(raw []byte) error {
		raw[0] = rateByte
		return nil
	})
}

// SetProfileReportRateHz sets a profile's polling rate (Hz) and makes it take
// effect. The firmware only loads a profile's rate on a profile *switch*, so we
// bounce through another enabled profile and back.
func (d *Device) SetProfileReportRateHz(sector, hz int) error {
	v, ok := rateByteForHz(hz)
	if !ok {
		return fmt.Errorf("unsupported polling rate %d Hz", hz)
	}
	if err := d.SetProfileReportRate(sector, v); err != nil {
		return err
	}
	return d.ReloadProfile(sector)
}

// ReloadProfile forces the firmware to (re)apply a profile's settings by
// switching to another enabled profile and back. Requires Onboard mode. The
// sector the device was on before the call is restored, so editing a profile
// never yanks the user onto the edited slot: when the edited sector is the
// active one the bounce-back reloads its rate immediately; when it is not,
// the new rate simply loads on the next switch to that sector.
func (d *Device) ReloadProfile(sector int) error {
	if err := d.SetOnboardMode(OnboardModeOnboard); err != nil {
		return err
	}
	orig := 0
	if cur, err := d.CurrentProfileSector(); err == nil {
		orig = cur
	}
	other := 0
	if profs, err := d.Profiles(); err == nil {
		for _, p := range profs {
			if p.Sector != sector && p.Sector != orig && p.Enabled {
				other = p.Sector
				break
			}
		}
	}
	if other == 0 {
		return nil // no second enabled profile to bounce through
	}
	if err := d.SetCurrentProfileSector(other); err != nil {
		return err
	}
	time.Sleep(120 * time.Millisecond)
	target := orig
	if target == 0 {
		target = sector // unknown previous sector: land on the edited one
	}
	return d.SetCurrentProfileSector(target)
}

// WriteSectorRaw writes a full sector verbatim (the CRC is recomputed over the
// payload by writeSector, so a restored sector with a valid CRC round-trips
// unchanged) and verifies the result by reading it back. Used by backup
// restore.
func (d *Device) WriteSectorRaw(sector int, data []byte) error {
	if len(data) < 4 {
		return fmt.Errorf("sector data too small (%d bytes)", len(data))
	}
	idx, err := d.onboardIndex()
	if err != nil {
		return err
	}
	cp := append([]byte(nil), data...)
	return d.writeSector(idx, sector, cp)
}

// patchProfileSector reads a profile sector, applies mutate to a copy, and
// writes it back with a fresh CRC.
func (d *Device) patchProfileSector(sector int, mutate func(raw []byte) error) error {
	idx, err := d.onboardIndex()
	if err != nil {
		return err
	}
	info, err := d.ProfileInfo()
	if err != nil {
		return err
	}
	if info.SectorSize < 64 {
		return fmt.Errorf("implausible sector size %d (device busy?) — retry", info.SectorSize)
	}
	raw, err := d.readSectorChecked(idx, sector, info.SectorSize)
	if err != nil {
		return err
	}
	cp := append([]byte(nil), raw...)
	if err := mutate(cp); err != nil {
		return err
	}
	if bytes.Equal(cp, raw) {
		// The patch changed nothing (e.g. the name or rate is already the
		// requested value): skip the flash write and its verification
		// read-back — onboard memory has finite wear cycles.
		return nil
	}
	return d.writeSector(idx, sector, cp)
}
