// This file is derived from an extended version of linux-superstrike
// (https://github.com/k4z-1337/linux-superstrike), Copyright (c) 2026 mclol0,
// MIT License - see the repository LICENSE and README credits.

package hidpp

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const logitechVendor = "046D"

// Discover scans /dev/hidraw* for Logitech nodes that answer an HID++ 2.0 ping,
// returning an open Device for every index that answers (review M4: every
// candidate on a node is evaluated before selection — an early responder must
// not hide a supported device at a later index; the daemon's identity gate
// picks among them). Nodes that need root we silently skip and surface via
// PermissionDenied so the UI can prompt for the udev fix.
func Discover() (devices []*Device, permDenied bool, err error) {
	nodes, err := filepath.Glob("/dev/hidraw*")
	if err != nil {
		return nil, false, err
	}
	for _, node := range nodes {
		base := filepath.Base(node)
		hidID, hidName := sysfsInfo(base)
		if !strings.Contains(strings.ToUpper(hidID), logitechVendor) {
			continue
		}
		// Identity for the daemon's candidate gate (review H1): parsed from
		// sysfs, never from the name. A malformed or unreadable HID_ID leaves
		// vid/pid at 0, which matches no supported identity — discovery then
		// fails closed instead of guessing.
		_, vid, pid, _ := parseHidID(hidID)
		f, openErr := os.OpenFile(node, os.O_RDWR, 0)
		if openErr != nil {
			if os.IsPermission(openErr) {
				permDenied = true
			}
			continue
		}
		f.Close()

		nodeDevs, nodePerm := probeNode(node, vid, pid, hidName, Open)
		if nodePerm {
			permDenied = true
		}
		devices = append(devices, nodeDevs...)
	}
	return devices, permDenied, nil
}

// ProbeIndexOrder is the order in which discovery probes HID++ device indices
// on each node: the directly-attached index first, then the wildcard, then
// receiver slots. findMouse reuses it as the selection preference among
// multiple responding endpoints of one node (review M4).
var ProbeIndexOrder = []byte{0x01, 0xFF, 0x02, 0x03, 0x04, 0x05, 0x06}

// probeNode opens the node at every candidate index and returns one Device per
// index that answers the ping, tagged with the sysfs identity. Handles that do
// not answer are closed before returning (review M4: no leaked descriptors, no
// hidden candidates). openFn is the seam tests substitute for Open. Use a short
// probe timeout so a non-responding index (e.g. 0xFF on a dj child node)
// doesn't stall discovery for the full 4s.
func probeNode(node string, vid, pid uint16, name string, openFn func(path string, index byte) (*Device, error)) (devs []*Device, permDenied bool) {
	for _, idx := range ProbeIndexOrder {
		d, oerr := openFn(node, idx)
		if oerr != nil {
			if os.IsPermission(oerr) {
				permDenied = true
			}
			break
		}
		d.Timeout = 350 * time.Millisecond
		if _, perr := d.Ping(); perr != nil {
			d.Close()
			continue
		}
		d.Timeout = 4 * time.Second // normal operations
		d.Name = name
		d.VendorID, d.ProductID = vid, pid
		devs = append(devs, d)
	}
	return devs, permDenied
}

// sysfsInfo reads HID_ID and HID_NAME for a hidraw node from sysfs.
func sysfsInfo(base string) (id, name string) {
	data, err := os.ReadFile(fmt.Sprintf("/sys/class/hidraw/%s/device/uevent", base))
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case strings.HasPrefix(line, "HID_ID="):
			id = strings.TrimPrefix(line, "HID_ID=")
		case strings.HasPrefix(line, "HID_NAME="):
			name = strings.TrimPrefix(line, "HID_NAME=")
		}
	}
	return id, name
}

// parseHidID splits a sysfs HID_ID value ("0003:046D:40BD") into bus, vendor
// and product IDs. ok is false when the value is missing or malformed;
// callers must treat a failed parse as "identity unknown", never as a match.
func parseHidID(id string) (bus, vid, pid uint16, ok bool) {
	parts := strings.Split(id, ":")
	if len(parts) != 3 {
		return 0, 0, 0, false
	}
	b, err1 := strconv.ParseUint(parts[0], 16, 16)
	v, err2 := strconv.ParseUint(parts[1], 16, 16)
	p, err3 := strconv.ParseUint(parts[2], 16, 16)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return uint16(b), uint16(v), uint16(p), true
}

