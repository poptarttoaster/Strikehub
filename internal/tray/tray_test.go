package tray

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// The tests in this file are hermetic (review M3): the Tray talks to a
// fake backend instead of fyne.io/systray, so overlapping readiness,
// updates and shutdown can be exercised without a session bus, a display
// or hardware. The invariant under test: every menu-touching path
// (readiness, builds, updates, teardown) is serialized — two builds must
// never interleave ResetMenu/AddMenuItem calls, because the backend
// closes a removed item's click channel and a double close crashes —
// and callbacks may reenter daemon code without holding a tray lock.

// fakeBackend is a backend that records operations and can block menu
// adds on a test-controlled gate to force overlapping scenarios.
type fakeBackend struct {
	mu   sync.Mutex
	ops  []string
	live []*fakeEntry

	gate    chan struct{} // non-nil: menu adds block until closed
	gateHit chan struct{} // closed when the first gated call arrives
	once    sync.Once

	lastTooltip string
}

func (f *fakeBackend) record(op string) {
	f.mu.Lock()
	f.ops = append(f.ops, op)
	f.mu.Unlock()
}

func (f *fakeBackend) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ops...)
}

// gateWait blocks menu-add calls until the test closes the gate; the
// test learns about the first blocked call via gateHit. The wait happens
// outside f.mu so log() stays readable while a build is blocked.
func (f *fakeBackend) gateWait() {
	if f.gate == nil {
		return
	}
	f.once.Do(func() { close(f.gateHit) })
	<-f.gate
}

func (f *fakeBackend) SetOnTapped(func()) { f.record("tapped") }

func (f *fakeBackend) Run(onReady, onExit func()) (func(), func()) {
	f.record("run")
	return func() { f.record("start") }, func() {
		f.record("stop")
		// The real backend runs the exit callback synchronously inside
		// stop(); mirror that so the deadlock-freedom of onExit under
		// buildMu is exercised (review M3).
		onExit()
	}
}

func (f *fakeBackend) SetIcon([]byte)  { f.record("icon") }
func (f *fakeBackend) SetTitle(string) { f.record("title") }

func (f *fakeBackend) SetTooltip(tip string) {
	f.mu.Lock()
	f.lastTooltip = tip
	f.mu.Unlock()
	f.record("tooltip")
}

func (f *fakeBackend) ResetMenu() {
	f.mu.Lock()
	for _, e := range f.live {
		e.closeLocked()
	}
	f.live = nil
	f.ops = append(f.ops, "reset")
	f.mu.Unlock()
}

func (f *fakeBackend) AddMenuItem(title, tooltip string) menuEntry {
	f.gateWait()
	return f.add(title, false, false, false)
}

func (f *fakeBackend) AddMenuItemCheckbox(title, tooltip string, checked bool) menuEntry {
	f.gateWait()
	return f.add(title, checked, false, true)
}

func (f *fakeBackend) AddSeparator() { f.record("sep") }

// add records one menu item and registers it so ResetMenu closes it,
// mirroring the real backend's Remove-on-reset behaviour. Checkbox items
// are recorded as "check:<title>:<checked>" so the op log grammar can
// verify the rendered check state.
func (f *fakeBackend) add(title string, checked, sub, checkbox bool) *fakeEntry {
	e := &fakeEntry{be: f, title: title, checked: checked, clicked: make(chan struct{})}
	var op string
	switch {
	case sub:
		op = "sub:" + title
	case checkbox:
		op = fmt.Sprintf("check:%s:%t", title, checked)
	default:
		op = "add:" + title
	}
	f.mu.Lock()
	f.ops = append(f.ops, op)
	f.live = append(f.live, e)
	f.mu.Unlock()
	return e
}

// fakeEntry is one menu item in the fake backend.
type fakeEntry struct {
	be        *fakeBackend
	title     string
	checked   bool
	disabled  bool
	lastTitle string
	clicked   chan struct{}
	closed    bool // set by the backend's ResetMenu
}

func (e *fakeEntry) AddMenuItem(title, tooltip string) menuEntry {
	return e.be.add(title, false, true, false)
}

func (e *fakeEntry) AddMenuItemCheckbox(title, tooltip string, checked bool) menuEntry {
	return e.be.add(title, checked, true, true)
}

func (e *fakeEntry) Disable() {
	e.be.mu.Lock()
	e.disabled = true
	e.be.mu.Unlock()
}

func (e *fakeEntry) SetTitle(title string) {
	e.be.mu.Lock()
	e.lastTitle = title
	e.be.mu.Unlock()
}

func (e *fakeEntry) Clicked() <-chan struct{} { return e.clicked }

