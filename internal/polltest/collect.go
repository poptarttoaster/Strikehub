// collect.go — motion-frame aggregation and statistics for the polling-rate
// diagnostic. Everything here works purely on kernel CLOCK_MONOTONIC
// nanoseconds carried by the events, so tests can feed synthetic streams and
// assert exact numbers without any wall-clock dependency.
//
// A "report frame" is one EV_SYN/SYN_REPORT that closed a burst containing at
// least one non-zero EV_REL REL_X/REL_Y event: the unit of counting is the
// frame, never the individual X or Y event (a frame carrying both axes is one
// report, not two). Frames without motion (buttons, wheels, zero deltas) are
// not counted. A frame interrupted by EV_SYN/SYN_DROPPED — the kernel's queue
// overrun marker — is discarded and counted as a drop, never as motion; the
// frame that straddles the marker is discarded too (the kernel dropped every
// unconsumed event, so its composition is unknown), and any drop makes the
// whole measurement unreliable.
package polltest

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

const (
	// gapThreshold separates "still moving" from "motion paused": a frame
	// interval longer than this ends the current sustained-motion segment.
	// At the slowest supported rate (125 Hz) reports arrive every 8 ms, so
	// 100 ms is more than twelve missed reports — unambiguous idle.
	gapThreshold = 100 * time.Millisecond

	// graphWindow is the bounded time window the live graph aggregates over:
	// one bar per window, ≤ testDuration/graphWindow bars for the whole test.
	graphWindow = 250 * time.Millisecond

	// minUsableSamples and minSustained define "enough motion to measure
	// reliably": at least this many report intervals inside one uninterrupted
	// motion segment. Below either, the result says so instead of publishing a
	// number built on a handful of samples.
	minUsableSamples = 50
	minSustained     = 250 * time.Millisecond
)

// NotEnoughMotionMsg is the exact message the UI shows when the collected
// motion is too sparse or too short to publish a rate from.
const NotEnoughMotionMsg = "Not enough motion to measure reliably"

// Stats is the finished measurement: the numbers the Diagnostics tab shows on
// completion.
type Stats struct {
	Samples   int     // motion-bearing report frames counted
	MedianMs  float64 // median report interval inside sustained motion, ms
	TypicalHz float64 // 1 / median interval, rounded to whole Hz
	Reliable  bool    // enough sustained motion to trust TypicalHz
	Gaps      int     // motion pauses (frame intervals > gapThreshold)
	Drops     int     // kernel queue overruns (SYN_DROPPED events)
	Graph     []float64
}

// collector aggregates decoded events into motion-frame statistics. The read
// loop is the only writer; Status snapshots read under the same mutex.
type collector struct {
	mu sync.Mutex

	frames []int64 // monotonic ns of each counted frame's SYN_REPORT stamp
	wins   []int64 // motion frames per graph window, indexed from the first frame

	firstTs int64
	prevTs  int64
	hasPrev bool

	partial bool // the frame in progress carries non-zero REL_X/REL_Y

	suppressed bool // a queue overrun just happened: the next SYN_REPORT resyncs and counts nothing

	gaps  int // motion pauses
	drops int // SYN_DROPPED events
}

func newCollector() *collector { return &collector{} }

// add feeds one decoded event. ts is the event's monotonic nanosecond stamp.
// The read loop is the only caller; the mutex keeps Status snapshots and
// final stats race-free against it.
func (c *collector) add(ev Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch ev.Type {
	case evRel:
		// Motion is relative X/Y with a non-zero delta: wheel and hi-res
		// wheel events are not motion, and a zero delta is not movement.
		if (ev.Code == relX || ev.Code == relY) && ev.Val != 0 {
			c.partial = true
		}
	case evSyn:
		switch ev.Code {
		case synReport:
			if c.suppressed {
				// The frame straddling a queue overrun has unknown
				// composition — the kernel dropped every unconsumed event
				// and the marker landed mid-frame. This SYN_REPORT is the
				// resync point: clear the marker and the partial frame,
				// count nothing.
				c.suppressed = false
				c.partial = false
			} else if c.partial {
				c.partial = false
				c.recordFrame(ev.Ts)
			}
			// A frame without motion carries no report-rate information.
		case synDropped:
			// Queue overrun: the kernel flushed every unconsumed event,
			// including whatever part of the frame in progress had been
			// delivered. Discard the partial frame, count the drop, and
			// suppress the frame that straddles the marker until the next
			// SYN_REPORT resyncs.
			c.drops++
			c.partial = false
			c.suppressed = true
		}
	}
}

// recordFrame appends one counted frame and its graph-window bucket.
func (c *collector) recordFrame(ts int64) {
	if !c.hasPrev {
		c.firstTs = ts
		c.hasPrev = true
	} else if ts-c.prevTs > int64(gapThreshold) {
		c.gaps++
	}
	c.prevTs = ts
	c.frames = append(c.frames, ts)

	w := int((ts - c.firstTs) / int64(graphWindow))
	for len(c.wins) <= w {
		c.wins = append(c.wins, 0)
	}
	c.wins[w]++
}

