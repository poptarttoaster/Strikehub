# Peer-review handoff — the last two review findings: Diagnostics cancel race, evdev rule scope

Date: 2026-12-16. Author: StrikeHub maintainer (with AI assistance).
Reviewer audience: another LLM performing a code review / double check. This
file states what changed, why, what was verified, and where the reviewer's
attention should go. Review the diff of commit `b0ec796` ("Fix the last two
peer-review findings: cancel races and evdev rule scope"); this document is
committed immediately after it, so the tarball's HEAD is the documentation
commit. Background: `c3edc25` / `3b54bc3` are the previous handoff round and
`b135d4e` the Gaming-tab merge — useful context, but this change is
independent of all three.

These were the **final two** findings from the review of the
`strikehub-full-build-c3edc25` package. Everything else from that review was
already addressed in earlier commits. The patch was deliberately kept to
these two findings: no daemon, protocol, config, Dashboard, or Gaming changes.

## Update — pre-push review of `332749a` (2026-12-16)

A pre-push review of the `332749a` branch found two further issues in the
same two areas. **The commit carrying these fixes is the review target for
the final state**; the body below remains the record of `b0ec796` and is
superseded wherever this section and it disagree — including the intro's
"no daemon changes" scope note, which round 2 does not keep (it adds an
additive `runId` to the polltest wire shape). Still no config, Dashboard,
Gaming, or store changes; the live daemon / GUI / `bin/` were untouched, and
no udev rule was installed, reloaded, or triggered.

### Finding 1 (round 2) — cancellation is scoped by run ID, end to end

Round 1's generation-keyed intent (`pollCancelGen` / `cancelPending`) stops a
stale cancel from re-firing, but it cannot prove the *daemon* cancels the run
the user meant: a cancel RPC landing after a newer start could still stop the
newer test if the daemon only checked "is anything active". Cancellation is
now scoped by a daemon-assigned **run ID** (the runner's generation counter):

- **Wire shape** (`internal/polltest`): `Status` gains `RunID int64` (json
  `runId`). `Cancel(runID int64)` checks ownership **under the runner lock**
  before cancelling anything:
  - `runID <= 0` → `"missing polling-rate test id"` — a cancel with no id can
    never stop a real test;
  - a test is active but `gen != runID` → `"no active polling-rate test with
    id %d"` — the delayed / duplicate-cancel case; the active run is
    untouched;
  - `gen == runID` → flip to `StateCancelled` and close the cancel channel
    (state flip + close under one lock hold, so two concurrent cancels of the
    same run cannot double-close);
  - a Start is still opening (`reserved != 0`): `reserved == runID` records
    `cancelReq` so Start honours it **before publishing** (hand-back
    unstarted); `reserved != runID` → `"no starting polling-rate test with id
    %d"`;
  - the run already reached a terminal state and `status.RunID == runID` →
    harmless no-op reporting current status (repeated cancel of the same run
    is safe); any other id → `"no polling-rate test with id %d"`.
- **Daemon** (`internal/daemon`): `CancelPollTest` decodes `{"runId": int64}`
  and delegates to `Runner.Cancel`; reservation / `TestDuration` /
  `IdleTimeout` / `Shutdown`-terminal semantics are unchanged.
- **Server-side-state regressions** (`internal/polltest/runner_test.go`,
  `internal/daemon/polltest_test.go`): a missing / stale / wrong id never
  cancels the active or reserved run; a repeated cancel of the same run is
  harmless; a cancel during Start is honoured before publish; a delayed
  cancel cannot stop a newer run (fresh distinct id); ids are monotonic.
- **GUI** (`internal/ui`): `pollRunID` (the run id the UI last rendered,
  stored in `applyPollStatus` **before** `pollActive.Store`) and
  `pollCancelSent` (the generation whose Cancel RPC is on the wire — set
  **only** when an RPC actually leaves) back a new `cancelRun(runID, gen)`
  helper. `cancelPollTest` records the intent (`pollCancelGen`), coalesces on
  `pollCancelSent` (at most one cancel RPC per generation — tab exit,
  hide-to-tray, and the Cancel button all funnel here), and fires `cancelRun`
  with the current `pollRunID`. The start handler's hand-back fires
  `cancelRun(st.RunID, gen)` — the id its own start response published — and
  spawns **no** watcher. Window-close sends `{"runId": …}` only when
  `pollRunID > 0`. Round 1's `pollCancelGen` / `cancelPending` are retained
  for synchronous intent recording and the stale-snapshot guard. All RPCs
  stay off the UI thread.

### Finding 2 (round 2) — the wired evdev rule is restored, with live evidence

Round 1 dropped the wired `046d:c0a8` evdev line because the wired mouse was
absent and its topology could not be captured. The wired mouse has since
been connected, and its **whole physical device** was enumerated read-only
across all three USB interfaces (no `udevadm test` / `trigger`, no rule
installed):

- `3-1:1.0` → HID `…C0A8.0020` → `input42` → `event2`: `id/vendor=046d`,
  `id/product=c0a8`, `ID_INPUT_MOUSE=1`, REL bitmap carrying REL_X/REL_Y —
  the motion node. **The only event node the wired line matches**, and the
  node `Discover` / `SelectX2` select.
- `3-1:1.1` → HID `…C0A8.0021` → `input43` → `event3`: same vendor/product
  but `ID_INPUT_KEYBOARD` and no `ID_INPUT_MOUSE` — correctly excluded.
- `3-1:1.2` → HID `…C0A8.0022` (interface class `03`, subclass `00`,
  usbmisc): no input child, so no event node at all.

The README therefore **restores** the wired evdev line
(`ATTRS{id/product}=="c0a8"` + `ENV{ID_INPUT_MOUSE}=="1"`), keeps both
hidraw lines and the wireless evdev line, and rewrites the wired
troubleshooting to walk the **whole** device across every interface / input
parent rather than assuming a single `inputM` → `eventN`. The wireless
line's evidence is **historical** — the LIGHTSPEED receiver was unplugged
during this round and could not be re-captured; the README says so rather
than claiming a fresh capture. ACL prose now separates what the rule
**grants** (`MODE=0660` `root:input` + `uaccess` → `user:<you>:rw-`, i.e.
read/write) from what StrikeHub **does** (opens evdev read-only, no
`EVIOCGRAB`), and no longer cites a live `getfacl` as proof the rule fired —
on this machine the observed ACL on the event nodes comes from OpenRGB's
broad `046d` `uaccess` rule (`60-openrgb.rules`), not from the recommended
one. Still no `input`-group / root advice; unrelated devices (MonsGeek
`3151:5030`, fifine `3142:0c33`) stay out of both rules.

### Round-2 verification

- `gofmt -l` over the seven touched Go files (`internal/polltest/polltest.go`,
  `internal/polltest/runner_test.go`, `internal/daemon/daemon.go`,
  `internal/daemon/polltest_test.go`, `internal/ui/app.go`,
  `internal/ui/diagnostics.go`, `internal/ui/polltest_lifecycle_test.go`):
  clean. `git diff --check`: clean. `go build ./...`, `go vet ./...`: clean.
- `go test -count=1 ./...` and `go test -race -count=1 ./...`: all packages
  ok.
- Cancellation regressions under `-race -v`: `internal/polltest` 6/6,
  `internal/daemon` 8/8 `TestPollTestAPI*`, `internal/ui` 8/8 `TestPollTest*`
  — all PASS.

## 1. Product requirement (what the change must satisfy)

**Finding 1 — the Diagnostics polling test must cancel reliably when the
Start and Cancel RPCs reach the daemon out of order.**

1. The user's cancel intent (Cancel button, tab exit, hide-to-tray, window
   close) is recorded **synchronously**, before the cancel RPC leaves.
2. If `StartPollTest` succeeds *after* the cancel intent was recorded (the
   daemon processed the cancel first — nothing reserved yet — then processed
   the start), that same test is cancelled (handed back) and its status
   watcher is **not** spawned.
3. A stale "active" status snapshot that was on the wire when the cancel
   landed must not reactivate the UI or restart polling.
4. A subsequent test starts normally; the old cancel intent cannot stop it.
5. The daemon's reservation / time-limit semantics are preserved; no
   protocol changes.
6. All RPCs stay off the UI (GL) thread.
7. The window-close path accounts for process exit racing the background RPC.

**Finding 2 — the optional evdev udev rules in `README.md` must target only
the verified motion interface, per transport.**

1. The existing hidraw rules (wireless modalias + wired `046d:c0a8`) are kept
   verbatim.
2. The evdev rule matches only the verified motion interface per transport —
   verified against udev properties or captured sysfs topology, **not** by
   VID/PID alone and **not** by `ID_INPUT_MOUSE` alone.
3. The effective ACL is described accurately.
4. If the narrow match is unverifiable for one transport, that rule is
   dropped and the gap documented.
5. Never recommend `input`-group membership or root.
6. The rules are verified **without** installing or triggering them.
7. The text shows why the motion node matches and the keyboard /
   consumer-control siblings do not.

## 2. What changed (file by file)

### Finding 1 — `internal/ui/app.go`, `internal/ui/diagnostics.go`, `internal/ui/polltest_lifecycle_test.go`

- `internal/ui/app.go`
  - New field `pollCancelGen atomic.Uint64` beside `pollGen` / `pollActive` /
    `pollStarting`. It records the generation a cancel was requested for,
    stored as `gen+1` (`0` = no pending intent). The field comment explains
    the out-of-order rationale and the generation keying.
  - `SetOnClosed` (window close): when `pollActive || pollStarting`, it
    stores `pollCancelGen = pollGen+1` **before** spawning the best-effort
    `CancelPollTest` goroutine, so a late start response or watcher render
    during process wind-down cannot reactivate a test that was closed away.
    Delivery stays best-effort (fyne.Run returns when the last window
    closes); the daemon cancels orphaned tests on its own shutdown and bounds
    them by `TestDuration` / `IdleTimeout` regardless.
  - Hide-to-tray (the `startXctl` on-hidden path) calls `cancelPollTest()`
    inside the `fyne.Do` after `win.Hide()` — the same intent-recording path
    as the Cancel button.
  - `onTabSelected`: leaving the Diagnostics tab while a test is running or
    starting calls `cancelPollTest()` (pre-existing behaviour; it now also
    records the intent).
- `internal/ui/diagnostics.go`
  - `cancelPollTest`: after the `!pollActive && !pollStarting` guard it
    captures `gen := pollGen.Load()` (**not** bumped) and stores
    `pollCancelGen = gen+1` **synchronously**, before the RPC goroutine is
    spawned. The rest is unchanged: a failed cancel (test already finished)
    resyncs via `refreshPollStatus`; a successful cancel applies its terminal
    snapshot.
  - New helper `cancelPending(gen)`: `pollCancelGen.Load() == gen+1`.
    Keyed by generation, so a newer start (which bumps `pollGen`) supersedes
    the intent and an old cancel can never stop a newer test.
  - `startPollTest` response handler: a new branch — on success, if
    `cancelPending(gen) && pollActiveState(st.State)`, it calls
    `cancelPollTest()` (handing the test back through the same cancel path)
    and **skips** `applyPollStatus` and the watcher spawn. The cancel's own
    response, not the start snapshot, renders the final state.
    `pollStarting.Store(false)` remains the **last** statement, so the
    hand-back's `cancelPollTest` guard (`!pollActive && !pollStarting`)
    always passes.
  - `pollTest` watcher: a stale-snapshot guard inside `fyne.Do` —
    `if !pollActive.Load() && pollActiveState(st.State) { return }`. A
    still-active snapshot that left the wire before the cancel was processed
    is discarded: no reactivation, no polling restart. A failed cancel leaves
    `pollActive` set, so its resync still renders.
  - `refreshPollStatus` deliberately does **not** suppress on cancel intent
    (the comment explains why): the resync after a failed cancel exists
    precisely to render the daemon's current truth, and an active status
    there is current truth rather than a stale snapshot — applying it
    re-enables Cancel so the user can retry.
  - `applyPollStatus`: unchanged, but its final `pollActive.Store(active)`
    remains the only synchronisation point the guards above and the tests
    observe.
- `internal/ui/polltest_lifecycle_test.go`
  - `fakePollDaemon` gating extended from one shared gate per method to
    **per-call FIFO**: `gates map[string][]chan struct{}` plus
    `released map[string]int`. `gateResponse(method)` appends a gate; the
    n-th call to a method waits on `gates[method][n-1]`, and calls beyond the
    queued gates share the last one (this preserves the legacy per-method
    behaviour `TestGamingWiring` relies on — one gate per method, called once
    each). `release(method)` unblocks the next queued gate in call order;
    releasing an exhausted or never-queued method is a no-op, so the drain
    cleanup may release unconditionally.
  - Three new deterministic ordering tests (detailed in §4). The four
    pre-existing lifecycle tests are unchanged and still pass.

### Finding 2 — `README.md`

- The two previous evdev lines (wireless `40bd` **and** wired `c0a8`, both
  matching `KERNEL=="event*"` on vendor/product only) are replaced by a
  **single wireless evdev line** narrowed to the verified motion interface:

  ```
  SUBSYSTEM=="input", KERNEL=="event*", ATTRS{id/vendor}=="046d", \
    ATTRS{id/product}=="40bd", ENV{ID_INPUT_MOUSE}=="1", \
    MODE="0660", TAG+="uaccess"
  ```

- The wired `046d:c0a8` evdev line is **dropped** — the device was absent on
  the verification machine, so its interface topology (which event node
  carries motion, whether keyboard / consumer-control collections sit beside
  it) could not be captured. The README documents the gap and a 4-step
  procedure to close it when the mouse is connected by cable.
- Prose rewritten: the hidraw lines (unchanged) are described as granting the
  two verified Superstrike identities only; the evdev section explains the
  `ATTRS` walk-up, the `ID_INPUT_MOUSE` narrowing (and why the keyboard /
  consumer-control siblings do not match), the effective ACL
  (`0660` `root:input` + `uaccess` → per-seat ACL via `73-seat-late`, with
  live `getfacl` evidence), and the wired gap plus procedure.
- Unchanged: the hidraw rules, the "numbered below 73" ordering rationale in
  the intro, and the read-only / no-`EVIOCGRAB` note.

Not touched: daemon, HID++ layer, store/config, protocol, Dashboard layout,
the rest of the Diagnostics tab (graph / stats rendering), the Gaming tab.
Intentionally unformatted files were left alone (see AGENTS.md):
`internal/hidpp/features.go`, `internal/hidpp/profile.go`,
`internal/ui/battery.go`, `cmd/strikehub-probe/main.go`.

## 3. Design decisions worth sanity-checking

1. **Intent recorded synchronously, keyed by generation.** `pollCancelGen`
   stores `gen+1` (not a boolean) so `cancelPending(gen)` distinguishes
   "cancel for this generation" from "cancel for an older generation". A
   newer start bumps `pollGen`, so the old intent stops applying on its own.
   Reviewer: confirm no path clears or overwrites `pollCancelGen` in a way
   that loses a pending intent, and that no path lets an old intent apply to
   a newer generation.
2. **`pollStarting` is cleared last in the start handler.** The hand-back
   `cancelPollTest()` relies on its `!pollActive && !pollStarting` guard
   passing; because `pollStarting.Store(false)` is the last statement, the
   guard always sees `true`. Reviewer: if a future edit moves
   `pollStarting.Store(false)` earlier, the hand-back silently no-ops.
3. **`refreshPollStatus` is deliberately not suppressed on cancel intent.**
   This is asymmetric with the watcher guard, and a reviewer may be tempted
   to "fix" it for symmetry. The comment explains why: the resync after a
   failed cancel must render the daemon's current truth (an active status
   there is current, not stale), and re-enabling Cancel lets the user retry.
   The watcher guard and the resync have different jobs.
