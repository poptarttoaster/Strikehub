// Package ui renders the StrikeHub control panel with Fyne. The GUI never
// talks to the mouse directly: every read and write goes through the
// StrikeHub daemon over its Unix-domain JSON API, so the daemon stays the
// single owner of device state. Closing the window is a full quit: the GUI
// asks the daemon to shut down (tray icon included) before the process
// exits; minimizing instead hides the window to the tray and leaves both
// processes running.
//
// Portions of this file (the tab scaffold and several small layout helpers)
// are derived from linux-superstrike's internal/ui/ui.go, Copyright (c) 2026
// mclol0, MIT License - see the repository LICENSE and README credits.
package ui

import (
	_ "embed"
	"fmt"
	"image"
	"image/color"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"strikehub/internal/api"
)

// superstrike.png: device artwork trimmed from the official Logitech G PRO X2
// SUPERSTRIKE press photo (top view), downscaled to 480x760 and given a soft
// glow halo so it sits in the dark UI. Hotspot coords in dashboard.go share
// this 480x760 space.
//
//go:embed superstrike.png
var superstrikePNG []byte

// Window icon is a rasterized PNG: Fyne's SVG-to-window-icon path silently
// produces nothing on this stack, and oversized PNGs (256px) also fail to
// land in _NET_WM_ICON. icon.png is a 128px crop of the product photo above
// (transparent background); the tray embeds its own 64px copy.
//
//go:embed icon.png
var iconPNG []byte

var (
	mouseRes = fyne.NewStaticResource("superstrike.png", superstrikePNG)
	iconRes  = fyne.NewStaticResource("icon.png", iconPNG)
)

const (
	guiVersion = "1.0.0"

	// dpiMin/dpiMax/dpiStep are the verified live sensor limits of this
	// device: 100..44000, and the sensor only accepts multiples of 20
	// (other values are rounded to the nearest multiple — verified live).
	dpiMin        = 100
	dpiMax        = 44000
	dpiStep       = 20
	refreshPeriod = 2 * time.Second
	debounceDelay = 350 * time.Millisecond

	// quitGracePeriod bounds how long the process waits for the
	// window-close handler's best-effort daemon Quit request to be
	// delivered before it exits; the daemon answers that method
	// immediately, so the wait only bites when the daemon is wedged.
	quitGracePeriod = 2 * time.Second

	// bhopMinMs/bhopMaxMs/bhopStepMs are the verified host bunny-hop
	// (scroll-wheel filter) limits of this device (internal/hidpp/surface.go):
	// the wire byte is milliseconds ÷ 10, and 0 means off.
	bhopMinMs  = 100
	bhopMaxMs  = 1000
	bhopStepMs = 10
)

// capabilityRates is the device's full hardware polling-rate range (0x8061
// ExtendedAdjustableReportRate indices 0..6): up to 8000 Hz on LIGHTSPEED
// wireless, hardware-capped at 1000 Hz when USB-wired. Onboard and software
// profile editors offer this full range because a profile's rate is a stored
// value applied on wireless; the live dashboard offers only the device's
// currently-supported list.
var capabilityRates = []int{125, 250, 500, 1000, 2000, 4000, 8000}

// defaultRates is used when the device does not report its supported list.
var defaultRates = capabilityRates

// ---------------------------------------------------------------------------
// State mirrors — the JSON shapes served by the daemon API. They deliberately
// duplicate the daemon's view types so the GUI stays a thin client.
// ---------------------------------------------------------------------------

type deviceView struct {
	Name     string `json:"name"`
	Firmware string `json:"firmware"`
}

type batteryView struct {
	Percent   int  `json:"percent"`
	Charging  bool `json:"charging"`
	Available bool `json:"available"`
}

type profileView struct {
	Slot    int    `json:"slot"`
	Sector  int    `json:"sector"`
	Enabled bool   `json:"enabled"`
	Name    string `json:"name"`
	DPIX    int    `json:"dpiX"`
	DPIY    int    `json:"dpiY"`
	RateHz  int    `json:"rateHz"`
	// LOD is the lift-off distance stored for the profile's edited DPI
	// stage (1 = Low, 2 = Medium, 3 = High); nil when the sector's layout
	// evidence does not hold or the stage carries no LOD.
	LOD *int `json:"lod,omitempty"`
}

type liveView struct {
	DPI           int   `json:"dpi"`
	RateHz        int   `json:"rateHz"`
	RateSupported []int `json:"rateSupported"`
	// Surface is the gaming-surface mode the device reports (0 = Auto,
	// 1 = On, 2 = Off); nil when the read failed or the feature is absent.
	Surface *int `json:"surface,omitempty"`
}

