// Package tray implements the StrikeHub status-notifier (tray) icon using
// fyne.io/systray, whose Linux backend is pure Go over DBus (SNI +
// dbusmenu) — no GTK/toolkit dependency, matching the daemon's constraints.
//
// The tray degrades gracefully: if no session bus is available the icon
// simply never appears and Update/Stop are no-ops.
package tray

import (
	_ "embed"
	"fmt"
	"strings"
	"sync"

	"fyne.io/systray"
)

//go:embed icon.png
var iconPNG []byte

// ProfileView is one onboard profile as shown in the tray menu.
type ProfileView struct {
	Slot    int
	Name    string
	Enabled bool
	Active  bool
}

// State is everything the tray needs to render itself.
type State struct {
	Connected      bool
	DeviceName     string
	BatteryPercent int
	BatteryOK      bool
	Charging       bool
	Mode           int // 1 = onboard, 2 = software
	ModeName       string
	ActiveSlot     int
	Profiles       []ProfileView
	LastError      string
}

// Callbacks the tray menu invokes.
type Callbacks struct {
	Open    func()         // "Open StrikeHub"
	Reapply func()         // "Reapply settings"
	SetMode func(mode int) // onboard/software toggle
	Switch  func(slot int) // profile submenu item
	Refresh func()         // "Refresh" in the profiles submenu
	Exit    func()         // "Exit"
}

// backend is the tray backend seam (review M3): every status-notifier
// operation goes through it. The production implementation delegates to
// fyne.io/systray; tests substitute a fake so overlapping readiness,
// updates and shutdown can be exercised without a session bus.
type backend interface {
	SetOnTapped(f func())
	// Run registers the tray and returns the start/stop funcs; onReady
	// fires on the backend's own goroutine once the icon is exported.
	Run(onReady, onExit func()) (start, stop func())
	SetIcon(png []byte)
	SetTitle(title string)
	SetTooltip(tip string)
	ResetMenu()
	AddMenuItem(title, tooltip string) menuEntry
	AddMenuItemCheckbox(title, tooltip string, checked bool) menuEntry
	AddSeparator()
}

// menuEntry is one menu item, top-level or nested in a submenu. The
// AddMenuItem/AddMenuItemCheckbox methods add child items (the real
// backend maps them to AddSubMenuItem/AddSubMenuItemCheckbox on the
// parent item).
type menuEntry interface {
	AddMenuItem(title, tooltip string) menuEntry
	AddMenuItemCheckbox(title, tooltip string, checked bool) menuEntry
	Disable()
	SetTitle(title string)
	// Clicked returns the item's click channel. The backend closes it
	// when the item is removed by a menu rebuild, which ends the watch
	// goroutine (see Tray.watch).
	Clicked() <-chan struct{}
}

// systrayBackend delegates every call to fyne.io/systray's package-level
// API (Linux backend: pure Go over DBus, no toolkit dependency).
type systrayBackend struct{}

func (systrayBackend) SetOnTapped(f func()) { systray.SetOnTapped(f) }
func (systrayBackend) Run(onReady, onExit func()) (func(), func()) {
	return systray.RunWithExternalLoop(onReady, onExit)
}
func (systrayBackend) SetIcon(png []byte)    { systray.SetIcon(png) }
func (systrayBackend) SetTitle(t string)     { systray.SetTitle(t) }
func (systrayBackend) SetTooltip(tip string) { systray.SetTooltip(tip) }
func (systrayBackend) ResetMenu()            { systray.ResetMenu() }
func (systrayBackend) AddMenuItem(title, tooltip string) menuEntry {
	return systrayEntry{systray.AddMenuItem(title, tooltip)}
}
func (systrayBackend) AddMenuItemCheckbox(title, tooltip string, checked bool) menuEntry {
	return systrayEntry{systray.AddMenuItemCheckbox(title, tooltip, checked)}
}
func (systrayBackend) AddSeparator() { systray.AddSeparator() }

// systrayEntry adapts a *systray.MenuItem to the menuEntry seam.
type systrayEntry struct{ item *systray.MenuItem }

func (e systrayEntry) AddMenuItem(title, tooltip string) menuEntry {
	return systrayEntry{e.item.AddSubMenuItem(title, tooltip)}
}
func (e systrayEntry) AddMenuItemCheckbox(title, tooltip string, checked bool) menuEntry {
	return systrayEntry{e.item.AddSubMenuItemCheckbox(title, tooltip, checked)}
}
func (e systrayEntry) Disable()                 { e.item.Disable() }
func (e systrayEntry) SetTitle(title string)    { e.item.SetTitle(title) }
func (e systrayEntry) Clicked() <-chan struct{} { return e.item.ClickedCh }