4. **The stale-snapshot guard relies on the `pollActive` store-last
   invariant.** `applyPollStatus` stores `pollActive` **last** (after the
   render), so `!pollActive && pollActiveState(st.State)` is a reliable
   "UI already went inactive; this active snapshot is stale" signal, and it
   gives the tests a happens-before edge under the fyne test driver.
   Reviewer: if that store moved up front, the guard's ordering guarantee
   weakens.
5. **Window-close intent is best-effort.** The process can exit before the
   cancel RPC lands; the daemon's shutdown cancel plus `TestDuration` /
   `IdleTimeout` are the backstop. Recording the intent **before** the
   goroutine (not after) is what stops a late render from reactivating.
   Reviewer: judge whether the best-effort window is adequate.
6. **Per-call FIFO gates preserve the legacy shared-gate behaviour.** Calls
   beyond the queued gates share the last gate. This is deliberate (keeps
   `TestGamingWiring` working with its one-gate-per-method setup), but it
   means a test that queues N gates then calls a method N+1 times has the
   (N+1)-th call block on the N-th gate. Reviewer: confirm no test relies on
   that accidentally.

## 4. Test strategy

All three new tests are hermetic (fake daemon over a unix socket; never the
live socket or the user's config) and deterministic: every response is gated,
so the RPC closures run in exactly the order the real daemon produces them,
and each step is observed through an atomic (`pollStarting` / `pollActive`)
or the fake daemon's mutex-protected log **before** the next gate opens. That
gives the widget-writing closures a happens-before edge — under the fyne
**test** driver `fyne.Do` closures run inline on the RPC goroutine, so
wall-clock waits prove nothing under `-race` (same subtlety as the Gaming
wiring test, §4 of `handoff-gaming-tab-merge.md`).

- `TestPollTestCancelBeforeStartOrdering` — reproduces the exact
  out-of-order case. The user cancels while `StartPollTest` is in flight; the
  daemon answers the cancel first (nothing reserved → "no active
  polling-rate test"), then processes the start, so the test runs anyway. The
  start response must take the cancel-intent branch: fire a follow-up cancel
  and never spawn a watcher. Asserts: the intent is recorded synchronously
  (`pollCancelGen == 2`) before the RPC leaves; `pollGen` is **not** bumped
  by the cancel; no reactivation (`pollActive` stays false after the start
  response); exactly **2** cancel RPCs (the user's failed one + the
  follow-up) and exactly **1** start RPC; a single status resync; and **no
  watcher** (the status-poll count is unchanged across 3 `pollStatusPeriod`
  intervals).
- `TestPollTestStaleStatusAfterCancel` — the watcher's status fetch is on the
  wire when the user cancels via tab exit (`onTabSelected`). The cancel's
  terminal response deactivates the UI first; the still-active snapshot is
  released afterwards and the watcher's guard must discard it. Asserts: no
  reactivation, no second status fetch over 3 periods, exactly 1 cancel RPC,
  generation stays 1.
- `TestPollTestOldCancelCannotStopNewTest` — after the gen-1 cancel,
  `cancelPending(1)` is true and `cancelPending(2)` is false. A gen-2 start
  must run normally: activate, watch once, see the terminal `done` snapshot,
  retire; polling stops; exactly 2 starts and 1 cancel. The old intent never
  fires again.

Existing coverage kept: `TestPollTestDoubleStartRefused`,
`TestPollTestWatcherRetiresOnTerminal`, `TestPollTestCancelOnTabExit`,
`TestPollTestCancelWhileStarting`, and `TestGamingWiring` (which depends on
the legacy one-gate-per-method behaviour the FIFO change preserves).

## 5. Verification evidence

- `gofmt -l` over the three touched Go files
  (`internal/ui/app.go`, `internal/ui/diagnostics.go`,
  `internal/ui/polltest_lifecycle_test.go`): clean.
  (`internal/ui/battery.go` is intentionally unformatted and untouched.)
- `git diff --check`: clean. `go build ./...`, `go vet ./...`: clean.
- `go test -count=1 ./...`: all packages ok (2026-12-16).
- `go test -race ./internal/ui/ ./internal/polltest/`: ok. The three new
  ordering tests also passed `-count=2` under `-race` during development.
- Live-system verification was **read-only**: sysfs topology
  (`/sys/class/input/*`), `udevadm info -q property`, and
  `getfacl /dev/input/event2`. No udev rule was installed, no `udevadm
  trigger` or `udevadm test` was run, the daemon service was **not**
  restarted, the GUI was **not** rebuilt or restarted, and the physical mouse
  was not disturbed.
- Environment-blocked checks: **none** — everything above is green. The only
  gap is the wired evdev rule, which is a deliberate documentation gap (the
  device was absent during verification), not a blocked check.

## 6. Reviewer focus areas / known risks

- **Hand-back guard ordering** (decision 2): `pollStarting.Store(false)`
  must stay last in the start handler, or the hand-back no-ops.
- **Resync asymmetry** (decision 3): `refreshPollStatus` intentionally does
  not suppress on intent — do not "fix" it for symmetry.
- **`pollActive` store-last invariant** (decision 4): the watcher's
  stale-snapshot guard depends on it.
- **FIFO gate overflow** (decision 6): extra calls share the last gate;
  confirm no test relies on that accidentally.
- **Window-close best-effort** (decision 5): the process can exit before the
  RPC lands; the daemon is the backstop.
- **udev `ID_INPUT_MOUSE` ordering dependency**: the narrowing relies on
  `60-input-id.rules` running the `input_id` import before any `70-` rule
  (lexical order). On a distro that lacks that import the
  `ENV{ID_INPUT_MOUSE}` match fails and the rule never fires — a safe
  failure (no access granted; the diagnostic reports permission denied and
  names the node). Flag it if a VID/PID-only fallback is preferred, but the
  finding explicitly ruled out VID/PID-alone and `ID_INPUT_MOUSE`-alone
  assumptions, so this dependency is deliberate.
- **Wired evdev gap**: documented, not silently dropped. The 4-step procedure
  in the README is the intended way to close it.
- **Scope discipline**: nothing outside these two findings was touched. Flag
  any drive-by change you spot.

## 7. Reproducing the checks

```sh
cd strikehub
# Static checks on the touched files
gofmt -l internal/ui/app.go internal/ui/diagnostics.go internal/ui/polltest_lifecycle_test.go
go build ./... && go vet ./...
# Full suite + race on the affected packages
go test -count=1 ./...
go test -race ./internal/ui/ ./internal/polltest/
# The change itself
git show b0ec796 --stat
git diff b0ec796^ b0ec796 -- internal/ui/app.go internal/ui/diagnostics.go \
  internal/ui/polltest_lifecycle_test.go README.md
# The three new ordering tests, verbose
go test -count=1 -v ./internal/ui/ \
  -run 'TestPollTestCancelBeforeStartOrdering|TestPollTestStaleStatusAfterCancel|TestPollTestOldCancelCannotStopNewTest'
```

## 8. Build artifacts at handoff time

- `bin/strikehubd`, `bin/strikehub-gui` and `bin/featdump` in this package
  were rebuilt from a clean tree at the commit the tarball was made from. Go
  stamps each binary with the revision it was built from (`buildvcs`), so the
  file hashes track the exact commit.
- The running installation was **not** disturbed for this handoff: the daemon
  service and the GUI keep their previous binaries / inodes (no restart). The
  on-disk `bin/` was rebuilt at this commit for the package, but that replaced
  the files on disk only — the running processes were left on their existing
  inodes. The packaged binaries are review artifacts only.
- Package contents: the full working tree including `.git` (complete commit
  history), the built binaries in `bin/`, and this document at
  `docs/handoff-cancel-race-and-udev-rules.md`.
- **Pushed and CI-green (2026-12-16, user-approved).** After sign-off the user
  approved the push; `main` advanced on `origin` as a fast-forward
  `c3edc25..fec110a` — **4 commits** (`b0ec796`, `332749a`, `aafa7e2`,
  `fec110a`). The CI workflow ran on that exact commit and completed **green**
  end to end — run `49913368016` (build, vet, test, race) on `ubuntu-latest`
  in ~1.5 min. The live daemon / GUI were **not** restarted for this; the
  on-disk `bin/` was rebuilt at `fec110a` for the package above, with no
  service restart or device interaction following.