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
	Open      func()           // "Open StrikeHub"
	Reapply   func()           // "Reapply settings"
	SetMode   func(mode int)   // onboard/software toggle
	Switch    func(slot int)   // profile submenu item
	Refresh   func()           // "Refresh" in the profiles submenu
	Exit      func()           // "Exit"
}

// Tray wraps the systray icon. It is safe for concurrent use.
type Tray struct {
	cb Callbacks

	mu       sync.Mutex
	ready    bool
	started  bool
	state    State
	sig      string // structural signature of the last built menu
	modeItem [3]*systray.MenuItem
	battItem *systray.MenuItem
	statusItem *systray.MenuItem
	errItem  *systray.MenuItem
	start    func()
	stop     func()
}

// New creates a tray (without starting it).
func New(cb Callbacks) *Tray {
	return &Tray{cb: cb}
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
		systray.SetOnTapped(t.cb.Open)
	}

	start, stop := systray.RunWithExternalLoop(t.onReady, t.onExit)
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
	if stop != nil {
		stop()
	}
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
	systray.SetIcon(iconPNG)
	systray.SetTitle("StrikeHub")
	t.mu.Lock()
	t.ready = true
	s := t.state
	t.mu.Unlock()
	t.buildMenu(s)
	t.applyInfo(s)
}

func (t *Tray) onExit() {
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
	t.mu.Lock()
	s := t.state
	need := t.sig != s.signature() || t.modeItem[0] == nil
	t.mu.Unlock()
	if need {
		t.buildMenu(s)
	}
	t.applyInfo(s)
}

func (t *Tray) buildMenu(s State) {
	systray.ResetMenu()

	open := systray.AddMenuItem("Open StrikeHub", "Show the StrikeHub control panel")
	go t.watch(open, func() { if t.cb.Open != nil { t.cb.Open() } })
	re := systray.AddMenuItem("Reapply settings", "Push the current settings to the mouse again")
	go t.watch(re, func() { if t.cb.Reapply != nil { t.cb.Reapply() } })

	systray.AddSeparator()

	onboard := systray.AddMenuItemCheckbox("Onboard mode", "Settings live in the mouse's onboard memory", s.Mode == 1)
	software := systray.AddMenuItemCheckbox("Software mode", "StrikeHub keeps settings and applies them on connect", s.Mode == 2)
	go t.watch(onboard, func() { if t.cb.SetMode != nil { t.cb.SetMode(1) } })
	go t.watch(software, func() { if t.cb.SetMode != nil { t.cb.SetMode(2) } })

	systray.AddSeparator()

	profiles := systray.AddMenuItem("Profiles", "Switch the active onboard profile")
	for _, p := range s.Profiles {
		title := fmt.Sprintf("Slot %d", p.Slot)
		if p.Name != "" {
			title += " — " + p.Name
		}
		item := profiles.AddSubMenuItemCheckbox(title, "", p.Active)
		if !p.Enabled {
			item.Disable()
		}
		go t.watch(item, func() { if t.cb.Switch != nil { t.cb.Switch(p.Slot) } })
	}
	refresh := profiles.AddSubMenuItem("Refresh", "Re-read profiles from the mouse")
	go t.watch(refresh, func() { if t.cb.Refresh != nil { t.cb.Refresh() } })

	systray.AddSeparator()

	t.battItem = systray.AddMenuItem("Battery: …", "")
	t.battItem.Disable()
	t.statusItem = systray.AddMenuItem("…", "")
	t.statusItem.Disable()
	if s.LastError != "" {
		t.errItem = systray.AddMenuItem(truncate("⚠ "+s.LastError, 60), "")
		t.errItem.Disable()
	} else {
		t.errItem = nil
	}

	systray.AddSeparator()
	exit := systray.AddMenuItem("Exit", "Stop the StrikeHub daemon")
	go t.watch(exit, func() { if t.cb.Exit != nil { t.cb.Exit() } })

	t.mu.Lock()
	t.sig = s.signature()
	t.modeItem = [3]*systray.MenuItem{onboard, software, nil}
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
	systray.SetTooltip(tip.String())
}

// watch blocks on a menu item's click channel and runs fn. systray items
// deliver clicks via ClickedCh; the goroutine pattern keeps DBus callbacks
// from blocking each other. The channel is closed when the item is removed,
// so the goroutine ends with the menu rebuild.
func (t *Tray) watch(item *systray.MenuItem, fn func()) {
	for range item.ClickedCh {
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