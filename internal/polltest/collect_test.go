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
	// The kernel keeps the newest event after the marker, so the next frame
	// straddles the overrun: its composition is unknown and its SYN_REPORT is
	// only the resync point — the frame counts as nothing.
	feedMotionFrame(c, baseTs+2_000_000)
	// A clean frame after the resync still counts.
	feedMotionFrame(c, baseTs+3_000_000)

	if c.drops != 1 {
		t.Errorf("drops = %d, want 1", c.drops)
	}
	s := c.stats()
	if s.Samples != 1 {
		t.Errorf("samples = %d, want 1 (dropped frame and resync frame not counted)", s.Samples)
	}
	if s.Drops != 1 {
		t.Errorf("stats drops = %d, want 1", s.Drops)
	}
	if s.Reliable {
		t.Errorf("a drop must make the result unreliable, got %s", s)
	}
}

// TestCollectorDropMakesResultUnreliable pins the review requirement that any
// queue overrun invalidates the measurement: a dense 1 kHz stream with one
// SYN_DROPPED mid-burst still has ~1 s of clean samples around it, but the
// timeline is incomplete, so the result must not publish a rate.
func TestCollectorDropMakesResultUnreliable(t *testing.T) {
	c := newCollector()
	feedStream(c, 500, time.Millisecond) // 500 ms of clean 1 kHz motion
	// Queue overrun mid-frame: the partial frame is lost.
	c.add(Event{Ts: baseTs + int64(500*time.Millisecond) + 500_000, Type: evSyn, Code: synDropped})
	offset := int64(501 * time.Millisecond) // resync 1 ms later: no gap
	for i := 0; i < 500; i++ {
		feedMotionFrame(c, baseTs+offset+int64(time.Duration(i)*time.Millisecond))
	}

	s := c.stats()
	// 500 clean frames before the drop + 499 after: the first frame following
	// the marker is the resync frame and counts as nothing, even though the
	// drop here happened to land between frames (the client cannot know that).
	if s.Samples != 999 {
		t.Errorf("samples = %d, want 999 (resync frame swallowed)", s.Samples)
	}
	if s.Drops != 1 {
		t.Errorf("drops = %d, want 1", s.Drops)
	}
	if s.Gaps != 0 {
		t.Errorf("gaps = %d, want 0 (the resync is not a motion pause)", s.Gaps)
	}
	if s.Reliable {
		t.Errorf("expected unreliable with a drop, got %s", s)
	}
	if s.TypicalHz != 0 {
		t.Errorf("typical = %v Hz, want 0 for an unreliable result", s.TypicalHz)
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

// TestCollectorLiveRateStableWhileWindowFills is the regression test for the
// live-rate sawtooth: the in-progress window used to report its frame count
// over the FULL window length, so the live figure ramped from ~0 to the true
// rate as each 250 ms window filled and reset at every boundary. Sampling the
// live view at several phases inside a window at 8 kHz must always report
// the sustained rate, and a window observed for less than half its span must
// not join the graph at all.
func TestCollectorLiveRateStableWhileWindowFills(t *testing.T) {
	c := newCollector()
	step := 125 * time.Microsecond

	// 900 ms saturated: window 3 is in progress with 150 ms observed.
	feedStream(c, 7200, step)
	graph, rateHz, _, _ := c.live()
	if len(graph) != 4 {
		t.Fatalf("live graph = %d windows, want 4", len(graph))
	}
	if rateHz < 7500 || rateHz > 8500 {
		t.Errorf("live rate 150 ms into a window = %v Hz, want ~8000", rateHz)
	}

	// Advance to 25 ms into window 4: the fresh window is held back, the
	// reported figure stays the closed window's. (Old code: 1 frame over
	// 250 ms = 4 Hz, and a 4 Hz bar next to the 8000 Hz ones.)
	for i := 7200; i < 8200; i++ {
		feedMotionFrame(c, baseTs+int64(time.Duration(i)*step))
	}
	graph, rateHz, _, _ = c.live()
	if len(graph) != 4 {
		t.Errorf("live graph = %d windows, want 4 (fresh window held back)", len(graph))
	}
	if rateHz < 7500 || rateHz > 8500 {
		t.Errorf("live rate at window start = %v Hz, want ~8000", rateHz)
	}

	// 124.9 ms into window 4: still held back (just under the half-span
	// gate). Old code reported ~4000 Hz here.
	for i := 8200; i < 9000; i++ {
		feedMotionFrame(c, baseTs+int64(time.Duration(i)*step))
	}
	graph, rateHz, _, _ = c.live()
	if len(graph) != 4 {
		t.Errorf("live graph = %d windows, want 4", len(graph))
	}
	if rateHz < 7500 || rateHz > 8500 {
		t.Errorf("live rate 124.9 ms into a window = %v Hz, want ~8000", rateHz)
	}

	// One frame past the half-span mark: window 4 joins, normalized by its
	// observed span (1000 frames over 125 ms), so the rate stays 8000.
	feedMotionFrame(c, baseTs+int64(time.Duration(9000)*step))
	graph, rateHz, _, _ = c.live()
	if len(graph) != 5 {
		t.Fatalf("live graph = %d windows, want 5", len(graph))
	}
	if rateHz < 7500 || rateHz > 8500 {
		t.Errorf("live rate at half-span gate = %v Hz, want ~8000", rateHz)
	}
}

// TestCollectorGraphTrailingWindow covers the graph's right edge: the frames
// past the last full window (the test's overshoot tail) must not draw as a
// misleading sliver, while a trailing window observed for a meaningful span
// must survive, normalized by its observed span rather than the full window.
func TestCollectorGraphTrailingWindow(t *testing.T) {
	c := newCollector()
	feedStream(c, 2000, time.Millisecond)    // 2 s at 1 kHz: 8 windows
	feedMotionFrame(c, baseTs+2_000_100_000) // one frame 0.1 ms past them
	s := c.stats()
	if len(s.Graph) != 8 {
		t.Fatalf("graph windows = %d, want 8 (near-empty trailing window dropped)", len(s.Graph))
	}
	if s.Graph[7] < 900 || s.Graph[7] > 1100 {
		t.Errorf("graph[7] = %v Hz, want ~1000", s.Graph[7])
	}

	// A stream that stops 9 ms into its last window: that window is held
	// back instead of drawing a near-zero bar.
	c2 := newCollector()
	for i := 0; i < 1760; i++ {
		feedMotionFrame(c2, baseTs+int64(time.Duration(i)*time.Millisecond))
	}
	s2 := c2.stats()
	if len(s2.Graph) != 7 {
		t.Errorf("graph windows = %d, want 7 (9 ms-observed trailing window dropped)", len(s2.Graph))
	}
}