// DeviceName reads the marketing name via feature 0x0005 (DeviceNameType),
// assembling it across however many 16-byte chunks the device reports.
func (d *Device) DeviceName() (string, error) {
	f, err := d.FeatureIndex(FeatDeviceName)
	if err != nil {
		// A failed lookup is transient, not absence: propagate it as-is
		// instead of dressing it up as "unavailable" (review
		// M-transient-lookup-errors). Callers that swallow the error see
		// the same no-name fallback either way; diagnostics no longer lie.
		return "", err
	}
	if f.Index == 0 {
		return "", fmt.Errorf("DeviceNameType unavailable")
	}
	lenResp, err := d.Call(f.Index, 0x00) // getDeviceNameCount
	if err != nil {
		return "", err
	}
	if len(lenResp) < 1 {
		return "", ErrShortRead
	}
	total := int(lenResp[0])
	var b strings.Builder
	// getDeviceName returns 16-byte pages, NUL-padded on the last one
	// (hardware evidence, review #16: feature index 0x03, total=18, pages at
	// offsets 0 and 16 — the old 15-byte step made consecutive pages overlap
	// by one byte and duplicated it, smearing "SUPERSTRIKE" as
	// "SUPERSTRIIKE"). The offset parameter indexes the string, so the step
	// must equal the page size.
	const pageSize = 16
	for off := 0; off < total; off += pageSize {
		chunk, err := d.Call(f.Index, 0x01, byte(off)) // getDeviceName(offset)
		if err != nil {
			return "", err
		}
		for _, c := range chunk {
			if c == 0 {
				break
			}
			b.WriteByte(c)
		}
		if b.Len() >= total {
			break
		}
	}
	return strings.TrimRight(b.String(), "\x00 "), nil
}

// Battery holds a normalised battery reading from whichever battery feature the
// device implements.
type Battery struct {
	Percent   int
	Charging  bool
	Available bool
	Source    string // which feature reported it
}

// Battery reads charge state, preferring UnifiedBattery (0x1004) and falling
// back to BatteryUnifiedLevelStatus (0x1000).
func (d *Device) Battery() (Battery, error) {
	if f, err := d.FeatureIndex(FeatUnifiedBattery); err == nil && f.Index != 0 {
		// getStatus = func 1: [stateOfCharge, ?, status, ...]
		resp, err := d.Call(f.Index, 0x01)
		if err == nil && len(resp) >= 3 {
			return Battery{
				Percent:   int(resp[0]),
				Charging:  resp[2] == 1 || resp[2] == 3,
				Available: true,
				Source:    "UnifiedBattery(0x1004)",
			}, nil
		}
	}
	if f, err := d.FeatureIndex(FeatBatteryStatus); err == nil && f.Index != 0 {
		// getBatteryLevelStatus = func 0: [level%, nextLevel, status]
		resp, err := d.Call(f.Index, 0x00)
		if err == nil && len(resp) >= 3 {
			return Battery{
				Percent:   int(resp[0]),
				Charging:  resp[2] >= 3,
				Available: true,
				Source:    "BatteryUnifiedLevelStatus(0x1000)",
			}, nil
		}
	}
	return Battery{Available: false}, nil
}

// DPIInfo describes the adjustable-DPI capability of sensor 0.
type DPIInfo struct {
	Current int
	Default int
	Min     int
	Max     int
	Step    int
}

// dpiFeature resolves the device's DPI feature, preferring the extended
// variant (0x2202) used by current mice like the Superstrike, then falling
// back to the classic 0x2201. ext reports which one was found. A lookup
// error — timeout, busy, short read — is returned as-is: a failed lookup
// says nothing about whether the feature exists, so it must never be
// dressed up as absence (review M-transient-lookup-errors). The classic
// fallback is tried only when the extended lookup succeeded and reported
// index 0; if the classic lookup then fails, that failure propagates too.
// Only when both lookups succeed and both report index 0 does the device
// genuinely lack an adjustable-DPI feature, and that wraps ErrUnsupported.
func (d *Device) dpiFeature() (idx byte, ext bool, err error) {
	f, err := d.FeatureIndex(FeatExtAdjDPI)
	if err != nil {
		return 0, false, err
	}
	if f.Index != 0 {
		return f.Index, true, nil
	}
	f, err = d.FeatureIndex(FeatAdjustableDPI)
	if err != nil {
		return 0, false, err
	}
	if f.Index != 0 {
		return f.Index, false, nil
	}
	return 0, false, fmt.Errorf("no adjustable-DPI feature: %w", ErrUnsupported)
}

func be16(b []byte) int {
	if len(b) < 2 {
		return 0
	}
	return int(b[0])<<8 | int(b[1])
}

