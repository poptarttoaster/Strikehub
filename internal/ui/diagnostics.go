package ui

import (
	"fmt"
	"image/color"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
)

// The Diagnostics tab hosts the on-demand polling-rate test. It measures the
// rate at which the mouse actually delivers motion reports to the OS by
// having the daemon read the device's evdev node — read-only, no input
// grab, no setting changes, and completely independent of the HID++ command
// path. The GUI is a thin client: it calls StartPollTest / CancelPollTest /
// PollTestStatus and renders the daemon's snapshots; every number shown
// comes from the daemon's measurement, never from the GUI.
//
// Deliberately not presented as a USB bus analyzer: the graph is the rate
// the host receives (kernel input-layer timestamps), not bus-level timing.

// pollTestView mirrors the daemon's polltest.Status JSON shape. It belongs
// to the state-mirror convention in app.go: the GUI stays a thin client and
// deliberately duplicates the daemon's wire shape. RunID is the daemon-side
// run identifier: CancelPollTest names it, and the daemon checks ownership
// under its runner lock, so a delayed or duplicated cancel can never stop a
// newer test.
type pollTestView struct {
	State     string    `json:"state"`
	RunID     int64     `json:"runId"`
	Device    string    `json:"device"`
	ElapsedMs int64     `json:"elapsedMs"`
	RateHz    float64   `json:"rateHz"`
	TypicalHz float64   `json:"typicalHz"`
	MedianMs  float64   `json:"medianMs"`
	Samples   int       `json:"samples"`
	Graph     []float64 `json:"graph"`
	Gaps      int       `json:"gaps"`
	Drops     int       `json:"drops"`
	Reliable  bool      `json:"reliable"`
	Message   string    `json:"message"`
}

// Test states as served by the daemon (mirror of the daemon's constants).
const (
	pollStateIdle      = "idle"
	pollStateWaiting   = "waiting"
	pollStateRunning   = "running"
	pollStateDone      = "done"
	pollStateCancelled = "cancelled"
	pollStateTimeout   = "timeout"
	pollStateError     = "error"
)

const (
	// pollStatusPeriod is the status refresh cadence while a test runs: a
	// few refreshes per second, independent of the sampling rate (the
	// daemon aggregates the graph into bounded windows; the GUI just draws
	// it).
	pollStatusPeriod = 250 * time.Millisecond

	// graphBarMax caps the bars the graph draws. The daemon emits one bar
	// per 250 ms window, so a 10 s test produces at most 40; the pool has
	// headroom and older windows are dropped if it is ever exceeded.
	graphBarMax = 48
)

// pollActiveState reports whether a state means a test is in flight.
func pollActiveState(s string) bool {
	return s == pollStateWaiting || s == pollStateRunning
}

func (a *App) buildDiagnostics() fyne.CanvasObject {
	a.pollState = wrapText(widget.NewLabel("Press Start test, then move the mouse."))
	a.pollState.TextStyle = fyne.TextStyle{Italic: true}

	a.pollGraph = newRateGraph()

	a.pollStats = wrapText(widget.NewLabel(""))

	a.pollDetail = wrapText(widget.NewLabel(""))
	a.pollDetail.TextStyle = fyne.TextStyle{Italic: true}

	a.pollStart = widget.NewButton("Start test", a.startPollTest)
	a.pollCancel = widget.NewButton("Cancel", a.cancelPollTest)
	a.pollCancel.Disable()

	note := wrapText(widget.NewLabel(
		"Counts the motion reports the kernel actually delivers to the OS (evdev): a report counts only when it carries a non-zero X or Y delta, so button presses, wheel ticks, and idle frames never inflate the number. Queue overruns (SYN_DROPPED) are reported, never counted as motion, and make the result unreliable — move the mouse briskly and continuously so the measurement stays clean. This is the rate the host receives — not a USB bus capture — and it is independent of the configured rate on the Dashboard. The test is read-only: it never grabs the input device, changes a setting, or talks to the mouse over HID++; HID++ replies and battery notifications are never counted."))
	note.TextStyle = fyne.TextStyle{Italic: true}

	card := panel("Polling rate", "what the host actually receives", container.NewVBox(
		a.pollState,
		a.pollGraph,
		a.pollStats,
		a.pollDetail,
		container.NewHBox(a.pollStart, a.pollCancel),
		layoutGap(6),
		note,
	))
	return container.NewVScroll(container.NewPadded(container.NewVBox(card)))
}

