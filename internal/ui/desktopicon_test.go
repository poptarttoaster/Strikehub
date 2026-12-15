package ui

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestRefreshDesktopIcon covers the desktop-entry icon sync with a fake HOME:
// clean machines must see no side-effect writes, while a machine with the
// entry installed gets its stale raster replaced by the embedded icon.png and
// its stale scalable vector removed.
func TestRefreshDesktopIcon(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	appDir := filepath.Join(home, ".local", "share", "applications")
	iconDir := filepath.Join(home, ".local", "share", "icons", "hicolor", "128x128", "apps")
	svgDir := filepath.Join(home, ".local", "share", "icons", "hicolor", "scalable", "apps")
	iconPath := filepath.Join(iconDir, "strikehub.png")
	svgPath := filepath.Join(svgDir, "strikehub.svg")

	// Clean machine: no entry, no icon - nothing may be created.
	refreshDesktopIcon()
	if _, err := os.Stat(iconPath); !os.IsNotExist(err) {
		t.Fatalf("clean machine should stay untouched, stat err = %v", err)
	}
	if _, err := os.Stat(appDir); !os.IsNotExist(err) {
		t.Fatalf("clean machine should stay untouched, stat err = %v", err)
	}

	// Installed machine: entry present, stale raster, stale vector.
	for _, d := range []string{appDir, iconDir, svgDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stale := []byte("stale-icon-bytes")
	if err := os.WriteFile(filepath.Join(appDir, "strikehub.desktop"), []byte("[Desktop Entry]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(iconPath, stale, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svgPath, stale, 0o644); err != nil {
		t.Fatal(err)
	}

	refreshDesktopIcon()

	got, err := os.ReadFile(iconPath)
	if err != nil {
		t.Fatalf("reading refreshed icon: %v", err)
	}
	if !bytes.Equal(got, iconPNG) {
		t.Fatal("refreshed icon does not match the embedded icon.png")
	}
	if _, err := os.Stat(svgPath); !os.IsNotExist(err) {
		t.Fatalf("stale vector should be removed, stat err = %v", err)
	}

	// Second pass over already-current files is a no-op.
	refreshDesktopIcon()
	got2, err := os.ReadFile(iconPath)
	if err != nil || !bytes.Equal(got2, iconPNG) {
		t.Fatalf("idempotence broken: err = %v, equal = %v", err, bytes.Equal(got2, iconPNG))
	}
}