// closeLocked closes the click channel under the backend lock, exactly
// like the real backend's MenuItem.Remove.
func (e *fakeEntry) closeLocked() {
	if !e.closed {
		e.closed = true
		close(e.clicked)
	}
}

// ---------------------------------------------------------------------------
// Op-log grammar helpers
// ---------------------------------------------------------------------------

// buildSegments splits the op log into per-build segments. Ops outside the
// top-level build grammar (icon/title/tooltip/run/start/stop/tapped and
// submenu children) are filtered; every segment starts with "reset".
func buildSegments(ops []string) [][]string {
	var segs [][]string
	cur := []string{}
	flush := func() {
		if len(cur) > 0 {
			segs = append(segs, cur)
		}
		cur = nil
	}
	for _, op := range ops {
		switch {
		case op == "reset":
			flush()
			cur = []string{"reset"}
		case strings.HasPrefix(op, "sub:"),
			op == "icon", op == "title", op == "tooltip",
			op == "run", op == "start", op == "stop", op == "tapped":
			// not part of the top-level build grammar
		default:
			cur = append(cur, op)
		}
	}
	flush()
	return segs
}

// expectedTopLevel is the exact top-level op sequence one buildMenu call
// produces for state s (submenu children filtered out of the log).
func expectedTopLevel(s State) []string {
	return []string{
		"reset",
		"add:Open StrikeHub",
		"add:Reapply settings",
		"sep",
		fmt.Sprintf("check:Onboard mode:%t", s.Mode == 1),
		fmt.Sprintf("check:Software mode:%t", s.Mode == 2),
		"sep",
		"add:Profiles",
		"sep",
		"add:Battery: …",
		"add:…",
		"sep",
		"add:Exit",
	}
}

// checkWellFormed validates one build segment structurally, for cases
// where the exact state order is nondeterministic (concurrent updates).
func checkWellFormed(t *testing.T, seg []string) {
	t.Helper()
	if len(seg) == 0 || seg[0] != "reset" {
		t.Fatalf("segment must start with reset: %v", seg)
	}
	i := 1
	expect := func(want string) {
		t.Helper()
		if i >= len(seg) {
			t.Fatalf("segment truncated at op %d, want %q (full: %v)", i, want, seg)
		}
		if seg[i] != want {
			t.Fatalf("segment op %d = %q, want %q (full: %v)", i, seg[i], want, seg)
		}
		i++
	}
	expectPrefix := func(want string) {
		t.Helper()
		if i >= len(seg) || !strings.HasPrefix(seg[i], want) {
			t.Fatalf("segment op %d = %q, want prefix %q (full: %v)", i, seg[i], want, seg)
		}
		i++
	}
	expect("add:Open StrikeHub")
	expect("add:Reapply settings")
	expect("sep")
	expectPrefix("check:Onboard mode:")
	expectPrefix("check:Software mode:")
	expect("sep")
	expect("add:Profiles")
	expect("sep")
	expect("add:Battery: …")
	expect("add:…")
	if i < len(seg) && strings.HasPrefix(seg[i], "add:⚠") {
		i++ // optional error item
	}
	expect("sep")
	expect("add:Exit")
	if i != len(seg) {
		t.Fatalf("trailing ops in segment: %v", seg[i:])
	}
}

func equalOps(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func countResets(ops []string) int {
	n := 0
	for _, op := range ops {
		if op == "reset" {
			n++
		}
	}
	return n
}

// await fails the test if done does not close within a generous timeout.
func await(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not finish — deadlock suspected (review M3)", what)
	}
}

// findEntry returns the live entry with the given title.
func findEntry(t *testing.T, f *fakeBackend, title string) *fakeEntry {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.live {
		if e.title == title {
			return e
		}
	}
	t.Fatalf("no live entry %q; live: %v", title, liveTitles(f))
	return nil
}