// ---------------------------------------------------------------------------
// API plumbing
//
// Errors surface inline in the state line rather than in a modal dialog:
// this diagnostic is expected to fail softly (no device, sparse motion,
// cancel races), and the retry affordance lives in the state line and the
// Start button. That is a deliberate deviation from the mutate/query
// convention, which reserves dialogs for settings mistakes.
// ---------------------------------------------------------------------------

// startPollTest begins a test. The StartPollTest RPC runs off the UI thread
// (the client timeout is 30 s — the GL thread must never block on it). While
// it is in flight pollStarting refuses a second click, and the generation
// guard discards the response should a newer start ever supersede this one.
func (a *App) startPollTest() {
	if a.pollActive.Load() || a.pollStarting.Load() {
		return
	}
	a.pollStarting.Store(true)
	gen := a.pollGen.Add(1)
	// The new run's daemon-side id is unknown until the start response
	// publishes it: a cancel arriving in this window can only record its
	// intent (pollCancelGen) — the hand-back below fires the RPC with the
	// id the response carries.
	a.pollRunID.Store(0)
	a.pollStart.Disable() // in flight: a second click must not double-start
	var st pollTestView
	go func() {
		err := a.client.Call("StartPollTest", nil, &st)
		fyne.Do(func() {
			if a.pollGen.Load() != gen {
				return
			}
			if err != nil {
				a.pollStart.Enable()
				a.pollState.SetText("✖ " + err.Error())
			} else if a.cancelPending(gen) && pollActiveState(st.State) {
				// A cancel was recorded for this generation while the
				// start RPC was in flight, and the daemon started the
				// test anyway: hand it back now, through the same cancel
				// path, naming the run this response just published —
				// and never spawn the watcher. The cancel's own response,
				// not this snapshot, renders the final state.
				a.cancelRun(st.RunID, gen)
			} else {
				a.applyPollStatus(&st)
				if pollActiveState(st.State) {
					// One watcher per test: it polls until the state
					// turns terminal (or the daemon goes away) and never
					// outlives its generation.
					go a.pollTest(gen)
				}
			}
			// Cleared last: readers of pollStarting (the start guard, the
			// cancel guard) then only ever see it false once this response
			// has been fully handled.
			a.pollStarting.Store(false)
		})
	}()
}

// cancelPollTest requests a stop for the run the UI currently knows about.
// It is called from the Cancel button, from tab exit, from hide-to-tray, and
// from the window-close path — any of them may fire while another cancel for
// the same run is already on the wire, so the request coalesces: the intent
// is recorded once per generation and at most one RPC leaves per run.
//
// A cancel that lands while the StartPollTest RPC is still in flight cannot
// fire an RPC yet — the daemon has not published the run id the cancel must
// name — so it records the intent (pollCancelGen) and returns; the start
// handler then hands the test back through cancelRun with the id its own
// response carries. The intent is recorded synchronously, before anything
// else, so a start response or watcher render that still runs cannot
// reactivate a test the user already handed back.
func (a *App) cancelPollTest() {
	if !a.pollActive.Load() && !a.pollStarting.Load() {
		return
	}
	// The generation is captured, not bumped: the daemon flips the state to
	// cancelled, the watcher notices the terminal state and retires, and
	// this cancel's own response must still be allowed to repaint the UI.
	gen := a.pollGen.Load()
	a.pollCancelGen.Store(gen + 1)
	if a.pollCancelSent.Load() == gen {
		// A cancel RPC for this very run is already on the wire (tab
		// exit and hide-to-tray both funnel here): coalesce into it —
		// the daemon treats a repeated cancel of the same run as a
		// harmless no-op anyway, but one RPC per run keeps the wire
		// honest.
		return
	}
	runID := a.pollRunID.Load()
	if runID <= 0 {
		// The start RPC is still in flight: the run id is unknown until
		// its response lands, and the hand-back path fires the cancel
		// then. The intent recorded above is what the hand-back keys on.
		// No in-flight marker is set: none has left the wire.
		return
	}
	// The marker is set only when an RPC is actually fired, so it means
	// strictly "a cancel for this generation is on the wire" — and the
	// response handler lifts it, making a retry possible.
	a.pollCancelSent.Store(gen)
	a.cancelRun(runID, gen)
}

