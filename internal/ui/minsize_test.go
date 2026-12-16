package ui

import (
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/theme"

	"strikehub/internal/api"
)

// TestContentMinSizes is a dev-only probe: prints the minimum size of each
// tab's content so layout regressions (windows that cannot shrink) are found
// without launching the GUI.
func TestContentMinSizes(t *testing.T) {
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
		container.NewTabItemWithIcon("Diagnostics", theme.InfoIcon(), a.buildDiagnostics()),
		container.NewTabItemWithIcon("Settings", theme.SettingsIcon(), a.buildSettings()),
	)
	content := container.NewBorder(nil, a.buildBanner(), nil, nil, a.tabs)
	for _, ti := range a.tabs.Items {
		t.Logf("tab %-10s min=%v", ti.Text, ti.Content.MinSize())
		// Scrollable tabs report a small min of their own; the real floor
		// is the scrolled content's min size.
		if sc, ok := ti.Content.(*container.Scroll); ok {
			t.Logf("  scroll content min=%v", sc.Content.MinSize())
		}
	}
	t.Logf("full   min=%v", content.MinSize())
}