type analogSetView struct {
	Actuation int  `json:"actuation"`
	Rapid     int  `json:"rapid"`
	RapidOff  bool `json:"rapidOff"`
	Haptics   int  `json:"haptics"`
}

type analogView struct {
	Caps struct {
		Buttons         int `json:"buttons"`
		MaxActuation    int `json:"maxActuation"`
		MaxRapidTrigger int `json:"maxRapidTrigger"`
		MaxHaptics      int `json:"maxHaptics"`
	} `json:"caps"`
	L analogSetView `json:"L"`
	R analogSetView `json:"R"`
}

type softwareState struct {
	DPIX    int           `json:"dpiX"`
	DPIY    int           `json:"dpiY"`
	RateHz  int           `json:"rateHz"`
	AnalogL analogSetView `json:"analogL"`
	AnalogR analogSetView `json:"analogR"`

	// SurfaceMode is the gaming-surface setting (0 = Auto, 1 = On, 2 = Off);
	// nil means "never configured" — applying leaves the device alone.
	SurfaceMode *int `json:"surfaceMode,omitempty"`
	// BunnyHopMs is the host bunny-hop window: nil = never configured,
	// 0 = off, otherwise 100..1000 ms in steps of 10 (volatile; re-applied
	// on connect).
	BunnyHopMs *int `json:"bunnyHopMs,omitempty"`
	// LOD is the lift-off distance setting (1 = Low, 2 = Medium, 3 = High);
	// nil means "never configured" — applying leaves the device's current
	// LOD alone (volatile; re-applied on connect, deferred while the
	// gaming surface is Off).
	LOD *int `json:"lod,omitempty"`
}

type softwareProfileView struct {
	Name     string        `json:"name"`
	Active   bool          `json:"active"`
	Software softwareState `json:"software"`
}

type lockView struct {
	Enabled bool `json:"enabled"`
	Slot    int  `json:"slot"`
}

type buttonView struct {
	Index int    `json:"index"`
	Kind  string `json:"kind"`
	Code  int    `json:"code"`
	Mods  int    `json:"mods"`
	Text  string `json:"text"`
}

type stateSnapshot struct {
	Connected        bool                  `json:"connected"`
	Device           *deviceView           `json:"device,omitempty"`
	Battery          *batteryView          `json:"battery,omitempty"`
	Mode             int                   `json:"mode"`
	ModeName         string                `json:"modeName"`
	ActiveSlot       int                   `json:"activeSlot"`
	ActiveSector     int                   `json:"activeSector"`
	DefaultSlot      int                   `json:"defaultSlot"`
	Locked           lockView              `json:"locked"`
	SoftwareProfiles []softwareProfileView `json:"softwareProfiles"`
	Profiles         []profileView         `json:"profiles"`
	Live             *liveView             `json:"live,omitempty"`
	Analog           *analogView           `json:"analog,omitempty"`
	Software         softwareState         `json:"software"`
	// Pending* mirror the daemon's desired-vs-confirmed state: the stored
	// settings are not (yet) confirmed on the device, so the UI must not
	// imply they are applied.
	Pending      bool   `json:"pending,omitempty"`
	PendingWhy   string `json:"pendingWhy,omitempty"`
	PendingAfter int    `json:"pendingAttempts,omitempty"`
	LastError    string `json:"lastError,omitempty"`
	Warning      string `json:"warning,omitempty"`
	Autostart    bool   `json:"autostart"`
	Tray         bool   `json:"tray"`
	UptimeSec    int64  `json:"uptimeSec"`
}

// ---------------------------------------------------------------------------
// App
// ---------------------------------------------------------------------------

