# StrikeHub reliability pass — development notes

Date: 2026-12-15
Branch: `reliability-pass` (worktree `/home/dragonized/strikehub-dev`, from master `1c953e1`)
Review basis: independent static source review (14 findings, recovered verbatim in
`docs/review-2026-12-15.txt`).

Ground rules honored throughout:

- No rewrite or redesign; no removal of working functionality. The HID++
  implementation is unchanged except where a finding names it.
- The live installation was not touched. It runs from
  `/home/dragonized/strikehub/bin` (master `1c953e1`); insurance copies of the
  live binaries are in `/tmp/opencode/install-backup-20261215/`. Rollback is in
  the last section.
- Every finding below states: confirmed status, implemented fix, test result,
  remaining limitation. Nothing marked "verified on hardware" was verified on
  hardware — no physical device tests were performed in this pass.

Commits on `reliability-pass`:

| commit | contents |
|---|---|
| `79aabbe` | core daemon/store/API/UI fixes (findings 1–3, 5–8, 10–12) + store persistence hardening |
| `5cce08b` | reset detection, safe restore, flash-write hygiene, tray-gated hide (findings 4, 8, 9, 13, GUI side of 5) |
| `44551a6` | automated test suite + `ActiveSoftware=0` persistence bug fix |
| (next) | this document + process-identity test |

---

## Findings and fixes

### 1. Failed config application must not leave the device treated as configured — DONE (code)

**Fix.** A pending/retry engine in `internal/daemon/daemon.go`:

- `notePending(why)` marks desired-vs-confirmed divergence; the first failure
  schedules an immediate retry on the next monitor tick, later failures use a
  bounded backoff (`pendingDelay`: 500 ms doubling, ceiling 15 s).
- `retryPending` re-applies the policy; success (with read-back verification
  via `verifyApplied`/`verifyAppliedOn`) clears pending; a hard failure spaces
  out the next attempt; after `maxPendingAttempts = 20` failures automatic
  retries pause (next check in 24 h) until the next config change or reconnect.
- Conditions outside the daemon's control return `*deferredError` and are
  re-checked on a slow 5-minute schedule (`deferredRetry`) instead of burning
  attempts.
- `Snapshot` exposes `Pending`, `PendingWhy`, `PendingAttempts` so neither the
  tray nor the GUI can imply an unconfirmed change took effect.

**Tests.** `internal/daemon/pending_test.go`: backoff curve bounded and
monotonic, snapshot transitions (note/due/ceiling-pause/clear/reset).

**Limitation.** The engine state machine is tested; `applyPolicyTracked`
itself needs a physical device and is exercised only by the hardware checks
listed at the end. No fake-device seam was introduced (see "Automated tests"
section for the rationale).

### 2. Hardware-op synchronization audit — DONE (audit + conversions)

**Fix.** Audited every fetch-then-use site in `internal/daemon`: all hardware
transactions now run inside `withDevice`, which holds `devMu` for the whole
multi-command operation, so disconnects, profile writes, reads and config
changes cannot interleave. Lock discipline documented and statically checked:
`devMu` before `mu`, never reversed. `Shutdown` made idempotent
(`shutdownOnce`).

**Tests.** Race detector green on all daemon paths exercised by the suite;
lock-order invariant verified by audit script (no dynamic concurrency test —
see limitation).

**Limitation.** A concurrent-hardware-operations test needs a fake device
seam; not added in this pass. The audit is static, plus race-tested engine
paths.

### 3. spawnGUI must search PATH, never re-exec the daemon — DONE

**Fix.** `spawnGUI` (`internal/daemon/daemon.go`) prefers `strikehub-gui`
adjacent to the daemon binary, then `exec.LookPath("strikehub-gui")`. It never
falls back to its own executable path (the old bug). Missing binary produces an
explicit `lastError`. The spawned child is reaped (`cmd.Wait` goroutine) and
its recorded pid forgotten on exit, so `processAlive` never sees a zombie.

**Tests.** `internal/daemon/spawngui_test.go`: PATH stub launch (shell stub
records that it ran) and missing-binary error path.

**Limitation.** None significant.

### 4. Resets between health checks; connection notifications — DONE (bounded detection), notification deferred

**Fix.** `health()` (every ~6 s from the monitor tick) now also reads the
device's Onboard mode and compares it with the desired `cfg.Mode`. A mismatch
(the known USB re-enumeration reset to Onboard) is logged, pending state
reset, and the policy re-applied with a fresh retry cycle. Live values
(DPI, report rate, analog settings, active sector) are deliberately **not**
auto-corrected: the mouse changes those with its own buttons and re-applying
would fight the user; the 30 s `refreshLive` poll keeps the caches honest.
Mode is not switchable from the mouse, so mode drift can only be a reset.

**Tests.** Mode-comparison logic is inside `health()`, which needs a device;
covered by the hardware checklist item below. The re-apply path reuses the
tested pending engine.

**Limitation.** Detection latency is bounded by the ~6 s health tick, not
instant. The supported instant-notification mechanism is udev; the machine's
pre-existing udev rules are disabled and were left untouched (privileged
change — needs explicit user approval). Until then, bounded-poll detection is
the implemented behavior.

### 5. Desired vs confirmed configuration; preserve 8000 Hz over wired — DONE

**Fix.** The pending engine (finding 1) separates desired (`store.Config`)
from confirmed state. The store keeps a desired 8000 Hz wireless rate:
`clampSoftware` accepts every documented rate including 8000 and only
normalizes nonsense values to 1000. When the current connection cannot reach
the desired rate (wired ceiling 1000 Hz), `applySoftware` returns
`*deferredError` — the rest of the settings still apply, the preference is
kept, and the slow deferred re-check (5 min) plus the wireless reconnect
re-apply cover the recovery. The GUI now surfaces the state: `stateSnapshot`
carries `Pending`/`PendingWhy`/`PendingAttempts` and the dashboard banner
shows "Settings not confirmed on device: …" instead of implying success.

**Tests.** `internal/store/store_test.go` (8000 survives round-trip; invalid
rate → 1000), `internal/daemon/pending_test.go` (`rateInList` wireless vs
wired ceilings, `deferredError` typing, `TestDeferredScheduleArming` for the
slow arming schedule: pending + reason set, re-check `deferredRetry` away,
`pendingDue` flips only once elapsed), banner wiring compiled and race-
tested with the UI suite.

**Limitation.** None remaining: the wireless↔wired switch behavior was
verified on the physical mouse (checklist item 4, 2026-12-15).

### 6. Rapid trigger Off encoding — HARDWARE-TESTED: level-0 "off" REJECTED by the device; warn/retry behavior correct

**Fix.** `analogView` maps device rapid level 0 back to `RapidOff=true` so
the checkbox round-trips with the writer, which encodes "off" as logical
level 0. Because this firmware has **no confirmed distinct encoding for
off**, the writer emits an explicit unverified-encoding warning instead of
claiming success; nothing is reported as applied that was not confirmed.

**Tests.** `internal/daemon/pending_test.go`: level 0 → RapidOff mapping,
non-zero levels unaffected, unavailable read → zero view.

