// evdev.go — read-only evdev access for the polling-rate diagnostic.
//
// Measurement path: the test opens the mouse's evdev node read-only. evdev
// broadcasts events to every client and no exclusive grab is ever issued
// (EVIOCGRAB), so the test never disturbs the desktop or the mouse
// settings. Whether the daemon's user may read /dev/input/event* at all
// depends on the system's device permissions; README.md documents how to
// grant narrow read-only access. HID++ replies and battery notifications
// travel over hidraw, not evdev, so they can never be counted as motion
// reports here.
//
// Timestamps: EVIOCSCLOCKID asks evdev to stamp events with CLOCK_MONOTONIC
// instead of the default CLOCK_REALTIME. The stamps are kernel input-layer
// times — when the input core received the report — so intervals measure the
// device's report cadence as the kernel sees it, not USB bus timing. The
// clock switch flushes any events already queued for the client and queues a
// SYN_DROPPED; the collector treats that as a discard, not motion.
package polltest

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	sysfsRootDefault = "/sys/class/input"
	devRootDefault   = "/dev/input"

	// EVIOCSCLOCKID is _IOW('E', 0xa0, int): it selects the clock evdev uses
	// for event timestamps. Kept untyped so it fits both the signed and
	// unsigned IoctlSetInt variants across architectures.
	eviocSclockid  = 0x400445a0
	clockMonotonic = 1 // CLOCK_MONOTONIC

	// _IOC request-number layout (asm-generic/ioctl.h): identical on every
	// Linux architecture, so the EVIOCGBIT number can be a constant.
	iocNrShift   = 0
	iocTypeShift = 8  // NR bits
	iocSizeShift = 16 // NR + type bits
	iocDirShift  = 30 // NR + type + size bits
	iocRead      = 2  // _IOC_READ

	// eviocgbitRel is EVIOCGBIT(EV_REL, 8) = _IOC(_IOC_READ, 'E', 0x20+EV_REL,
	// 8): ask evdev for the node's REL bitmap. REL_MAX (0x0c) fits one
	// unsigned long, so 8 bytes carry the whole bitmap; the kernel copies the
	// native-endian long array raw (bits_to_user in drivers/input/evdev.c).
	eviocgbitRel = iocRead<<iocDirShift | 8<<iocSizeShift | 'E'<<iocTypeShift | (0x20+evRel)<<iocNrShift

	// relMotionBits marks REL_X (bit 0) and REL_Y (bit 1) — the codes that
	// carry pointer motion — in a REL bitmap.
	relMotionBits = 1<<relX | 1<<relY

	// evdev event codes (include/uapi/linux/input-event-codes.h).
	evSyn      = 0x00
	synReport  = 0x00
	synDropped = 0x02
	evRel      = 0x02
	relX       = 0x00
	relY       = 0x01

	// recordSize is sizeof(struct input_event) on 64-bit userspace:
	// struct timeval (2×int64) + u16 type + u16 code + s32 value = 24 bytes.
	recordSize = 24
	// readChunk sizes the read buffer: one syscall amortises ~170 events at
	// 8 kHz, so the sampling loop stays far off the CPU budget.
	readChunk = 4096
)

// Candidate is one input device node discovered through sysfs, with its USB
// identity parsed from id/{bustype,vendor,product} — never from the marketing
// name, mirroring the daemon's hidraw discovery discipline.
type Candidate struct {
	Input   string // sysfs node name, e.g. "input25"
	Event   string // evdev node name, e.g. "event11"
	Path    string // full device path, e.g. "/dev/input/event11"
	Bus     uint16
	Vendor  uint16
	Product uint16
	Name    string // marketing name from sysfs (informational only)
}

// Describe renders the candidate for status messages, e.g.
// `event11 (046d:40bd "Logitech X2 SUPERSTRIKE")`.
func (c Candidate) Describe() string {
	return fmt.Sprintf("%s (%04x:%04x %q)", c.Event, c.Vendor, c.Product, c.Name)
}

