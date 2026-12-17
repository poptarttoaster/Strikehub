package ui

import (
	"fmt"
	"sort"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"strikehub/internal/api"
)

func (a *App) buildSettings() fyne.CanvasObject {
	a.updaters = append(a.updaters, a.updateSettings)

	// --- HITS import / export ---
	a.hitsEntry = widget.NewEntry()
	a.hitsEntry.SetPlaceHolder("Paste a HITS code (e.g. INS-CS2 or its 16-digit form)")
	a.hitsOut = wrapText(widget.NewLabel(""))
	a.hitsOut.Wrapping = fyne.TextWrapWord
	a.hitsOut.TextStyle = fyne.TextStyle{Italic: true}

	importBtn := widget.NewButtonWithIcon("Import", theme.ContentAddIcon(), func() {
		code := strings.TrimSpace(a.hitsEntry.Text)
		if code == "" {
			a.showError(fmt.Errorf("paste a HITS code first"))
			return
		}
		var res struct {
			Code    string `json:"code"`
			Applied bool   `json:"applied"`
			Warning string `json:"warning"`
		}
		a.query("ImportHits", map[string]any{"code": code}, &res, func() {
			a.hitsEntry.SetText(res.Code)
			msg := "Imported — stored by StrikeHub."
			if res.Applied {
				msg = "Imported and applied to the mouse."
			}
			if res.Warning != "" {
				msg += " " + res.Warning
			}
			a.hitsOut.SetText(msg)
			a.refresh()
		})
	})
	exportBtn := widget.NewButtonWithIcon("Export current settings", theme.ContentCopyIcon(), func() {
		var res struct {
			Code string `json:"code"`
		}
		a.query("ExportHits", nil, &res, func() {
			a.hitsEntry.SetText(res.Code)
			a.hitsOut.SetText("Exported — the code above is G HUB–compatible; copy it anywhere.")
		})
	})
	hitsSection := panel("HITS codes",
		"Import / export Superstrike analog settings in the official G HUB–compatible HITS format.",
		container.NewVBox(
			container.NewBorder(nil, nil, nil, container.NewHBox(importBtn, exportBtn), a.hitsEntry),
			a.hitsOut,
		))

	// --- Backups ---
	a.backupBox = container.NewVBox(widget.NewLabel("Loading…"))
	a.backupStat = wrapText(widget.NewLabel(""))
	a.backupStat.TextStyle = fyne.TextStyle{Italic: true}
	newBackupBtn := widget.NewButtonWithIcon("Create backup now", theme.ContentAddIcon(), func() {
		var res struct {
			Path string `json:"path"`
		}
		a.query("Backup", nil, &res, func() {
			a.backupStat.SetText("Backup written: " + res.Path)
			a.loadBackups()
		})
	})
	backupHeader := container.NewBorder(nil, nil, caption("Saved backups"), newBackupBtn, nil)
	backupSection := panel("Configuration backups",
		"StrikeHub keeps its config and every backup under ~/.config/strikehub — nothing else on disk is touched.",
		container.NewVBox(backupHeader, a.backupBox, a.backupStat))

	// --- Autostart ---
	a.autoCheck = widget.NewCheck("Start the StrikeHub daemon automatically at login", nil)
	a.autoCheck.OnChanged = func(on bool) {
		if a.syncingActive() {
			return
		}
		var res struct {
			Enabled bool `json:"enabled"`
		}
		a.query("SetAutostart", map[string]any{"enabled": on}, &res, func() {
			a.withSync(func() { a.autoCheck.SetChecked(res.Enabled) })
		})
	}
	autoSection := panel("Daemon", "", container.NewVBox(a.autoCheck))

	// --- Daemon info ---
	a.infoSocket = widget.NewLabel("—")
	a.infoUptime = widget.NewLabel("—")
	a.infoTray = widget.NewLabel("—")
	a.infoVersion = widget.NewLabel("StrikeHub " + guiVersion + " · native Go daemon + Fyne panel · no input interception, no polling layer")
	a.infoVersion.TextStyle = fyne.TextStyle{Italic: true}
	a.infoVersion.Wrapping = fyne.TextWrapWord

	rescanBtn := widget.NewButtonWithIcon("Rescan for mouse", theme.ViewRefreshIcon(), func() {
		a.mutate("Rescan", nil)
		a.refresh()
	})
	infoRow := func(k string, v *widget.Label) fyne.CanvasObject {
		return container.NewBorder(nil, nil, widget.NewLabel(k), nil, v)
	}
	infoSection := panel("Status", "", container.NewVBox(
		infoRow("Control socket", a.infoSocket),
		infoRow("Daemon uptime", a.infoUptime),
		infoRow("Tray icon", a.infoTray),
		container.NewHBox(layoutGap(8), rescanBtn),
		a.infoVersion,
	))

	// --- Verified vs unsupported features ---
	verified := []string{
		"✔ DPI — independent X/Y, 100–44000 in steps of 20",
		"✔ Polling rate — 125–8000 Hz (8000 Hz on LIGHTSPEED wireless; USB-wired caps at 1000 Hz)",
		"✔ Lift-off distance — Low/Medium/High; rides the 0x2202 fn6 DPI write (confirmed by ack + DPI read-back), stored per onboard profile, re-applied on every connect; applies while the surface is Auto or On",
		"✔ Left/right actuation point — 1–10",
		"✔ Left/right rapid trigger + minimum actuation — 1–5",
		"✔ Left/right click haptics — 0–6 (0 = Off)",
		"✔ Gaming surface mode — Auto/On/Off (ModeStatus 0x8090), every write verified by read-back",
		"✔ Bunny hop (bhop) — scroll-wheel filter 100–1000 ms in steps of 10 (0 = Off); volatile, re-applied on every connect",
		"✔ Button assignments — mouse buttons, keyboard keys with modifiers, media keys, mouse functions",
		"✔ Onboard profiles (5 slots) — edit, rename, enable/disable, duplicate, import/export, set default, global lock",
		"✔ Software presets — unlimited, create/edit/delete/apply manually",
		"✔ Configuration backups — create, list and restore StrikeHub config + onboard sectors under ~/.config/strikehub",
		"✔ HITS import/export — G HUB–compatible codes",
		"✔ Battery status, firmware version, onboard/software modes, auto-restore after reconnect",
	}
	unsupported := []string{
		"✖ Wheel tilt assignment — not exposed",
		"✖ Rapid trigger Off — no verified encoding on this firmware (the level-0 write is rejected); levels 1–5 apply",
		"✖ Separate wired vs wireless rate values — single rate control; USB-wired automatically caps at 1000 Hz",
		"✖ Automatic game-profile switching — Wayland forbids detecting other applications' windows",
		"✖ Live button remapping outside onboard profiles — the device has no such feature",
	}
	list := func(items []string) *widget.Label {
		l := widget.NewLabel(strings.Join(items, "\n"))
		l.Wrapping = fyne.TextWrapWord
		return l
	}
	featSection := panel("Feature support", "", container.NewVBox(
		caption("Verified against the device protocol"),
		list(verified),
		layoutGap(6),
		caption("Investigated but not available"),
		list(unsupported),
	))

	return container.NewVScroll(container.NewPadded(container.NewVBox(
		hitsSection,
		backupSection,
		autoSection,
		infoSection,
		featSection,
	)))
}

