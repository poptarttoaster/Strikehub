package ui

import (
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
)

// TestGamingWiring is hermetic (no device, no window run): it drives the
// Gaming tab's controls exactly as user input would and asserts the daemon
// requests they produce — the click-setting sliders → SetAnalog (one
// debounced write per side, carrying the final values), the scroll-wheel
// entry → SetBunnyHop (an out-of-range window is rejected), and the sensor
// selector → SetGamingSurface. It also pins the merged tab set: Haptics is
// gone and Gaming takes its slot as one vertically scrollable tab.
//
// Synchronization: under the fyne test driver every fyne.Do closure runs
// inline on the RPC goroutine that queued it (async.EnsureNotMain), so the
// write responses are gated: each mutate goroutine stays blocked on its
// HTTP read for the whole test body, and the test goroutine is the only one
// touching widgets (assertions go through the fake daemon's
// mutex-protected request log — see the note in polltest_lifecycle_test.go).
//
// Draining: the gated writes are released at the end of the body — and,
// should the body fail early, by the cleanup registered below — against a
// responder that answers a benign empty snapshot, with the snapshot
// updaters replaced up front by a counting no-op. Each released goroutine
// then writes only a.snap (under snapMu) and the counter: no widget, no
// error dialog, no overlay. The test waits for all of them to finish
// before returning, so nothing outlives it to race with the next test.
func TestGamingWiring(t *testing.T) {
	fd, client := newFakePollDaemon(t)
	fd.responder = func(method string, n int) (any, string) {
		// A benign empty snapshot: released mutate goroutines run
		// applySnapshot against the counting no-op updaters below, so
		// no widget is ever touched off the test goroutine. No
		// t.Errorf here — the responder runs on daemon goroutines.
		return stateSnapshot{}, ""
	}
	fd.gateResponse("SetAnalog")
	fd.gateResponse("SetBunnyHop")
	fd.gateResponse("SetGamingSurface")

	a := newPollTestApp(t, client)

	// Counting no-op updaters: the snapshot applications below must not
	// repaint widgets from RPC goroutines (the view logic itself is
	// covered by TestHapticsModeViews and TestContentMinSizes).
	var applied atomic.Int32
	a.updaters = []func(stateSnapshot){
		func(stateSnapshot) { applied.Add(1) },
	}

	// Drain: release any gated writes still held and wait for every
	// mutate goroutine to finish applying, so none outlives the test.
	// Registered after the fake daemon's cleanup, so it runs before the
	// server shuts down (cleanups are LIFO). On the passing path the
	// body has already drained everything and this returns at once.
	t.Cleanup(func() {
		want := fd.count("SetAnalog") + fd.count("SetBunnyHop") + fd.count("SetGamingSurface")
		fd.release("SetAnalog")
		fd.release("SetBunnyHop")
		fd.release("SetGamingSurface")
		deadline := time.Now().Add(3 * time.Second)
		for applied.Load() < int32(want) {
			if time.Now().After(deadline) {
				t.Errorf("drain timed out: %d of %d mutate goroutines finished",
					applied.Load(), want)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})

	// --- the merged tab set ---
	var names []string
	for _, ti := range a.tabs.Items {
		names = append(names, ti.Text)
	}
	want := []string{"Dashboard", "Profiles", "Buttons", "Gaming", "Diagnostics", "Settings"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("tab set: got %v, want %v", names, want)
	}
	sc, ok := a.tabs.Items[3].Content.(*container.Scroll)
	if !ok || sc.Direction != fyne.ScrollVerticalOnly {
		t.Errorf("Gaming must be one vertically scrollable tab, got %T", a.tabs.Items[3].Content)
	}

	// --- click settings: left click ---
	// Each SetValue fires the debounced scheduler; the debounce replaces
	// pending calls, so one SetAnalog carries the final values.
	a.anaL.actSlider.SetValue(8)
	a.anaL.rtSlider.SetValue(4)
	a.anaL.hapSlider.SetValue(0)
	waitPollCond(t, 3*time.Second, "the debounced left-click SetAnalog to reach the daemon", func() bool {
		return fd.count("SetAnalog") == 1
	})
	body := fd.lastBody(t, "SetAnalog")
	if got := bodyNum(t, body, "button"); got != 0 {
		t.Errorf("SetAnalog button: got %v, want 0 (left)", got)
	}
	set, _ := body["set"].(map[string]any)
	if set == nil {
		t.Fatalf("SetAnalog body has no set object: %v", body)
	}
	assertBodyNum(t, "actuation", set, 8)
	assertBodyNum(t, "rapid", set, 4)
	assertBodyNum(t, "haptics", set, 0)

	// --- click settings: right click (separate debouncer) ---
	a.anaR.actSlider.SetValue(7)
	a.anaR.rtSlider.SetValue(3)
	a.anaR.hapSlider.SetValue(2)
	waitPollCond(t, 3*time.Second, "the debounced right-click SetAnalog to reach the daemon", func() bool {
		return fd.count("SetAnalog") == 2
	})
	body = fd.lastBody(t, "SetAnalog")
	if got := bodyNum(t, body, "button"); got != 1 {
		t.Errorf("SetAnalog button: got %v, want 1 (right)", got)
	}
	set, _ = body["set"].(map[string]any)
	if set == nil {
		t.Fatalf("SetAnalog body has no set object: %v", body)
	}
	assertBodyNum(t, "actuation", set, 7)
	assertBodyNum(t, "rapid", set, 3)
	assertBodyNum(t, "haptics", set, 2)

	// --- scroll wheel: a valid window writes; an invalid one is rejected ---
	// SetText fires OnChanged exactly like typed input does.
	a.bhopEntry.SetText("250")
	waitPollCond(t, 3*time.Second, "the debounced SetBunnyHop to reach the daemon", func() bool {
		return fd.count("SetBunnyHop") == 1
	})
	assertBodyNum(t, "ms", fd.lastBody(t, "SetBunnyHop"), 250)
	a.bhopEntry.SetText("25") // out of range: the scheduler must not write
	time.Sleep(debounceDelay + 100*time.Millisecond)
	if n := fd.count("SetBunnyHop"); n != 1 {
		t.Errorf("invalid window 25 must not produce a request: got %d SetBunnyHop calls", n)
	}

	// --- sensor: the surface selector writes immediately ---
	a.surfaceSel.SetSelectedIndex(1) // "On"
	waitPollCond(t, 3*time.Second, "SetGamingSurface to reach the daemon", func() bool {
		return fd.count("SetGamingSurface") == 1
	})
	assertBodyNum(t, "mode", fd.lastBody(t, "SetGamingSurface"), 1)

	// --- drain the gated writes ---
	// Four mutate goroutines are parked on the gates: one per click side,
	// one for the bunny-hop window, one for the surface mode. Release
	// them and wait for every one to finish applying, so none outlives
	// the test.
	fd.release("SetAnalog")
	fd.release("SetBunnyHop")
	fd.release("SetGamingSurface")
	waitPollCond(t, 3*time.Second, "all mutate goroutines to finish applying", func() bool {
		return applied.Load() == 4
	})
}

// TestSensorRowOrder pins the Sensor card's layout: the lift-off distance
// row comes before the gaming surface row, and both rows carry the
// feature's real name as a high-importance label — rendered in the accent
// colour by accentTheme — so the names stand out from the hint text.
func TestSensorRowOrder(t *testing.T) {
	_, client := newFakePollDaemon(t)
	a := newPollTestApp(t, client)

	sc, ok := a.tabs.Items[3].Content.(*container.Scroll)
	if !ok {
		t.Fatalf("Gaming tab content: got %T, want *container.Scroll", a.tabs.Items[3].Content)
	}
	var labels []*widget.Label
	collectLabels(sc.Content, &labels)

	lodIdx, surfIdx := -1, -1
	for i, l := range labels {
		switch l.Text {
		case "Lift-Off Distance":
			lodIdx = i
		case "Gaming Surface Mode":
			surfIdx = i
		}
	}
	if lodIdx < 0 || surfIdx < 0 {
		var got []string
		for _, l := range labels {
			got = append(got, l.Text)
		}
		t.Fatalf("sensor row labels missing: got %v", got)
	}
	if lodIdx > surfIdx {
		t.Errorf("lift-off distance row must come before gaming surface mode: lod at %d, surface at %d", lodIdx, surfIdx)
	}
	for _, i := range []int{lodIdx, surfIdx} {
		if got := labels[i].Importance; got != widget.HighImportance {
			t.Errorf("label %q: Importance = %v, want widget.HighImportance", labels[i].Text, got)
		}
	}
}

// collectLabels walks a widget tree collecting labels in tree order. Every
// layout container in the tab (VBox, Padded, Stack, Border) is a plain
// *fyne.Container whose children live in Objects; the scroll wrapper
// exposes its child as Content.
func collectLabels(obj fyne.CanvasObject, out *[]*widget.Label) {
	switch o := obj.(type) {
	case *widget.Label:
		*out = append(*out, o)
	case *fyne.Container:
		for _, c := range o.Objects {
			collectLabels(c, out)
		}
	case *container.Scroll:
		collectLabels(o.Content, out)
	}
}

// assertBodyNum checks that a request-body field holds the wanted number.
func assertBodyNum(t *testing.T, key string, body map[string]any, want float64) {
	t.Helper()
	if got := bodyNum(t, body, key); got != want {
		t.Errorf("%s: got %v, want %v", key, got, want)
	}
}

// bodyNum reads a JSON number field, failing the test when missing.
func bodyNum(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("field %s missing or not a number in %v", key, m)
	}
	return v
}
