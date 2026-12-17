# StrikeHub

A native Linux control app for the **Logitech PRO X 2 SUPERSTRIKE** — onboard
profiles, DPI, lift-off distance, polling rate, gaming surface and bunny hop,
haptics, and button remapping — with a background daemon, a system-tray icon,
and a dark Fyne GUI. No Wine, no cloud account, no G HUB.

![StrikeHub](assets/screenshot.png)

StrikeHub is built on the
[linux-superstrike](https://github.com/k4z-1337/linux-superstrike) baseline by
**mclol0** (account now **k4z-1337**): the HID++ protocol layer in
`internal/hidpp` and the GUI's visual foundation in `internal/ui` derive
directly from that project. On top of it, StrikeHub
adds a daemon + tray + GUI stack and a multi-pass reliability review
verified against real hardware — the full engineering log is in
[`docs/reliability-pass.md`](docs/reliability-pass.md).

> 🤖 **AI-assisted development** — StrikeHub's own code (daemon, tray, GUI,
> store, API, reliability layer) was written with an AI coding assistant
> (**Qwen4** via [OpenCode](https://opencode.ai)) working under the author's
> direction: the author made the architecture and design decisions and
> performed all hardware testing and verification. The assistant is a tool —
> not a contributor, author, or copyright holder.

## Features

- **Onboard profiles** — manage all 5 onboard profiles: per-profile DPI (X/Y),
  lift-off distance, polling rate, enable/disable, set-active, rename,
  duplicate, import/export, and a global profile lock. Writes go to the
  mouse's onboard memory (CRC-verified, read back), so settings survive
  replug, wake, and reboot.
- **Software presets** — unlimited StrikeHub-side presets of the current
  software settings; create, edit, delete, and apply them manually.
- **Polling rate** — 125–8000 Hz. The device is capped at 1000 Hz wired;
  wireless goes up to 8000 Hz. An on-demand diagnostic counts the motion
  reports the kernel actually delivers, so the rate the host receives is
  measured, not assumed.
- **Lift-off distance (LOD)** — Low, Medium, or High sensor lift-off
  distance. The saved preference rides the same HID++ write as the DPI
  values, is re-applied when the gaming surface mode flips back on, and can
  be stored per onboard profile; available while the surface is Auto or On.
- **Gaming surface & bunny hop** — sensor surface mode (Auto/On/Off, feature
  `0x8090`) and the scroll-wheel bunny-hop filter (feature `0x80E0`),
  applied immediately in software mode.
- **Haptics** — analog-trigger click haptics, actuation point, and rapid
  trigger (HID++ feature `0x1B0C`, HITS code format); G HUB–compatible HITS
  codes can be imported and exported.
- **Button remapping** — remap any button to another mouse button, a keyboard
  key (with Ctrl/Shift/Alt/Super), a media key, a built-in function (DPI /
  profile cycle, etc.), or disable it. Assignments are written into the
  mouse's onboard profile, so they survive replug.
- **Live dashboard** — battery, firmware, connection mode, active profile.
- **Configuration backups** — create, list, and restore backups of the
  StrikeHub config and the mouse's onboard sectors, kept under
  `~/.config/strikehub`.
- **Tray + autostart** — the daemon owns the tray icon; one click opens the
  GUI. Autostart at login is a toggle in the app.
- **Scriptable API** — JSON over a Unix domain socket
  (`$XDG_RUNTIME_DIR/strikehub.sock`, method-as-path), e.g.:
  `curl --unix-socket "$XDG_RUNTIME_DIR/strikehub.sock" http://localhost/GetState`.

## Install

### Build from source

Requires Go 1.26.3 or newer (the version pinned by `go.mod`). The daemon is
pure Go; the GUI needs cgo — a C toolchain plus the X11 and OpenGL
development headers that GLFW (pulled in by Fyne) and the GL bindings
compile against (GLFW links `libX11 libXrandr libXinerama libXi libXcursor
libXxf86vm`; the GL bindings need `GL/glx.h` and friends; GLFW's joystick
layer reads `linux/input.h`, which ships with the C library headers):

| Distro        | Packages                                                                                                          |
| ------------- | ----------------------------------------------------------------------------------------------------------------- |
| Arch          | `base-devel libx11 libxrandr libxinerama libxi libxcursor libxxf86vm xorgproto libglvnd mesa`                      |
| Debian/Ubuntu | `build-essential libx11-dev libxrandr-dev libxinerama-dev libxi-dev libxcursor-dev libxxf86vm-dev libgl1-mesa-dev` |
| Fedora        | `gcc make libX11-devel libXrandr-devel libXinerama-devel libXi-devel libXcursor-devel libXxf86vm-devel mesa-libGL-devel kernel-headers` |

On Arch the GL headers and `libGL` come from `libglvnd` (the runtime driver
is `mesa`); Debian/Ubuntu and Fedora equivalents come from their Mesa dev
packages. Debian/Ubuntu also have the `xorg-dev` umbrella if you prefer it.

```sh
git clone https://github.com/poptarttoaster/Strikehub
cd Strikehub
go build -o bin/strikehubd ./cmd/strikehubd
go build -o bin/strikehub-gui ./cmd/strikehub-gui
```

### Desktop requirements

- **Display server** — the GUI uses GLFW's X11 backend, so on a Wayland
  session it runs through XWayland (present by default on KDE Plasma and
  GNOME).
- **Tray** — the daemon publishes a `StatusNotifierItem` over the session
  D-Bus. KDE Plasma's tray shows it natively; GNOME Shell needs an
  AppIndicator-style extension.
- **Autostart** — the entry the app writes is a standard XDG autostart
  desktop file, picked up at login by KDE Plasma, GNOME, XFCE, and other
  compliant desktops.

### Mouse permissions (one-time udev rule)

StrikeHub talks to the mouse over `/dev/hidraw*` for HID++ control, and the
polling-rate diagnostic reads the mouse's evdev node (`/dev/input/event*`)
read-only. Grant your user access to both with a udev rule numbered **below
73** — systemd's `73-seat-late.rules` is what turns the `uaccess` tag into a
per-user ACL, and udev applies rules in lexical order, so a `99-` rule sets
the tag too late:

```sh
sudo tee /etc/udev/rules.d/70-logitech-superstrike.rules >/dev/null <<'EOF'
# Wireless Superstrike via the LIGHTSPEED receiver: the exact modalias of
# the hid-logitech-dj child device (bus 0003, group 0102, vendor 046d,
# product 40bd). Verified against live sysfs and the kernel's encoding.
KERNEL=="hidraw*", SUBSYSTEM=="hidraw", ATTRS{modalias}=="hid:b0003g0102v0000046Dp000040BD", MODE="0660", TAG+="uaccess"
# Wired Superstrike (direct USB): the 046d:c0a8 identity captured from the
# kernel USB log when the mouse was plugged in by cable.
KERNEL=="hidraw*", SUBSYSTEM=="hidraw", ATTRS{idVendor}=="046d", ATTRS{idProduct}=="c0a8", MODE="0660", TAG+="uaccess"
# Polling-rate diagnostic: the mouse's evdev motion node, one line per
# transport. An event node carries no identity of its own, so ATTRS walks
# up the sysfs chain to the input device that owns it and matches its
# id/vendor and id/product files. ID_INPUT_MOUSE — set by the input_id
# import in 60-input-id.rules, which runs before this file — keeps the
# match on the motion interface only, excluding the mouse's own keyboard
# collection.
# Wireless (046d:40bd under the LIGHTSPEED receiver):
SUBSYSTEM=="input", KERNEL=="event*", ATTRS{id/vendor}=="046d", ATTRS{id/product}=="40bd", ENV{ID_INPUT_MOUSE}=="1", MODE="0660", TAG+="uaccess"
# Wired (046d:c0a8 on direct USB):
SUBSYSTEM=="input", KERNEL=="event*", ATTRS{id/vendor}=="046d", ATTRS{id/product}=="c0a8", ENV{ID_INPUT_MOUSE}=="1", MODE="0660", TAG+="uaccess"
EOF
sudo udevadm control --reload-rules && sudo udevadm trigger
```

The hidraw lines grant access to the two verified Superstrike identities
only — not to every Logitech device, and not to the receiver's own hidraw
nodes. The wireless line matches the exact HID modalias the kernel exports
for the mouse
(`hid:b%04Xg%04Xv%08Xp%08X`, from `hid-core.c`; the `0102` group is assigned
by `hid-logitech-dj` for every LIGHTSPEED/DJ receiver child device and is
stable across kernel versions). The wired line matches the `046d:c0a8` USB
identity captured from the kernel log. StrikeHub opens only the mouse's
hidraw nodes — never the receiver's or raw USB devices — so no broader access
is needed; the daemon skips hidraw nodes it cannot open and reports a
permission problem only when no accessible node answers at all.

The evdev lines serve the polling-rate diagnostic, which counts the motion
reports the kernel delivers to the OS; everything else StrikeHub does runs
over hidraw alone, so they are optional if you never run that test. Each
line is the narrowest match the verified topology supports:

- An event node carries no identity of its own, so `ATTRS{id/vendor}` and
  `ATTRS{id/product}` walk up the sysfs chain to the input device that owns
  the node and read its `id/vendor` / `id/product` files — the same fields
  the diagnostic's discovery reads. Wireless (captured while the receiver
  was plugged in): the mouse is the only input device under the LIGHTSPEED
  receiver, and its motion node owns `id/vendor=046d` / `id/product=40bd`.
  Wired (captured with the mouse on cable): the device presents three USB
  interfaces, and only the one behind interface `1.0` produces an input
  device with the mouse identity — `input42` → `event2`,
  `id/product=c0a8`.
- `ENV{ID_INPUT_MOUSE}=="1"` keeps the rule on the motion interface. The
  flag comes from the `input_id` import in `60-input-id.rules`, which runs
  before any `70-` rule, and the mouse's node carries it. Wired: the
  mouse's own keyboard interface (`1.1` → `input43` → `event3`) carries
  `ID_INPUT_KEYBOARD` but not `ID_INPUT_MOUSE`, and its third interface
  (`1.2`, usbmisc) has no input child at all — so exactly one event node
  matches the wired line. Wireless: the keyboard and consumer-control event
  nodes that sit alongside the mouse belong to a different USB device
  (`3151:5030`) and carry no `ID_INPUT_MOUSE`; the one sibling that does —
  that keyboard's mouse collection — is excluded by the same
  vendor/product identity check.

What the rules grant, and what StrikeHub uses: `MODE="0660"` makes the node
`root:input` read/write, and `TAG+="uaccess"` is turned by
`73-seat-late.rules` into an ACL entry for the user logged into the seat
(`user:<you>:rw-`) — so the grant is read/write, with neither `input`-group
membership nor root involved, and no other node is touched. StrikeHub
itself only ever opens the node read-only (see below), so the write half of
the grant is unused by the diagnostic.

The wired line is backed by a live enumeration of a connected wired mouse,
not a guess. The `046d:c0a8` device presents three USB interfaces, and the
walk covered all of them:

- Interface `1.0` is the mouse collection: `input42` → `event2`, carrying
  `id/vendor=046d`, `id/product=c0a8`, `ID_INPUT_MOUSE=1`, and a REL
  capability bitmap with REL_X/REL_Y set — the motion node the diagnostic
  reads. It is the only event node the wired line matches.
- Interface `1.1` is the mouse's own keyboard collection: `input43` →
  `event3`, same vendor/product but `ID_INPUT_MOUSE` unset (only
  `ID_INPUT_KEYBOARD`) — correctly excluded.
- Interface `1.2` (interface class `03`, subclass `00`, usbmisc) has no
  input child, so it produces no event node at all.

If the diagnostic still reports a permission failure on a wired mouse,
verify the whole physical device rather than assuming one node:

1. Locate the mouse's USB device (`lsusb -d 046d:c0a8`); the diagnostic's
   error also names the node it tried to open (`cannot read
   /dev/input/eventN: permission denied`).
2. Walk every interface of that device, not just one: for each
   `/sys/bus/usb/devices/<busid>:1.x`, list its `input*` children, and for
   each input device list its `event*` children. An interface can have
   several input devices and an input device several event nodes — do not
   stop at the first `inputM` → `eventN` pair you find.
3. For each event node, check its owner:
   `readlink -f /sys/class/input/eventN/device` gives the input directory;
   its `id/vendor` / `id/product` should read `046d` / `c0a8`, and
   `udevadm info -q property -p /sys/class/input/eventN` should report
   `ID_INPUT_MOUSE=1` only for the motion node.
4. If a `046d:c0a8` motion node exists but the rule missed it, confirm the
   installed file matches the one above (numbered below `73`) and reload
   udev; a node without `ID_INPUT_MOUSE` is correctly excluded and needs
   no rule.

The diagnostic opens the node read-only and never grabs it (no EVIOCGRAB),
so measuring never disturbs the desktop or changes a mouse setting.

Then replug the device — the dongle for wireless, the cable for wired — or
reboot.

### Run

```sh
./bin/strikehubd
```

The daemon registers the tray icon and spawns the GUI hidden; click the tray
icon to open it. A manually-started `strikehub-gui` also begins hidden — set
`STRIKEHUB_SHOW=1` to have its window appear right away. Closing the window
quits the whole app: the GUI asks the daemon to shut down and the tray icon
disappears with it. Minimizing hides the window to the tray instead, leaving
both running. Config lives in
`$XDG_CONFIG_HOME/strikehub`, falling back to `~/.config/strikehub` when
`XDG_CONFIG_HOME` is unset; enabling autostart
writes a standard XDG autostart entry under the same base
(`$XDG_CONFIG_HOME/autostart/strikehub.desktop`).

## Status

Verified on a physical **PRO X 2 SUPERSTRIKE**: wireless over the LIGHTSPEED
receiver (`046d:40bd`) covers onboard-profile writes (including the
per-profile lift-off-distance byte), DPI, lift-off distance (two-phase lift
test: ~180× tracking-event contrast between the Low and High settings at the
same lift height), polling rate (measured on-device and with the evdev
diagnostic), gaming-surface and bunny-hop controls (wire formats verified on
the live device), haptics, button remapping, battery, tray, autostart, and
GUI. Wired (direct USB-C, `046d:c0a8`) was exercised on the physical
device for connect and the 1000 Hz polling ceiling; its hidraw rule rests
on kernel-log identity evidence, and its evdev rule on a live enumeration
of the wired mouse's interfaces (only the mouse collection's motion node
carries `ID_INPUT_MOUSE`).
If a mode isn't detected, open an issue with your output — reports from
different receivers, kernels, and desktops are especially welcome.