// countAndFirst returns the number of counted frames and the first frame's
// stamp (O(1); the read loop checks it after every event to spot the first
// motion and to run the event-driven duration check).
func (c *collector) countAndFirst() (int, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.frames), c.firstTs
}

// windowRate reports the report rate of graph window i, or ok=false when the
// window must not be reported yet. A window's rate is its frame count over
// the span actually observed: the full window length once a later frame
// closed it, otherwise the elapsed span of the in-progress window. A window
// observed for less than half its span is held back: a freshly opened window
// would otherwise report a fraction of the true rate while it fills (the
// live rate sawtoothing from zero at every window boundary), and a nearly
// empty trailing window — the frames past the test duration — would draw as
// a misleading sliver.
func (c *collector) windowRate(i int) (float64, bool) {
	start := c.firstTs + int64(i)*int64(graphWindow)
	cov := int64(graphWindow)
	if i == len(c.wins)-1 {
		cov = c.prevTs - start
		if cov < int64(graphWindow)/2 {
			return 0, false
		}
	}
	return float64(c.wins[i]) * float64(time.Second) / float64(cov), true
}

// live returns the streaming view: elapsed-since-first-frame is derived by
// the runner from wall time; here we expose the bounded graph and the rate of
// the most recent reported window. The in-progress window joins the graph
// once it has been observed for at least half its span (windowRate), so the
// live figure tracks the sustained rate instead of ramping from zero as each
// window fills.
func (c *collector) live() (graph []float64, rateHz float64, gaps, drops int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	graph = make([]float64, 0, len(c.wins))
	for i := range c.wins {
		// Windows are ordered and only the in-progress one (last) can be
		// held back, so the first miss ends the loop.
		hz, ok := c.windowRate(i)
		if !ok {
			break
		}
		graph = append(graph, hz)
		rateHz = hz
	}
	return graph, rateHz, c.gaps, c.drops
}

// stats computes the final numbers. Usable intervals are the consecutive-frame
// gaps inside sustained motion (≤ gapThreshold); intervals spanning a pause
// are excluded so a mouse that moves, stops, and moves again does not smear
// the median. Reliability needs both a sample count and a sustained span.
func (c *collector) stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()

	s := Stats{Samples: len(c.frames), Gaps: c.gaps, Drops: c.drops}
	s.Graph = make([]float64, 0, len(c.wins))
	for i := range c.wins {
		if hz, ok := c.windowRate(i); ok {
			s.Graph = append(s.Graph, hz)
		}
	}
	if len(c.frames) < 2 {
		return s
	}

	// Intervals between consecutive frames; split at pauses.
	var usable []int64
	runStart := 0
	maxRun := time.Duration(0)
	for i := 1; i < len(c.frames); i++ {
		iv := time.Duration(c.frames[i] - c.frames[i-1])
		if iv <= gapThreshold {
			usable = append(usable, int64(iv))
		} else {
			// Pause: close the current run and start a new one.
			if span := c.frames[i-1] - c.frames[runStart]; span > int64(maxRun) {
				maxRun = time.Duration(span)
			}
			runStart = i
		}
	}
	if span := c.frames[len(c.frames)-1] - c.frames[runStart]; span > int64(maxRun) {
		maxRun = time.Duration(span)
	}

	// A queue overrun means the kernel dropped motion reports: the sample
	// timeline is incomplete, so no rate from it is trustworthy no matter how
	// much motion surrounded the drop.
	s.Reliable = len(usable) >= minUsableSamples && maxRun >= minSustained && c.drops == 0
	if !s.Reliable {
		return s
	}
	sort.Slice(usable, func(i, j int) bool { return usable[i] < usable[j] })
	var med int64
	if len(usable)%2 == 1 {
		med = usable[len(usable)/2]
	} else {
		med = (usable[len(usable)/2-1] + usable[len(usable)/2]) / 2
	}
	s.MedianMs = float64(med) / float64(time.Millisecond)
	if med > 0 {
		s.TypicalHz = float64(1e9) / float64(med)
		// Report whole Hz: sub-Hz precision would imply a resolution the
		// kernel timestamps do not have.
		s.TypicalHz = float64(int(s.TypicalHz + 0.5))
	}
	return s
}

// String renders the final stats for logs and status messages.
func (s Stats) String() string {
	if !s.Reliable {
		return fmt.Sprintf("%s (%d samples, %d gaps, %d drops)", NotEnoughMotionMsg, s.Samples, s.Gaps, s.Drops)
	}
	return fmt.Sprintf("measured %.0f Hz (median interval %.3f ms, %d samples, %d gaps, %d drops)",
		s.TypicalHz, s.MedianMs, s.Samples, s.Gaps, s.Drops)
}
