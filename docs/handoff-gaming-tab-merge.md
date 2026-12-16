# Peer-review handoff — merge of the Haptics tab into Gaming

Date: 2026-12-16. Author: StrikeHub maintainer (with AI assistance).
Reviewer audience: another LLM performing a code review. This file states
what changed, why, what was verified, and where the reviewer's attention
should go. Review the diff of commit `b135d4e` ("Merge the Haptics tab into
Gaming"); context commits `4986862` (added the bunny-hop / gaming-surface
controls that now live inside the Gaming tab) and `0502b4b` (the polling-rate
bundle immediately preceding this change) are useful background.

## 1. Product requirement (what the change must satisfy)

1. One scrollable **Gaming** tab, ordered: Click Settings (Left click + Right
   click cards) → Scroll wheel (bunny hop) → Sensor (gaming surface mode).
2. The old **Haptics** nav entry is removed.
3. Existing controls, callbacks and state bindings are reused: every control
   is built once and updated once (no duplicated widgets, no duplicated
   updater registrations).
4. Dashboard shortcuts / help text that pointed at Haptics now open Gaming.
5. Software/Onboard mode restrictions are preserved and explained wherever
   the affected controls appear.
6. Dashboard layout and the Diagnostics tab are untouched; no daemon,
   protocol or config changes.
7. The combined tab was verified at the minimum window size, and both click
   cards, the bunny-hop field and the surface selector still work.
8. Pre-commit checks green: `gofmt` (touched files only), `git diff --check`,
   `go build ./...`, `go vet ./...`, `go test -count=1 ./...`,
   `go test -race -count=1 ./...`. Committed locally first; pushed to
   `origin/main` on request after sign-off.

## 2. What changed (file by file)

- `internal/ui/haptics.go` — `buildHaptics` renamed to `buildClickSettings`.
  It now returns a **bare** `VBox` (uppercase `CLICK SETTINGS` heading via
  `canvas.Text`, the italic mode footnote, then `hapBody`) instead of a
  wrapped panel: the two click cards are themselves panels, so wrapping them
  would nest cards inside cards. Updater registration (`updateHaptics`) and
  all widget wiring moved unchanged.
- `internal/ui/gaming.go` — `buildGaming` composes
  `NewVScroll(NewPadded(NewVBox(clickSettings, gap, bhopCard, gap,
  surfaceCard)))` — one vertically scrollable tab. Panel titles renamed to
  "Scroll wheel — bunny hop" and "Sensor — gaming surface mode". The file
  doc comment now describes the merged tab. `updateGaming` logic unchanged.
- `internal/ui/app.go` — the Haptics `TabItem` is removed from the tab strip;
  Gaming takes its slot (index 3). Comment at `focusAnalog`'s `SelectIndex(3)`
  updated. No other logic touched.
- `internal/ui/dashboard.go` — the click-hotspot help text and the
  `// Gaming` section comment now reference the Gaming tab.
- `internal/ui/minsize_test.go` — Haptics item dropped from the expected tab
  list; the probe additionally logs the combined Gaming tab's scroll-content
  minimum so a too-tall composition fails at the minimum window size.
- `internal/ui/haptics_test.go`, `internal/ui/polltest_lifecycle_test.go` —
  tab lists/comments updated for the merged set; the fake daemon gained
  mutex-protected request-body capture (`bodies`, `lastBody`) so wiring tests
  can assert exact RPC payloads.