func liveTitles(f *fakeBackend) []string {
	var titles []string
	for _, e := range f.live {
		titles = append(titles, e.title)
	}
	return titles
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestTrayUpdateBeforeReady: an Update before readiness only stores the
// state; onReady then builds exactly that state, and applyInfo still
// reaches the items and tooltip through the backend seam.
func TestTrayUpdateBeforeReady(t *testing.T) {
	f := &fakeBackend{}
	tr := New(Callbacks{})
	tr.be = f

	st := State{
		Connected:      true,
		DeviceName:     "PRO X2 SUPERSTRIKE",
		BatteryPercent: 57,
		BatteryOK:      true,
		Mode:           1,
		ModeName:       "Onboard",
	}
	tr.Update(st)
	if ops := f.log(); len(ops) != 0 {
		t.Errorf("Update before readiness must not touch the backend: %v", ops)
	}

	tr.onReady()

	segs := buildSegments(f.log())
	if len(segs) != 1 {
		t.Fatalf("want exactly one build, got %d: %v", len(segs), f.log())
	}
	if !equalOps(segs[0], expectedTopLevel(st)) {
		t.Errorf("build mismatch:\n got %v\nwant %v", segs[0], expectedTopLevel(st))
	}

	batt := findEntry(t, f, "Battery: …")
	if batt.lastTitle != "Battery: 57%" {
		t.Errorf("battery title = %q, want %q", batt.lastTitle, "Battery: 57%")
	}
	status := findEntry(t, f, "…")
	if status.lastTitle != "PRO X2 SUPERSTRIKE · Onboard" {
		t.Errorf("status title = %q, want %q", status.lastTitle, "PRO X2 SUPERSTRIKE · Onboard")
	}
	f.mu.Lock()
	tooltip := f.lastTooltip
	f.mu.Unlock()
	if !strings.Contains(tooltip, "Battery 57%") {
		t.Errorf("tooltip must carry the battery level: %q", tooltip)
	}
}

// TestTrayOverlappingReadyAndUpdate pins review M3: the backend fires
// onReady on its own goroutine, so it can overlap an Update. The update
// must wait for the in-flight build instead of interleaving a second
// ResetMenu into it (the old code could double-close a removed item's
// click channel and crash).
func TestTrayOverlappingReadyAndUpdate(t *testing.T) {
	f := &fakeBackend{gate: make(chan struct{}), gateHit: make(chan struct{})}
	tr := New(Callbacks{})
	tr.be = f

	readyDone := make(chan struct{})
	go func() { tr.onReady(); close(readyDone) }()
	<-f.gateHit // the readiness build is blocked mid-build, holding buildMu

	updateDone := make(chan struct{})
	want := State{Connected: true, Mode: 2, ModeName: "Software"}
	go func() { tr.Update(want); close(updateDone) }()

	select {
	case <-updateDone:
		t.Error("Update must wait for an in-flight build to finish (review M3)")
	case <-time.After(150 * time.Millisecond):
	}
	// Still exactly one build started: the update could not slip a
	// second ResetMenu into the blocked one.
	if n := countResets(f.log()); n != 1 {
		t.Errorf("want 1 reset while the build is blocked, got %d: %v", n, f.log())
	}

	close(f.gate)
	await(t, readyDone, "onReady")
	await(t, updateDone, "Update")

	segs := buildSegments(f.log())
	if len(segs) != 2 {
		t.Fatalf("want two serialized builds, got %d: %v", len(segs), f.log())
	}
	if !equalOps(segs[0], expectedTopLevel(State{})) {
		t.Errorf("first build (readiness snapshot) mismatch:\n got %v\nwant %v", segs[0], expectedTopLevel(State{}))
	}
	if !equalOps(segs[1], expectedTopLevel(want)) {
		t.Errorf("second build (pending update) mismatch:\n got %v\nwant %v", segs[1], expectedTopLevel(want))
	}
}

// TestTrayConcurrentUpdates: a burst of Updates from the daemon's refresh
// loop, overlapping each other and a rebuild, must serialize cleanly —
// every build segment is well-formed, the final menu reflects the last
// state, and nothing races or deadlocks (run under -race).
func TestTrayConcurrentUpdates(t *testing.T) {
	f := &fakeBackend{}
	tr := New(Callbacks{})
	tr.be = f
	tr.onReady()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tr.Update(State{
				Connected: i%2 == 0,
				Mode:      1 + i%2,
				ModeName:  []string{"Onboard", "Software"}[i%2],
			})
		}(i)
	}
	final := State{Connected: true, Mode: 2, ModeName: "Software"}
	wg.Wait()
	tr.Update(final) // deterministic last state: differs from every burst state

	segs := buildSegments(f.log())
	if len(segs) < 2 {
		t.Fatalf("want at least the initial build plus one rebuild, got %d: %v", len(segs), f.log())
	}
	for _, seg := range segs {
		checkWellFormed(t, seg)
	}
	if !equalOps(segs[len(segs)-1], expectedTopLevel(final)) {
		t.Errorf("final build mismatch:\n got %v\nwant %v", segs[len(segs)-1], expectedTopLevel(final))
	}
}