**Physical verification (2026-12-15, live device).** Toggling rapid-off on
both buttons was performed against the connected mouse. The writer's
`SetRapidTrigger(level 0)` **times out** ("hidpp: timed out waiting for
device response") on every attempt and the device **stays at level 1** —
level 0 is not accepted as a rapid-trigger value. A level-1 write in the same
session succeeds, so the timeout is specific to level 0, not a dead device.
The reliability behavior worked exactly as designed: the daemon refused to
claim success, surfaced "rapid-off encoding unverified … unchanged", marked
the change pending, and retried with backoff (6 attempts before the change
was reverted). Reverting to rapid-on (level 1) restored config↔device
consistency; the mouse never physically left level 1, so there was no
user-visible change.

**Limitation.** The logical level-0 "off" encoding is **confirmed wrong** on
this firmware: rapid trigger is valid only at levels 1–5 and has no "off"
state reachable through the rapid-trigger setter. A genuine "rapid trigger
off" would need a different mechanism (a separate feature flag/bit) that is
not yet identified; until then rapid-off is non-functional, and the daemon
correctly reports it as unconfirmed rather than applied. Identifying the
correct encoding is future work.

**Amendment (review M6).** The warn-and-retry approach recorded above is
superseded: retrying a known-rejected level-0 command has no prospect of
success and only burns the retry budget. See the M6 entry under "Second
review pass" — rapid-off is now treated as unsupported on this firmware
(never sent, never retried), and the replacement encoding stays pending
physical evidence.

### 7. Stop discarding JSON decoding errors — DONE

**Fix.** Daemon-side `decode()` uses `bytes.Reader` + `dec.More()` and
rejects trailing data; all 21 call sites in `Handle` check the error. The API
layer (`internal/api/api.go`) validates bodies with `json.Valid` (rejects
malformed and trailing data before the handler runs), rejects bodies over
1 MiB with an explicit "request body too large" instead of truncating into a
confusing parse error, and bounds method names (`validMethod`: ≤40 chars,
letters only).

**Tests.** `internal/api/api_test.go` (wire-level: trailing data rejected,
malformed rejected, valid accepted, oversize rejected with server still
healthy afterwards, unknown method, method-name bounds) and
`internal/daemon/pending_test.go` (`decode` unit: nil, valid, trailing,
malformed).

**Limitation.** None.

### 8. Backup validation, recovery backup, interrupted restores — DONE

**Fix.**

- `BackupFile.Validate` (store): kind, version range, mode, slot and sector
  ranges (1..5), non-empty base64 payload decodable within plausible size.
  `LoadBackup` rejects names with path separators and validates before
  returning.
- `restore()` (daemon) now: (a) creates a **recovery backup** of the current
  config plus every onboard sector *before* touching anything, and refuses
  the restore if that snapshot cannot be created; (b) writes sectors first —
  every sector validated against the device, all writes in one device
  session — and saves the config only after the sector writes succeed, so a
  failed flash write leaves the stored config intact; (c) names the failed
  sector and the recovery-backup path in every partial-restore error.
- Offline device with a sector-bearing backup: refused without modifying
  anything ("reconnect and retry"). Config-only backups restore at any time.

**Tests.** `internal/store/store_test.go`: backup round-trip and nine
rejection cases (separator name, corrupt JSON, wrong kind, bad version,
invalid mode, slot range, sector range, bad base64, empty payload). The
restore ordering itself needs a device; covered by the checklist item.

**Limitation.** An interrupted flash write mid-restore can only be exercised
with real hardware; the recovery-backup path is the designed answer and is
reported explicitly when it happens.

### 9. Onboard write audit — DONE

**Fix / audit results.**

- `writeSector` recomputes the CRC-16/CCITT-FALSE checksum and verifies by
  full read-back (confirmed against implementation).
- `patchProfileSector` (name/rate/DPI/enabled patches) now **skips the flash
  write when the patch changed nothing** — previously every set call rewrote
  the sector even for identical values, burning wear cycles.
- `readSectorChecked` verifies CRC and retries transiently; sector size has
  a plausibility guard (`< 64` → "device busy").
- Every write path (duplicate, import, button assignment, lock) is bounded by
  `validateSlot`/`slotSector`; `DuplicateProfile` audited clean.

**Tests.** `internal/hidpp/crc_test.go`: standard check vector
(`"123456789"` → `0x29B1`), empty-input init value, table sanity, big-endian
byte order matching `writeSector`.

**Physical verification (2026-12-15, live device).** Confirmed by the A/B
test in checklist item 7: a changed name performs a real flash write with
read-back verification, and re-issuing the identical name skips the flash
write entirely. Observed via temporary STRIKEHUB_TRACE-gated logging at the
skip/write decision point (`patchProfileSector`), reverted after testing;
the deployed binary was untouched. No remaining limitation on the skip.

### 10. Single-instance daemon — DONE

**Fix.** `api.Serve` binds the socket first. On `EADDRINUSE` it probes the
holder (`ProbeAlive`: raw POST `/Ping`, matches the `"ok": true` reply):
a live daemon → `ErrAlreadyRunning`, the second instance exits quietly
(never steals the socket, never creates a competing hardware controller);
a dead one → stale file removed, bind retried once. Shutdown unlinks only
its own socket inode (`inodeOf` comparison), so a replacement socket created
by someone else in the meantime is never removed.

**Tests.** `internal/api/api_test.go`: second Serve on a live socket →
`ErrAlreadyRunning` and the original still serving; stale plain file and
closed-listener file both replaced successfully; `ProbeAlive` dead cases.

**Limitation.** Inherent UDS race (probe-then-remove) is acceptable: bind is
atomic, so at most one instance wins the socket; the loser exits.

### 11. Duplicate GUI instances after daemon restarts — DONE

**Fix.** `openGUI` signals only a pid verified via `/proc/<pid>/comm` to be
exactly `strikehub-gui`; dead or recycled pids are cleared from the record.
The GUI re-registers its pid every 30 s (`registerGUI` in `internal/ui/app.go`,
bounded fast retries first), so a restarted daemon finds the running GUI
instead of spawning a duplicate window. `spawnGUI` reaps its child (finding
3).

**Tests.** `internal/daemon/gui_test.go`: self-alive, test binary is not the
GUI, pid beyond the kernel limit neither alive nor GUI, reaped child neither.

**Limitation.** End-to-end "restart daemon → tray Open reuses the running
GUI" needs a live session; checklist item.

### 12. Event-driven PropertyNotify watcher — DONE

**Fix.** The 50 ms X11 property poll in `internal/ui/xtray.go` is replaced by
event-driven monitoring: `XSelectInput(PropertyChangeMask)` on the window,
`unix.Select` on `XConnectionNumber` with a bounded 500 ms timeout tick
(stop-responsiveness and self-healing), `XPending` drain (never `QLength`),
foreign KWin `PropertyNotify` events tolerated (e.g.
`_KDE_NET_WM_USER_CREATION_TIME`), `EINTR` continues the loop. The state
transition mechanism is unchanged: single `_NET_WM_STATE` read, EWMH
ClientMessage to root (`sh_send_state`) — the form KWin on Wayland honors —
and `onHidden` invoked outside the lock. The event mechanism was verified
with a two-connection probe before the rewrite. gofmt-clean file.

**Tests.** Compile + UI race suite; the watcher itself is X-session
behavior — checklist item (KDE Plasma XWayland minimize-to-tray must be
re-confirmed in the live session).

**Limitation.** None known beyond the physical re-verification.

### 13. GUI accessible without a tray host — DONE

**Fix.** `checkState` gates the hide-to-tray transition on the daemon's tray
availability (`allowHide` callback reading the snapshot's `Tray` flag). With
no tray host the watcher leaves the window manager's ordinary iconified state
alone — taskbar button intact, window reachable — instead of applying
SKIP_TASKBAR and hiding with no icon to bring it back. Before the first
snapshot arrives the gate defaults to "do not hide" (safe). The gate is
evaluated outside the X lock; a stale gate read self-corrects on the next
tick.

**Tests.** Compiled and race-tested with the UI suite; behavior is session-
dependent — checklist item.

**Limitation.** Tray availability is only as fresh as the 2 s state refresh;
a tray host appearing/disappearing between refreshes delays the gate change
by at most one refresh period.

### 14. Preserve design, illustration, sliders, icons — CONSTRAINT HONORED

No visual or interaction changes in this pass except the new banner text for
the pending state (finding 5) and the tray-gated minimize behavior
(finding 13), both required by the review. Product illustration, custom
sliders, taskbar/tray icons and the dark theme are untouched. gofmt
invariants preserved: `app.go` stays at exactly its 3 baseline hunks;
`xtray.go`/`haptics.go`/`slider.go` stay clean. Physical visual confirmation
is a checklist item.

**Confirmation.** Done 2026-12-15: the user walked the live GUI (opened from
the tray) and confirmed design, illustration, sliders, icons and the click
heatmap are unchanged and working (checklist item 10).

---

## Bug found by the new tests (fixed in `44551a6`)

`store.normalize()` rewrote a saved `ActiveSoftware` index of `0` to `-1`
whenever software profiles existed ("0 means unset" heuristic), while the
daemon assigns **0-based** indices (`profiles.go`) and uses `-1` as the none
sentinel. Net effect: activating the *first* software profile never survived
a restart. `normalize` now only clamps out-of-range/stale indices to none;
`internal/store/store_test.go` pins 0, 1, -1 and stale-index round-trips plus
the no-profiles case.

---

## Bug found during hardware verification — tray single-click open (this pass)

**Symptom.** On KDE Plasma (XWayland), after minimize-to-tray a single
left-click on the tray icon (one `Activate`) did not reliably bring the window
back: it stayed `IsUnMapped` and a second click was often needed.

**Root cause.** Two issues compounded:

1. KWin does **not** de-iconify a window when `_NET_WM_STATE_HIDDEN` /
   `_NET_WM_STATE_SKIP_TASKBAR` are merely *removed*; the window stays
   `IsUnMapped`. Clearing the EWMH state alone (what `reveal()` used to do)
   is not enough to restore it.
2. The state-removal ClientMessages went out on the private X connection while
   the actual map came from GLFW's `ShowWindow` on the GL thread's connection
   — two connections with no ordering, so the map could race the WM's
   iconify. GLFW's `_glfwPlatformShowWindow` also early-returns when it thinks
   the window is already visible, so `win.Show()` can skip the map entirely.

**Fix.** `reveal()` (`internal/ui/xtray.go`) now sends an explicit
`XMapWindow` on the private connection *after* the two state-removal
ClientMessages, so the removals and the map are ordered on one connection and
KWin processes the HIDDEN removal before the MapRequest. `showWindow`
(`internal/ui/app.go`) additionally re-asserts the show once after 200 ms
(`reassertShow`) as a race safety net, guarded by `inTray` so it never re-shows
a window the user has hidden back to the tray. Mapping an already-mapped
window is a no-op, so the extra map is harmless.

**Verification (2026-12-15, live KWin session).**

- `SIGUSR1` (the exact signal the daemon sends on tray open) restored the
  window **4/4** cycles: `IsUnMapped` + `[HIDDEN, SKIP_TASKBAR]` → one signal
  → `IsViewable` + `[FOCUSED]`.
- A real D-Bus `org.kde.StatusNotifierItem.Activate` **method call** (the
  message Plasma sends on left-click) restored the window **4/4**, with the
  daemon logging "signalled to open window" and exactly one GUI process (no
  duplicate spawn).
- Trace (`STRIKEHUB_TRACE=1`) confirmed the ordering: `reveal: enter
  map_state=0` → `XMapWindow` → window `IsViewable`; the 200 ms re-assert then
  found `map_state=2` and was a no-op.
- A literal physical left-click on the tray icon (05:34:16) was recorded
  end-to-end with `dbus-monitor` + a window-state poller: plasmashell sent
  `ProvideXdgActivationToken` + `Activate` (exactly one method call, serial
  40436), the daemon logged exactly one "signalled to open window", one
  `showWindow`->`reveal` cycle ran, and the window went `IsUnMapped` +
  `[HIDDEN, SKIP_TASKBAR]` -> `IsViewable` + `[FOCUSED]` with no duplicate GUI
  process; the re-assert again found `map_state=2` (no-op).

**Harness note.** An early apparent failure was a `dbus-send` artifact:
fire-and-forget `dbus-send` (no `--print-reply`) emits a D-Bus *signal*, not a
*method call*, which systray does not route to the `Activate` handler. With
`--print-reply` (a proper method call, as Plasma sends) the path works. This
is a test-tool quirk, not a product issue.

---

## Bug found during icon-swap verification — stale desktop-entry icon (post-pass, 2026-12-15)

**Symptom.** With the product-photo-icons build installed, the tray icon
showed the new mouse crop but the KDE task bar (and app-menu entry) kept
showing the old raster: the window's `_NET_WM_ICON` and the daemon's embedded
tray icon had changed, the task bar had not.

**Root cause.** KDE resolves a window's icon through the matching `.desktop`
entry's `Icon=` path, not through `_NET_WM_ICON`. On machines where
`~/.local/share/applications/strikehub.desktop` and a hicolor icon were
installed by hand, `Icon=` points at a static file
(`~/.local/share/icons/hicolor/128x128/apps/strikehub.png`) plus a stale
scalable vector; nothing kept those in sync with the binary, so every icon
change left the task bar stale. (The repo's daemon writes only the autostart
entry, which carries no `Icon=`.)

**Fix.** `internal/ui/desktopicon.go`: the GUI refreshes that on-disk raster
from its embedded `icon.png` at startup and removes the stale scalable vector
slot (the project ships no vector any more). Gated on the entry or an icon
file actually existing, so clean machines get no side-effect writes; failures
are best-effort and silent.

**Tests.** `internal/ui/desktopicon_test.go`: hermetic, fake `HOME` — clean
machine untouched; installed machine gets the embedded bytes written and the
stale vector removed; second pass idempotent.

**Verification (2026-12-15, live session, commit `f8d1783`).** The fix build
ran on the live system: the on-disk raster became byte-identical to the
embedded `icon.png` (md5 `2ecc03cc…`), the stale svg was removed, the entry
file itself was untouched, and no extra window appeared. A screen capture
showed the mouse crop in the system tray and in the task bar band; the user
confirmed in the live session that tray, task bar and title bar all show the
intended icon ("working as intended … for the icons"). The test install is
reversible: binaries and icon files are backed up under `/tmp/opencode/`.

**Limitation.** KDE caches icons in memory; a shell that already cached the
old file could keep showing it until the entry is re-created or plasmashell
restarts. Not observed in this session.

---

## Automated tests — coverage vs the review's list

New hermetic tests (no device, no GUI, no network): `internal/store`
(persistence, quarantine, backups, normalization), `internal/api` (strict
JSON, oversize, single-instance, stale sockets, ProbeAlive), `internal/daemon`
(pending engine, deferred error, rate ceilings, analog round-trip, strict
decode, spawnGUI PATH stub, process identity), `internal/hidpp` (CRC).

| Review test area | Coverage |
|---|---|
| Daemon reconnect behavior | **Not covered hermetically** — needs a fake device seam; monitor-loop re-apply reuses the tested pending engine. Hardware checklist. |
| Failed config application and retries | Engine state machine covered; full apply path needs a device. |
| Quick device disconnect/reconnect | Not covered (seam); `withDevice` serialization audited statically. |
| Concurrent hardware operations | Lock-order static audit + race detector on engine paths; no concurrent device test. |
| Device disconnection during profile writes | Not covered (seam); writes hold `devMu` for the whole session. |
| Malformed API requests | **Covered** (`api_test.go`, `decode` unit). |
| Configuration persistence | **Covered** (`store_test.go`, incl. the ActiveSoftware bug). |
| Invalid and interrupted backup restoration | Structural rejection **covered**; interrupted flash restore needs a device. |
| Daemon and GUI single-instance | Socket-level **covered**; pid-identity **covered**; end-to-end needs a session. |
| Rapid trigger state representation | Codec-level **covered**; physical encoding pending (finding 6). |
| Desired versus actual hardware settings | Rate ceilings/deferral/persistence/banner **covered**; actual confirmation needs a device. |

**On mockable hardware interfaces:** the review allows introducing them
"where necessary without unnecessarily rewriting the working HID++
implementation". `hidpp.Device` is a concrete type used across every call
site; threading an interface seam through the daemon would be a wide
rewrite of working code. Decision: test the pure logic and engine state
hermetically (done above), and cover device-interaction areas with the
physical checklist instead. If deeper coverage is ever wanted, the natural
seam is a small `deviceAPI` interface around the handful of methods the
daemon calls — deliberately not done in this pass.

---

## Gates (all run in `/home/dragonized/strikehub-dev`)

Environment: Go 1.27.5, `GOFLAGS=-mod=mod GOPROXY=off GOSUMDB=off`,
`CGO_ENABLED=1` (X11).

- `gofmt`: all 17 baseline files at or below their recorded hunk counts
  (`app.go` exactly 3; `xtray.go`/`haptics.go`/`slider.go` 0); `store.go`
  0; every new test file 0.
- `go build ./...` — green.
- `go vet ./...` — green.
- `go test ./...` — green (api, daemon, hidpp, hits, store, ui; the rest
  have no test files).
- `go test -race ./internal/daemon/ ./internal/store/ ./internal/api/
  ./internal/hidpp/ ./internal/ui/ ./internal/hits/` — green.
- Production builds: `bin/strikehubd` and `bin/strikehub-gui` built in the
  worktree only (`bin/` is gitignored). **Not installed, not run against the
  live setup.**

---

## Hardware checklist (user-assisted; status updated as items are walked)

1. **RapidOff (finding 6):** toggle rapid trigger off on the physical mouse;
   confirm behavior matches and the UI checkbox reflects it after a refresh.
   — **TESTED 2026-12-15:** level-0 "off" is **rejected** by the device:
   `SetRapidTrigger(level 0)` times out every attempt and the device stays
   at level 1, while a level-1 write in the same session succeeds. The
   daemon's warn/pending/retry behavior worked as designed (nothing
   reported as applied); the change was reverted cleanly. The level-0
   encoding is confirmed wrong on this firmware — a real "rapid off" needs
   a different mechanism (future work). See finding 6.
2. **Tray UX (findings 12–14):** on KDE Plasma (XWayland): left-click tray
   icon opens the window, right-click menu works, minimize hides to tray and
   the tray icon brings it back; taskbar entry behavior unchanged.
   — **FIXED + VERIFIED 2026-12-15 (incl. physical click):** the single-click
   open bug (window stayed `IsUnMapped`) is fixed by an explicit `XMapWindow`
   in `reveal()` plus a 200 ms re-assert (see "Bug found during hardware
   verification"). Left-click open verified **4/4** via `SIGUSR1` and **4/4**
   via a real D-Bus `Activate` method call; right-click menu, minimize-to-tray
   and taskbar behavior confirmed working. A literal physical left-click on the
   tray icon was then recorded end-to-end (05:34:16): plasmashell sent
   `ProvideXdgActivationToken` + `Activate` (serials 40435/40436), the daemon
   logged exactly one "signalled to open window", the GUI ran one
   `showWindow`->`reveal` cycle (the 200 ms re-assert found `map_state=2`,
   no-op), and the window went `IsUnMapped [HIDDEN, SKIP_TASKBAR]` ->
   `IsViewable [FOCUSED]` with no duplicate GUI process. Item complete.
3. **No-tray accessibility (finding 13):** with no tray host available,
   minimize leaves a normal taskbar entry (window reachable). — pending.
4. **Wired/wireless polling (finding 5):** with the mouse wired at a 1000 Hz
   ceiling and 8000 Hz desired, the banner shows the deferred/pending state
   and the preference is not lost; switching to LIGHTSPEED wireless applies
   8000 Hz.
   — **VERIFIED 2026-12-15 (physical cable swap):** with the mouse wireless,
   `SetRate 8000` applied cleanly (live 8000, no pending). Unplugging the
   LIGHTSPEED dongle and plugging the USB-C cable reconnected wired at the
   1000 Hz ceiling; the connect path deferred the rate ("settings deferred
   (report rate 8000 Hz deferred: current connection supports up to 1000 Hz
   (8000 Hz needs LIGHTSPEED wireless)) — re-checking in 5m0s"), the GUI
   banner showed "⚠ Settings not confirmed on device: …" (screenshot) with
   the dashboard noting the wired cap, and both snapshot and config kept
   rateHz 8000 — the preference was not lost. The slow 5-minute re-check
   fired on schedule (armed 05:59:18, logged 06:04:20): re-apply, still
   deferred, re-armed ("settings still deferred … — next check in 5m0s")
   without consuming the attempt ceiling. Unplugging the cable and
   re-plugging the dongle reconnected wireless (06:04:51, mode Onboard
   reset); the connect path re-applied 8000 Hz cleanly (silent apply,
   pending cleared, banner back to "● Connected", live 8000, wireless
   support list restored). Hermetic coverage added for the arming schedule
   (`TestDeferredScheduleArming`); gofmt/vet/test/race green.
5. **Reset detection (finding 4):** unplug/replug the mouse (USB
   re-enumeration → Onboard mode); the daemon re-applies the policy within
   ~6 s (check the daemon log for "firmware reset detected").
   — **VERIFIED 2026-12-15 (physical dongle unplug/replug):** unplugging
   the LIGHTSPEED dongle dropped the device ("device lost"); on replug the
   mouse reconnected in **Onboard** mode (the known re-enumeration reset)
   while the desired cfg.Mode was Software. The daemon re-applied the
   policy immediately — the connect path re-applies on every reconnect
   (applyPolicyDev reads the live mode, sees Onboard≠Software, switches
   the device and writes the software settings). Clean apply: no "apply
   policy failed", no connect warning, `pending=None`, no `lastErr`;
   verifyApplied's mode read-back confirmed Software. The ~6 s health-tick
   backstop (detectPolicyReset) then ran for ~3 min (roughly two dozen
   checks) logging **zero** "firmware reset detected" — ongoing
   confirmation the live mode stayed equal to the desired Software mode.
   Mechanism note: the literal "firmware reset detected" line is the
   health-tick backstop for mode drift *while staying connected*; on a
   clean unplug/replug the connect path re-applies first, so that line
   correctly does not appear. The finding's purpose (detect the reset,
   re-apply the policy) is verified.
6. **Restore flow (finding 8):** back up, modify, restore; confirm the
   recovery backup appears before the restore and a deliberate failure names
   the sector + recovery path.
   — **VERIFIED 2026-12-15:** recovery backup created and logged *before*
   the restore; config round-tripped byte-identical (defaultSlot 1→2→1,
   sha256 stable). The deliberate-failure naming leg still needs a real
   mid-write interruption.
7. **No-op writes (finding 9):** setting a profile name/rate to its current
   value performs no flash write (no device activity in the log).
   — **VERIFIED 2026-12-15 (A/B against the live device):** on slot 2
   (disabled, so the active profile was undisturbed), `WriteProfile
   {"slot":2,"patch":{"name":"probe"}}` performed a real flash write
   (255-byte sector; read-back shows `probe`). Re-issuing the same name
   logged `sector 2: patch is a no-op — skipping flash write` and performed
   no sector write. Restoring `name:""` performed another real write; the
   profile returned to baseline (name `''`, dpi 800, rate 8000, enabled
   false). The restored sector differed from baseline only in the name
   region (`0x00` vs erased `0xFF` — the product's normal empty-name
   encoding) and the recomputed CRC-16; every functional field matched.
   The production daemon logs nothing about sector writes, so the "no
   device activity in the log" criterion was observed with temporary
   STRIKEHUB_TRACE-gated lines at the exact skip/write decision point in
   `patchProfileSector`; the instrumentation was reverted afterwards (tree
   clean, deployed binary untouched — the trace build stayed in `/tmp`).
   Observation: firing `SetMode`→read→`SetMode` back-to-back (no settle
   time) dropped the wireless link once ("device error 0x08 (busy)"); the
   mouse recovered on a physical wake and the daemon reconnected
   automatically. With settle time between commands the whole sequence ran
   cleanly.
8. **Single instance (finding 10):** starting a second daemon while one runs
   exits quietly; the running instance keeps serving.
   — **VERIFIED 2026-12-15:** second daemon exits with "strikehubd is
   already running"; the running instance keeps serving.
9. **GUI re-registration (finding 11):** restart the daemon, then tray
   "Open" reuses the running GUI instead of spawning a duplicate.
   — **VERIFIED 2026-12-15:** daemon restart → GUI re-registers on the 30 s
   tick → tray Activate signals the running GUI ("signalled to open
   window"); exactly one GUI process, no duplicate.
10. **Visual parity (finding 14):** design, illustration, sliders and icons
    unchanged.
    — **VERIFIED 2026-12-15 (user eyeball on the live GUI):** with the window
    opened from the tray, the user walked the tabs and confirmed the design,
    product illustration, custom sliders and icons are unchanged (the
    polished dark UI as approved) and the click heatmap still renders and
    tracks correctly on the mouse. No visual drift from the reliability
    pass; the only UI additions remain the pending-state banner fields and
    the tray-gated minimize. Item complete.

---

## Second review pass — 2026-12-15 (findings H1–H3, M1–M6, L1–L3)

Basis: the peer-review handoff (`StrikeHub-Qwen4-Review-Handoff.md`), traced
against HEAD `c385d23` — exactly the reviewed commit, so the review's line
numbers apply directly to the current code. Ground rules honored: smallest
coherent change per root cause; hermetic tests only (fake devices / temp
dirs); no physical-device claims beyond the cited kernel-journal captures;
the live daemon, installed desktop files, udev configuration and the mouse
are untouched; nothing is deployed, tagged or published from this pass.
Each finding below states: confirmed status at `c385d23`, implemented fix,
hermetic test result, and remaining limitation.

### H1. Discovery can select an unrelated Logitech mouse — FIXED

**Confirmed status.** Still applies at `c385d23`. `findMouse`
(internal/daemon/daemon.go:548–585) scored candidates by name and features
(+6 Superstrike-like name, +8 analog-buttons, +4 onboard-profiles, −4
receiver name) and selected the *smallest* positive score — inverted from
its own comment — so an unrelated mouse qualifying with onboard profiles
alone (score 4) outranked the genuine Superstrike (score 18), and
connectAsync applied the configured policy to whatever won
(daemon.go:529–542). Fixing the comparison direction alone would still
leave other devices eligible, exactly as the review says.

**Identity evidence.** Adequate, from repository/hardware captures, not
guesses:

- Wireless `046d:40bd` — hid-logitech-dj child of the LIGHTSPEED receiver,
  kernel name "Logitech X2 SUPERSTRIKE", HID++ 4.2, device index 0x01
  (kernel journal capture 2026-12-15; upstream
  k4z-1337/linux-superstrike `REVERSE_ENGINEERING.md` notes).
- Wired `046d:c0a8` — kernel name "Logitech PRO X2 SUPERSTRIKE" (kernel
  journal capture 2026-12-15 01:35:50, `usb 6-4: New USB device found,
  idVendor=046d, idProduct=c0a8`).
- `046d:c54d` is the LIGHTSPEED receiver itself — a transport, not the
  mouse — and is explicitly excluded.

The captures never show wireless and wired enumerating simultaneously;
simultaneous enumeration is treated as ambiguity, not as a tie to break.

**Implemented fix.** `findMouse` (now a Daemon method) gates candidates on
the sysfs USB identity parsed from `HID_ID` — never on the marketing name
or the feature set. `hidpp.Discover` parses `HID_ID` into
`Device.VendorID`/`Device.ProductID`; a malformed or unreadable identity
stays 0:0 and matches nothing (fail closed). Only `046d:40bd` and
`046d:c0a8` are eligible; the receiver and every unrelated mouse are
ineligible regardless of name or features. More than one eligible candidate
fails closed with an "ambiguous identity" error instead of guessing. Every
handle not returned is closed before returning, so a rejected or ambiguous
discovery leaks no file descriptors (part of review M4's handle-leak; the
rest of M4 — multi-index probing, monitor TOCTOU, connect-after-Shutdown —
is addressed under M4). Discovery is injectable via a `Daemon.discover`
field (production: `hidpp.Discover`), so the acceptance lineups run
hermetically.

**Test result.** `internal/daemon/findmouse_test.go` (hermetic; fake
lineups, no hardware): genuine `40bd` wins over an impostor with a
Superstrike-like name, an unrelated mouse and the receiver; wired `c0a8`
qualifies alone; unrelated-alone is rejected with an error naming the
supported identities and `connectAsync` publishes nothing (no device, no
writes); a dual-identity lineup fails closed as ambiguous; `connectAsync`
publishes exactly the identity-verified device from a mixed lineup.
`go build ./...`, `go vet ./...`, `go test ./...` and
`go test -race ./...` green.

**Remaining limitation.** Selection is identity-only by design: a genuine
device whose sysfs `HID_ID` cannot be read is rejected (fail closed) rather
than trusted on name alone. The dual-transport ambiguity path has not been
observed on hardware; if it ever occurs in practice, a transport preference
would be a user decision, not a guess in code.

---

### H2. Full restore can corrupt flash; recovery path is unreliable — FIXED

**Status: confirmed at `c385d23`, still applies.** Traced before editing:

- `ops.go restore()` created the recovery backup in one `withDevice`
  session, then wrote sectors in a *second* session — the backup and the
  mutation could land on different devices if the mouse re-enumerated
  between them.
- The restore preflight was conditional on `ProfileInfo` succeeding (its
  failure silently skipped range validation), never compared the decoded
  payload length to the device's `SectorSize`, and never verified the
  backup's original CRC. `hidpp.writeSector` *recomputes* the trailing
  checksum over whatever bytes it is handed, so a corrupted payload was
  "repaired" into a valid CRC and baked into flash. A corrupt sector late
  in the list could fail after earlier sectors were already written.
- `store.Validate` accepted duplicate slot/sector mappings — two entries
  claiming one slot would silently overwrite each other on restore.
- `profiles.go ImportProfile` checked kind and `len(raw) >= 4` only: no
  version gate (the export stamps `"version": 1`, the import ignored it),
  no exact size check, no CRC check.
- The recovery snapshot used unchecked `ReadSector` (no CRC verification),
  and the backup's `Enabled` flags were never restored — they live in the
  control sector and are written via `SetProfileEnabled`.

**Implemented fix.** One session, whole-document preflight, precise errors:

- `hidpp.VerifySectorCRC(raw)` exported: verifies the payload's trailing
  CRC-16/CCITT-FALSE against the payload itself. `writeSector`'s recompute
  stays as-is (it is identity for valid input); verification now happens
  *before* the write, so a corrupt payload can never be repaired into flash.
- `store.Validate` rejects duplicate slot/sector mappings (the named
  deficiency). It deliberately does *not* add CRC/exact-size checks: those
  need the device layout, so they live in the daemon preflight; the store
  stays dependency-free and existing valid v1 backups keep loading.
- `daemon/ops.go`: new `sectorDevice` interface seam (`ProfileInfo`,
  `Profiles`, `WriteSectorRaw`, `SetProfileEnabled`) — same pattern as the
  existing `verifyDevice` seam — so the pipeline runs hermetically against a
  fake device. `preflightRestore` validates the whole document before the
  first flash write: layout metadata required (never optional), slot/sector
  ranges against the device's own `Count`, unique slot/sector mappings,
  exact payload size vs `SectorSize`, original CRC. `restoreSectors` runs
  the whole pipeline in the single `withDevice` session: metadata →
  preflight → CRC-checked recovery snapshot via `Profiles()` (only written
  once the document is known good, so a refused restore touches nothing) →
  data-sector writes → enabled flags via `SetProfileEnabled` *only where
  they differ* (flash wear; the control sector is not a data sector) →
  cache refresh, same session.
- Error split: a preflight refusal reports "restore refused: … — zero
  writes performed" with no recovery path (nothing changed); a mid-write or
  enable failure embeds the sector, the count of sectors written so far,
  the underlying error, and the recovery backup path; a config-save failure
  after successful sector writes keeps its own wording plus the recovery
  path. `restore()` maps `ErrNotConnected` to "restore needs the mouse"
  (nothing modified).
- `profiles.go`: `profileExportVersion = 1` constant; `ImportProfile` now
  gates on the export version (missing → refuse; ≠1 → refuse naming the
  version) *before any device use*, and inside the write session checks
  readable layout metadata, exact size vs the device's `SectorSize`, and
  the original CRC before `WriteSectorRaw`. The old `len < 4` floor is
  dropped (the exact check subsumes it online). Export still writes v1 —
  valid existing v1 backups/exports are unaffected.

**Test result.** `internal/daemon/restore_test.go` (hermetic; fake
`sectorDevice`, test-local CRC-16 fixtures, temp config dir): a corrupt
sector *late* in the document means zero writes, no recovery file, and an
error naming the CRC and "zero writes performed"; a wrong-size payload is
rejected naming both sizes; duplicate mappings are rejected; unreadable
layout metadata refuses with zero writes; a mid-write failure reports the
sector, the earlier-sector count, the injected error and the recovery path,
and that backup exists and loads with the pre-restore snapshot; an enable
failure reports the differing slot and recovery path after all data sectors
were written; a fully valid v1 restore succeeds with the exact call order
(info → snapshot → writes 1,2,3 → enable only slots 2,3 → refresh, all
against the one device instance); config-only restore works offline with a
config recovery snapshot; the import version gate refuses v2 and
unversioned documents while a valid v1 passes the gate. `store_test.go`
adds duplicate-slot/duplicate-sector rejection plus a unique-mappings-accepted
compatibility case. Full `go build ./...`, `go vet ./...`, `go test ./...`
and `go test -race ./...` green.

**Remaining limitation.** No physical-device claims: the pipeline was
exercised only against the fake device. The enabled-flag restore is new
behavior (the old code never restored flags); it is covered hermetically
and on hardware by the existing restore path's read-back verification, but
a physical flash-cycle check belongs to the hardware checklist, not this
pass. Uncertain wire encodings (Rapid Trigger Off replacement, M6) stay
pending on evidence — not guessed here.

---

### H3. A slow daemon can lose its socket to a second instance — FIXED

**Status: confirmed at `c385d23`, still applies.** `internal/api` and
`cmd/strikehubd` were untouched by H1/H2, so the reviewed lines still hold:

- `api.Serve` decided ownership from one short read: `ProbeAlive` dialled
  with a 400 ms timeout and made a single 512-byte read with a 600 ms
  deadline. A timeout or a reply split across reads fell through to
  `os.Remove` even while the other daemon still held the listener open —
  the slow daemon lost its socket file to the starter.
- There was no ownership lock at all: two daemons started simultaneously
  raced on the socket path, and a second daemon started with a *custom*
  `-socket` path never collided at all even though it would share the same
  mouse device and config directory.
- `main.go` exited **0** when another instance was already running, so
  scripts and service managers could not tell a refused start from a clean
  one.

**Implemented fix.** OS-held ownership lock for the daemon lifetime:

- `api.AcquireInstanceLock` takes an exclusive, non-blocking `flock` on a
  **fixed per-user path** (`LockPath`: `$XDG_RUNTIME_DIR/strikehub.lock`,
  falling back to `~/.config/strikehub/strikehub.lock` or the temp dir —
  mirroring `SocketPath`'s resolution but with a constant name). The path
  deliberately does not depend on `-socket`: two daemons with different
  custom socket paths still serialize, because they share device and config
  ownership. The kernel drops the lock when the process dies — even on
  SIGKILL — so a crashed daemon never wedges the next start. The holder's
  PID is recorded in the lock file (0600) for diagnostics; the file is
  never unlinked (the lock lives on the inode; unlinking would race a
  concurrent opener).
- `Serve` takes the lock **first**, for the daemon's lifetime (released by
  the returned shutdown func, after the socket file is removed). A second
  instance — same path or custom path — is refused with `ErrAlreadyRunning`
  before it touches anything. Stale-socket recovery (probe → remove →
  rebind) therefore only ever runs under the lock: the only thing that can
  own the path at that point is a dead process. A live server that still
  answers a Ping (a foreign listener, or an older daemon without the lock)
  is never stolen from. Socket stays 0600.
- `ProbeAlive` hardened as defense in depth: it now accumulates reads
  until the full reply (`"ok": true`) arrives, the peer closes, or the
  deadline passes — a split or late reply can no longer be mistaken for
  death by a single short read.
- `main.go`: `ErrAlreadyRunning` now exits **1** (a refused second start is
  a failed start), and the error names the guard that fired (lock holder
  PID, or the answering socket).

**Test result.** `internal/api/lock_test.go` (hermetic; `XDG_RUNTIME_DIR`
redirected to a temp dir per test, no hardware, no real-user paths):
instance-lock handover (second acquisition refused naming the holder PID;
rejected attempt does not clobber the PID record; release hands over);
concurrent startup on one path (exactly one wins and keeps serving, the
other is refused); custom-path serialization (B refused while A holds the
lock, B's socket file never created, B binds cleanly after handover);
stale recovery only under the lock (stale file untouched while refused,
recovered after handover); live split/slow reply not stolen (probe
accumulates the two-write reply → `ErrAlreadyRunning`, socket file
survives); socket and lock file both 0600; `LockPath` resolution mirrors
`SocketPath` across all three fallbacks. Existing `api_test.go` tests keep
passing under the lock (each test redirected to a temp runtime dir);
`TestSingleInstance` now documents the refusal happening at the lock.
Full `go build ./...`, `go vet ./...`, `go test ./...` and
`go test -race ./...` green; both native builds (`strikehubd`,
`strikehub-gui`) compile to `/tmp/opencode/h3-check/` — not installed, not
run against the live setup.

**Remaining limitation.** No physical-device or multi-process claims: the
concurrency tests run in one process (flock semantics are kernel-enforced,
but a two-process race on a real machine was not exercised). The lock is
advisory — a second *older* build without the lock can still race the
socket; the hardened `ProbeAlive` is the only guard there, and it now
requires a complete reply before removing. `ErrAlreadyRunning` exiting 1
changes the contract for anything that scripted "exit 0 = fine"; the
autostart desktop entry and the tray are unaffected (neither inspects the
exit code).

---

### M2. Failed read-back can get marked confirmed — FIXED

**Status: confirmed at `c385d23`, still applies at `b23029e`.** H1/H2/H3
did not touch the verification paths, so the reviewed lines still hold:

- `applyPolicyTracked` cleared pending whenever `verifyApplied` returned
  an empty mismatch list — and `verifyAppliedOn` **skipped every getter
  that failed** (`err == nil && …`), so a device that answered nothing at
  all was "confirmed".
- The three direct setters (`setAnalog`, `setDPI`, `setRate`) each
  guarded their read-back with `if … err == nil` and returned without
  marking anything pending when the read failed after a successful write
  acknowledgement.
- DPI verification compared **X only** (`sw.DPIX`), even though the
  extended DPI feature (0x2202) exposes Y — a Y-only failure was never
  caught.

**Implemented fix.** Four-state verification, per the acceptance
criteria:

- New `verifyVerdict` buckets every checked field: `Mismatched` (device
  disagrees), `Unreadable` (getter failed — **not confirmable now**),
  `Unsupported` (device lacks the feature — nothing to confirm).
  `confirmed()` requires zero mismatches **and** zero unreadable fields;
  unsupported never blocks confirmation.
- New `hidpp.ErrUnsupported` sentinel: the feature-missing errors
  (ANALOG_BUTTONS, OnboardProfiles, adjustable-DPI, report-rate) are
  wrapped with it, so verification can tell "the device cannot do this"
  from "the read failed right now". Original message texts are preserved
  (sentinel appended).
- `verifyAppliedOn` rewritten to bucket every getter: mode, DPI X **and
  Y** (Y compared only where `CurrentDPIXY` reports the DPI_Y capability
  bit set; unexposed Y is bucketed unsupported, never a mismatch), rate,
  both analog buttons, and the onboard active-sector check.
- `applyPolicyTracked`: unreadable fields keep the settings pending
  (retry engine re-applies and re-verifies; the existing attempt ceiling
  still bounds it); unsupported fields are logged only. A device that
  vanishes mid-verification yields an unreadable verdict — offline is
  never confirmation.
- New `hidpp.Device.CurrentDPIXY()` reads X and Y (Y only with the
  capability bit; X word and its zero-fallback follow `CurrentDPI`
  exactly; a capability-read failure fails the whole read rather than
  guessing).
- Direct setters: `setDPI` and `setRate` now route their read-back
  through seam functions (`verifyDPIAfterSet` / `verifyRateAfterSet`,
  small `dpiReader`/`rateReader` interfaces in the established
  `sectorDevice` style) — a failed read after a successful
  acknowledgement marks the change pending ("acknowledged but read-back
  failed"), and `setDPI` compares Y where exposed. `setAnalog` routes
  its read-back through `analogReadbackProblem`: a failed read appends
  "read-back failed after set" instead of passing silently.

**Test result.** `internal/daemon/verify_test.go` (hermetic; fake
`verifyDevice`/`dpiReader`/`rateReader`, no hardware, no real device
nodes): all-match confirms; every-getter-fails stays unconfirmed with no
invented mismatches (5 unreadable fields); **Y-only mismatch** caught
(X matches, Y differs); unexposed Y bucketed unsupported and never a
mismatch; unsupported features never block confirmation; plain mismatch
bucketed; onboard sector unreadable/unsupported/mismatch; failed read
after successful setter ack stays unconfirmed for DPI, rate and analog;
Y-only and X mismatches at the DPI seam; live caches refresh on
successful reads; rapid-off convention preserved; offline verification
never confirms. Full `go build ./...`, `go vet ./...`, `go test ./...`
and `go test -race ./...` green; both native builds compile to
`/tmp/opencode/m2-check/` — not installed, not run against the live
setup. `gofmt` clean on every touched file (the pre-existing EOF-newline
debt in `ops.go` was fixed as a side effect; untouched files keep their
recorded debt).

**Remaining limitation.** No physical-device claims: the confirmation
logic is exercised against fakes only. The setter *glue* (the
`withDevice` closures around the seam functions) is straight-line code
not covered by a fake wire layer — building one would mean simulating
HID++ feature enumeration, which is out of scope for this pass; the
decision logic inside the seams is fully covered. A getter that fails
permanently now keeps settings pending until the attempt ceiling pauses
retries (previously it "confirmed" silently) — that is the intended
trade: unconfirmed beats falsely confirmed.

---

### M1. Concurrent settings can leave disk and hardware inconsistent — FIXED

**Status: confirmed at `c385d23`, still applies at `d6be908`.** H1–H3
and M2 did not touch the setter lock structure, so the reviewed lines
still hold (line numbers shifted): `setDPI` (`ops.go:982`) saves under
`mu`, unlocks, then writes under `devMu` via `withDevice`; `setRate` and
`setAnalog` follow the same persist→unlock→write shape. Two concurrent
setters can persist in one order and write in the other, leaving disk
and hardware disagreeing, and an older operation's completion can reset
or clear pending bookkeeping a newer operation established.

**Implemented fix.** A transaction mutex serializes whole settings
transactions, per the acceptance criteria:

- New `txnMu` on `Daemon` (`daemon.go`); the documented lock order is
  now **txnMu → devMu → mu, never the reverse**. Every settings
  mutator takes `txnMu` for its whole body: `setMode`, `setSoftware`,
  `setAnalog`, `setDPI`, `setRate`, `switchProfile`, `importHits`,
  `restore` (sector writes + recovery backup + config save + apply),
  `setLock`, `applySoftwareProfile`, and the public
  `applyPolicyTracked`. Persist, device write, read-back and pending
  bookkeeping therefore happen as one unit: a second setter can never
  persist or write underneath an in-flight transaction, and an older
  operation cannot leave pending state that contradicts a newer one.
- `applyPolicyTracked` split into a public lock-taking wrapper and
  `applyPolicyTrackedHeld` (the body) for the mutators that already
  hold `txnMu` (`setMode`, `setSoftware`, `setAnalog`, restore). The
  three monitor-side callers (`retryPending`, `detectPolicyReset`,
  `connectAsync`) were audited: none holds `devMu` or `mu`, so the
  public wrapper is safe there. `withDevice` callbacks never take
  `txnMu` — no lock-order inversion exists (the only nesting is
  txnMu→devMu→mu).
- Scope note: profile CRUD (`DuplicateProfile`, `ImportProfile`,
  `setProfileButton`) and `reapply`/`refreshLive` are **not** wrapped —
  the device-only paths have no persist-then-write inversion, and
  `reapply` reads config without persisting. `switchProfile` is wrapped
  because it persists the active slot.
- Offline and deferred behavior preserved: the offline branches
  (store-for-connect, wireless-ceiling refusals) are unchanged and
  still run inside the transaction; a refusal persists nothing.
- New `hidpp.NewDevice(f, path, index)` constructor seam: `Open` is
  unchanged production code, tests build a `Device` over an in-process
  socket pair. No wire behavior was invented.

**Test result.** `internal/daemon/txn_test.go` (hermetic: `syscall`
socket pair + responder goroutine speaking the classic-DPI wire
protocol, config dir redirected to a temp dir, no hardware, no device
nodes): **deterministic interleaving** — op1 gated at the wire ack
(mid-transaction, past its persist); op2 must not complete, persist or
reach the wire while op1 is in flight; on release, disk, wire order and
hardware all agree (`[800, 1600]`, final 1600). **Stale-op pending** —
a confirmed older write cannot leave contradictory bookkeeping when the
newer write's read-back is stale (pending names the newer value).
**Offline paths preserved** — setDPI/setAnalog/setRate store for
connect with the original warnings. **Ceiling guard preserved** — a
refused rate persists nothing and reaches no wire call. Negative check:
with the `txnMu` wrap temporarily removed from `setDPI`, the
interleaving test fails exactly as the review predicted ("disk changed
under the in-flight transaction: 1600, want 800") — the test pins the
fix, not just the happy path. Full `go build ./...`, `go vet ./...`,
`go test ./...` and `go test -race ./...` green; both native builds
compile to `/tmp/opencode/m1-check/` — not installed, not run against
the live setup. `gofmt` clean on every touched file (the pre-existing
EOF-newline debt in `profiles.go` was fixed as a side effect; untouched
files keep their recorded debt).

**Remaining limitation.** No physical-device claims: the transaction
serialization is exercised against a fake wire device only. Real-device
timing (the ~2 s settle between commands) is untouched by this change —
`txnMu` only orders transactions, it adds no delays and changes no wire
bytes. The user's deliberate 1 kHz polling setting is not logged or
modified by any test (tests run against temp config dirs).

---

### M3. Concurrent tray rebuilds can race and crash — FIXED

**Status: confirmed at `c385d23`, still applies at `1cc3f6f`.** H1–H3,
M2 and M1 did not touch the tray package. The reviewed shape still
holds: `onReady` (fired by the backend on its own goroutine) and
`Update`→`refreshMenu`→`buildMenu` could overlap; `buildMenu` wrote the
item pointers (`battItem`, `statusItem`, `errItem`, `modeItem`, `sig`)
outside the mutex that `applyInfo`-style readers take, and pinned
`fyne.io/systray` v1.12.1 `ResetMenu` snapshots items and removes them
— `Remove` closes the item's `ClickedCh`, so two overlapping resets
could remove the same item and double-close its channel (a panic).

**Implemented fix.** Per the acceptance criteria — readiness, builds,
updates and teardown serialized; reentrant callbacks never hold a tray
lock across daemon code:

- New `backend` interface seam: every status-notifier operation
  (`SetOnTapped`, `Run`, `SetIcon`, `SetTitle`, `SetTooltip`,
  `ResetMenu`, `AddMenuItem`, `AddMenuItemCheckbox`, `AddSeparator`)
  goes through it, plus a `menuEntry` seam for items (add child,
  `Disable`, `SetTitle`, `Clicked`). `systrayBackend`/`systrayEntry`
  adapt the pinned systray API unchanged; `New` wires the real backend,
  so the public API and production behavior are untouched.
- New `buildMu` serializes everything that touches the menu:
  `onReady`, `refreshMenu` (the whole signature-check-and-rebuild, so
  `sig` can no longer be published by one build while another resets)
  and `Stop`'s teardown. `mu` now guards state and item pointers only.
  The only lock nesting is buildMu→mu (and mu alone inside
  `onExit`), so no inversion exists.
- `onExit` deliberately does **not** take buildMu: the real backend
  runs it synchronously inside `stop()`, which `Stop` holds buildMu
  around — taking it there would deadlock. The exit path touches no
  menu items, so `mu` suffices.
- `refreshMenu` re-checks `ready` under buildMu before rebuilding, so
  a teardown that lands mid-refresh cannot rebuild into a dead tray.
- `watch(item, fn)` runs every callback **lock-free** (the watch
  goroutine selects on `Clicked()`; the backend closing the channel on
  removal ends it). A click handler that reenters daemon code — e.g.
  "Reapply settings" → `daemon.reapply` → `trayUpdate` → `Update` —
  never holds a tray lock across daemon code, and `Update` takes
  buildMu only after the callback returns.

**Test result.** `internal/tray/tray_test.go` (hermetic: `fakeBackend`
/`fakeEntry` with an operation-log grammar, build gating via
test-controlled channels, and `ResetMenu` closing `Clicked` channels to
mirror systray's `Remove` — no session bus, no hardware): update
before ready is buffered and applied on ready; **overlapping
readiness/update** serialize without interleaved backend operations;
concurrent updates never double-build or corrupt `sig`; **stop during
a gated build** completes teardown safely; stop without run is a
no-op; **callback reentry** (click handler calls `Update` from inside
the watch goroutine) does not deadlock; unchanged signature skips the
rebuild. All 7 pass under `go test -race ./internal/tray/` as well.
Full `go build ./...`, `go vet ./...`, `go test ./...` and
`go test -race ./...` green (run together with the M1 gate); both
native builds compile — not installed, not run against the live
setup. `gofmt` clean on every touched file.

**Remaining limitation.** No physical tray-host claims: the fake
backend reproduces the pinned systray's observable semantics (Removed
items close `ClickedCh`; `ResetMenu` removes everything) but not its
DBus internals. KDE Plasma XWayland tray/taskbar behavior is unchanged
by construction — the production backend path is byte-identical to the
previous direct calls — but a live tray-host smoke test was not run in
this pass (live daemon untouched, per the pass constraints).

---

### M4. Discovery leaves handles open and stops at the first receiver slot — FIXED

**Status: confirmed at `c385d23`, still applies at `aa36c73`; the
handle-closure half was already mitigated by H1.** The reviewed shape
still holds: `Discover` broke out of the index loop at the first index
that answered `Ping`, so an earlier responder could hide a supported
mouse at a later index on the same node; `monitorLoop` checked and set
`connecting` in two separate critical sections, so a scheduled retry
and a forced `rescan` could both launch `connectAsync` against the
same offline state; and `connectAsync` could publish a discovered
device after `Shutdown` had closed the current handle. H1's `findMouse`
had already added `closeAll` — every handle not returned is closed, so
a rejected or ambiguous discovery leaked no fds — but that only covered
the one-handle-per-node world the break-on-first scan produced.

**Implemented fix.** Per the acceptance criteria:

- **Evaluate every candidate before selecting one.** `Discover` now
  delegates each Logitech node to a `probeNode` seam that opens and
  pings every index in `ProbeIndexOrder` (`0x01` direct, `0xFF`
  wildcard, then receiver slots `0x02`–`0x06`) — no early break. One
  `Device` is returned per answering index, tagged with the sysfs
  identity (H1), with the normal-operations 4 s timeout restored; a
  non-answering index is closed and the scan continues. A
  permission-denied open breaks the index loop and still reports
  `permDenied` (the daemon's udev hint). The probe timeout stays at
  350 ms so a dead index does not stall the scan.
- **Close every discarded handle.** `probeNode` closes non-responders
  itself. In `findMouse`, several indices answering on one node are one
  physical device (wildcard firmware replies to both the device index
  and `0xFF`), not ambiguity: duplicates are dropped by `Device.Path`
  after the eligibility filter — the first per node in
  `ProbeIndexOrder` wins — and the existing `closeAll` releases them.
  Devices with no known node path (test lineups) are never deduped, so
  H1's fail-closed rule for genuinely distinct devices is preserved.
- **Atomic discovery scheduling.** New `beginConnect` performs the
  gate check-and-set in one critical section, and `monitorLoop`'s
  scheduled retry routes through it. `rescan` was audited and already
  performs an atomic check-and-set in a single `mu` section (it resets
  the backoff and launches only if it won the gate), so no change was
  needed there. Exactly one racer can start discovery; a tick that is
  not yet due starts nothing.
- **No publication after shutdown.** `connectAsync` now checks `stop`
  at three points: after discovery and before any device IO (close the
  handle, return); under `devMu` before the publish (close, return);
  and before the cached-state publish (return). `Shutdown` closes
  `stop` before it takes `devMu`, so a device published while `stop`
  was still open is guaranteed to be closed by `Shutdown` afterwards —
  every interleaving is leak-free: the handle is owned by whichever
  side reaches it last, and both sides close.
- Diagnostics: `describeDevs` now annotates each candidate with its
  probe index (`@0x%02X`), so ambiguity errors say which endpoint
  answered where.

**Test result.** Hermetic, no hardware and no device nodes:
`internal/hidpp/device_test.go` drives `probeNode` through the `openFn`
seam over socket-pair fakes (responders answer the discovery ping; dead
indices reply with a well-formed HID++ 2.0 error so the scan fails
fast): all seven indices are opened, responders come back in
`ProbeIndexOrder` with sysfs identity and the restored 4 s timeout,
non-responding handles are closed — observed through the peer socket,
because descriptor numbers are reused by the kernel and an fd-number
check would be meaningless — and returned handles stay open. 3× green.
`internal/daemon/discover_test.go` (4 tests): same-node duplicate
(`0x01` + `0xFF` on one node) keeps the preferred `0x01` endpoint,
closes the duplicate, and is not ambiguous; distinct-node ambiguity
still fails closed with both handles closed; **shutdown during
discovery** publishes nothing, closes the handle, and leaves the
device untouched (verified with `MSG_PEEK|MSG_DONTWAIT` on the test
side of the pair — any pending data means the daemon wrote to it after
shutdown); **`beginConnect`** admits exactly one of 64 racers, and the
gate stays shut while an attempt is in flight or the backoff window
has not passed. Negative check: with the three `stop` guards removed,
the shutdown test fails on all three assertions (published, leaked,
touched) — the tests pin the fix, not just the happy path. Full
`go build ./...`, `go vet ./...`, `go test ./...` and
`go test -race ./...` green; both native builds compile to
`/tmp/opencode/m4-check/` — not installed, not run against the live
setup. `gofmt` clean on every touched file.

**Remaining limitation.** No physical-device claims: the
evaluate-all-indices scan is exercised against fake devices only, and
on real hardware a node whose single working index is not first pays
up to the 350 ms probe timeout per dead index, lengthening a single
discovery attempt (attempt frequency stays gated by the existing
backoff curve). Wildcard-index duplicates on real firmware were not
observed in this pass — the dedupe is defensive. The user's deliberate
1 kHz polling setting is untouched: no code path or test in this
change reads, logs or writes it.

---

### M5. The documented udev rule grants broader access than needed — FIXED

**Status: confirmed at `c385d23`, still applies at `b541909`.** The README
rule (README.md:61–76) granted `uaccess` by Logitech vendor alone on hidraw
and USB devices, while the daemon opens only the mouse's hidraw nodes for
device I/O (internal/hidpp/device.go:24–56). A vendor-wide rule hands the
logged-in user read/write access to every Logitech device plugged in — the
receiver and unrelated peripherals included — far beyond what StrikeHub
needs. The README was unchanged since the reviewed commit, so the finding
applies as written.

**Rule design — the narrowest rule the verified identifiers support.** Per
the acceptance criteria, every identifier in the narrowed rule is
evidence-backed and nothing is guessed:

- **Wireless mouse `046d:40bd`.** The rule matches the exact modalias of the
  hid-logitech-dj child device — `hid:b0003g0102v0000046Dp000040BD` — read
  live from sysfs (`/sys/bus/hid/devices/0003:046D:40BD.000C/modalias`,
  byte-checked with `od`). The encoding is source-verified, not a guess: the
  kernel's hid core exports modalias as `hid:b%04Xg%04Xv%08Xp%08X` from
  `hdev->bus/group/vendor/product` (`hid-core.c`), and `hid-logitech-dj`
  assigns `HID_GROUP_LOGITECH_DJ_DEVICE` (`0x0102`) to every non-27MHz
  receiver child device (`hid-logitech-dj.c`). The group constant exists
  since Linux 4.4 and is unchanged through 6.12, so the string is stable
  across kernel versions rather than a snapshot of one build.
- **Wired mouse `046d:c0a8`.** The rule matches the USB vendor/product. The
  identity comes from the kernel journal capture recorded under H1 (this
  doc: `usb 6-4: New USB device found, idVendor=046d, idProduct=c0a8`), not
  a guess. The wired device is not connected during this pass, so its
  hid-device modalias could not be live-probed; the rule therefore uses the
  USB-level attributes the capture proves. udev's `ATTRS` searches the
  devpath upwards and multiple `ATTRS` clauses must match on the same
  device — the USB device carries both `idVendor` and `idProduct`.
- **Receiver `046d:c54d` — deliberately not granted.** Its hid modalias is
  `hid:b0003g0001v0000046Dp0000C54D` (live sysfs), a different string from
  the wireless line, and its USB product is `c54d`, not `c0a8`, so neither
  line matches the receiver's hidraw nodes. StrikeHub never writes to the
  receiver (H1 excludes it from eligibility), so denying it is correct and
  safe.
- The `SUBSYSTEM=="usb"` vendor-wide line is **removed**: the codebase has
  zero usbfs/libusb/USBDEVFS references (grep over all non-test Go files,
  exit 1), so raw USB device nodes are never opened.

Rule ordering is preserved: the file stays numbered `70-`, below systemd's
`73-seat-late.rules`, which is what turns the `uaccess` tag into the
per-user ACL. The live installation's existing rule is **not** modified by
this pass (udev configuration is out of scope and stays the source of
truth); adopting the narrowed rule is a user decision via the steps in the
README.

**Daemon-side tolerance — the narrowing's safety property.**
`hidpp.Discover` already skips hidraw nodes that fail to open with a
permission error (`os.IsPermission` → `permDenied = true`, continue;
device.go:40–46), and `findMouse` consults `permDenied` only when nothing at
all was discovered (daemon.go:682–687). So receiver nodes becoming
inaccessible under the narrowed rule cannot block mouse discovery: an
accessible mouse node is still found and published, while a discovery where
every node is denied fails closed with the udev hint instead of writing
anywhere.

**Test result.** Hermetic, no hardware and no device nodes:
`internal/daemon/findmouse_test.go` adds two tests over the H1 lineup
harness. `TestFindMouseNarrowRulePermDeniedWithMouse` returns the
identity-verified genuine device with `permDenied=true` (the receiver's
nodes denied): `findMouse` selects the genuine device and `connectAsync`
publishes it. `TestFindMousePermDeniedAloneNoWrites` returns no devices with
`permDenied=true`: `findMouse` fails closed with the udev hint and
`connectAsync` publishes nothing, so no write can reach any device. Both
green, and the full H1/M4 lineup suite stays green. `gofmt` clean on the
touched file; `git diff --check`, `go build ./...`, `go vet ./...`,
`go test ./...` and `go test -race ./...` green; both native builds compile
to `/tmp/opencode/m5-check/` — not installed, not run against the live
setup.

**Remaining limitation.** No physical-device claims. The wired transport's
rule line is journal-evidence only — the device was not connected during
this pass, so the hidraw-node-under-that-USB-device topology is
standard-but-unprobed here (the same devpath-walk mechanism is live-proven
for the wireless topology: the installed vendor-wide rule's ACL on hidraw11
comes from the receiver's USB ancestor). The user's deliberate 1 kHz
polling setting is untouched: no code path or test in this change reads,
logs or writes it.

---

### M6. Rapid Trigger Off sends a known-rejected command and retries it — FIXED

**Status: confirmed at `c385d23`, still applies at `00e2e5d`.** The author
hardware evidence (this doc: section 6, hardware checklist item 1) records
`SetRapidTrigger(level 0)` timing out on every attempt, the device staying at
level 1, and a level-1 write in the same session succeeding. At the reviewed
commit `applyAnalogSet` (internal/daemon/ops.go:640–658) still sent
`SetRapidTrigger(b, 0)` for a rapid-off request and appended an
"encoding unverified" warning on failure; the warning flowed
`warningsError` → `applyPolicyTrackedHeld` (ops.go:407–408) → `notePending`
→ the monitor loop's `retryPending`, re-applying up to `maxPendingAttempts`
(20) times — the hardware run showed exactly that churn (6 attempts before
the change was reverted). The verification side compounds it:
`verifyAppliedOn` (ops.go:547–552) bucketed an off request against a
non-zero device level as `Mismatched`, and `verifyAnalogSetOn`
(ops.go:904–909) applied the same "level 0 == off" convention on the
`setAnalog` API path, so a device that can never express off kept the change
permanently unconfirmed. The code was unchanged since the reviewed commit, so
the finding applies as written. This entry supersedes section 6's earlier
"warn/retry correct" position: retrying a known-rejected command has no
prospect of success and only burns the retry budget.

**Fix — never send the rejected command, guess nothing.** Per the acceptance
criteria:

- **Writer.** `applyAnalogSet` (ops.go:650–664) skips the rapid write
  entirely when `RapidOff`: no wire command, no warning, no path into
  `notePending`. Actuation and haptics still apply, and the device's rapid
  level stays where it is. No replacement encoding is invented — the
  substitute stays pending physical evidence (see Remaining limitation).
- **Verification.** `verifyAppliedOn` (ops.go:548–556) buckets a desired
  rapid-off as `Unsupported` ("button %d rapid-off not supported by this
  firmware") whatever level the device reports: logged only (ops.go:419–421),
  never a mismatch, never blocks confirmation. `verifyAnalogSetOn`
  (ops.go:903–921) drops the rapid comparison entirely for off requests — any
  device level confirms the rest of the set, mirroring the writer's
  "off stays ignored" behavior on the wire.
- **UI.** The rapid-trigger checkbox is display-only (`c.rtCheck.Disable()`,
  internal/ui/haptics.go:74–83) with a visible note in the rapid-trigger
  group ("Rapid trigger Off is not supported by this firmware — the level
  stays at the selected value.", haptics.go:131–146), and the settings tab's
  unsupported-features list (internal/ui/settings.go:140) names it.
  `analogView` (ops.go:156–168) keeps the level-0 → RapidOff mapping for
  display: state set outside StrikeHub stays renderable and the checkbox
  stays consistent with it.
- **Older saved settings.** A pre-M6 config with `RapidOff=true` loads
  unchanged; at apply time the off request is ignored (no wire command, no
  warning, no pending churn) and every other desired setting still applies
  and confirms. The stored shape is preserved, so an older config and a
  newer one agree.

**Test result.** Hermetic, no hardware and no device nodes:
`internal/daemon/rapidoff_test.go` stands a socket-pair fake on the wire
that speaks the software-mode protocol (IRoot feature lookup, classic DPI
0x2201, classic report rate 0x8060, analog buttons 0x1B0C) and refuses a
level-0 rapid write the way the tested firmware does.
`TestApplyAnalogSetRapidOffSkipsWire` (rapidoff_test.go:222): a rapid-off
apply produces zero warnings, zero level-0 writes on the wire, exactly the
actuation and haptics sets, and the device's rapid level untouched.
`TestApplyAnalogSetRapidOnWritesLevel` (:262): the verified rapid-on path
still writes the requested level — skipping off does not disable rapid
trigger. `TestLegacyRapidOffApplyNoRetryChurn` (:304): through the real
apply engine, an older saved config with `RapidOff=true` applies cleanly —
no pending state, no retry attempts, DPI/rate/actuation/haptics all written
and confirmed, no rejected command on the wire.
`TestSetAnalogRapidOffStoresWithoutPending` (:374): the live `setAnalog`
setter stores the off request's shape, writes the other analog settings, and
confirms without pending churn. `verify_test.go`: the pure-match baseline
moves off the rapid-off convention (`matchingSoftware`/`matchingFake`,
:47–69); the new `TestVerifyAppliedRapidOffUnsupported` (:186) pins device
levels 0/1/5 → confirmed, no mismatch, Unsupported entry; the
`TestAnalogReadbackProblem` subtest (:407) is rewritten for the new
convention (any level confirms the rest). `TestAnalogViewRapidOff`
(pending_test.go:144–160) stays unchanged and green — the display mapping is
deliberately preserved.

`gofmt` clean on the touched files; `git diff --check`, `go build ./...`,
`go vet ./...`, `go test ./...` and `go test -race ./...` green; both native
builds compile to `/tmp/opencode/m6-check/` — not installed, not run against
the live setup.

**Remaining limitation.** No physical-device claims: the fake-device results
above are protocol-level, and the live mouse was not touched by this change.
The replacement encoding for Rapid Trigger Off stays pending physical
evidence — no wire command or device ID is guessed; a genuine off would need
a separate mechanism that is not yet identified (this doc: section 6,
Limitation). The user's deliberate 1 kHz polling setting is untouched: no
code path or test in this change reads, logs or writes it.

**Follow-up (user direction, 2026-12-15, during the physical-test pass).**
The display-only checkbox added by this fix was removed entirely at the
user's request: rapid trigger is now slider-only (levels 1–5) in the analog
card (internal/ui/haptics.go) and in the software-preset editor
(internal/ui/profiles.go), so no Off affordance is offered anywhere in the
UI. The daemon-side guard from M6 is unchanged — an off request is still
bucketed `Unsupported` and the rejected level-0 write is never sent — and
the settings tab still lists the Off gap under unsupported features. Saved
configs with `RapidOff=true` load unchanged and the off part is ignored at
apply time.

---

### L1. Source installation docs and the autostart entry — FIXED

**Status: confirmed at `c385d23`, still applies at `66dcab7`.** The code in
this area was unchanged since the reviewed commit. At `c385d23`
`setAutostart` (ops.go:1449–1487) rendered the entry from an `Exec=%s`
template with the raw absolute path — no quoting, no escaping — and
hardcoded `filepath.Join(home, ".config", "autostart")` while `store.Dir`
(store.go:96–108) honored `XDG_CONFIG_HOME`. The reviewer's separate GLib
check confirmed the Exec failure mode directly: GLib refuses an unquoted
Exec value for an executable under a directory containing a space (a
reserved character must be quoted as a whole) and loaded the entry once it
was quoted. The `~/.config` placement is a static mismatch: the autostart
entry ignored the XDG override the rest of the config follows. The README
side applied as written too: "Go 1.26+" against `go.mod`'s `go 1.26.3`,
`cd strikehub` against a clone that creates `Strikehub`, and a dependency
one-liner naming no real packages.

**Fix — smallest coherent change per root cause; the encoding was verified
layer by layer against the real consumers.**

- **Escaping (ops.go:1743–1818).** New `desktopExecArg` emits the
  file-level bytes every consumer of the file agrees on, verified against
  GLib 2.90 (`g_key_file_load_from_file`, `g_shell_parse_argv`,
  `g_desktop_app_info` launch with an argv recorder) and
  desktop-file-validate 0.29 with real files and real launches. GKeyFile's
  file parser unescapes only `\\ \n \t \r`; any other backslash sequence
  (`\$ \"` and the like) makes it drop the whole Exec key, so the entry
  fails to load — a literal backslash, quote, dollar sign or backtick is
  therefore written as two backslashes plus the character, which the
  key-file layer reduces to one and `g_shell_parse_argv` collapses (inside
  double quotes) to the literal. Raw control bytes fail the validator's
  control-character check, so newline, tab and carriage return are written
  as the two-byte key-file escapes `\n \t \r`. Percent signs are doubled
  (`%` → `%%`) unconditionally, quoted or not: GLib expands field codes
  before shell-parsing and silently drops a percent followed by an unknown
  character, and percent is a field-code introducer rather than a reserved
  character, so doubling does not force quoting. An argument containing
  any of the spec's 19 reserved characters (space, tab, newline, `"`, `'`,
  `\`, `>`, `<`, `~`, `|`, `&`, `;`, `$`, `*`, `?`, `#`, `(`, `)`, `` ` ``)
  or any other control byte is quoted as a whole; reserved characters that
  need no escape form stay raw inside the quotes. The old template's
  unquoted Exec is exactly the shape GLib refuses to load.
- **XDG placement (store.go:99–108, ops.go:1833–1877).** Extracted
  `store.Base()` — `XDG_CONFIG_HOME` when set and non-empty, else
  `$HOME/.config`, creating nothing on disk; `Dir()` is now `Base()` plus
  the `strikehub` subdir and its create. `setAutostart` writes
  `$XDG_CONFIG_HOME/autostart/strikehub.desktop` (fallback
  `~/.config/autostart`) — the same base as the config file, no hardcoded
  home. Removal semantics (missing entry is not an error) and the
  `Autostart` config persistence are unchanged.
- **Docs (README.md).** Install now states Go 1.26.3+ (the `go.mod` pin),
  `cd Strikehub` (the clone directory), and the full native dependency set
  per distro — verified against package ownership on the build machine:
  Arch `base-devel libx11 libxrandr libxinerama libxi libxcursor
  libxxf86vm xorgproto libglvnd mesa` (GLFW's link line and include set;
  `linux/input.h` ships with the C library headers), with Debian/Ubuntu and
  Fedora equivalents. A new Desktop-requirements section documents the
  display server (the GUI uses GLFW's X11 backend, so Wayland sessions run
  it through XWayland), the tray (systray is a pure D-Bus
  `StatusNotifierItem`: KDE Plasma shows it natively, GNOME Shell needs an
  AppIndicator-style extension), and XDG autostart pickup. The Run section
  names the config and autostart paths in XDG terms. Source-only
  distribution is unchanged — the repo ships source and docs only.

**Test result.** Hermetic, no hardware and no real config touched:
`internal/daemon/autostart_test.go` — `TestDesktopExecArg` pins the exact
file-level bytes for 20 cases (every escape form, every quoting trigger,
`%` doubling quoted and unquoted, the `a\$b` and trailing-backslash
composites, control-character escapes); `TestDesktopExecArgKeyFileSafe`
sweeps every printable ASCII character and asserts the encoding never
contains a key-file-invalid escape and that quoting triggers exactly on
reserved plus control characters; `TestAutostartContent` pins the entry
structure and the quoted Exec for a space path;
`TestSetAutostartXDGConfigHome` (temp `XDG_CONFIG_HOME` and `HOME`)
asserts the entry lands under `$XDG_CONFIG_HOME/autostart`, never leaks
into `$HOME/.config`, its Exec matches `desktopExecArg` of the real test
binary, the config persists true→false, and re-removal is a no-op;
`TestSetAutostartHomeFallback` covers the no-XDG case.
`internal/store/store_test.go` adds `TestBaseXDGConfigHome`,
`TestBaseHomeFallback`, `TestBaseNoHomeErrors` and
`TestDirUsesBaseAndCreates` (Base creates nothing; Dir creates the
`strikehub` subdir under it).

The encoding was additionally verified out-of-band with real GLib launches
(probe artifacts under /tmp, not shipped): all 14 pathological paths —
space, `%`, `$`, backtick, `\`, `"`, `'`, `<>`, trailing `\`, the `\`+`$`
composite, newline, tab, carriage return and a kitchen sink — pass
desktop-file-validate 0.29, restore byte-exactly through GKeyFile, and
launch through `g_desktop_app_info` with the original argv (the recorded
argv keeps the control characters and the expanded percent).

`gofmt` clean on the touched files; `git diff --check`, `go build ./...`,
`go vet ./...`, `go test ./...` and `go test -race ./...` green; both native
builds compile to `/tmp/opencode/l1-check/` — not installed, not run against
the live setup.

**Remaining limitation.** A path containing a literal `%` cannot be launched
by GLib under any encoding: the load-time existence check runs on the
pre-expansion Exec string (gdesktopappinfo-main.c:2234), so the
spec-mandated `50%%` form points at a mirror path that does not exist, and
the raw form is silently mangled at expansion (`50%/cmd` → `50cmd`). The
`%%` encoding is still the correct, validator-clean choice, and paths
without a percent sign — the overwhelmingly common case — are fully fixed;
the limitation is GLib's, documented here rather than worked around. The
user's deliberate 1 kHz polling setting is untouched: no code path or test
in this change reads, logs or writes it.

---

### L2. Device polling and transaction duration — FIXED

**Status: confirmed at `c385d23`, still applies.** H1–M6 touched neither
`refreshLive` nor `writeSector`, so the reviewed lines still hold (shifted:
`refreshLive` is ops.go:669, `writeSector` was profile.go:423 before this
change):

- **Polling.** `refreshLive` — the pollLoop's every-30 s read — called
  `dev.DPI()` while consuming only `di.Current`. `DPI()` resolves the DPI
  feature, pages the capability list (`readDpiList`: one request on classic
  0x2201, up to 16 page requests on extended 0x2202) and only then fetches
  the current value; the list's Min/Max/Step were dropped every cycle.
- **Transaction duration.** `writeSector` tolerates a complete per-call HID
  timeout (4 s) on each begin/chunk/commit step while callers hold `txnMu`
  (the shared settings-transaction lock): a 512-byte sector is up to 66
  steps, so a device that stops acking held the lock for up to ~264 s. The
  verification read-back was unbounded as well.

**Fix.**

- `refreshLive` now reads `CurrentDPI()` (device.go:322) — a single get, no
  list paging, the same wire call as `DPI().Current`, already documented as
  the cheap periodic read and used by the verification paths. `readState`
  keeps the full `DPI()`: it runs once at connect (daemon.go:548) and feeds
  the snapshot's DPI range — the only consumer of the list data.
- Sector writes now have an overall wall-clock budget: `Device.WriteBudget`
  (hidpp.go:122, default 60 s, overridable) is checked before every step —
  begin, each 16-byte chunk, commit — and the verification read-back shares
  the same deadline (`readSectorBy`, profile.go:299). The per-step tolerance
  is unchanged: an isolated step that does not ack still gets its full
  per-call timeout. If the budget expires mid-write, `writeSector` stops
  without verifying and returns the new `hidpp.ErrWriteUncertain` sentinel
  (hidpp.go:62): the outcome is unknown, the write is not retried.
- No automatic repetition of an uncertain flash write: `writeSector` never
  re-issues a step; the patch path (`patchProfileSector`) and the restore
  path (`restoreSectors`) already fail fast on a write error (traced — the
  pending/retry engine only tracks software-mode settings, never sector
  data). The sentinel lets any caller tell "outcome unknown, do not retry"
  from "confirmed failure".

**Why 60 s.** A healthy write completes in well under a second (physical
verification 2026-12-15, hardware checklist item 7: a changed name performs
a real flash write with read-back). At the 4 s per-call timeout the budget
still absorbs ~15 fully timed-out steps across the whole transaction — far
more than the sporadic missing acknowledgements the writer tolerates — while
the worst-case `txnMu` hold drops from ~264 s to ~64 s (budget plus one
in-flight call). A device that misses *every* step's ack is broken or busy,
not exhibiting the "some steps may omit acknowledgements" behaviour; for it,
`ErrWriteUncertain` is the honest report, and the next `readState`/profile
refresh shows the device's true state without any blind write.

**Tests (hermetic, fake device).** New `internal/hidpp/writebudget_test.go`
(socketpair fake, the M1/M6 pattern):

- `TestWriteSectorHappyPathVerifies`: a fully acked write round-trips —
  exactly one begin, 32 chunks, one commit, 32 verification pages, stored
  bytes match — the budget does not disturb healthy writes.
- `TestWriteSectorBudgetBoundsElapsed`: a non-acking fake with a 250 ms
  budget and 25 ms per-call timeout yields `ErrWriteUncertain` with elapsed
  ≤ 500 ms (the unbounded writer grinds ~850 ms), exactly one begin (no
  re-issue), well under 32 chunks, no commit and no verification reads.
  Mutation-checked: restoring the unbounded writer fails this test
  (elapsed 0.82 s, no error raised).
- `TestWriteSectorMismatchIsNotUncertain`: an acked write whose read-back is
  corrupted reports a plain verification failure, *not* `ErrWriteUncertain`
  (the M2 taxonomy: the write completed; the data did not).

New `internal/daemon/livepoll_test.go`: `TestRefreshLiveUsesLightweightDPIRead`
counts requests to the classic DPI feature on a fake mouse — `refreshLive`
issues 0 capability-list reads, 1 current-DPI get, and `liveDPI` becomes the
fake's 800. Mutation-checked: restoring `DPI()` fails it (1 list read).

**Physical verification.** None for this change — no claims are made. The
live daemon and the physical mouse are untouched; whether real firmware ever
misses acks inside the 60 s budget belongs to the hardware checklist, not
this pass. The user's deliberate 1 kHz polling setting is untouched.

**Gates.** `gofmt` clean on the touched files (`profile.go`'s pre-existing
struct-alignment debt left alone, per this pass's convention); `git diff
--check`, `go build ./...`, `go vet ./...`, `go test -count=1 ./...` and
`go test -race -count=1 ./...` green; both native builds compile to
`/tmp/opencode/l2-check/` — not installed, not run against the live setup.

---

### L3. Release validation and public claims — FIXED (CI + claims); scenario coverage already closed by the fix commits

**Status: confirmed at `c385d23`.** Three parts, all still true at this
commit:

- **No CI.** Nothing checked in: no `.github/` directory and no
  Makefile/CI config in `git ls-files` at the reviewed commit.
- **Scenario coverage.** The review noted the existing tests did not
  exercise mixed-device discovery, flash preflight, overlapping tray
  updates, and device-write ordering. That gap was closed by the fix
  commits themselves (evidence below) — this commit adds no new Go tests.
- **Public claims.** README's Status said "Wired and Bluetooth modes should
  work too". Evidence audit against the repo: wireless is physically
  verified (hardware checklist); wired was physically exercised for connect
  and the 1000 Hz ceiling (checklist item 4, the 2026-12-15 cable swap) but
  its udev-rule topology is journal-evidence only (M5's remaining-
  limitation note); **Bluetooth has zero evidence anywhere** — no mention
  in `docs/reliability-pass.md`, no test, and the discovery path targets
  USB hidraw nodes. The Disclaimer attributed the Logitech artwork but did
  not document that redistribution permission is unresolved. The README's
  udev section was audited and is accurate as written (the wired rule is
  described as "captured from the kernel USB log"), so it was left alone.

**Fix.**

- New `.github/workflows/ci.yml`: `ubuntu-latest` — a runner that permits
  Unix domain sockets, which the hermetic daemon/API/hidpp suites use —
  with `setup-go` on `go-version-file: go.mod`, the apt X11/OpenGL headers
  from the README's build table (cgo for the GUI and tray packages), then
  `go build ./...`, `go vet ./...`, `go test -count=1 ./...` and
  `go test -race -count=1 ./...`. No gofmt step: the repo carries
  pre-existing gofmt debt in files this pass never touches, and a
  repo-wide gate would fail on them (the per-commit convention is
  gofmt-on-touched-files, enforced in review, not CI).
- README Status rewritten to separate the evidence: wireless verified on
  hardware (the feature list), wired physically exercised for connect and
  the polling ceiling with the journal-only udev note, and Bluetooth
  explicitly **untested and pending**. No firmware-version claims are made
  in the README; firmware-behaviour claims (missing step acks, the live
  fn6 DPI setter no-op, stale get registers) live in the engineering log
  with their verification dates.
- README Disclaimer gained an explicit **artwork-permission pending**
  paragraph naming the affected files: `internal/ui/superstrike.png`
  (trimmed from the official product photo), `internal/ui/icon.png` (a
  128 px crop of it), `internal/tray/icon.png` (derived from it), and
  `assets/screenshot.png` (the capture shows the artwork). No permission
  has been sought or granted and no legal conclusion is drawn — the
  question is flagged, with an invitation for an issue or a
  remove/replace PR.

**Scenario-coverage evidence (fixed by the H1/M4, H2, M3, M1 commits):**

- Mixed-device discovery: `TestFindMouseDistinctNodesStillAmbiguous`,
  `TestFindMouseSameNodeDuplicateNotAmbiguous`, `TestBeginConnectAtomic`,
  `TestConnectAsyncShutdownDuringDiscovery` (`discover_test.go`) plus the
  `findmouse_test.go` mixed/dual-identity cases.
- Flash preflight: `TestRestorePreflightLateBadSectorZeroWrites`,
  `TestRestorePreflightWrongSizeRejected`,
  `TestRestorePreflightDuplicateMappingRejected`,
  `TestRestorePreflightInfoUnreadableRejected`,
  `TestRestoreMidWriteFailureReportsRecovery`,
  `TestRestoreEnableFlagFailureReportsRecovery` (`restore_test.go`).
- Overlapping tray: `TestTrayOverlappingReadyAndUpdate`,
  `TestTrayUpdateBeforeReady`, `TestTrayConcurrentUpdates`,
  `TestTrayStopDuringBuild`, `TestTrayStopWithoutRun` (`tray_test.go`).
- Device-write ordering: `TestTxnSerializesDPIWrites`,
  `TestTxnStaleOpCannotClearNewerPending`, `TestTxnOfflinePathsPreserved`,
  `TestTxnRateCeilingGuardPreserved` (`txn_test.go`).

**Runner-suitability check.** The suites are headless-safe on a bare
runner: the tray suite drives a fake backend seam, the daemon/hidpp/api
suites use socket pairs and temp dirs, and the UI suite is pure widget
logic — no test creates a window or an X display (no `app.New`/`driver`
use in any `_test.go`); only the cgo *builds* need the apt headers the
workflow installs.

**Verification status.** Static: the workflow's four command steps mirror
commands green locally (Go 1.26.3); end-to-end execution on GitHub
Actions is impossible in this pass — nothing is pushed — so the first real
CI run happens on the next push. Fake-device: none added (no Go code
changed). Physical: none; Bluetooth remains pending hardware verification
and the artwork question remains pending a rights answer. The live daemon
and the physical mouse are untouched.

**Gates.** No Go files touched (gofmt n/a); `git diff --check` clean;
`go build ./...`, `go vet ./...`, `go test -count=1 ./...` and
`go test -race -count=1 ./...` re-run green; both native builds compile to
`/tmp/opencode/l3-check/` as a baseline re-check.

---

## Follow-up findings (physical pass, post-review)

### 13. Transient `0x08 busy` on idempotent reads triggers a full reconnect — OPEN
Old-binary journal shows two transient `device error 0x08 (busy)` events on
read-only queries (15:42, 16:58); each one took the device-lost path and cost
a 5–11 s outage. Planned fix: bounded retry-with-backoff for idempotent reads
only — fn parity is *not* a reliable read/write discriminator (the analog
setter and getDeviceName share fn 0x01), so the retry must hang off
explicitly read-marked call paths. Awaiting reproduction on the new builds;
the no-automatic-repetition doctrine for uncertain flash writes is untouched.

**Physical-pass update (18:42):** user unplugged and replugged the cable.
The loss was a genuine ENODEV (`write /dev/hidraw11: no such device`), not
`0x08 busy` — #13 did not reproduce on this event. Detection was immediate,
reconnect took ~5 s (18:42:13 lost → 18:42:18 connected), and no churn
followed. One transient `discover: no hidraw permission` line appeared at
18:42:15: the new wired hidraw nodes appeared before the udev `uaccess` ACL
had settled, and the next discovery cycle opened the node fine (daemon is
running on `/dev/hidraw8`, the c0a8 wired interface). Self-healing OS-level
race at replug; daemon behaviour was correct (log + retry). Not filed.

### 14. Haptics footnote over-claims where changes persist — FIXED
The tab footnote said changes "persist in the active onboard profile".
Software mode persists to StrikeHub's config.json plus a live device write;
onboard mode persists to config.json only (an onboard-sector write for analog
is not firmware-verified and is deliberately skipped). The footnote is now
per-mode, and the onboard-mode body carries the full explanation (#15).

### 15. Onboard mode offered Haptics sliders that cannot reach the mouse — FIXED
In onboard mode a slider move stores config and returns a warning, but
nothing on the mouse changes — a confusing no-op. The Haptics tab now shows
an explanation instead of the sliders in onboard mode, pointing at the
Dashboard mode selector (house pattern shared with the Buttons and Profiles
tabs). Fyne layouts do not skip hidden widgets, so the body is swapped
rather than hidden; hermetic coverage in haptics_test.go.

### 16. DeviceName assembly duplicated a byte at every 16-byte page boundary — FIXED
Found during the physical pass while chasing the "PRO X2 SUPERSTRIKE"
log line: a throwaway read-only probe (deleted after use) dumped the raw
feature 0x0005 bytes — the firmware string is clean (`total=18`, pages
`"PRO X2 SUPERSTRI"` + `"IKE\0…"`). The assembly loop stepped `off += 15`
while the device returns 16-byte pages, so consecutive pages overlapped by
one byte and duplicated it: index 15 (`I`) appeared in both pages, smearing
the name as "SUPERSTRIIKE" in the connect log, the dashboard label and the
tray title. A longer name would smear at every boundary. Fixed to step by
the page size; hermetic coverage in devicename_test.go pins the exact
hardware case, a three-page name (no boundary duplication), and the
exact-page-length case, including the requested offset sequence.

## Review follow-up findings (second batch, 2026-12-15)

Three findings from the review follow-up after the first batch was
committed. Same ground rules: hermetic tests only, focused patches, and the
live installation stays on its build until the batch is complete and
user-approved.

### H-restore-coverage. A restore can overwrite sectors the recovery snapshot never captured — FIXED

**Status: confirmed in code at `e043607`.** `restoreSectors`
(internal/daemon/ops.go) builds its recovery snapshot from `Profiles()`,
but `hidpp.Device.Profiles` skips any slot whose sector read fails
(`continue` on a bad read — internal/hidpp/profile.go), so the snapshot can
silently miss sectors. A backup whose targets include such a sector would
be written to flash with no recoverable copy of its pre-restore state, and
the mid-write recovery message would point at a backup that does not cover
the damaged sector.

**Fix.** A coverage gate now runs after the snapshot read and before the
recovery file is saved and before the first hardware write. Every target
(slot, sector) in the document must be covered by a snapshot entry with
(a) the same sector, (b) a matching slot-to-sector mapping (the snapshot's
slot for that sector equals the document's slot), (c) a full-sector-size
payload, and (d) a valid trailing CRC (`hidpp.VerifySectorCRC`). A miss
refuses the restore with an error naming the slot and sector, zero writes,
and no recovery file — a refused restore touches neither device nor disk.
Valid partial v1 backups keep working: the gate only refuses when a target
sector is genuinely uncovered.

**Test result.** Hermetic only (fake sector device; no hardware):
`internal/daemon/restore_test.go` adds
`TestRestoreRefusesWhenSnapshotMissesTargetSector` — the reproduced case:
5-slot layout, `Profiles()` returns only sector 1, the backup carries a
CRC-valid sector 2 → refusal naming slot/sector, zero `WriteSectorRaw`
calls, zero control-sector writes, no recovery file, config directory
untouched. `TestRestoreRefusesOnBadSnapshotSector` covers a corrupt snapshot
payload (CRC mismatch) and a slot/sector mapping disagreement.
`TestRestoreMidWriteFailureReportsRecovery` now covers every target sector
in its snapshot fixture and asserts the recovery backup holds the
pre-restore contents of all three target sectors (coverage assertions),
while still pinning the mid-write failure reporting. The existing preflight,
enable-flag, ordering and config-only tests stay green unchanged. `gofmt`
clean on the touched files; `git diff --check`, `go build ./...`,
`go vet ./...`, `go test -count=1 ./...` and `go test -race -count=1 ./...`
green.

**Remaining limitation.** No physical-device claims — the gate is verified
only against the fake sector device, never against the live mouse.

---

### M-instance-lock. The instance lock was released before hardware shutdown finished — FIXED

**Status: confirmed at `e043607`.** `api.Serve` returned a single shutdown
closure that stopped the API server, removed the socket file and released
the per-user instance lock in one step, and `main.go` called it before
`d.Shutdown()`. On the signal path (SIGINT/SIGTERM) the lock was therefore
handed over while the device shutdown was still pending: a replacement
daemon could start in that window, take the lock, and open the same mouse
while the old daemon was still closing its device handle and stopping its
loops.

**Fix.** `api.Serve` now returns `(*http.Server, stopAPI, releaseLock,
error)`: `stopAPI` stops API work and removes only our own socket file
(inode-checked) but keeps the instance lock; `releaseLock` is a separate,
idempotent function the caller invokes last. `main.go` extracts the
teardown order into `shutdownOrder(stopAPI, shutdownHardware, releaseLock)`
— API stop → hardware shutdown → lock release — so a replacement is refused
with `ErrAlreadyRunning` until the device is fully shut down. Checked
paths:

- **Signal path:** `main` runs the whole order itself; the lock is held
  until `d.Shutdown` has closed the device.
- **Tray/API quit:** `ShutdownRequested` runs `d.Shutdown` on the
  requester's goroutine, and `done` closes only after the device is closed
  and the tray stopped; `main` then wakes, its `d.Shutdown` is a `sync.Once`
  no-op, and the lock is released last — still held throughout hardware
  shutdown.
- **Startup failure:** every `Serve` error path releases the lock before
  returning (unchanged), so a failed start never wedges the next one; the
  refused-second-start exit never held the lock in the first place.
- **Custom sockets:** preserved — the lock path stays the fixed per-user
  `LockPath()` (independent of `-socket`), and `stopAPI` removes only the
  socket file whose inode `Serve` bound.

**Test result.** Hermetic, no hardware: `cmd/strikehubd/main_test.go` adds
`TestShutdownOrderHoldsLockUntilHardwareShutdownCompletes` — the real
`shutdownOrder` with a fake hardware shutdown blocked on a channel: while
it is blocked, a replacement acquisition is refused with `ErrAlreadyRunning`;
after it completes and the lock is released, a replacement acquires cleanly;
the order api → hardware → lock is asserted. `internal/api/lock_test.go`
adds `TestServeStopKeepsLockUntilReleased` (stopAPI keeps the lock and
removes the socket file; release is idempotent) and extends
`TestServeCustomPathsShareLock`: after A's API stop, custom-path B is still
refused until A's lock is released. All existing `Serve` call sites updated
to the new signature. `gofmt` clean on the touched files; `git diff
--check`, `go build ./...`, `go vet ./...`, `go test -count=1 ./...` and
`go test -race -count=1 ./...` green.

**Remaining limitation.** No physical-device claims — the ordering is
verified against the real lock and fakes, not against a live shutdown with
the mouse attached. The live daemon was not restarted for this change.

---

### M-transient-lookup-errors. Feature lookups conflated transient failures with genuine absence — FIXED

**Status: confirmed at `e043607`, unchanged through fixes 1–2.** The feature
resolution helpers treated any `FeatureIndex` lookup failure — timeout,
device busy (`0x08`), short read — as "the device lacks this feature":
`onboardIndex` (internal/hidpp/onboard.go) and `analogIndex`
(internal/hidpp/analog.go) wrapped it in `ErrUnsupported`,
`dpiFeature` (internal/hidpp/device.go) silently fell through from a failed
extended (0x2202) lookup to the classic 0x2201 probe and finally reported
"no adjustable-DPI feature", `ReportRate`/`SetReportRate` did the same for
0x8061/0x8060, and `DeviceName` dressed a lookup failure up as
"DeviceNameType unavailable". Because the daemon's verification buckets
`ErrUnsupported` as non-blocking Unsupported, a transient lookup failure
marked a present, working feature as missing instead of leaving it
unconfirmed.

**Fix.** Lookup failures now propagate as-is; `ErrUnsupported` ("genuinely
absent") is returned only when the lookup succeeds and reports index 0. For
DPI and report rate the classic fallback is tried only when the extended
lookup genuinely reported absence (index 0, no error) — a transient extended
failure propagates immediately without probing classic. `DeviceName`
propagates the raw lookup error instead of the misleading "unavailable"
message; callers that swallow the error fall back the same way, so only the
diagnostics change. Happy-path wire bytes are unchanged: same function
codes, parameters and sequences as before; the only behavioral change is
suppressing the fallback lookup when the extended lookup fails transiently.
Audit of the remaining verification getters: `OnboardMode`, `AnalogCaps`,
`DPI`/`CurrentDPI`/`CurrentDPIXY`/`SetDPI`, `ReportRate`/`SetReportRate` and
`CurrentProfileSector` all resolve through the fixed lookup sites; the
daemon's `addReadProblem` (internal/daemon/ops.go) already buckets
`ErrUnsupported` → Unsupported (non-blocking) and everything else →
Unreadable (blocking), so the hidpp-side fix suffices — no daemon change.
`Battery`, `Has` and `EnumerateFeatures` were audited too: their callers
already swallow or surface the error verbatim, no conflation.

**Test result.** Hermetic only (socketpair fake device; no hardware): new
`internal/hidpp/lookup_test.go` scripts the IRoot `getFeature` lookup —
served index, busy error `0x08`, or no reply (caller timeout) — and records
the exact lookup and wire sequences. Coverage: onboard and analog transient
timeout and busy surface as `ErrTimeout`/`*HIDPPError{Code: 0x08}`, never
`ErrUnsupported`, while genuine absence wraps `ErrUnsupported`; a DPI
extended-lookup timeout propagates and the classic fallback is not tried
(lookup order asserted `[0x2202]`); extended-absent plus classic timeout
propagates (sequence `[0x2202 0x2201]`); every DPI caller propagates the
transient error; both features absent → `ErrUnsupported`; the classic
fallback is still reached on genuine absence with the classic wire sequence
unchanged (list fn 1, get fn 2, sensor byte 0); the extended happy path is
unchanged (extended lookup only, list paging fn 2, get fn 5); the
report-rate transient/busy/absence contract holds for both getter and
setter (each stays on the extended lookup only after a transient failure,
classic absence wraps `ErrUnsupported`), with the extended happy-path wire
sequence unchanged (list fn 1 mask, get fn 2 with the inferred connection
byte); `DeviceName` lookup timeout surfaces as `ErrTimeout`, not
"unavailable". `gofmt` clean on the touched files; `git diff --check`,
`go build ./...`, `go vet ./...`, `go test -count=1 ./...` and
`go test -race -count=1 ./...` green.

**Remaining limitation.** No physical-device claims — lookup behavior is
verified against fake socketpair devices, never against the live mouse.
The live daemon was not restarted for this change, and the polling rate
stays at the user's 1 kHz setting.

### Review sign-off and first push (2026-12-15, user-approved)

Astra's review of this second batch (H-restore-coverage,
M-instance-lock, M-transient-lookup-errors) signed off on `548cfcf`;
the user approved the push. `main` was pushed to `origin` as a
fast-forward `c385d23..548cfcf` — **21 commits** (18 first-batch +
3 follow-up fixes) — and the remote verified at the same SHA.

With the first push, the L3 CI workflow ran end-to-end for the first
time: GitHub Actions run #1 (`.github/workflows/ci.yml`, job
`build-test`) on `548cfcf` completed **green** on `ubuntu-latest` in
~3m45s — native deps, build (including the cgo GUI/tray), vet, test and
race all pass on the runner. The pending item "CI end-to-end validation
requires a first push" is now closed; the run covers exactly the
committed tree, no local-only build differences (the author's
machine-local icon overlay is not committed).

Docs-only commit; no code, tests, daemon or device behavior changed.

---

## Physical pass log (2026-12-15, user-assisted)

Results observed on the live device (wireless `046d:40bd` over receiver
`046d:c54d`, wired `046d:c0a8`, then wireless again for the idle-sleep
observation), with the session recorder running.
Fake-device results live in the per-finding entries above; this section is
what the hardware actually did:

- **H3 second-instance lock**: refusal with holder PID, exit 1 — live pass.
- **GUI slider moves** (actuation 5, rapid 2, haptics 3, mode→Onboard,
  slot→1, ~18:24): config.json only; slot 1's 255-byte sector byte-identical
  to baseline — onboard flash untouched by UI edits, as designed.
- **Onboard/Software toggle** (user, ~18:41): mode selector switches the
  device's onboard mode and the Haptics tab body swaps (#15 UI); verifiably
  working per user.
- **Wired cable test** (user unplugged + replugged + nudged, 18:42):
  immediate ENODEV detection on the old wireless node; one transient
  `no hidraw permission` discovery line while the udev ACL settled;
  reconnect to the wired interface in ~5 s; device resets to Onboard on
  replug (known quirk) and the daemon re-applied the stored Software mode
  within ~1 s (state poll reads the device's real mode back: 2);
  battery 92 % with `charging: true` (cable recognised); DPI 800; polling
  quiet afterwards, no `0x08 busy`, no reconnect churn. **Pass.**
- **Observation resolved (filed as #16)**: the firmware's DeviceName string
  (feature 0x0005) is clean on the wire; the extra "I" in "SUPERSTRIKE"
  came from our 15-byte page step overlapping the device's 16-byte pages.
  Fixed and hermetically tested; the log/label/tray title now show the
  correct name after the daemon re-swap.
- **Write battery** (~18:50–18:53, user-approved, RPC-driven, GUI watched):
  - **(a) Onboard profile round-trip — slot 5: PASS.** Mode 2→1→2 via
    `SetMode`; slot 5 (disabled, not active) dpiX 1200→1300, device read-back
    1300, restored 1200, name/enabled/dpiY untouched; mode restored.
    Observation: during the onboard window the device reported the active
    onboard profile's stored analog settings (actuation 5, rapid 2, haptics 3)
    instead of software's 1/1/2 — the mouse running its own stored profile is
    the mode working as intended, and the switch back re-applied the software
    settings including the user's 1 kHz rate.
  - **(b) Analog set round-trip on L: PASS.** rapid 1→3 and haptics 2→4
    confirmed on device read-back with zero warnings (first-attempt
    confirmation, no retry churn); restored to 1/1/2; right button untouched
    throughout.
  - **(c) M6 off-request: PASS.** `rapidOff: true` returned ok with no
    warning and no error; the rapid write was skipped — device rapid stayed
    at 1, unchanged (no level-0 attempt, no rejection, no retry churn; the
    journal stayed quiet); the off intent persisted to config.json (the
    device view still derives rapidOff from the device level, so it reads
    unchanged); clearing the flag resumed the rapid write at the stored
    level and config returned to exact baseline.
- **GUI process note**: the GUI process was found exited before the battery —
  clean exit, no crash, no coredump (the window-close path; its liveness was
  not confirmed between the 18:40 relaunch and the 18:45 daemon stop).
  Relaunched from a fresh build for observation.
- **Idle sleep/wake observation** (~18:52–19:05, wireless `046d:40bd` over
  receiver `046d:c54d`; user swapped wired→wireless so the mouse would idle):
  left alone, the mouse idle-slept on its own after ~7 min. Sleep detection at
  18:59:42 — the daemon's idempotent read returned a transient `device error
  0x08 (busy)` (feature idx 0x00 fn 0x01) and marked the device lost; the
  recorder's `conn` flipped true→false the same second. The daemon then polled
  discovery at ~16 s intervals ("no Logitech HID++ device answered") for ~5 min
  with bounded backoff and **no churn**. The user woke the mouse (moved it);
  at 19:05:15 the daemon reconnected on the next discovery tick (`connected:
  PRO X2 SUPERSTRIKE … mode Onboard` — the known re-enumeration reset) and
  re-applied the stored Software mode + settings (anaL/R 1/1/2) within ~2 s
  (19:05:17). Battery 96 %, `charging: false` (wireless, no cable); `lastError`
  and `warning` empty throughout. **Pass.** The `0x08 busy` here was a
  legitimate sleep-detection trigger on a genuinely absent device — the
  reconnect was clean, with no transient-busy churn — so **finding #13 remains
  OPEN / unreproduced**.

## Rollback

The live installation is untouched and remains the source of truth:

- Live binaries: `/home/dragonized/strikehub/bin/{strikehubd,strikehub-gui,featdump}`
  (built from master `1c953e1`). Running processes started from them.
- Insurance copies: `/tmp/opencode/install-backup-20261215/` (same three
  binaries, copied 2026-12-15 before any dev work).
- Dev build: `/home/dragonized/strikehub-dev/bin/` (worktree only; never
  installed by this pass).

**To discard the dev work entirely:** nothing is installed, so no action is
required. Optionally delete the worktree and branch:

```sh
git -C /home/dragonized/strikehub worktree remove /home/dragonized/strikehub-dev --force
git -C /home/dragonized/strikehub branch -D reliability-pass
```

**To deploy the dev build after approval** (replaces live binaries; keep the
backup copies):

```sh
# 1. stop the running instance (single-instance socket makes a double
#    start harmless, but stop it cleanly first)
pkill -f '/home/dragonized/strikehub/bin/strikehubd' || true
pkill -f '/home/dragonized/strikehub/bin/strikehub-gui' || true
# 2. install dev binaries
install -m 755 /home/dragonized/strikehub-dev/bin/strikehubd \
               /home/dragonized/strikehub/bin/strikehubd
install -m 755 /home/dragonized/strikehub-dev/bin/strikehub-gui \
               /home/dragonized/strikehub/bin/strikehub-gui
# 3. restart the daemon (GUI starts from the tray on demand)
/home/dragonized/strikehub/bin/strikehubd &
```

**To roll back a deployment:** restore the insurance copies over
`/home/dragonized/strikehub/bin/`, restart the daemon:

```sh
install -m 755 /tmp/opencode/install-backup-20261215/strikehubd \
               /home/dragonized/strikehub/bin/strikehubd
install -m 755 /tmp/opencode/install-backup-20261215/strikehub-gui \
               /home/dragonized/strikehub/bin/strikehub-gui
pkill -f '/home/dragonized/strikehub/bin/strikehubd' || true
/home/dragonized/strikehub/bin/strikehubd &
```

**Shared state note:** dev and live builds share `~/.config/strikehub`
(config/backups) and the same `$XDG_RUNTIME_DIR/strikehub.sock`. The
single-instance guard (finding 10) prevents a dev daemon from running
alongside the live one — a second start exits quietly with
`ErrAlreadyRunning`. Corrupt-config quarantine and the ActiveSoftware fix
are forward-compatible: the dev build reads and writes the same v1 config
format.

---

## Remaining known items (not findings, carried from the review backlog)

- `maxHaptics` wording in the UI is imprecise (cosmetic).
- Game detection is not implemented (unavailable under Wayland); software
  profiles apply manually or as default — the daemon never claims
  auto-switching it cannot do.

---

## Post-pass correction — 2026-12-16 (Bluetooth premise)

The README's "**Bluetooth is untested and pending**" Status note (written
by the 2026-12-15 pass and recorded above, including "Bluetooth remains
pending hardware verification") rested on a false premise: the PRO X 2
SUPERSTRIKE has no Bluetooth radio. Logitech's own specification lists the
connection type as LIGHTSPEED 2 wireless only, and independent reviews
(Tom's Hardware, PC Gamer, RTINGS) confirm the absence. Bluetooth was never
a scope of this project, so the README note is removed and its issue
invitation rewritten to name the transports that exist. No code or test
change accompanies the correction: discovery has always targeted USB hidraw
nodes and nothing in the tree ever opened a Bluetooth transport.

---

## Push and CI verification (2026-12-16, user-approved)

The user approved pushing the LOD bundle: `main` advanced on `origin` as a
fast-forward `2c7b26d..7db5794` — **4 commits** (LOD feature `d2690a7`,
sensor-tab restyle `10282b5`, review fixes `6f780e8`, docs refresh
`7db5794`) — and the remote verified at the same SHA.

GitHub Actions run #7 (`.github/workflows/ci.yml`, job `build-test`) on
`7db5794` completed **green** on `ubuntu-latest` in ~1m22s — every step
passed: native deps, build (including the cgo GUI/tray), vet, test and
race tests. The external review of the LOD fixes has not signed off yet;
this record covers the push and the CI verification only.

Docs-only commit; no code, tests, daemon or device behavior changed.
- Full feature-parity sweep against G HUB still needs the physical mouse.