func (a *App) updateSettings(s stateSnapshot) {
	if a.autoCheck.Checked != s.Autostart && !a.syncingActive() {
		a.withSync(func() { a.autoCheck.SetChecked(s.Autostart) })
	}
	a.infoSocket.SetText(api.SocketPath())
	a.infoUptime.SetText(humanDuration(s.UptimeSec))
	tray := "unavailable (no session bus)"
	if s.Tray {
		tray = "active"
	}
	a.infoTray.SetText(tray)
}

// loadBackups refreshes the backup list from the daemon.
func (a *App) loadBackups() {
	var res struct {
		Backups []string `json:"backups"`
	}
	a.query("ListBackups", nil, &res, func() {
		names := append([]string(nil), res.Backups...)
		sort.Sort(sort.Reverse(sort.StringSlice(names)))
		sig := strings.Join(names, "|")
		if sig == a.backupSig {
			return
		}
		a.backupSig = sig
		a.backupBox.Objects = nil
		if len(names) == 0 {
			a.backupBox.Add(widget.NewLabel("No backups yet — settings changes are saved automatically; create one manually any time."))
		}
		for _, n := range names {
			n := n
			restore := widget.NewButtonWithIcon("Restore", theme.HistoryIcon(), func() {
				dialog.ShowConfirm("Restore backup",
					"Restore "+n+"? The current configuration will be replaced.",
					func(ok bool) {
						if !ok {
							return
						}
						var s stateSnapshot
						a.query("Restore", map[string]any{"name": n}, &s, func() {
							a.applySnapshot(&s)
							a.backupStat.SetText("Restored " + n)
							a.loadBackups()
						})
					}, a.win)
			})
			a.backupBox.Add(container.NewBorder(nil, nil, widget.NewLabel(n), restore))
		}
		a.backupBox.Refresh()
	})
}