// Tray wraps the systray icon. It is safe for concurrent use.
type Tray struct {
	cb Callbacks
	be backend

	// mu guards the state fields below; buildMu serializes everything
	// that touches the menu (readiness, builds, updates, teardown) —
	// review M3: overlapping builds used to interleave ResetMenu calls,
	// and the backend closes a removed item's ClickedCh, so two
	// concurrent resets could double-close it and crash.
	mu         sync.Mutex
	buildMu    sync.Mutex
	ready      bool
	started    bool
	state      State
	sig        string // structural signature of the last built menu
	modeItem   [3]menuEntry
	battItem   menuEntry
	statusItem menuEntry
	errItem    menuEntry
	start      func()
	stop       func()
}

// New creates a tray (without starting it).
func New(cb Callbacks) *Tray {
	return &Tray{cb: cb, be: systrayBackend{}}
}

// Run registers the tray icon. It returns immediately; menu callbacks fire
// on DBus event goroutines.
func (t *Tray) Run() {
	t.mu.Lock()
	if t.started {
		t.mu.Unlock()
		return
	}
	t.started = true
	t.mu.Unlock()

	// Tray-first behaviour: a left-click on the icon opens the window.
	// systray flips ItemIsMenu to false once a tap handler is set, and
	// Plasma then sends Activate on left-click instead of popping the menu;
	// right-click still shows the registered dbusmenu (Plasma imports it
	// directly, the ContextMenu() method is only a dbusmenu-less fallback),
	// so the menu stays fully reachable.
	if t.cb.Open != nil {
		t.be.SetOnTapped(t.cb.Open)
	}

	start, stop := t.be.Run(t.onReady, t.onExit)
	t.mu.Lock()
	t.start = start
	t.stop = stop
	t.mu.Unlock()
	start()
}

// Stop removes the tray icon (best effort).
func (t *Tray) Stop() {
	t.mu.Lock()
	stop := t.stop
	t.stop = nil
	t.mu.Unlock()
	if stop == nil {
		return
	}
	// Serialize teardown against in-flight builds (review M3): the
	// backend removes menu items when the tray exits, which must not
	// overlap a build. onExit runs synchronously inside stop() and only
	// takes mu, so holding buildMu here cannot deadlock.
	t.buildMu.Lock()
	defer t.buildMu.Unlock()
	stop()
}

// Update refreshes icon state. Structural changes (connection, mode, profile
// list, active slot) rebuild the menu; cosmetic changes only rewrite the
// info items and tooltip.
func (t *Tray) Update(s State) {
	t.mu.Lock()
	t.state = s
	ready := t.ready
	t.mu.Unlock()
	if !ready {
		return // onReady will apply the pending state
	}
	t.refreshMenu()
}

func (t *Tray) onReady() {
	// Serialize readiness against updates and teardown (review M3): the
	// backend fires onReady on its own goroutine, so it can overlap an
	// Update from the daemon's refresh loop.
	t.buildMu.Lock()
	defer t.buildMu.Unlock()
	t.be.SetIcon(iconPNG)
	t.be.SetTitle("StrikeHub")
	t.mu.Lock()
	t.ready = true
	s := t.state
	t.mu.Unlock()
	t.buildMenu(s)
	t.applyInfo(s)
}

func (t *Tray) onExit() {
	// No buildMu here: the real backend runs onExit synchronously
	// inside stop(), which Stop calls while holding buildMu — taking
	// it here would deadlock. The exit path touches no menu items, so
	// mu alone is enough.
	t.mu.Lock()
	t.ready = false
	t.mu.Unlock()
}

// signature captures everything that changes the menu structure.
func (s State) signature() string {
	var b strings.Builder
	fmt.Fprintf(&b, "c=%t;m=%d;a=%d;", s.Connected, s.Mode, s.ActiveSlot)
	for _, p := range s.Profiles {
		fmt.Fprintf(&b, "p%d=%t/%t;", p.Slot, p.Enabled, p.Active)
	}
	if s.LastError != "" {
		b.WriteString("e=1;")
	}
	return b.String()
}

func (t *Tray) refreshMenu() {
	// The whole refresh is serialized (review M3): overlapping refreshes
	// used to interleave ResetMenu/AddMenuItem calls on the backend.
	t.buildMu.Lock()
	defer t.buildMu.Unlock()
	t.mu.Lock()
	if !t.ready {
		t.mu.Unlock()
		return // torn down mid-flight; nothing to rebuild
	}
	s := t.state
	need := t.sig != s.signature() || t.modeItem[0] == nil
	t.mu.Unlock()
	if need {
		t.buildMenu(s)
	}
	t.applyInfo(s)
}