type App struct {
	fyneApp fyne.App
	win     fyne.Window
	client  *api.Client
	done    chan struct{}

	// quitDone receives one token when the window-close handler's
	// best-effort daemon Quit request has been sent; Run waits a bounded
	// moment on it before exiting so the tray icon goes away with the
	// window. Buffered size 1 with a non-blocking send: a second send can
	// never panic.
	quitDone chan struct{}

	// tray-first window control: the window starts hidden (no taskbar
	// entry) and a private X connection turns the WM's minimize into
	// hide-to-tray. xOnce starts the watcher at most once; xMu guards x.
	xOnce sync.Once
	xMu   sync.Mutex
	x     *xctl

	// inTray is true while the window is hidden to the tray; shownOnce is
	// true once the window has been surfaced at least once. Both are only
	// touched on the GL thread (the fyne.Do closures and applySnapshot), so
	// they need no mutex.
	inTray    bool
	shownOnce bool

	snapMu sync.Mutex
	snap   stateSnapshot

	tabs     *container.AppTabs
	updaters []func(stateSnapshot)

	// syncMu guards syncing/editUntil: while syncing > 0 the programmatic
	// control updates must not fire OnChanged handlers; editUntil suppresses
	// snapshot churn for a short window after the user last touched a control.
	syncMu    sync.Mutex
	syncing   int
	editUntil time.Time

	// global status banner
	banner *widget.Label

	// dashboard
	connDot   *canvas.Circle
	dName     *widget.Label
	dFw       *widget.Label
	batt      *batteryGauge
	dBattPct  *widget.Label
	dBattTxt  *widget.Label
	modeSel   *widget.Select
	profVal   *canvas.Text
	dpiXTile  *canvas.Text
	dpiYTile  *canvas.Text
	rateTile  *canvas.Text
	dpiHint   *widget.Label
	dpiXEntry *widget.Entry
	dpiYEntry *widget.Entry
	rateSel   *widget.Select
	rateHint  *widget.Label
	dpiDeb    *debouncer

	// profiles
	onboardBox *fyne.Container
	onboardSig string
	lockCard   *widget.Card
	lockCheck  *widget.Check
	lockSlot   *widget.Select
	softBox    *fyne.Container
	softSig    string
	softStatus *widget.Label

	// buttons
	anaBox  *fyne.Container
	anaHint *widget.Label
	anaL    *analogCtrls
	anaR    *analogCtrls
	anaDe   [2]*debouncer
	// haptics tab body: swapped between the slider cards and the
	// onboard-mode explanation (fyne layouts do not skip hidden widgets,
	// so hiding would leave dead space). The card grid stays built and
	// just leaves the body while the explanation is shown.
	hapBody       *fyne.Container
	hapCards      fyne.CanvasObject
	hapExplain    *widget.Label
	capsNote      *widget.Label
	hapView       int
	assignBox     *fyne.Container
	assignHint    *widget.Label
	buttons       []buttonView
	assignSlot    int
	focusedAssign int

	// gaming tab
	surfaceSel  *widget.Select
	surfaceHint *widget.Label
	lodSel      *widget.Select
	lodHint     *widget.Label
	bhopEntry   *widget.Entry
	bhopHint    *widget.Label
	bhopDeb     *debouncer

	// diagnostics tab — polling-rate test (thin client over the daemon API)
	pollState  *widget.Label
	pollGraph  *rateGraph
	pollStats  *widget.Label
	pollDetail *widget.Label
	pollStart  *widget.Button
	pollCancel *widget.Button
	// pollActive is set while the daemon reports a test in flight; it gates
	// the start/cancel buttons and the cancel-on-tab-exit path. pollStarting
	// covers the window while a StartPollTest RPC is in flight — a cancel
	// arriving there is honoured by the daemon against the reserved
	// generation. pollGen counts starts: every start supersedes the last, so
	// a stale watcher or a late snapshot can never repaint the UI of a
	// newer test.
	pollActive   atomic.Bool
	pollStarting atomic.Bool
	pollGen      atomic.Uint64
	// pollCancelGen records the generation a cancel was requested for,
	// stored as gen+1 (0 = none). The user's cancel — Cancel button, tab
	// exit, hide-to-tray, window close — is recorded synchronously: a
	// cancel arriving while the StartPollTest RPC is in flight cannot name
	// the run yet (the daemon publishes the id only with the start
	// response), so the intent is remembered there and the start response
	// hands the test back instead of reactivating the UI or spawning a
	// watcher. Keyed by generation, so a later start supersedes the intent
	// and an old cancel can never stop a newer test.
	pollCancelGen atomic.Uint64
	// pollRunID is the daemon-side run id the UI last rendered (0 = none
	// known): set from every status snapshot, cleared when a start begins.
	// CancelPollTest names this id; the daemon checks it under its runner
	// lock, so a delayed or duplicated cancel can never stop a newer run.
	pollRunID atomic.Int64
	// pollCancelSent is the generation whose CancelPollTest RPC is on the
	// wire (0 = none). Tab exit, hide-to-tray, and the Cancel button all
	// funnel into cancelPollTest; coalescing on this marker keeps at most
	// one cancel RPC in flight per run. The marker lifts when the response
	// is handled, so a failed cancel can still be retried.
	pollCancelSent atomic.Uint64
	prevTab        string // previous tab name, for cancel-on-exit

	// settings
	hitsEntry   *widget.Entry
	hitsOut     *widget.Label
	backupBox   *fyne.Container
	backupSig   string
	backupStat  *widget.Label
	autoCheck   *widget.Check
	infoSocket  *widget.Label
	infoUptime  *widget.Label
	infoTray    *widget.Label
	infoVersion *widget.Label
}

// analogCtrls holds the per-side analog widgets plus their debouncer state.
type analogCtrls struct {
	side      int
	actSlider *accentSlider
	actVal    *canvas.Text
	rtSlider  *accentSlider
	rtVal     *canvas.Text
	hapSlider *accentSlider
	hapVal    *canvas.Text
}

