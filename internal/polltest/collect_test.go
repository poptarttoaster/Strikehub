package polltest

import (
	"strings"
	"testing"
	"time"
)

// The collector tests feed fully synthetic event streams with exact kernel
// timestamps — no wall clock, no devices — so every assertion is exact.

// baseTs is an arbitrary CLOCK_MONOTONIC-style stamp (5000 s after boot);
// only differences between stamps matter.
const baseTs = 5_000_000_000_000

// feedMotionFrame appends one motion-bearing report frame: a non-zero REL_X
// followed by the SYN_REPORT that closes it.
func feedMotionFrame(c *collector, ts int64) {
	c.add(Event{Ts: ts, Type: evRel, Code: relX, Val: 1})
	c.add(Event{Ts: ts, Type: evSyn, Code: synReport})
}

// feedStream appends n motion frames spaced step apart starting at baseTs.
func feedStream(c *collector, n int, step time.Duration) {
	for i := 0; i < n; i++ {
		feedMotionFrame(c, baseTs+int64(time.Duration(i)*step))
	}
}

func TestCollector1000Hz(t *testing.T) {
	c := newCollector()
	feedStream(c, 2000, time.Millisecond)

	s := c.stats()
	if !s.Reliable {
		t.Fatalf("expected reliable result, got %s", s)
	}
	if s.Samples != 2000 {
		t.Errorf("samples = %d, want 2000", s.Samples)
	}
	if s.MedianMs != 1.0 {
		t.Errorf("median = %v ms, want 1.0", s.MedianMs)
	}
	if s.TypicalHz != 1000 {
		t.Errorf("typical = %v Hz, want 1000", s.TypicalHz)
	}
	if s.Gaps != 0 || s.Drops != 0 {
		t.Errorf("gaps = %d, drops = %d, want 0/0", s.Gaps, s.Drops)
	}
}

func TestCollector8000Hz(t *testing.T) {
	c := newCollector()
	feedStream(c, 4000, 125*time.Microsecond)

	s := c.stats()
	if !s.Reliable {
		t.Fatalf("expected reliable result, got %s", s)
	}
	if s.Samples != 4000 {
		t.Errorf("samples = %d, want 4000", s.Samples)
	}
	if s.MedianMs != 0.125 {
		t.Errorf("median = %v ms, want 0.125", s.MedianMs)
	}
	if s.TypicalHz != 8000 {
		t.Errorf("typical = %v Hz, want 8000", s.TypicalHz)
	}
}

func TestCollectorSparseMotion(t *testing.T) {
	c := newCollector()
	feedStream(c, 10, time.Millisecond)

	s := c.stats()
	if s.Reliable {
		t.Fatalf("expected unreliable result for 10 samples, got %s", s)
	}
	if s.Samples != 10 {
		t.Errorf("samples = %d, want 10", s.Samples)
	}
	if s.TypicalHz != 0 {
		t.Errorf("typical = %v, want 0 for unreliable result", s.TypicalHz)
	}
	if !strings.Contains(s.String(), NotEnoughMotionMsg) {
		t.Errorf("String() = %q, want it to contain %q", s.String(), NotEnoughMotionMsg)
	}
}

func TestCollectorTooShortSamples(t *testing.T) {
	// Plenty of intervals, but the whole motion burst is far shorter than the
	// sustained-minimum window: 60 frames at 8 kHz span 7.4 ms.
	c := newCollector()
	feedStream(c, 60, 125*time.Microsecond)

	s := c.stats()
	if s.Reliable {
		t.Fatalf("expected unreliable result for a 7.4 ms burst, got %s", s)
	}
	if s.Samples != 60 {
		t.Errorf("samples = %d, want 60", s.Samples)
	}
}

func TestCollectorGapExcludedFromMedian(t *testing.T) {
	// Two sustained bursts separated by a 600 ms pause: the pause is one gap,
	// and the interval spanning it must not smear the median.
	c := newCollector()
	feedStream(c, 500, time.Millisecond)
	pause := baseTs + int64(499*time.Millisecond) + int64(600*time.Millisecond)
	for i := 0; i < 500; i++ {
		feedMotionFrame(c, pause+int64(time.Duration(i)*time.Millisecond))
	}

	s := c.stats()
	if s.Gaps != 1 {
		t.Errorf("gaps = %d, want 1", s.Gaps)
	}
	if !s.Reliable {
		t.Fatalf("expected reliable result, got %s", s)
	}
	if s.MedianMs != 1.0 {
		t.Errorf("median = %v ms, want 1.0 (gap interval excluded)", s.MedianMs)
	}
	if s.Samples != 1000 {
		t.Errorf("samples = %d, want 1000", s.Samples)
	}
}