// TestTrayStopDuringBuild pins review M3's teardown half: Stop must not
// tear the tray down while a build is in flight (the backend removes
// menu items on exit — overlapping a build could double-close a click
// channel). The exit callback runs synchronously inside stop() and must
// not deadlock on the build lock.
func TestTrayStopDuringBuild(t *testing.T) {
	f := &fakeBackend{gate: make(chan struct{}), gateHit: make(chan struct{})}
	tr := New(Callbacks{})
	tr.be = f
	tr.Run()

	readyDone := make(chan struct{})
	go func() { tr.onReady(); close(readyDone) }()
	<-f.gateHit // build in flight, holding buildMu

	stopDone := make(chan struct{})
	go func() { tr.Stop(); close(stopDone) }()

	select {
	case <-stopDone:
		t.Error("Stop must wait for an in-flight build to finish (review M3)")
	case <-time.After(150 * time.Millisecond):
	}
	for _, op := range f.log() {
		if op == "stop" {
			t.Error("backend stop ran while a build was in flight")
		}
	}

	close(f.gate)
	await(t, readyDone, "onReady")
	await(t, stopDone, "Stop")

	ops := f.log()
	if len(ops) == 0 || ops[len(ops)-1] != "stop" {
		t.Errorf("backend stop must be the last operation, got %v", ops)
	}
	tr.mu.Lock()
	ready := tr.ready
	tr.mu.Unlock()
	if ready {
		t.Error("onExit must have cleared readiness (it runs inside stop)")
	}

	// A second Stop is a no-op: the stop func was consumed.
	before := len(f.log())
	tr.Stop()
	if after := len(f.log()); after != before {
		t.Errorf("second Stop must not touch the backend: %v", f.log()[before:])
	}
}

// TestTrayStopWithoutRun: Stop before Run must be a harmless no-op.
func TestTrayStopWithoutRun(t *testing.T) {
	f := &fakeBackend{}
	tr := New(Callbacks{})
	tr.be = f
	tr.Stop()
	if ops := f.log(); len(ops) != 0 {
		t.Errorf("Stop without Run must not touch the backend: %v", ops)
	}
}

// TestTrayCallbackReenters pins review M3's callback contract: a menu
// click runs the callback without holding any tray lock, so the callback
// may reenter daemon code — including the tray's own Update — without
// deadlocking. The rebuild triggered by the reentry closes the clicked
// item's channel (the old code's crash vector), ending its watch
// goroutine.
func TestTrayCallbackReenters(t *testing.T) {
	var tr *Tray
	reentryDone := make(chan struct{})
	f := &fakeBackend{}
	tr = New(Callbacks{
		Exit: func() {
			// Reenter the tray from the callback: this must not
			// deadlock, and the rebuild must close the clicked
			// item's channel cleanly.
			tr.Update(State{Connected: true, Mode: 2, ModeName: "Software"})
			close(reentryDone)
		},
	})
	tr.be = f
	tr.Run()
	tr.onReady()

	exit := findEntry(t, f, "Exit")
	exit.clicked <- struct{}{} // fire the callback on the watch goroutine

	await(t, reentryDone, "callback reentry")

	f.mu.Lock()
	closed := exit.closed
	f.mu.Unlock()
	if !closed {
		t.Error("rebuild must close the clicked item's channel (watch goroutine ends)")
	}

	segs := buildSegments(f.log())
	if len(segs) != 2 {
		t.Fatalf("want the initial build plus the reentry rebuild, got %d: %v", len(segs), f.log())
	}
	want := State{Connected: true, Mode: 2, ModeName: "Software"}
	if !equalOps(segs[1], expectedTopLevel(want)) {
		t.Errorf("reentry rebuild mismatch:\n got %v\nwant %v", segs[1], expectedTopLevel(want))
	}
}

// TestTraySignatureSkip: an Update whose signature matches the last
// build only rewrites the info items — no second ResetMenu.
func TestTraySignatureSkip(t *testing.T) {
	f := &fakeBackend{}
	tr := New(Callbacks{})
	tr.be = f
	st := State{Connected: true, Mode: 1, ModeName: "Onboard", BatteryPercent: 30, BatteryOK: true}
	tr.onReady()  // builds the zero state first…
	tr.Update(st) // …then this rebuilds for st
	tr.Update(st) // identical signature: cosmetic refresh only

	segs := buildSegments(f.log())
	if len(segs) != 2 {
		t.Fatalf("want two builds (initial + state change), got %d: %v", len(segs), f.log())
	}
	if !equalOps(segs[1], expectedTopLevel(st)) {
		t.Errorf("state-change build mismatch:\n got %v\nwant %v", segs[1], expectedTopLevel(st))
	}
	// The third Update must not have added a third reset: count above.
}