// cancelRun fires one CancelPollTest RPC naming the run to stop, guarded by
// the generation the cancel was requested for. The daemon checks the id
// under its runner lock before cancelling anything, so a delayed or
// duplicated cancel — one that lands after the run it names ended and a
// newer test started — can never stop the newer test: the daemon refuses
// the stale id and the error path below resyncs instead.
func (a *App) cancelRun(runID int64, gen uint64) {
	a.pollCancel.Disable() // in flight: a second click must not double-cancel
	var st pollTestView
	go func() {
		err := a.client.Call("CancelPollTest", map[string]any{"runId": runID}, &st)
		fyne.Do(func() {
			// Lift the in-flight marker first: a retry of the same run
			// (the cancel failed, the test is still active, the user
			// clicks again) must not be coalesced away. Keyed by
			// generation, so a newer start's marker is left alone.
			if a.pollCancelSent.Load() == gen {
				a.pollCancelSent.Store(0)
			}
			if a.pollGen.Load() != gen {
				return
			}
			if err != nil {
				// The test may have ended on its own while the cancel
				// was in flight, or the id is stale: resync from the
				// daemon instead of guessing.
				a.refreshPollStatus()
				return
			}
			a.applyPollStatus(&st)
		})
	}()
}

// cancelPending reports whether a cancel was recorded for gen: the user
// asked for this generation's test to be stopped, so any still-active
// snapshot for it is stale until the cancel's own response lands. Keyed by
// generation: a newer start supersedes the intent, so an old cancel can
// never stop a newer test.
func (a *App) cancelPending(gen uint64) bool {
	return a.pollCancelGen.Load() == gen+1
}

// refreshPollStatus pulls the current test status — used to resync after a
// failed cancel and whenever the daemon state needs re-checking. The
// generation guard discards a response a newer start has superseded. A
// cancel recorded for the generation does not suppress this pull: the
// resync exists precisely for the case where the cancel failed, and an
// active status there is the daemon's current truth, not a stale snapshot —
// applying it re-enables Cancel so the user can retry.
func (a *App) refreshPollStatus() {
	gen := a.pollGen.Load()
	var st pollTestView
	go func() {
		err := a.client.Call("PollTestStatus", nil, &st)
		fyne.Do(func() {
			if a.pollGen.Load() != gen {
				return
			}
			if err != nil {
				a.pollDaemonLost(err)
				return
			}
			a.applyPollStatus(&st)
		})
	}()
}

// pollDaemonLost resets the UI when the daemon stops answering mid-test.
func (a *App) pollDaemonLost(err error) {
	a.pollActive.Store(false)
	a.pollStart.Enable()
	a.pollStart.SetText("Start test")
	a.pollCancel.Disable()
	a.pollState.SetText("✖ Lost contact with the daemon: " + err.Error())
}