// wrapText makes a label wrap onto multiple lines so long help strings do
// not inflate the window's minimum width.
func wrapText(l *widget.Label) *widget.Label {
	l.Wrapping = fyne.TextWrapWord
	return l
}

// dumpWide prints every object in the tree whose minimum width is large;
// only used by the STRIKEHUB_DEBUG path.
func dumpWide(o fyne.CanvasObject, depth int) {
	m := o.MinSize()
	if m.Width > 150 {
		fmt.Printf("DEBUG wide %T min=%v depth=%d\n", o, m, depth)
	}
	if c, ok := o.(*fyne.Container); ok {
		for _, ch := range c.Objects {
			dumpWide(ch, depth+1)
		}
	}
	if at, ok := o.(*container.AppTabs); ok {
		for _, ti := range at.Items {
			dumpWide(ti.Content, depth+1)
		}
	}
}

// Run builds the window hidden — a tray-only start with no taskbar entry —
// and blocks until the app quits. The window pops into the taskbar when
// opened from the tray icon: the daemon signals this process (SIGUSR1) to
// open it, and a GUI spawned as a fallback carries STRIKEHUB_SHOW=1 so it
// shows itself straight away. With zero windows the Fyne main loop simply
// waits, so the process idles in the tray. Closing the window is a full
// quit: the close handler asks the daemon to shut down (its tray icon
// included) and the process waits a bounded moment for that request to
// land before exiting; minimizing hides the window to the tray instead.
func Run() error {
	// Keep an installed desktop-entry icon in sync with this build before the
	// window can appear in the task bar (see desktopicon.go).
	refreshDesktopIcon()
	a := &App{
		client:   api.NewClient(""),
		done:     make(chan struct{}),
		quitDone: make(chan struct{}, 1),
	}
	a.fyneApp = app.NewWithID("local.strikehub.gui")
	a.fyneApp.Settings().SetTheme(accentTheme{})
	a.win = a.fyneApp.NewWindow("StrikeHub")
	a.win.SetIcon(iconRes)
	a.win.Resize(fyne.NewSize(900, 600))

	a.tabs = container.NewAppTabs(
		container.NewTabItemWithIcon("Dashboard", theme.HomeIcon(), a.buildDashboard()),
		container.NewTabItemWithIcon("Profiles", theme.StorageIcon(), a.buildProfiles()),
		container.NewTabItemWithIcon("Buttons", theme.GridIcon(), a.buildButtons()),
		container.NewTabItemWithIcon("Gaming", theme.ComputerIcon(), a.buildGaming()),
		container.NewTabItemWithIcon("Diagnostics", theme.InfoIcon(), a.buildDiagnostics()),
		container.NewTabItemWithIcon("Settings", theme.SettingsIcon(), a.buildSettings()),
	)
	a.tabs.OnChanged = func(ti *container.TabItem) { a.onTabSelected(ti) }
	a.tabs.SetTabLocation(container.TabLocationLeading)

	a.win.SetContent(container.NewBorder(nil, a.buildBanner(), nil, nil, a.tabs))
	a.win.SetOnClosed(func() {
		// Best-effort: a test started from this window must not outlive it.
		// The cancel RPC can block for up to the client timeout, so it must
		// never run on the UI thread. Closing the window ends the process
		// (fyne.Run returns when the last window closes), so delivery is
		// best-effort: the daemon cancels any orphaned test on its own
		// shutdown and bounds it by TestDuration / IdleTimeout regardless.
		if a.pollActive.Load() || a.pollStarting.Load() {
			// Record the intent before the RPC leaves: a start response or
			// watcher render that still runs while the process winds down
			// must not reactivate a test the user just closed away.
			a.pollCancelGen.Store(a.pollGen.Load() + 1)
			if runID := a.pollRunID.Load(); runID > 0 {
				// The run id names the test on the daemon; a delayed or
				// duplicated cancel can never stop a newer run. With no id
				// known yet (the start RPC is still in flight) there is
				// nothing to name: the daemon's own shutdown and lifetime
				// bounds above are the backstop.
				go func() {
					_ = a.client.Call("CancelPollTest", map[string]any{"runId": runID}, nil)
				}()
			}
		}
		// Closing the window is a full quit, not a hide-to-tray: ask the
		// daemon to shut down too so its tray icon disappears with the
		// window. Best-effort and off the GL thread — Run waits a bounded
		// moment for delivery before the process exits.
		go func() {
			_ = a.client.Call("Quit", nil, nil)
			select {
			case a.quitDone <- struct{}{}:
			default:
			}
		}()
		close(a.done)
	})
	a.startRefresh()
	if os.Getenv("STRIKEHUB_DEBUG") != "" {
		go func() {
			time.Sleep(1500 * time.Millisecond)
			fmt.Printf("DEBUG content=%v tabs=%v\n", a.win.Content().MinSize(), a.tabs.MinSize())
			for _, ti := range a.tabs.Items {
				fmt.Printf("DEBUG tab %s visible=%v min=%v\n", ti.Text, ti.Content.Visible(), ti.Content.MinSize())
			}
			dumpWide(a.win.Content(), 0)
		}()
	}
	// Tell the daemon our pid so its tray "Open" can signal this process
	// instead of spawning a duplicate window. Bounded retries cover a daemon
	// that is still starting; if it never shows up we surface the window
	// anyway so a manually-started GUI is not stranded without a tray. The
	// registration is then refreshed periodically: a restarted daemon
	// forgets our pid, and a lost registration would make its tray "Open"
	// spawn a second GUI instead of showing this one.
	go a.registerGUI()

	// The daemon opens the window by signalling us; serve those for the whole
	// run. showWindow is goroutine-safe (UI calls are marshalled to the GL
	// thread, X fixups run on the private connection).
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGUSR1)
	go func() {
		for range sigCh {
			a.showWindow()
		}
	}()

	// A GUI the daemon spawned as a fallback (no window process was alive)
	// was asked to show itself immediately.
	if os.Getenv("STRIKEHUB_SHOW") != "" {
		fyne.Do(a.showWindow)
	}

	a.fyneApp.Run()
	// The close handler asks the daemon to quit from a goroutine; give the
	// request a bounded moment to reach the daemon before the process exits,
	// so a full quit always delivers even while the window tears down.
	select {
	case <-a.quitDone:
	case <-time.After(quitGracePeriod):
	}
	return nil
}

