package hidpp

import (
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The tests in this file are hermetic (review L2): a socket pair stands in
// for the hidraw node, so the onboard sector writer can be driven without
// hardware. Invariants under test: a healthy fully-acked write still
// round-trips with exactly one of each step; a device that stops
// acknowledging is bounded by the overall write budget — elapsed time, not
// step count, cuts the transaction off, the per-step timeout tolerance is
// preserved, the begin-write is never re-issued, and the error is
// ErrWriteUncertain; and an acked-but-corrupt read-back is a plain
// verification failure, not an uncertain write.

// sectorFake is the test side of one socket pair acting as the onboard
// memory feature. ackWrite controls whether write steps (begin/chunk/commit)
// are acknowledged; corruptRead flips one byte of every read-back page.
// Every received request is counted so tests can pin attempt counts.
type sectorFake struct {
	t *testing.T
	w *os.File

	ackWrite    bool // answer begin/chunk/commit with an ack
	corruptRead bool // flip one byte in read-back pages

	mu       sync.Mutex
	sector   int    // sector number from the begin-write request
	stored   []byte // bytes received via chunk writes
	begins   int
	chunks   int
	commits  int
	readReqs int
}

func newSectorFake(t *testing.T, ackWrite bool) (*Device, *sectorFake, func()) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	devSide := os.NewFile(uintptr(fds[0]), "sector-fake-dev")
	fakeSide := os.NewFile(uintptr(fds[1]), "sector-fake-test")
	f := &sectorFake{t: t, w: fakeSide, ackWrite: ackWrite}
	dev := NewDevice(devSide, "/dev/fake-hidraw", 0xFF)
	go f.serve()
	return dev, f, func() {
		dev.Close()
		fakeSide.Close()
	}
}

func (f *sectorFake) serve() {
	buf := make([]byte, 64)
	for {
		n, err := f.w.Read(buf)
		if err != nil {
			return // device side closed: the test is over
		}
		req := buf[:n]
		if len(req) < 4 || req[0] != ReportLong {
			continue
		}
		idx, fnByte, params := req[2], req[3], req[4:]
		switch fnByte >> 4 {
		case 0x06: // begin write
			f.mu.Lock()
			f.begins++
			if len(params) >= 2 {
				f.sector = int(params[0])<<8 | int(params[1])
				f.stored = f.stored[:0]
			}
			f.mu.Unlock()
			if f.ackWrite {
				f.respond(idx, fnByte)
			}
		case 0x07: // chunk write
			f.mu.Lock()
			f.chunks++
			f.stored = append(f.stored, params...)
			f.mu.Unlock()
			if f.ackWrite {
				f.respond(idx, fnByte)
			}
		case 0x08: // commit
			f.mu.Lock()
			f.commits++
			f.mu.Unlock()
			if f.ackWrite {
				f.respond(idx, fnByte)
			}
		case 0x05: // read 16 bytes at an offset
			f.mu.Lock()
			f.readReqs++
			off := 0
			if len(params) >= 4 {
				off = int(params[2])<<8 | int(params[3])
			}
			page := make([]byte, 16)
			for i := range page {
				if off+i < len(f.stored) {
					page[i] = f.stored[off+i]
				}
			}
			if f.corruptRead {
				page[0] ^= 0xFF
			}
			f.mu.Unlock()
			f.respond(idx, fnByte, page...)
		default:
			// Unsupported function: a v2.0 error, which Call fails fast on.
			f.write([]byte{ReportLong, 0xFF, errMarkerV20, idx, fnByte, 0x09})
		}
	}
}

func (f *sectorFake) respond(idx, fnByte byte, params ...byte) {
	resp := []byte{ReportLong, 0xFF, idx, fnByte}
	resp = append(resp, params...)
	f.write(resp)
}

func (f *sectorFake) write(resp []byte) {
	if _, err := f.w.Write(resp); err != nil {
		f.t.Errorf("sector fake write: %v", err)
	}
}