// decodeDpiList decodes a DPI capability blob into min/max/step. Values are
// 16-bit big-endian, zero-terminated. A value whose top 3 bits are set
// (val>>13 == 0b111) is a range marker: its low 13 bits are the step and the
// following word is the range's upper bound.
func decodeDpiList(b []byte) (min, max, step int) {
	for i := 0; i+1 < len(b); {
		val := int(b[i])<<8 | int(b[i+1])
		if val == 0 {
			break
		}
		if val>>13 == 0b111 { // range step marker
			step = val & 0x1FFF
			i += 2
			if i+1 < len(b) {
				if last := int(b[i])<<8 | int(b[i+1]); last > max {
					max = last
				}
				i += 2
			}
			continue
		}
		if min == 0 || val < min {
			min = val
		}
		if val > max {
			max = val
		}
		i += 2
	}
	return min, max, step
}

// readDpiList fetches and decodes the sensor-0 DPI list. The extended feature
// (0x2202) pages the list via request (sensor, direction, page) with data
// starting at byte 3; the classic feature (0x2201) returns it in one reply
// with data at byte 1.
func (d *Device) readDpiList(idx byte, ext bool) (min, max, step int) {
	var data []byte
	if ext {
		for page := 0; page < 16; page++ {
			r, err := d.Call(idx, 0x02, 0x00, 0x00, byte(page))
			if err != nil || len(r) < 4 {
				break
			}
			data = append(data, r[3:]...)
			if n := len(data); n >= 2 && data[n-2] == 0 && data[n-1] == 0 {
				break
			}
		}
	} else if r, err := d.Call(idx, 0x01, 0x00); err == nil && len(r) > 1 {
		data = r[1:]
	}
	return decodeDpiList(data)
}

// DPI reads sensor 0's current DPI and range. Function numbers differ between
// the extended (0x2202: list=fn2, get=fn5) and classic (0x2201: list=fn1,
// get=fn2) features; in both, the current DPI is a big-endian word at offset 1.
func (d *Device) DPI() (DPIInfo, error) {
	idx, ext, err := d.dpiFeature()
	if err != nil {
		return DPIInfo{}, err
	}
	var info DPIInfo
	getFn := byte(0x02)
	if ext {
		getFn = 0x05
	}
	info.Min, info.Max, info.Step = d.readDpiList(idx, ext)
	cur, err := d.Call(idx, getFn, 0x00)
	if err != nil {
		return info, err
	}
	if len(cur) >= 5 {
		info.Current = be16(cur[1:3])
		info.Default = be16(cur[3:5])
		if info.Current == 0 { // some firmware reports current in the second word
			info.Current = info.Default
		}
	}
	if info.Min == 0 {
		info.Min = 100
	}
	if info.Max == 0 {
		info.Max = 32000
	}
	if info.Step == 0 {
		info.Step = 50
	}
	return info, nil
}

// CurrentDPI reads only sensor 0's current DPI (a single call, no list paging)
// — cheap enough for the periodic dashboard refresh.
func (d *Device) CurrentDPI() (int, error) {
	idx, ext, err := d.dpiFeature()
	if err != nil {
		return 0, err
	}
	getFn := byte(0x02)
	if ext {
		getFn = 0x05
	}
	cur, err := d.Call(idx, getFn, 0x00)
	if err != nil {
		return 0, err
	}
	if len(cur) < 5 {
		return 0, ErrShortRead
	}
	v := be16(cur[1:3])
	if v == 0 {
		v = be16(cur[3:5])
	}
	return v, nil
}

// CurrentDPIXY reads sensor 0's current DPI X and Y. Y is only exposed when
// the sensor's DPI_Y capability bit is set (extended feature 0x2202); on the
// classic feature (0x2201) — or when the bit is clear — hasY is false and y
// is 0. Verification compares Y only where the protocol exposes it (review
// M2); the X word and its zero-fallback follow CurrentDPI exactly.
func (d *Device) CurrentDPIXY() (x int, y int, hasY bool, err error) {
	idx, ext, derr := d.dpiFeature()
	if derr != nil {
		return 0, 0, false, derr
	}
	getFn := byte(0x02)
	if ext {
		getFn = 0x05
	}
	cur, err := d.Call(idx, getFn, 0x00)
	if err != nil {
		return 0, 0, false, err
	}
	if len(cur) < 5 {
		return 0, 0, false, ErrShortRead
	}
	x = be16(cur[1:3])
	if x == 0 { // some firmware reports current in the second word
		x = be16(cur[3:5])
	}
	if ext {
		dpiY, _, cerr := d.sensorCaps(idx)
		if cerr != nil {
			return 0, 0, false, cerr
		}
		if dpiY {
			if len(cur) < 7 {
				return 0, 0, false, ErrShortRead
			}
			y, hasY = be16(cur[5:7]), true
		}
	}
	return x, y, hasY, nil
}