// ---------------------------------------------------------------------------
// Tray-first window control
// ---------------------------------------------------------------------------

// uiTrace writes a debugging line to stderr when STRIKEHUB_TRACE is set.
func uiTrace(format string, args ...any) {
	if os.Getenv("STRIKEHUB_TRACE") != "" {
		fmt.Fprintf(os.Stderr, "strikehub-ui %s %s\n",
			time.Now().Format("15:04:05.000"), fmt.Sprintf(format, args...))
	}
}

// trayReassertDelay is how long showWindow waits before re-asserting the
// show. KWin de-iconifies a minimized window asynchronously, so the first map
// can race the window manager; re-asserting once the WM has settled makes a
// single tray click reliably bring the window back.
const trayReassertDelay = 200 * time.Millisecond

// showWindow pops the window into the taskbar and focuses it. It is safe to
// call from any goroutine. The first call also attaches the minimize
// watcher; later calls clear SKIP_TASKBAR/HIDDEN so the window manager
// de-iconifies the window and the taskbar button comes back. Because the
// window manager de-iconifies asynchronously, the show is re-asserted once
// shortly after (see reassertShow) so a single tray click is enough.
func (a *App) showWindow() {
	uiTrace("showWindow: enter")
	a.ensureXctl()
	a.showNow()
	go a.reassertShow()
}

// showNow maps the window, focuses it, and clears the tray-hidden EWMH state
// so the taskbar entry returns and the window manager de-iconifies it. The
// X fixups run on the private connection, off the GL thread.
func (a *App) showNow() {
	uiTrace("showNow: queue win.Show on GL thread")
	fyne.Do(func() {
		uiTrace("showNow[gl]: win.Show() inTray=%v", a.inTray)
		a.win.Show()
		a.win.RequestFocus()
		a.shownOnce = true
		a.inTray = false
		uiTrace("showNow[gl]: win.Show() done")
	})
	if x := a.getXctl(); x != nil {
		x.reveal()
	} else {
		uiTrace("showNow: no xctl yet (reveal skipped)")
	}
}

// reassertShow re-runs the show a moment after showWindow. The window manager
// (KWin) de-iconifies a minimized window asynchronously, so the first map can
// race it and leave the window unmapped: a single tray click then appears to
// do nothing — or flash into view and disappear — and a second click is
// needed. By the time this fires the WM has finished de-iconifying and the
// map sticks. It is a no-op if the window was hidden back to the tray in the
// meantime, so it never fights the user. inTray is GL-thread state, so the
// check and the show run together on the GL thread.
func (a *App) reassertShow() {
	time.Sleep(trayReassertDelay)
	fyne.Do(func() {
		if a.inTray {
			uiTrace("reassert[gl]: skipped (inTray)")
			return
		}
		uiTrace("reassert[gl]: win.Show() again")
		a.win.Show()
		a.win.RequestFocus()
		if x := a.getXctl(); x != nil {
			x.reveal()
		}
	})
}

