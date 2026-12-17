# StrikeHub — agent notes

Linux replacement for Logitech G HUB for the PRO X 2 SUPERSTRIKE mouse:
a Go daemon (HID++ over hidraw), a tray icon (StatusNotifierItem over
session D-Bus), and a dark Fyne GUI. User-facing docs: `README.md`.
Design/reliability notes: `docs/reliability-pass.md`.

## Layout

- `cmd/strikehubd` — daemon (device I/O, config, API server, tray).
- `cmd/strikehub-gui` — thin Fyne client; all device access goes through
  the daemon's socket API.
- `internal/hidpp` — HID++ wire layer (features, profiles, surface, …).
- `internal/daemon` — apply engine, live setters, verification, snapshots.
- `internal/ui` — Fyne tabs (Dashboard, Profiles, Buttons, Gaming,
  Diagnostics, Settings).
- `internal/store` — JSON config (`~/.config/strikehub/config.json`).
- `cmd/baseline-probe`, `cmd/modeprobe`, `cmd/surfacetest` — read-only /
  interactive diagnostic harnesses used to verify wire formats against a
  live device (gaming surface 0x8090, bunny hop 0x80E0, sensor/LOD 0x2202).
  Re-run them when re-verifying after a firmware change instead of guessing.
- `cmd/featdump`, `cmd/strikehub-probe` — read-only device probes: full
  HID++ feature-table dump and getter-only feature survey. Never write.

## Testing the GUI (read before automating it)

**The GUI always starts hidden — tray-first by design.** `ui.Run`
(`internal/ui/app.go`) builds the window hidden with no taskbar entry.
The window appears only when:

1. the daemon's tray "Open" signals the registered GUI pid (SIGUSR1), or
2. the process was started with `STRIKEHUB_SHOW=1`, or
3. no daemon answered `RegisterGUI` within ~10 s (fallback).

Closing the window is a **full quit**, not a minimize: the close handler asks
the daemon for `Quit` synchronously with a bounded 750 ms timeout — Fyne's GL
teardown can abort the process mid-shutdown, so delivery must not depend on a
detached goroutine — and the daemon's tray icon disappears with the window.
Minimizing hides the window to the tray and leaves both processes running.
Automation that clicks the window's X therefore takes the daemon down too —
restart `app-strikehub@autostart.service` afterwards.

So a plain `./bin/strikehub-gui` produces a live process with **no
window** — that is not a hang. To test the GUI manually or via desktop
automation, launch it with:

```sh
STRIKEHUB_SHOW=1 ./bin/strikehub-gui
```

The daemon owns the tray icon; the GUI registers its pid via
`RegisterGUI` so the tray can signal it instead of spawning a duplicate.

## Live verification

The daemon API is HTTP over a unix socket, method as path:

```sh
curl --unix-socket "$XDG_RUNTIME_DIR/strikehub.sock" http://localhost/GetState
```

Responses are `{"ok": true, "result": …}` or `{"ok": false, "error": …}`.
On this machine the daemon runs as the XDG-autostart unit
`app-strikehub@autostart.service` (restart with
`systemctl --user restart app-strikehub@autostart.service`); binaries
live in `bin/`.

## Checks

`go build ./...`, `go vet ./...`, `go test -race ./...` must stay green.
`gofmt` only files touched by the current change: some existing files are
intentionally unformatted (`internal/hidpp/features.go` is a verbatim
upstream copy; likewise `profile.go`, `internal/ui/battery.go`,
`cmd/strikehub-probe/main.go`).

## LOD specifics

Wire levels: 1 = Low, 2 = Medium, 3 = High (`hidpp.LOD*`). Live control
rides the extended DPI feature's set function (0x2202 fn6,
`[sensor, Xhi, Xlo, Yhi, Ylo, lod]`); `SetDPI(x, y, lod *int)` carries the
saved LOD on the same request. `lod == nil` preserves the device's current
LOD (classic DPI-only write); `lod == 0` clears the stored preference
without a mouse write. The setting is only available while the Gaming
Surface is Auto or On; Off defers it and a retry is scheduled. Onboard
profiles carry the same byte per DPI stage (sector `raw[8]` of the 255-byte
sector, CRC-16/CCITT-FALSE tail) — `VerifyProfileLOD` gates every edit
before any device write. The fn5 getter's LOD byte is stale on this
firmware: never show it as live, and never treat a DPI read-back as
physical LOD proof.

## Hardware discipline

Never guess wire formats. Verify against the live device or captured
G HUB traffic before implementing (the test device is PRO X 2
SUPERSTRIKE, wireless `046d:40bd`). Volatile settings (no getter) must
be re-issued on every apply; a failed read-back is never a silent pass.