// sensorCaps reads the 0x2202 fn1 sensor-capabilities byte for sensor 0.
// Bit 0 = independent DPI_Y, bit 1 = LOD control (Superstrike: 0x0F).
func (d *Device) sensorCaps(idx byte) (dpiY, lod bool, err error) {
	r, err := d.Call(idx, 0x01, 0x00)
	if err != nil {
		return false, false, err
	}
	if len(r) < 3 {
		return false, false, ErrShortRead
	}
	return r[2]&1 != 0, r[2]&2 != 0, nil
}

// SetDPI sets sensor 0's DPI (X and Y). The extended feature (0x2202) set is
// fn6, a long request [sensor, dpiX, dpiY, lod]. The firmware silently drops
// writes whose LOD byte contradicts the sensor's capabilities, so LOD must
// carry the sensor's current value when the LOD capability bit is set, and Y
// must be zero when the DPI_Y capability bit is clear. After the acknowledged
// write the value is read back (fn5) and the write retried once on mismatch;
// a readback that fails after the ack is treated as applied (the link may
// briefly resynchronise). The classic feature (0x2201) set is fn3 with X only.
//
// lod carries the lift-off distance the caller wants applied in the same fn6
// request: set to a level (1..3) it rides the write and the stale fn5
// carry-read is skipped; nil keeps the sensor's current LOD (the fn5
// carry-through). When the LOD capability bit is clear the byte is 0 and lod
// is ignored — the DPI still applies. An explicit lod outside 1..3 is
// refused at entry, before any IO. The classic feature carries no LOD byte:
// lod is ignored there too.
func (d *Device) SetDPI(x, y int, lod *int) error {
	if lod != nil && (*lod < LODLow || *lod > LODHigh) {
		return fmt.Errorf("lift-off distance %d out of range (%d = Low, %d = Medium, %d = High)", *lod, LODLow, LODMedium, LODHigh)
	}
	idx, ext, err := d.dpiFeature()
	if err != nil {
		return err
	}
	if !ext {
		_, err := d.Call(idx, 0x03, 0x00, byte(x>>8), byte(x&0xFF))
		return err
	}
	dpiY, lodCap, err := d.sensorCaps(idx)
	if err != nil {
		return err
	}
	lodByte := byte(0)
	if lodCap {
		if lod != nil {
			lodByte = byte(*lod) // apply the requested LOD with this DPI write
		} else {
			p, err := d.Call(idx, 0x05, 0x00)
			if err != nil {
				return err
			}
			if len(p) < 10 {
				return ErrShortRead
			}
			lodByte = p[9] // keep the sensor's current lift-off distance
		}
	}
	yArg := 0
	if dpiY {
		yArg = y
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if _, err := d.Call(idx, 0x06, 0x00, byte(x>>8), byte(x&0xFF), byte(yArg>>8), byte(yArg&0xFF), lodByte); err != nil {
			return err
		}
		time.Sleep(150 * time.Millisecond)
		p, err := d.Call(idx, 0x05, 0x00)
		if err != nil {
			return nil // acknowledged; readback unavailable — treat as applied
		}
		if len(p) < 7 {
			return ErrShortRead
		}
		if be16(p[1:3]) != x || (dpiY && be16(p[5:7]) != yArg) {
			lastErr = fmt.Errorf("DPI %d/%d not applied (device reports %d/%d)",
				x, yArg, be16(p[1:3]), be16(p[5:7]))
			continue
		}
		return nil
	}
	return lastErr
}

// extRateHz maps the 0x8061 ExtendedAdjustableReportRate index (0..6) to Hz.
// The device's getReportRateList returns a 16-bit bitmask where bit i means
// index i is supported.
var extRateHz = []int{125, 250, 500, 1000, 2000, 4000, 8000}

// legacyRateValues maps the classic 0x8060 byte values to Hz.
var legacyRateValues = []struct {
	Value byte
	Hz    int
}{
	{8, 125}, {4, 250}, {2, 500}, {1, 1000},
}

// rateConnType infers the 0x8061 connection-type byte used by fn0/fn2: a
// current list containing rates above 1000 Hz can only be the LIGHTSPEED
// wireless link (USB-wired caps at 1000 Hz); everything else is wired.
// Querying fn2 without this byte answers for the wired connection, so a
// wireless rate change looks like it never applied.
func rateConnType(mask byte) byte {
	if mask&0x70 != 0 { // bits 4-6 = 2000/4000/8000 Hz
		return 1 // GamingWireless
	}
	return 0 // Wired
}