// Discover scans root (a /sys/class/input-style directory) for input nodes
// and returns one Candidate per node that has an id triplet, a REL_X/REL_Y
// motion capability, and an eventNN child. Unreadable or malformed id files,
// nodes that cannot report relative motion, and nodes whose capability
// cannot be determined all make the node invisible: an unknown identity or
// capability never matches, so discovery fails closed instead of guessing.
// devRoot is where the eventNN child maps to (default /dev/input); it is
// joined into a path here, and opened read-only only by the capability
// fallback when the sysfs capabilities files are absent.
func Discover(root, devRoot string) ([]Candidate, error) {
	if devRoot == "" {
		devRoot = devRootDefault
	}
	dirs, err := filepath.Glob(filepath.Join(root, "input*"))
	if err != nil {
		return nil, err
	}
	var cands []Candidate
	for _, dir := range dirs {
		base := filepath.Base(dir)
		// Virtual sub-devices (input25::capslock, …) are not nodes.
		if strings.Contains(base, "::") {
			continue
		}
		st, err := os.Stat(filepath.Join(dir, "id"))
		if err != nil || !st.IsDir() {
			continue
		}
		bus, err1 := readHexID(filepath.Join(dir, "id", "bustype"))
		vid, err2 := readHexID(filepath.Join(dir, "id", "vendor"))
		pid, err3 := readHexID(filepath.Join(dir, "id", "product"))
		if err1 != nil || err2 != nil || err3 != nil {
			continue // identity unknown → never a candidate
		}
		event, err := findEventNode(dir)
		if err != nil {
			continue
		}
		if !nodeHasMotion(dir, filepath.Join(devRoot, event)) {
			continue // identity alone is not enough: the node must report motion
		}
		name, _ := os.ReadFile(filepath.Join(dir, "name"))
		cands = append(cands, Candidate{
			Input:   base,
			Event:   event,
			Path:    filepath.Join(devRoot, event),
			Bus:     bus,
			Vendor:  vid,
			Product: pid,
			Name:    strings.TrimSpace(string(name)),
		})
	}
	return cands, nil
}

// findEventNode returns the name of the node's eventNN child directory.
func findEventNode(dir string) (string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		n := e.Name()
		if rest, ok := strings.CutPrefix(n, "event"); ok {
			if _, err := strconv.Atoi(rest); err == nil {
				return n, nil
			}
		}
	}
	return "", os.ErrNotExist
}

// readHexID reads a sysfs hex identity file ("40bd\n") into a uint16.
func readHexID(path string) (uint16, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(data)), 16, 16)
	if err != nil {
		return 0, err
	}
	return uint16(v), nil
}

// parseRelBitmap decodes the kernel's capabilities/rel bitmap file. The input
// core prints the REL bitmap as hex words, highest word first, one word per
// 64 bits (input_print_bitmap in drivers/input/input.c); REL_MAX (0x0c)
// always fits a single word, and a node with no relative axes prints "0".
// The lowest word — the last token — carries REL_X (bit 0) and REL_Y (bit 1).
func parseRelBitmap(data []byte) (bool, error) {
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return false, errors.New("empty capabilities/rel file")
	}
	word, err := strconv.ParseUint(fields[len(fields)-1], 16, 64)
	if err != nil {
		return false, err
	}
	return word&relMotionBits != 0, nil
}

// ioctlMotionCapable asks evdev itself for the node's REL bitmap
// (EVIOCGBIT), the fallback for trees without the sysfs capabilities files.
// Strictly read-only: the node is opened without a grab and closed before
// returning, so the desktop is never disturbed.
func ioctlMotionCapable(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var bits [8]byte
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), uintptr(eviocgbitRel),
		uintptr(unsafe.Pointer(&bits[0])))
	if errno != 0 {
		return false, errno
	}
	return binary.NativeEndian.Uint64(bits[:])&relMotionBits != 0, nil
}

// nodeHasMotion reports whether the input node can deliver relative-axis
// motion (REL_X or REL_Y). A VID/PID match alone is not enough: one USB
// device can present several input nodes under the same identity (the X2's
// receiver exposes mouse, keyboard, and consumer-control nodes), and only
// nodes that report motion can carry a polling-rate measurement. The sysfs
// capabilities/rel bitmap decides; a tree without it falls back to
// EVIOCGBIT on the event node. Anything else — missing, malformed, or
// unreadable — makes the node invisible, so discovery fails closed.
func nodeHasMotion(sysfsDir, devPath string) bool {
	if data, err := os.ReadFile(filepath.Join(sysfsDir, "capabilities", "rel")); err == nil {
		if has, perr := parseRelBitmap(data); perr == nil {
			return has
		}
	}
	has, err := ioctlMotionCapable(devPath)
	return err == nil && has
}