// trayActive reports whether the daemon currently has a tray host. Before
// the first snapshot arrives this is false, which degrades to ordinary
// minimize behavior: the window stays reachable instead of being hidden with
// no tray icon to bring it back.
func (a *App) trayActive() bool {
	a.snapMu.Lock()
	defer a.snapMu.Unlock()
	return a.snap.Tray
}

// ensureXctl starts the minimize watcher once, off the main thread. The X
// window only exists after the first Show, so startXctl polls for it; the
// retries cover a transient failure to attach.
func (a *App) ensureXctl() {
	a.xOnce.Do(func() {
		go func() {
			for i := 0; i < 3; i++ {
				x := startXctl("StrikeHub", func() {
					fyne.Do(func() {
						uiTrace("onHidden[gl]: win.Hide() inTray->true")
						a.win.Hide()
						a.inTray = true
						// Hide-to-tray cancels an in-flight or starting
						// test for the same reason tab exit does: nobody
						// is watching the result. The cancel RPC itself
						// runs off this thread inside cancelPollTest.
						a.cancelPollTest()
					})
				}, a.trayActive)
				if x != nil {
					a.xMu.Lock()
					a.x = x
					a.xMu.Unlock()
					return
				}
				time.Sleep(200 * time.Millisecond)
			}
		}()
	})
}

func (a *App) getXctl() *xctl {
	a.xMu.Lock()
	defer a.xMu.Unlock()
	return a.x
}

// registerGUI tells the daemon this process's pid so its tray "Open" entry
// can signal us instead of spawning a duplicate window. Bounded fast retries
// cover a daemon that is still starting; afterwards a slow periodic
// re-registration keeps the daemon's record fresh across daemon restarts —
// a restarted daemon forgets the pid, and without re-registration its next
// "Open" would spawn a second window.
func (a *App) registerGUI() {
	registered := false
	for i := 0; i < 10; i++ {
		if err := a.client.Call("RegisterGUI", map[string]any{"pid": os.Getpid()}, nil); err == nil {
			registered = true
			break
		}
		time.Sleep(time.Second)
	}
	if !registered {
		// No daemon after 10s: no tray icon will ever signal us, so show the
		// window anyway rather than stranding the user with an invisible app.
		a.showWindow()
	}
	// Keep re-registering until the app quits. Failures are silent: the
	// window is already usable, and the daemon picks our pid back up the
	// moment it comes back.
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-a.done:
			return
		case <-t.C:
			_ = a.client.Call("RegisterGUI", map[string]any{"pid": os.Getpid()}, nil)
		}
	}
}

func (a *App) onTabSelected(ti *container.TabItem) {
	// Leaving the Diagnostics tab while a test is in flight — or still
	// starting — cancels it: the daemon keeps the evdev handle open only
	// for an active test, and a result nobody is watching is worth
	// nothing. cancelPollTest no-ops when nothing is running; the cancel
	// RPC itself runs off this thread. Best-effort — if it fails the next
	// status pull resyncs the buttons.
	if a.prevTab == "Diagnostics" && ti.Text != "Diagnostics" {
		a.cancelPollTest()
	}
	a.prevTab = ti.Text
	switch ti.Text {
	case "Profiles":
		a.refresh()
	case "Buttons":
		a.loadAssignments()
	case "Settings":
		a.loadBackups()
	}
}

// ---------------------------------------------------------------------------
// Daemon communication
// ---------------------------------------------------------------------------

func (a *App) startRefresh() {
	go func() {
		t := time.NewTicker(refreshPeriod)
		defer t.Stop()
		a.refreshOnce()
		for {
			select {
			case <-a.done:
				return
			case <-t.C:
				a.refreshOnce()
			}
		}
	}()
}

func (a *App) refresh() { go a.refreshOnce() }

func (a *App) refreshOnce() {
	var s stateSnapshot
	if err := a.client.Call("GetState", nil, &s); err != nil {
		fyne.Do(func() {
			a.banner.SetText("✖ StrikeHub daemon not reachable (" + err.Error() + ") — start it with: strikehubd")
		})
		return
	}
	fyne.Do(func() { a.applySnapshot(&s) })
}

// mutate calls a daemon method that returns a fresh Snapshot.
func (a *App) mutate(method string, params any) {
	go func() {
		var s stateSnapshot
		err := a.client.Call(method, params, &s)
		fyne.Do(func() {
			if err != nil {
				a.showError(err)
				return
			}
			a.applySnapshot(&s)
		})
	}()
}