## Credits & acknowledgements

StrikeHub stands on these projects and people:

- **[linux-superstrike](https://github.com/k4z-1337/linux-superstrike)** by
  **mclol0** (now **k4z-1337**) — the baseline this project is built on.
  Several files in `internal/hidpp` are verbatim copies of its protocol layer;
  others are extended versions. Its baseline Fyne GUI is likewise the source
  of the theme, the battery gauge, and the tab/layout code that `internal/ui`
  was split and reworked from. Its reverse-engineering work made StrikeHub
  possible. MIT.
- **[superstrike-hits](https://github.com/kazehana99k/Logitech-PRO-X2-SUPERSTRIKE-Linux-haptics-actuation-control-)**
  by **kazehana99k** — informed the analog-button (`0x1B0C`) protocol
  knowledge: record format, level-to-byte mappings, and value ranges. MIT.
- **[Solaar](https://github.com/pwr-Solaar/Solaar)** and
  **[libratbag](https://github.com/libratbag/libratbag)** — general HID++ 2.0
  reference; cited in code comments where wire formats were decoded. No code
  from either project is included.
- Built with [Fyne](https://fyne.io),
  [fyne.io/systray](https://github.com/fyne-io/systray), and
  [godbus](https://github.com/godbus/dbus).

Development was AI-assisted: **Qwen4** via [OpenCode](https://opencode.ai)
generated and edited most of StrikeHub's code under the author's direction.
The author made all design decisions and performed all hardware verification;
the assistant is a tool, not a contributor or copyright holder.

## Disclaimer

This is an **unofficial** community project. It is **not affiliated with,
authorized by, or endorsed by Logitech**. "Logitech", "G PRO", "PRO X2
SUPERSTRIKE", "LIGHTSPEED" and related names are trademarks of their
respective owners and are used here only nominatively, to describe hardware
compatibility. The PRO X2 SUPERSTRIKE product artwork shown in the app and in
this repository — including the window and tray icons derived from it — is
© Logitech and is included solely for product identification; no Logitech
software, firmware, or other copyrighted material is included or
redistributed.

Whether redistributing that artwork is permitted is **unresolved — flagged
as pending**: no permission has been sought or granted, and no legal
conclusion is drawn here. The affected files are
`internal/ui/superstrike.png` (device artwork trimmed from the official
product photo), `internal/ui/icon.png` (a 128 px crop of it),
`internal/tray/icon.png` (the tray icon derived from it), and
`assets/screenshot.png` (a capture that shows the artwork). An issue or
pull request that resolves the question — including by removing or
replacing the files — is welcome.

The protocol was reverse-engineered for interoperability with
hardware the author owns. StrikeHub writes to your mouse's onboard memory;
it is careful (CRC-verified writes, read-back), but the software is provided
"as is", without warranty of any kind — use at your own risk.

## License

[MIT](LICENSE) — Copyright (c) 2026 mclol0 (baseline protocol layer and GUI
foundation) and (c) 2026 poptarttoaster (StrikeHub). See [LICENSE](LICENSE).