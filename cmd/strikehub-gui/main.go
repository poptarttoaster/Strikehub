// Command strikehub-gui opens the StrikeHub control panel. It is a thin
// Fyne client: every device read and write goes through the StrikeHub
// daemon's Unix-domain API, so closing this window never stops the daemon
// or the tray icon.
package main

import (
	"fmt"
	"os"

	"strikehub/internal/ui"
)

func main() {
	if err := ui.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "strikehub-gui:", err)
		os.Exit(1)
	}
}