// ReportRate reads the current polling rate in Hz, preferring the extended
// feature 0x8061 (list=fn1, get=fn2 with connection type) and falling back to
// the classic 0x8060 (list=fn0 mask, get=fn1 value). A failed feature lookup
// is transient, not absence: it propagates as-is so the rate stays
// unconfirmed instead of being reported unsupported (review
// M-transient-lookup-errors). The classic fallback is tried only when the
// extended lookup succeeded and reported index 0; ErrUnsupported is returned
// only when both lookups succeed and both report absence.
func (d *Device) ReportRate() (current int, supported []int, err error) {
	f, e := d.FeatureIndex(FeatExtReportRate)
	if e != nil {
		return 0, nil, e
	}
	if f.Index != 0 {
		var mask byte
		if list, e := d.Call(f.Index, 0x01); e == nil && len(list) >= 2 {
			// The rate bits live in response byte 1; byte 0 is not a rate byte.
			mask = list[1]
			for i, hz := range extRateHz {
				if mask&(1<<uint(i)) != 0 {
					supported = append(supported, hz)
				}
			}
		}
		cur, e := d.Call(f.Index, 0x02, rateConnType(mask))
		if e != nil {
			return 0, supported, e
		}
		if len(cur) >= 1 && int(cur[0]) < len(extRateHz) {
			current = extRateHz[cur[0]]
		}
		return current, supported, nil
	}

	f, ferr := d.FeatureIndex(FeatReportRate)
	if ferr != nil {
		return 0, nil, ferr
	}
	if f.Index == 0 {
		return 0, nil, fmt.Errorf("no report-rate feature: %w", ErrUnsupported)
	}
	if list, e := d.Call(f.Index, 0x00); e == nil && len(list) >= 1 {
		mask := list[0]
		for _, rv := range legacyRateValues {
			if mask&rv.Value != 0 {
				supported = append(supported, rv.Hz)
			}
		}
	}
	cur, e := d.Call(f.Index, 0x01)
	if e != nil {
		return 0, supported, e
	}
	if len(cur) >= 1 {
		for _, rv := range legacyRateValues {
			if rv.Value == cur[0] {
				current = rv.Hz
			}
		}
	}
	return current, supported, nil
}

// SetReportRate sets the polling rate (Hz), preferring extended 0x8061
// (fn3 takes the rate index and applies it to the current connection) then
// classic 0x8060 (fn2, value). The extended write is verified by reading fn2
// back with the matching connection type; rates the current connection does
// not list (USB-wired caps at 1000 Hz) are refused before anything is sent.
func (d *Device) SetReportRate(hz int) error {
	f, e := d.FeatureIndex(FeatExtReportRate)
	if e != nil {
		// Transient lookup failure: nothing was written, and the rate is
		// left unconfirmed — never reported as an absent feature (review
		// M-transient-lookup-errors).
		return e
	}
	if f.Index != 0 {
		idx := -1
		for i, h := range extRateHz {
			if h == hz {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("unsupported report rate %dHz", hz)
		}
		conn := byte(0)
		if list, e := d.Call(f.Index, 0x01); e == nil && len(list) >= 2 {
			if list[1]&(1<<uint(idx)) == 0 {
				return fmt.Errorf("%dHz not reachable on the current connection (USB-wired caps at 1000 Hz; 8000 Hz needs LIGHTSPEED wireless)", hz)
			}
			conn = rateConnType(list[1])
		}
		if _, err := d.Call(f.Index, 0x03, byte(idx)); err != nil {
			return err
		}
		// A rate change can make the wireless link resynchronise, so a read
		// failure after the ack counts as applied; a differing value does not.
		time.Sleep(150 * time.Millisecond)
		cur, e := d.Call(f.Index, 0x02, conn)
		if e != nil {
			return nil
		}
		if len(cur) >= 1 {
			if int(cur[0]) == idx {
				return nil
			}
			if int(cur[0]) < len(extRateHz) {
				return fmt.Errorf("report rate %dHz not applied (device reports %dHz)", hz, extRateHz[cur[0]])
			}
		}
		return fmt.Errorf("report rate %dHz not applied", hz)
	}
	f, err := d.FeatureIndex(FeatReportRate)
	if err != nil {
		return err
	}
	if f.Index == 0 {
		return fmt.Errorf("no report-rate feature: %w", ErrUnsupported)
	}
	for _, rv := range legacyRateValues {
		if rv.Hz == hz {
			_, err = d.Call(f.Index, 0x02, rv.Value)
			return err
		}
	}
	return fmt.Errorf("unsupported report rate %dHz", hz)
}