// supportedIdentities mirrors the daemon's verified PRO X2 SUPERSTRIKE USB
// identities (internal/daemon: supportedIDentities), taken from sysfs and
// never from the marketing name:
//
//   - 046d:40bd — wireless through the LIGHTSPEED receiver (hid-logitech-dj
//     child node, kernel name "Logitech X2 SUPERSTRIKE").
//   - 046d:c0a8 — wired USB ("Logitech PRO X2 SUPERSTRIKE").
//
// 046d:c54d is the LIGHTSPEED receiver itself — a transport, not the mouse —
// and is deliberately absent: it must never qualify.
var supportedIdentities = []struct {
	vid, pid uint16
	what     string
}{
	{0x046D, 0x40BD, "wireless (LIGHTSPEED)"},
	{0x046D, 0xC0A8, "wired USB"},
}

// SelectX2 gates candidates down to the PRO X2 SUPERSTRIKE identity. Zero
// matches or several distinct nodes are both errors: the test refuses to
// guess which device to measure (and the receiver identity never qualifies).
func SelectX2(cands []Candidate) (Candidate, error) {
	var eligible []Candidate
	for _, c := range cands {
		for _, s := range supportedIdentities {
			if c.Vendor == s.vid && c.Product == s.pid {
				eligible = append(eligible, c)
				break
			}
		}
	}
	switch len(eligible) {
	case 0:
		return Candidate{}, fmt.Errorf("no PRO X2 SUPERSTRIKE input node found — supported identities: 046d:40bd (wireless), 046d:c0a8 (wired); scanned %d input device(s)", len(cands))
	case 1:
		return eligible[0], nil
	default:
		nodes := make([]string, 0, len(eligible))
		for _, c := range eligible {
			nodes = append(nodes, c.Event)
		}
		return Candidate{}, fmt.Errorf("ambiguous: %d SUPERSTRIKE input nodes (%s) — refusing to guess which one to measure", len(eligible), strings.Join(nodes, ", "))
	}
}

// Source is the read surface the measurement loop needs. Implementations
// must honour SetReadDeadline: Read returns os.ErrDeadlineExceeded (or a
// timeout error) once the deadline passes. pollFile (real devices) and the
// tests' synthetic stream both do.
type Source interface {
	Read(p []byte) (int, error)
	SetReadDeadline(t time.Time) error
	Close() error
}

// OpenEvent opens an evdev node read-only, switches its event clock to
// CLOCK_MONOTONIC, and wraps it in a poll-driven source.
//
// Two verified details shape this function:
//
//   - EVIOCSCLOCKID takes a *pointer* to the clock id (the kernel does
//     get_user on the argument), so IoctlSetPointerInt — not IoctlSetInt —
//     is required; passing the value by register made the kernel dereference
//     it as a user pointer and fail with EFAULT.
//   - Go's netpoller deadlines do not fire on evdev character devices
//     (verified: a 300 ms SetReadDeadline was ignored while the read
//     blocked for 13+ s), so deadlines are implemented with poll(2)
//     slices instead, on an O_NONBLOCK fd.
//
// The clock ioctl is issued before any read, so the clock switch's buffer
// flush cannot produce a phantom timestamped event.
func OpenEvent(path string) (Source, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.IoctlSetPointerInt(int(f.Fd()), eviocSclockid, clockMonotonic); err != nil {
		f.Close()
		return nil, fmt.Errorf("EVIOCSCLOCKID(CLOCK_MONOTONIC): %w", err)
	}
	return &pollFile{f: f}, nil
}

// pollFile implements Source over an evdev fd with poll(2)-based read
// deadlines. The fd is opened O_NONBLOCK and read with a raw syscall, so
// neither the os package's file semantics nor the runtime netpoller sit
// between the measurement loop and the device.
type pollFile struct {
	f        *os.File
	deadline time.Time
}

// SetReadDeadline records the deadline; Read enforces it with poll(2).
func (p *pollFile) SetReadDeadline(t time.Time) error {
	p.deadline = t
	return nil
}