// TestWriteSectorHappyPathVerifies pins that a fully acknowledged write still
// round-trips under the new budget: begin, every chunk and commit are acked,
// the read-back matches, and exactly one of each step is issued (review L2
// regression — the budget must not disturb healthy writes).
func TestWriteSectorHappyPathVerifies(t *testing.T) {
	dev, f, done := newSectorFake(t, true)
	defer done()
	dev.Timeout = 2 * time.Second

	data := make([]byte, 512) // 32 chunk steps
	for i := range data {
		data[i] = byte(i * 7)
	}

	if err := dev.writeSector(0x03, 0x0002, data); err != nil {
		t.Fatalf("writeSector: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.begins != 1 || f.commits != 1 {
		t.Errorf("begins=%d commits=%d, want 1 and 1", f.begins, f.commits)
	}
	if f.chunks != 32 {
		t.Errorf("chunks=%d, want 32 (512/16)", f.chunks)
	}
	if f.readReqs != 32 {
		t.Errorf("readReqs=%d, want 32 verification pages", f.readReqs)
	}
	if f.sector != 0x0002 {
		t.Errorf("begin sector=%#04x, want 0x0002", f.sector)
	}
	// data carries the recomputed CRC in its last two bytes; the fake stored
	// exactly what went on the wire.
	if string(f.stored) != string(data) {
		t.Errorf("stored sector does not match the written bytes")
	}
}

// TestWriteSectorBudgetBoundsElapsed pins review L2: when the device stops
// acknowledging, each write step still gets its full per-call timeout (the
// known firmware tolerance is preserved), but the transaction as a whole is
// bounded by WriteBudget — it aborts mid-stream with ErrWriteUncertain
// instead of grinding through every chunk and the commit, and it never
// re-issues the begin-write.
func TestWriteSectorBudgetBoundsElapsed(t *testing.T) {
	dev, f, done := newSectorFake(t, false) // never acks a write step
	defer done()
	dev.Timeout = 25 * time.Millisecond
	dev.WriteBudget = 250 * time.Millisecond

	data := make([]byte, 512) // 32 chunk steps
	start := time.Now()
	err := dev.writeSector(0x03, 0x0002, data)
	elapsed := time.Since(start)

	if !errors.Is(err, ErrWriteUncertain) {
		t.Fatalf("err = %v, want ErrWriteUncertain", err)
	}
	// The unbounded writer would need ~34 Timeout steps (~850 ms at these
	// settings) to grind through begin, every chunk and the commit before
	// the read-back failed; the budget must cut it off far earlier. The
	// upper bound keeps generous slack for scheduler jitter; the lower
	// bound proves the budget does not cut individual steps short.
	if elapsed > 500*time.Millisecond {
		t.Errorf("elapsed %v exceeds the 500 ms bound (budget 250 ms + slack)", elapsed)
	}
	if elapsed < 100*time.Millisecond {
		t.Errorf("elapsed %v is implausibly short — the budget must not cut steps short", elapsed)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.begins != 1 {
		t.Errorf("begins=%d, want exactly 1 (no re-issue of an uncertain write)", f.begins)
	}
	if f.chunks > 15 {
		t.Errorf("chunks=%d, want well under 32 — the writer must stop mid-stream", f.chunks)
	}
	if f.commits != 0 {
		t.Errorf("commits=%d, want 0 — commit must not start after the budget expired", f.commits)
	}
	if f.readReqs != 0 {
		t.Errorf("readReqs=%d, want 0 — verification must not start after the budget expired", f.readReqs)
	}
}

// TestWriteSectorMismatchIsNotUncertain pins the failure taxonomy (review L2
// with the M2 doctrine): when every write step is acked but the read-back
// does not match, the error is a plain verification failure — not
// ErrWriteUncertain. The write completed; the data did not.
func TestWriteSectorMismatchIsNotUncertain(t *testing.T) {
	dev, f, done := newSectorFake(t, true)
	defer done()
	dev.Timeout = 2 * time.Second
	f.corruptRead = true

	data := make([]byte, 64) // 4 chunk steps
	err := dev.writeSector(0x03, 0x0004, data)
	if err == nil {
		t.Fatal("corrupted read-back did not surface")
	}
	if errors.Is(err, ErrWriteUncertain) {
		t.Errorf("acked-but-corrupt write must not be ErrWriteUncertain: %v", err)
	}
	if !strings.Contains(err.Error(), "verification failed") {
		t.Errorf("err = %v, want a verification failure", err)
	}
}