func (t *Tray) buildMenu(s State) {
	t.be.ResetMenu()

	open := t.be.AddMenuItem("Open StrikeHub", "Show the StrikeHub control panel")
	go t.watch(open, func() {
		if t.cb.Open != nil {
			t.cb.Open()
		}
	})
	re := t.be.AddMenuItem("Reapply settings", "Push the current settings to the mouse again")
	go t.watch(re, func() {
		if t.cb.Reapply != nil {
			t.cb.Reapply()
		}
	})

	t.be.AddSeparator()

	onboard := t.be.AddMenuItemCheckbox("Onboard mode", "Settings live in the mouse's onboard memory", s.Mode == 1)
	software := t.be.AddMenuItemCheckbox("Software mode", "StrikeHub keeps settings and applies them on connect", s.Mode == 2)
	go t.watch(onboard, func() {
		if t.cb.SetMode != nil {
			t.cb.SetMode(1)
		}
	})
	go t.watch(software, func() {
		if t.cb.SetMode != nil {
			t.cb.SetMode(2)
		}
	})

	t.be.AddSeparator()

	profiles := t.be.AddMenuItem("Profiles", "Switch the active onboard profile")
	for _, p := range s.Profiles {
		title := fmt.Sprintf("Slot %d", p.Slot)
		if p.Name != "" {
			title += " — " + p.Name
		}
		item := profiles.AddMenuItemCheckbox(title, "", p.Active)
		if !p.Enabled {
			item.Disable()
		}
		go t.watch(item, func() {
			if t.cb.Switch != nil {
				t.cb.Switch(p.Slot)
			}
		})
	}
	refresh := profiles.AddMenuItem("Refresh", "Re-read profiles from the mouse")
	go t.watch(refresh, func() {
		if t.cb.Refresh != nil {
			t.cb.Refresh()
		}
	})

	t.be.AddSeparator()

	batt := t.be.AddMenuItem("Battery: …", "")
	batt.Disable()
	status := t.be.AddMenuItem("…", "")
	status.Disable()
	var errItem menuEntry
	if s.LastError != "" {
		errItem = t.be.AddMenuItem(truncate("⚠ "+s.LastError, 60), "")
		errItem.Disable()
	}

	t.be.AddSeparator()
	exit := t.be.AddMenuItem("Exit", "Stop the StrikeHub daemon")
	go t.watch(exit, func() {
		if t.cb.Exit != nil {
			t.cb.Exit()
		}
	})

	// Item pointers are published under mu: applyInfo reads them under
	// mu (review M3 — the old code wrote batt/status/err outside it).
	t.mu.Lock()
	t.sig = s.signature()
	t.modeItem = [3]menuEntry{onboard, software, nil}
	t.battItem, t.statusItem, t.errItem = batt, status, errItem
	t.mu.Unlock()
}

func (t *Tray) applyInfo(s State) {
	t.mu.Lock()
	batt, status := t.battItem, t.statusItem
	t.mu.Unlock()

	if batt != nil {
		if s.BatteryOK {
			state := ""
			if s.Charging {
				state = " · charging"
			}
			batt.SetTitle(fmt.Sprintf("Battery: %d%%%s", s.BatteryPercent, state))
		} else {
			batt.SetTitle("Battery: n/a")
		}
	}
	if status != nil {
		if s.Connected {
			dev := s.DeviceName
			if dev == "" {
				dev = "PRO X2 SUPERSTRIKE"
			}
			line := fmt.Sprintf("%s · %s", dev, s.ModeName)
			if s.ActiveSlot >= 0 && len(s.Profiles) > 0 {
				line += fmt.Sprintf(" · slot %d", s.ActiveSlot)
			}
			status.SetTitle(line)
		} else {
			status.SetTitle("Mouse not connected")
		}
	}
	var tip strings.Builder
	tip.WriteString("StrikeHub")
	if s.Connected {
		if s.BatteryOK {
			fmt.Fprintf(&tip, "\nBattery %d%%%s", s.BatteryPercent, boolSuffix(s.Charging))
		}
		fmt.Fprintf(&tip, "\n%s · %s", s.DeviceName, s.ModeName)
		if s.ActiveSlot > 0 {
			fmt.Fprintf(&tip, "\nActive profile: slot %d", s.ActiveSlot)
		}
	} else {
		tip.WriteString("\nMouse not connected — retrying")
	}
	if s.LastError != "" {
		fmt.Fprintf(&tip, "\n⚠ %s", truncate(s.LastError, 80))
	}
	t.be.SetTooltip(tip.String())
}

// watch blocks on a menu item's click channel and runs fn. The backend
// delivers clicks via the item's Clicked channel; the goroutine pattern
// keeps backend callbacks from blocking each other. The channel is closed
// when the item is removed by a menu rebuild, so the goroutine ends with
// the rebuild. fn runs without holding any tray lock, so callbacks may
// reenter daemon code (and the tray itself) without deadlocking
// (review M3 acceptance).
func (t *Tray) watch(item menuEntry, fn func()) {
	for range item.Clicked() {
		fn()
	}
}

func boolSuffix(b bool) string {
	if b {
		return " (charging)"
	}
	return ""
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