func TestCollectorSynDroppedDiscardsFrame(t *testing.T) {
	c := newCollector()
	// Frame in progress when the kernel overruns its queue: the partial frame
	// (REL_X already seen) must not be counted, and the drop must be recorded.
	c.add(Event{Ts: baseTs, Type: evRel, Code: relX, Val: 1})
	c.add(Event{Ts: baseTs + 1000, Type: evSyn, Code: synDropped})
	// A clean frame afterwards still counts.
	feedMotionFrame(c, baseTs+2_000_000)

	if c.drops != 1 {
		t.Errorf("drops = %d, want 1", c.drops)
	}
	s := c.stats()
	if s.Samples != 1 {
		t.Errorf("samples = %d, want 1 (dropped frame not counted)", s.Samples)
	}
	if s.Drops != 1 {
		t.Errorf("stats drops = %d, want 1", s.Drops)
	}
}

func TestCollectorNonMotionFramesNotCounted(t *testing.T) {
	c := newCollector()
	// Button-only frame, zero-delta relative frame, wheel frame (incl. hi-res),
	// and a frame whose motion axis is zero: none is a motion report.
	c.add(Event{Ts: baseTs, Type: 0x01, Code: 0x110, Val: 1}) // EV_KEY BTN_LEFT
	c.add(Event{Ts: baseTs, Type: evSyn, Code: synReport})
	c.add(Event{Ts: baseTs + 1000, Type: evRel, Code: relX, Val: 0})
	c.add(Event{Ts: baseTs + 1000, Type: evSyn, Code: synReport})
	c.add(Event{Ts: baseTs + 2000, Type: evRel, Code: 0x08, Val: 1}) // REL_WHEEL
	c.add(Event{Ts: baseTs + 2000, Type: evSyn, Code: synReport})
	c.add(Event{Ts: baseTs + 3000, Type: evRel, Code: 0x0B, Val: 4}) // hi-res wheel
	c.add(Event{Ts: baseTs + 3000, Type: evSyn, Code: synReport})

	s := c.stats()
	if s.Samples != 0 {
		t.Errorf("samples = %d, want 0", s.Samples)
	}
	if s.Reliable {
		t.Errorf("expected unreliable for zero motion frames")
	}
}

func TestCollectorXYInOneFrameCountsOnce(t *testing.T) {
	c := newCollector()
	// One report carrying both axes is one frame, not two.
	c.add(Event{Ts: baseTs, Type: evRel, Code: relX, Val: 3})
	c.add(Event{Ts: baseTs, Type: evRel, Code: relY, Val: -1})
	c.add(Event{Ts: baseTs, Type: evSyn, Code: synReport})

	n, first := c.countAndFirst()
	if n != 1 {
		t.Errorf("frames = %d, want 1", n)
	}
	if first != baseTs {
		t.Errorf("first ts = %d, want %d", first, baseTs)
	}
}

func TestCollectorGraphWindows(t *testing.T) {
	c := newCollector()
	// 2 s at 1 kHz spans 8 graph windows of 250 ms.
	feedStream(c, 2000, time.Millisecond)

	s := c.stats()
	if len(s.Graph) != 8 {
		t.Fatalf("graph windows = %d, want 8", len(s.Graph))
	}
	for i, hz := range s.Graph {
		if hz < 900 || hz > 1100 {
			t.Errorf("graph[%d] = %v Hz, want ~1000", i, hz)
		}
	}
}

func TestCollectorLiveView(t *testing.T) {
	c := newCollector()
	feedStream(c, 1000, time.Millisecond) // 1 s of motion

	graph, rateHz, gaps, drops := c.live()
	if gaps != 0 || drops != 0 {
		t.Errorf("gaps = %d, drops = %d, want 0/0", gaps, drops)
	}
	if len(graph) == 0 {
		t.Fatal("live graph empty")
	}
	// The last window holds the frames that arrived during it (~250 at 1 kHz).
	if rateHz <= 0 {
		t.Errorf("live rate = %v, want > 0", rateHz)
	}
	if rateHz > 1100 {
		t.Errorf("live rate = %v, want <= ~1000", rateHz)
	}
}
