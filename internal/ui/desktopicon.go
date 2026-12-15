package ui

import (
	"bytes"
	"os"
	"path/filepath"
)

// refreshDesktopIcon keeps the on-disk icon that desktop entries point at in
// sync with the embedded window icon. ~/.local/share/applications/strikehub.desktop
// (where present) uses Icon=<hicolor path>, and KDE's task bar and app menu
// resolve the icon through that file instead of _NET_WM_ICON when an entry
// matches the window, so a stale copy keeps showing an old icon after the
// binary's embedded icon changes. The scalable vector slot is dropped at the
// same time: the project ships no vector any more, and a stale one would win
// over the refreshed raster in small-size icon lookups. Machines without such
// an entry - and without an icon file - are left completely untouched.
func refreshDesktopIcon() {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	share := filepath.Join(home, ".local", "share")
	entry := filepath.Join(share, "applications", "strikehub.desktop")
	dir := filepath.Join(share, "icons", "hicolor", "128x128", "apps")
	path := filepath.Join(dir, "strikehub.png")
	svg := filepath.Join(share, "icons", "hicolor", "scalable", "apps", "strikehub.svg")

	if _, err := os.Stat(entry); err != nil {
		if _, err := os.Stat(path); err != nil {
			return // nothing installed to keep in sync
		}
	}

	if old, err := os.ReadFile(path); err != nil || !bytes.Equal(old, iconPNG) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return
		}
		_ = os.WriteFile(path, iconPNG, 0o644)
	}
	_ = os.Remove(svg)
}