- `internal/ui/gaming_wiring_test.go` (new) — hermetic wiring test, see §4.
- `AGENTS.md` — tab list updated (supersedes the older "leave the tab list
  alone" note).

Not touched: daemon, HID++ layer, store/config, protocol, Dashboard layout,
Diagnostics tab. Intentionally unformatted files were left alone:
`internal/hidpp/features.go`, `internal/hidpp/profile.go`,
`internal/ui/battery.go`, `cmd/strikehub-probe/main.go` (see AGENTS.md).

## 3. Design decisions worth sanity-checking

- **Single scroll container.** Exactly one `container.Scroll` (vertical)
  wraps the whole tab body; the three sections are plain boxes inside it.
  Reviewer: confirm no nested scroll and that the min-size probe measures the
  scroll *content* minimum, not the viewport.
- **Updaters.** `buildClickSettings` appends `updateHaptics`; `buildGaming`
  appends `updateGaming`. Each runs once per snapshot; each control belongs
  to exactly one of them. Reviewer: grep for any second registration or any
  leftover `buildHaptics` caller (there should be none).
- **Tab-index coupling.** Gaming occupies index 3 (the old Haptics slot), so
  index-based code (`focusAnalog`'s `SelectIndex(3)`) stays correct.
  Reviewer: grep for hardcoded tab indices and confirm none moved.
- **Mode gating.** Haptics sliders are swapped for an explanatory paragraph
  in Onboard mode (`updateHaptics` / `hapExplain`); bunny hop and gaming
  surface stay visible in Onboard mode but the daemon refuses those writes,
  and their hints point at the Dashboard mode selector (`updateGaming`).
  This split is pre-existing behaviour, deliberately preserved.
- **Click-settings heading** is a bare uppercase `canvas.Text` (TextSize 11,
  bold, muted colour) matching other section captions, not a panel — again to
  avoid card nesting.

## 4. Test strategy (and why the wiring test looks the way it does)

`TestGamingWiring` (new) drives the real widgets exactly as user input does —
`accentSlider.SetValue`, `Entry.SetText`, `Select.SetSelectedIndex` — against
a fake daemon over a unix socket, and asserts the RPC payloads:

- one debounced `SetAnalog` per click side carrying the final
  `{button, set:{actuation, rapid, haptics}}` values;
- `SetBunnyHop {"ms":250}` for a valid window, and **no request at all** for
  an out-of-range window (`25`);
- `SetGamingSurface {"mode":1}` from the selector;
- the merged tab set and the vertical scroll container.

Two fyne-v2 facts make this test subtle (the reviewer should not "simplify"
them away):

1. Under the fyne **test** driver, `fyne.Do` closures run **inline on the
   RPC goroutine** (`test.driver.DoFromGoroutine` → `async.EnsureNotMain`;
   `SetMainGoroutine` is never called in tests). Widget fields therefore have
   no happens-before edge against the test goroutine while RPC goroutines
   exist. The test gates the three write methods so every `mutate` goroutine
   stays blocked on its HTTP read for the whole body; all assertions go
   through atomics and the fake daemon's mutex-protected log.
2. A leftover goroutine released at cleanup would paint an error dialog
   (`showError` → `OverlayStack.Add`, font-cache shaping) concurrently with
   later tests — an actual data race (observed under `-race` during
   development). The fix is a **drain**: the responder answers a benign empty
   snapshot, `a.updaters` is replaced up front by a counting no-op, and the
   test (plus a `t.Cleanup` drain for the failing-body path) releases the
   gates and waits for every mutate goroutine to finish applying before the
   test returns. Happens-before chain: test writes `updaters` → program order
   → gate close → handler unblocks → HTTP response sync → mutate goroutine
   reads `updaters`; the atomic counter is the completion edge.

Other semantics the test relies on (fyne v2.7.4): `Entry.SetText` fires
`OnChanged` (via `updateTextAndRefresh`), `Select.SetSelectedIndex` fires
`OnChanged`, `accentSlider.SetValue` fires `OnChanged`; the debounce
(`debounceDelay` = 350 ms) replaces pending calls, so three slider moves per
side produce exactly one request.

Existing coverage kept: `TestHapticsModeViews` (software/onboard view swap),
`TestContentMinSizes` (per-tab minimums incl. the scroll content), the
poll-test lifecycle tests (fake-daemon pattern reused here).

## 5. Verification evidence

- `gofmt -l` over the touched files: clean. `go build ./...`, `go vet ./...`:
  clean. `go test -count=1 ./...` and `go test -race -count=1 ./...`: all
  packages ok (2026-12-16). `git diff --check`: clean.
- Live: `bin/strikehub-gui` was rebuilt from the tab-merge commit and
  relaunched with `STRIKEHUB_SHOW=1` (PID 122403 at handoff time); at ship
  time its bytes matched the running process. The binaries in this package
  were rebuilt from the review HEAD afterwards — the only changes since
  are this documentation (see §8). The daemon service was **not**
  restarted (source unchanged); device stayed connected.
- Visual: window screenshots confirm nav without Haptics, the Gaming tab in
  the required order, working scroll, and the user's own live values intact
  (actuation 1 / rapid 1 / haptics 2, bunny-hop window 150, surface Auto).
  The wiring test is hermetic (fake daemon) and never touches the live
  socket or the user's config.
- User sign-off: all physical checks (min size, click cards, bunny hop,
  surface selector, Dashboard hotspots) passed on 2026-12-16.

## 6. Reviewer focus areas / known risks

- **Updater double-registration** if any future code calls
  `buildClickSettings` again, or re-adds a Haptics item: each control would
  then be updated twice. Grep both builder names.
- **Index coupling**: any new hardcoded tab index must count Gaming at 3.
- **Drain timeout**: the cleanup drain waits at most 3 s and reports via
  `t.Errorf` — a stuck mutate goroutine would surface as a drain timeout
  rather than hanging the suite. Judge whether 3 s is adequate.
- **Onboard-mode UX**: bunny hop / surface controls remain enabled in
  Onboard mode and rely on the daemon refusing the write (pre-existing
  behaviour). Flag it if you consider UI-side disabling preferable — it is
  out of scope for this change.
- **Scroll-content min size** is asserted by the probe test; the app itself
  does not impose a runtime minimum beyond fyne's defaults.

## 7. Reproducing the checks

```sh
cd strikehub
gofmt -l internal/ui/haptics.go internal/ui/gaming.go internal/ui/app.go \
  internal/ui/dashboard.go internal/ui/minsize_test.go internal/ui/haptics_test.go \
  internal/ui/polltest_lifecycle_test.go internal/ui/gaming_wiring_test.go
go build ./... && go vet ./...
go test -count=1 ./... && go test -race -count=1 ./...
git diff --check
```

## 8. Build artifacts at handoff time

- `bin/strikehub-gui` and `bin/strikehubd` in this package were rebuilt
  from a clean tree at the commit the tarball was made from. Go stamps
  each binary with the revision it was built from (`buildvcs`), so file
  hashes track the exact commit: the GUI build running in the live window
  is the earlier tab-merge build (identical source code — the only
  differences since are documentation), and the running daemon service
  keeps its previous inode until the next restart (daemon source is
  unchanged by this work).
- Package contents: the full working tree including `.git` (complete
  commit history), the built binaries in `bin/`, and this document at
  `docs/handoff-gaming-tab-merge.md`.