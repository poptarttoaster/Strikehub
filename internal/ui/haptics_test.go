package ui

import (
	"strings"
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/theme"

	"strikehub/internal/api"
)

// TestHapticsModeViews is hermetic (no device, no window run): it drives
// updateHaptics with synthetic snapshots and asserts the Gaming tab's
// click-settings section swaps between the slider cards in software mode
// and the onboard-mode explanation in onboard mode (review #15), and that
// the footnote matches the mode (review #14).
func TestHapticsModeViews(t *testing.T) {
	a := &App{client: api.NewClient(""), done: make(chan struct{})}
	a.fyneApp = test.NewApp()
	a.fyneApp.Settings().SetTheme(accentTheme{})
	a.win = a.fyneApp.NewWindow("StrikeHub")
	a.win.Resize(fyne.NewSize(900, 600))
	a.tabs = container.NewAppTabs(
		container.NewTabItemWithIcon("Dashboard", theme.HomeIcon(), a.buildDashboard()),
		container.NewTabItemWithIcon("Profiles", theme.StorageIcon(), a.buildProfiles()),
		container.NewTabItemWithIcon("Buttons", theme.GridIcon(), a.buildButtons()),
		container.NewTabItemWithIcon("Gaming", theme.ComputerIcon(), a.buildGaming()),
		container.NewTabItemWithIcon("Settings", theme.SettingsIcon(), a.buildSettings()),
	)

	a.updateHaptics(stateSnapshot{Mode: 1})
	if len(a.hapBody.Objects) != 1 || a.hapBody.Objects[0] != a.hapExplain {
		t.Fatalf("onboard view: expected the explanation alone, got %d objects", len(a.hapBody.Objects))
	}
	if !strings.Contains(a.hapExplain.Text, "Dashboard") {
		t.Errorf("onboard explanation must point at the mode selector: %q", a.hapExplain.Text)
	}
	if h := a.hapBody.MinSize().Height; h <= 0 {
		t.Errorf("onboard body has no height: %v", a.hapBody.MinSize())
	}

	a.updateHaptics(stateSnapshot{Mode: 2})
	if len(a.hapBody.Objects) != 1 || a.hapBody.Objects[0] != a.hapCards {
		t.Fatalf("software view: expected the cards grid, got %d objects", len(a.hapBody.Objects))
	}
	if !strings.Contains(a.capsNote.Text, "software config") {
		t.Errorf("software footnote should state where changes persist: %q", a.capsNote.Text)
	}

	// Repeated mode switches must stay consistent (no duplicated bodies).
	a.updateHaptics(stateSnapshot{Mode: 1})
	a.updateHaptics(stateSnapshot{Mode: 2})
	a.updateHaptics(stateSnapshot{Mode: 1})
	if len(a.hapBody.Objects) != 1 || a.hapBody.Objects[0] != a.hapExplain {
		t.Fatalf("after repeated mode switches the body should still be the explanation, got %d objects", len(a.hapBody.Objects))
	}
}