// Read waits for the fd to become readable (or a hangup/error flag) and
// then reads whatever the kernel has queued. A spurious wakeup re-polls;
// the deadline expiry surfaces as os.ErrDeadlineExceeded, which the runner
// recognises as a slice timeout.
func (p *pollFile) Read(buf []byte) (int, error) {
	for {
		timeout := -1
		if !p.deadline.IsZero() {
			d := time.Until(p.deadline)
			if d <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timeout = int(d.Milliseconds()) + 1
		}
		pfds := []unix.PollFd{{
			Fd:     int32(p.f.Fd()),
			Events: unix.POLLIN | unix.POLLERR | unix.POLLHUP | unix.POLLNVAL,
		}}
		n, err := unix.Poll(pfds, timeout)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n == 0 {
			return 0, os.ErrDeadlineExceeded
		}
		rn, rerr := unix.Read(int(p.f.Fd()), buf)
		if rerr == syscall.EAGAIN {
			continue // spurious readiness; re-poll
		}
		return rn, rerr
	}
}

// Close releases the device handle.
func (p *pollFile) Close() error { return p.f.Close() }

// Event is one decoded struct input_event. Ts is the kernel CLOCK_MONOTONIC
// stamp in nanoseconds.
type Event struct {
	Ts   int64
	Type uint16
	Code uint16
	Val  int32
}

// encodeEvent builds one 24-byte input_event record (native endian — the
// kernel writes host byte order). Used by tests to synthesise streams.
func encodeEvent(ts int64, typ, code uint16, val int32) []byte {
	b := make([]byte, recordSize)
	sec := ts / int64(time.Second)
	usec := (ts % int64(time.Second)) / int64(time.Microsecond)
	binary.NativeEndian.PutUint64(b[0:8], uint64(sec))
	binary.NativeEndian.PutUint64(b[8:16], uint64(usec))
	binary.NativeEndian.PutUint16(b[16:18], typ)
	binary.NativeEndian.PutUint16(b[18:20], code)
	binary.NativeEndian.PutUint32(b[20:24], uint32(val))
	return b
}

// decodeEvent parses one 24-byte input_event record.
func decodeEvent(b []byte) Event {
	sec := int64(binary.NativeEndian.Uint64(b[0:8]))
	usec := int64(binary.NativeEndian.Uint64(b[8:16]))
	return Event{
		Ts:   sec*int64(time.Second) + usec*int64(time.Microsecond),
		Type: binary.NativeEndian.Uint16(b[16:18]),
		Code: binary.NativeEndian.Uint16(b[18:20]),
		Val:  int32(binary.NativeEndian.Uint32(b[20:24])),
	}
}

// recReader turns a byte stream into decoded events, carrying a partial
// record across reads (a deadline can interrupt a chunk mid-event).
type recReader struct {
	src  Source
	buf  [readChunk]byte
	part []byte
}

// next blocks until one full event is available or the source's read deadline
// expires. Read errors are returned as-is; the caller decides what a timeout
// or a hangup means.
func (rd *recReader) next() (Event, error) {
	for len(rd.part) < recordSize {
		n, err := rd.src.Read(rd.buf[:readChunk-len(rd.part)])
		if err != nil {
			return Event{}, err
		}
		if n == 0 {
			continue
		}
		rd.part = append(rd.part, rd.buf[:n]...)
	}
	ev := decodeEvent(rd.part[:recordSize])
	rd.part = rd.part[recordSize:]
	return ev, nil
}

// isTimeoutErr reports whether err is a read-deadline expiry (the runner's
// slice/idle mechanism), covering both the os.File deadline error and the
// synthetic timeouts tests inject.
func isTimeoutErr(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var t interface{ Timeout() bool }
	return errors.As(err, &t) && t.Timeout()
}

// isDeviceLostErr reports whether err means the input node went away (the
// device was unplugged or the handle revoked): evdev reads fail with ENODEV
// once the device no longer exists, and the fd itself turns bad.
func isDeviceLostErr(err error) bool {
	return errors.Is(err, syscall.ENODEV) ||
		errors.Is(err, syscall.ENXIO) ||
		errors.Is(err, syscall.EBADF) ||
		errors.Is(err, os.ErrClosed)
}