// query calls a daemon method with a custom result type; onResult runs on the
// UI thread after success.
func (a *App) query(method string, params any, out any, onResult func()) {
	go func() {
		err := a.client.Call(method, params, out)
		fyne.Do(func() {
			if err != nil {
				a.showError(err)
				return
			}
			if onResult != nil {
				onResult()
			}
		})
	}()
}

func (a *App) showError(err error) {
	dialog.ShowError(err, a.win)
}

func (a *App) applySnapshot(s *stateSnapshot) {
	a.snapMu.Lock()
	a.snap = *s
	a.snapMu.Unlock()
	for _, u := range a.updaters {
		u(*s)
	}
}

// ---------------------------------------------------------------------------
// Feedback suppression
// ---------------------------------------------------------------------------

func (a *App) userTouch() {
	a.syncMu.Lock()
	a.editUntil = time.Now().Add(2500 * time.Millisecond)
	a.syncMu.Unlock()
}

func (a *App) recentEdit() bool {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	return time.Now().Before(a.editUntil)
}

func (a *App) syncingActive() bool {
	a.syncMu.Lock()
	n := a.syncing
	a.syncMu.Unlock()
	return n > 0
}

// withSync runs fn with the sync guard raised so control callbacks ignore the
// resulting OnChanged noise.
func (a *App) withSync(fn func()) {
	a.syncMu.Lock()
	a.syncing++
	a.syncMu.Unlock()
	fn()
	a.syncMu.Lock()
	a.syncing--
	a.syncMu.Unlock()
}

// ---------------------------------------------------------------------------
// Debouncer
// ---------------------------------------------------------------------------

type debouncer struct {
	mu    sync.Mutex
	timer *time.Timer
	delay time.Duration
}

func newDebouncer(d time.Duration) *debouncer {
	return &debouncer{delay: d}
}

// triggerWith schedules f after the debounce delay, replacing any pending
// call. The closure is built on the caller's (UI) thread so it can safely
// read widget state.
func (b *debouncer) triggerWith(f func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timer != nil {
		b.timer.Stop()
	}
	b.timer = time.AfterFunc(b.delay, f)
}

// cancel stops any pending call without running it.
func (b *debouncer) cancel() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
}

// ---------------------------------------------------------------------------
// Small UI helpers (visual language shared with the dashboard tiles)
// ---------------------------------------------------------------------------

func setText(t *canvas.Text, s string) {
	t.Text = s
	t.Refresh()
}

func caption(s string) *widget.Label {
	l := widget.NewLabel(s)
	l.TextStyle = fyne.TextStyle{Bold: true}
	return l
}

// metricTile builds a card showing a small caption above a large accent
// value, with an optional italic hint line below.
func metricTile(captionText, hint string) (*fyne.Container, *canvas.Text) {
	cap := canvas.NewText(strings.ToUpper(captionText), rgb(textMuted))
	cap.TextSize = 10
	cap.TextStyle = fyne.TextStyle{Bold: true}
	val := canvas.NewText("—", rgb(accent))
	val.TextSize = 26
	val.TextStyle = fyne.TextStyle{Bold: true}
	items := []fyne.CanvasObject{cap, val}
	if hint != "" {
		h := canvas.NewText(hint, rgb(textFaint))
		h.TextSize = 10
		h.TextStyle = fyne.TextStyle{Italic: true}
		items = append(items, h)
	}
	body := container.NewPadded(container.NewVBox(items...))
	return container.NewStack(tileBG(), body), val
}

// tileBG is a flat rounded panel surface behind tiles and sections.
func tileBG() *canvas.Rectangle {
	r := canvas.NewRectangle(rgb(panelFill))
	r.StrokeColor = rgb(panelEdge)
	r.StrokeWidth = 1
	r.CornerRadius = 8
	return r
}

// panel wraps a titled section in a flat card surface, G HUB-style: small
// uppercase gray heading above the body.
func panel(title, sub string, body fyne.CanvasObject) fyne.CanvasObject {
	var inner []fyne.CanvasObject
	if title != "" {
		t := canvas.NewText(strings.ToUpper(title), rgb(textMuted))
		t.TextSize = 11
		t.TextStyle = fyne.TextStyle{Bold: true}
		inner = append(inner, t)
	}
	if sub != "" {
		s := widget.NewLabel(sub)
		s.TextStyle = fyne.TextStyle{Italic: true}
		s.Truncation = fyne.TextTruncateEllipsis
		inner = append(inner, s)
	}
	inner = append(inner, body)
	return container.NewStack(tileBG(), container.NewPadded(container.NewVBox(inner...)))
}

// layoutGap is a fixed-size transparent spacer.
func layoutGap(px float32) fyne.CanvasObject {
	return container.NewGridWrap(fyne.NewSize(px, px), canvas.NewRectangle(color.Transparent))
}