// pollTest is the per-test status watcher: it polls the daemon every
// pollStatusPeriod and repaints until the test reaches a terminal state,
// its generation is superseded by a newer start, or the daemon stops
// answering. Spawning one watcher per test — instead of one persistent
// loop — means an idle Diagnostics tab costs nothing and a stale loop can
// never outlive its test.
func (a *App) pollTest(gen uint64) {
	t := time.NewTicker(pollStatusPeriod)
	defer t.Stop()
	for {
		select {
		case <-a.done:
			return
		case <-t.C:
			// A newer start supersedes this watcher; so does a test that
			// already turned terminal (e.g. via a cancel response).
			if a.pollGen.Load() != gen || !a.pollActive.Load() {
				return
			}
			var st pollTestView
			err := a.client.Call("PollTestStatus", nil, &st)
			fyne.Do(func() {
				if a.pollGen.Load() != gen {
					return
				}
				if err != nil {
					a.pollDaemonLost(err)
					return
				}
				// A cancel recorded for this generation deactivated the
				// UI (its response is terminal); a still-active snapshot
				// in flight when the cancel landed is stale: applying it
				// would reactivate the UI and keep the watcher polling a
				// test the user already handed back. A failed cancel
				// leaves pollActive set, so its resync still renders.
				if !a.pollActive.Load() && pollActiveState(st.State) {
					return
				}
				a.applyPollStatus(&st)
			})
			// fyne.Do does not wait: the exit decision reads the RPC
			// result (already filled), not the UI state. A terminal state
			// or a lost daemon retires the watcher.
			if err != nil || !pollActiveState(st.State) {
				return
			}
		}
	}
}

// applyPollStatus renders one snapshot: state line, numbers, graph, and
// button availability. Runs on the UI thread (fyne.Do).
func (a *App) applyPollStatus(st *pollTestView) {
	// Record the run id this snapshot names: the cancel paths fire with
	// it, and the start handler clears it when a new run supersedes the
	// old one. Stored before the render completes, so the final
	// pollActive.Store below publishes it to every reader.
	a.pollRunID.Store(st.RunID)
	active := pollActiveState(st.State)

	switch st.State {
	case pollStateWaiting:
		a.pollState.SetText("Move the mouse to begin")
	case pollStateRunning:
		a.pollState.SetText(fmt.Sprintf("Measuring — %.1f s elapsed", float64(st.ElapsedMs)/1000))
	case pollStateDone:
		if st.Reliable {
			a.pollState.SetText("Test complete")
		} else {
			// The daemon's message carries the exact retry guidance.
			a.pollState.SetText(st.Message)
		}
	case pollStateCancelled:
		a.pollState.SetText("Test cancelled")
	default: // idle, timeout, error: the daemon's message says it best
		if st.Message != "" {
			a.pollState.SetText(st.Message)
		} else {
			a.pollState.SetText("Press Start test, then move the mouse")
		}
	}

	switch {
	case st.State == pollStateRunning:
		a.pollStats.SetText(fmt.Sprintf("Live rate: %.0f Hz · %d frames counted", st.RateHz, st.Samples))
	case st.State == pollStateDone && st.Reliable:
		// Labeled "Measured motion report rate" so it is never confused
		// with the configured rate on the Dashboard.
		a.pollStats.SetText(fmt.Sprintf("Measured motion report rate: %.0f Hz · median report interval %.3f ms · %d samples",
			st.TypicalHz, st.MedianMs, st.Samples))
	case st.State == pollStateDone:
		a.pollStats.SetText(fmt.Sprintf("%d samples · %d gaps · %d drops", st.Samples, st.Gaps, st.Drops))
	default:
		a.pollStats.SetText("")
	}

	if st.Device != "" {
		a.pollDetail.SetText(fmt.Sprintf("%s · gaps: %d · queue overruns: %d", st.Device, st.Gaps, st.Drops))
	} else {
		a.pollDetail.SetText("")
	}

	a.pollGraph.set(st.Graph)

	if active {
		a.pollStart.Disable()
		a.pollCancel.Enable()
	} else {
		a.pollStart.Enable()
		a.pollCancel.Disable()
		if st.State == pollStateDone && !st.Reliable {
			a.pollStart.SetText("Retry test")
		} else {
			a.pollStart.SetText("Start test")
		}
	}

	// The active flag flips only once the render is complete, so every
	// reader — the start/cancel guards, the watcher's tick, the window-close
	// path — sees a state the UI already reflects. On the UI thread this is
	// indistinguishable from storing up front; the ordering also gives the
	// lifecycle tests a synchronization point against the fyne.Do closures
	// they drive (under the test driver those run inline on the RPC
	// goroutine, so wall-clock waits prove nothing under -race).
	a.pollActive.Store(active)
}