// numEntry is a small entry pre-filled with an integer.
func numEntry(v int) *widget.Entry {
	e := widget.NewEntry()
	e.SetText(fmt.Sprintf("%d", v))
	return e
}

func entryInt(e *widget.Entry, fallback int) int {
	v := 0
	if _, err := fmt.Sscanf(strings.TrimSpace(e.Text), "%d", &v); err != nil || v == 0 {
		return fallback
	}
	return v
}

// ---------------------------------------------------------------------------
// Absolute layout + hotspots (interactive device illustration)
// ---------------------------------------------------------------------------

type absLayout struct{ rects []image.Rectangle }

func (l *absLayout) Layout(objs []fyne.CanvasObject, _ fyne.Size) {
	for i, o := range objs {
		if i < len(l.rects) {
			r := l.rects[i]
			o.Move(fyne.NewPos(float32(r.Min.X), float32(r.Min.Y)))
			o.Resize(fyne.NewSize(float32(r.Dx()), float32(r.Dy())))
		}
	}
}

func (l *absLayout) MinSize(objs []fyne.CanvasObject) fyne.Size {
	var w, h float32
	for i := range objs {
		if i < len(l.rects) {
			r := l.rects[i]
			if float32(r.Dx()) > w {
				w = float32(r.Dx())
			}
			if float32(r.Dy()) > h {
				h = float32(r.Dy())
			}
		}
	}
	return fyne.NewSize(w, h)
}

// hotspot is an invisible, hover-highlighting tap target layered over the
// device illustration.
type hotspot struct {
	widget.BaseWidget
	hint  string
	onTap func()
	rect  *canvas.Rectangle
}

func newHotspot(hint string, onTap func()) *hotspot {
	h := &hotspot{hint: hint, onTap: onTap}
	h.ExtendBaseWidget(h)
	h.rect = canvas.NewRectangle(color.NRGBA{0x5B, 0xC0, 0xFF, 0x00})
	h.rect.CornerRadius = 10
	return h
}

func (h *hotspot) CreateRenderer() fyne.WidgetRenderer {
	return widget.NewSimpleRenderer(h.rect)
}

func (h *hotspot) Tapped(*fyne.PointEvent) {
	if h.onTap != nil {
		h.onTap()
	}
}

func (h *hotspot) TappedSecondary(*fyne.PointEvent) {}

// Fyne only routes pointer-hover events to objects implementing
// desktop.Hoverable, so the highlight rides MouseIn/MouseOut.
var _ desktop.Hoverable = (*hotspot)(nil)

func (h *hotspot) MouseIn(*desktop.MouseEvent) {
	h.setHover(true)
}

func (h *hotspot) MouseMoved(*desktop.MouseEvent) {}

func (h *hotspot) MouseOut() {
	h.setHover(false)
}

func (h *hotspot) setHover(on bool) {
	if on {
		h.rect.FillColor = color.NRGBA{0x5B, 0xC0, 0xFF, 0x26}
	} else {
		h.rect.FillColor = color.NRGBA{0x5B, 0xC0, 0xFF, 0x00}
	}
	h.rect.Refresh()
}

// ---------------------------------------------------------------------------
// Status banner
// ---------------------------------------------------------------------------

func (a *App) buildBanner() fyne.CanvasObject {
	a.banner = widget.NewLabel("Starting…")
	a.banner.Wrapping = fyne.TextWrapWord
	a.banner.TextStyle = fyne.TextStyle{Monospace: true}
	bg := tileBG()
	return container.NewVBox(widget.NewSeparator(), container.NewStack(bg, container.NewPadded(a.banner)))
}

func (a *App) updateBanner(s stateSnapshot) {
	switch {
	case !s.Connected:
		a.banner.SetText("⚠ Mouse not connected — changes are stored and will apply on connect.")
	case s.Pending:
		// Desired settings are stored but not confirmed on the device; the
		// daemon is retrying with bounded backoff. Say so instead of
		// implying the change took effect.
		why := s.PendingWhy
		if why == "" {
			why = "apply failed or device unreachable"
		}
		a.banner.SetText("⚠ Settings not confirmed on device: " + why)
	case s.Warning != "":
		a.banner.SetText("⚠ " + s.Warning)
	case s.LastError != "":
		a.banner.SetText("✖ " + s.LastError)
	default:
		tray := "tray off"
		if s.Tray {
			tray = "tray active"
		}
		a.banner.SetText(fmt.Sprintf("● Connected · %s · daemon up %s", tray, humanDuration(s.UptimeSec)))
	}
}

func humanDuration(sec int64) string {
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	if sec < 3600 {
		return fmt.Sprintf("%dm", sec/60)
	}
	return fmt.Sprintf("%dh%dm", sec/3600, (sec%3600)/60)
}