// ---------------------------------------------------------------------------
// rateGraph — bar chart of the per-window report rate
// ---------------------------------------------------------------------------

// rateGraph draws one bar per aggregation window, scaled to the peak window
// in the current data. It follows the batteryGauge pattern (custom widget +
// renderer): a fixed pool of bar rectangles is resized on layout, so
// refreshing never reallocates objects.
type rateGraph struct {
	widget.BaseWidget
	values []float64
}

func newRateGraph() *rateGraph {
	g := &rateGraph{}
	g.ExtendBaseWidget(g)
	return g
}

// set replaces the graph data and repaints.
func (g *rateGraph) set(values []float64) {
	if len(values) > graphBarMax {
		values = values[len(values)-graphBarMax:]
	}
	g.values = values
	g.Refresh()
}

func (g *rateGraph) CreateRenderer() fyne.WidgetRenderer {
	track := canvas.NewRectangle(color.NRGBA{0xFF, 0xFF, 0xFF, 0x0D})
	track.CornerRadius = 4
	bars := make([]*canvas.Rectangle, graphBarMax)
	objs := []fyne.CanvasObject{track}
	for i := range bars {
		bars[i] = canvas.NewRectangle(rgb(accent))
		objs = append(objs, bars[i])
	}
	peak := canvas.NewText("", rgb(textMuted))
	peak.TextSize = 10
	objs = append(objs, peak)
	return &rateGraphRenderer{g: g, track: track, bars: bars, peak: peak, objs: objs}
}

type rateGraphRenderer struct {
	g     *rateGraph
	track *canvas.Rectangle
	bars  []*canvas.Rectangle
	peak  *canvas.Text
	objs  []fyne.CanvasObject
}

func (r *rateGraphRenderer) MinSize() fyne.Size { return fyne.NewSize(120, 76) }

func (r *rateGraphRenderer) Objects() []fyne.CanvasObject { return r.objs }

func (r *rateGraphRenderer) Destroy() {}

func (r *rateGraphRenderer) Layout(size fyne.Size) {
	const captionH = 14
	trackH := size.Height - captionH
	if trackH < 8 {
		trackH = 8
	}
	r.track.Resize(fyne.NewSize(size.Width, trackH))
	r.track.Move(fyne.NewPos(0, captionH))
	r.peak.Move(fyne.NewPos(size.Width-r.peak.MinSize().Width, 0))

	n := len(r.g.values)
	peak := 0.0
	for _, v := range r.g.values {
		if v > peak {
			peak = v
		}
	}
	const gap = 2.0
	barW := float32(0)
	if n > 0 && size.Width > 0 {
		barW = (size.Width - gap*float32(n-1)) / float32(n)
		if barW < 1 {
			barW = 1
		}
	}
	for i, bar := range r.bars {
		if i >= n || barW <= 0 {
			bar.Resize(fyne.NewSize(0, 0))
			continue
		}
		// A zero-count window (a motion pause mid-test) still gets a 1 px
		// sliver so the gap stays visible.
		h := float32(1)
		if peak > 0 {
			if hh := trackH * float32(r.g.values[i]/peak); hh > h {
				h = hh
			}
		}
		bar.Resize(fyne.NewSize(barW, h))
		bar.Move(fyne.NewPos(float32(i)*((size.Width-gap*float32(n-1))/float32(n))+float32(i)*gap, captionH+trackH-h))
	}
}

func (r *rateGraphRenderer) Refresh() {
	if n := len(r.g.values); n > 0 {
		peak := 0.0
		for _, v := range r.g.values {
			if v > peak {
				peak = v
			}
		}
		r.peak.Text = fmt.Sprintf("peak %.0f Hz · 250 ms windows", peak)
	} else {
		r.peak.Text = "no data yet"
	}
	r.Layout(r.g.Size())
	canvas.Refresh(r.g)
}
