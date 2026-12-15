//go:build linux

// Tray-first window control: the StrikeHub window lives in the tray icon and
// only appears on screen when opened from there. X11 (XWayland) gives us the
// two levers we need: _NET_WM_STATE_SKIP_TASKBAR hides the window's taskbar
// entry, and the window manager's minimize (which sets _NET_WM_STATE_HIDDEN and
// unmaps the window) is converted into "hidden without a taskbar entry".
//
// Fyne/GLFW exposes no minimize callback, so a private X connection watches
// the window's _NET_WM_STATE via PropertyNotify events and, when the WM
// iconifies it, adds SKIP_TASKBAR. State changes must be delivered as EWMH
// _NET_WM_STATE ClientMessages: KWin (Wayland) ignores a raw XChangeProperty
// on _NET_WM_STATE for taskbar purposes. Reading still decodes libX11's
// format-32 Atom* (8-byte stride) array per entry (wire format verified in
// probe6/interop.c; the event path was verified with a two-connection probe:
// select on XConnectionNumber wakes on a foreign property write, XPending
// drains it, and the format-32 read-back sees the change).
package ui

/*
#cgo LDFLAGS: -lX11
#include <X11/Xlib.h>
#include <X11/Xatom.h>
#include <stdlib.h>
#include <string.h>

// sh_send_state delivers an EWMH _NET_WM_STATE change as a ClientMessage sent
// to the root window. KWin (Wayland) only updates its taskbar model for state
// changes sent this way; a raw XChangeProperty on _NET_WM_STATE is silently
// ignored for taskbar purposes. action: 1 = add, 0 = remove, 2 = toggle.
static void sh_send_state(Display *dpy, Window win, Atom state, long action,
			  Atom atom) {
	XClientMessageEvent ev;
	memset(&ev, 0, sizeof(ev));
	ev.type = ClientMessage;
	ev.window = win;
	ev.message_type = state;
	ev.format = 32;
	ev.data.l[0] = action;
	ev.data.l[1] = (long)atom;
	ev.data.l[2] = 0;
	ev.data.l[3] = 1; // source indication: the window's own application
	ev.data.l[4] = CurrentTime;
	XSendEvent(dpy, DefaultRootWindow(dpy), False,
		   SubstructureNotifyMask | SubstructureRedirectMask, (XEvent *)&ev);
	XFlush(dpy);
}
*/
import "C"

import (
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// xctl owns a private X connection to the StrikeHub window plus the watcher
// goroutine that reacts to minimize. Xlib serializes calls per connection, but
// our read-modify-write of _NET_WM_STATE is not atomic across goroutines, so a
// mutex guards every property operation.
type xctl struct {
	mu       sync.Mutex
	dpy      *C.Display
	win      C.Window
	stateAt  C.Atom
	skipAt   C.Atom
	hiddenAt C.Atom
	nameAt   C.Atom
	utf8At   C.Atom
	onHidden func() // called (watcher goroutine) after a minimize is detected
	// allowHide reports whether hiding to the tray is safe right now (a tray
	// host exists to bring the window back). Evaluated on the watcher
	// goroutine; nil means "always allow". When it returns false the watcher
	// leaves the window manager's ordinary iconified state alone — no
	// SKIP_TASKBAR, no onHidden — so the taskbar button stays and the window
	// remains reachable.
	allowHide func() bool
	stop      chan struct{}
	closed    bool
}

// startXctl attaches to the top-level window named name and starts the
// minimize watcher. It returns nil when no X display or no such window is
// available, in which case the caller falls back to plain show/hide. onHidden
// is invoked after the watcher re-asserts SKIP_TASKBAR so the caller can stop
// rendering (Fyne Hide) and complete the hide-to-tray transition. allowHide,
// when non-nil, gates that transition: with no tray host available the
// watcher must not hide the window (see the xctl field comment).
//
// The window must already exist (Fyne creates the X window lazily on the first
// Show), so this is called right after the first show.
func startXctl(name string, onHidden func(), allowHide func() bool) *xctl {
	dpy := C.XOpenDisplay(nil)
	if dpy == nil {
		return nil
	}
	x := &xctl{
		dpy:       dpy,
		stateAt:   xIntern(dpy, "_NET_WM_STATE"),
		skipAt:    xIntern(dpy, "_NET_WM_STATE_SKIP_TASKBAR"),
		hiddenAt:  xIntern(dpy, "_NET_WM_STATE_HIDDEN"),
		nameAt:    xIntern(dpy, "_NET_WM_NAME"),
		utf8At:    xIntern(dpy, "UTF8_STRING"),
		onHidden:  onHidden,
		allowHide: allowHide,
		stop:      make(chan struct{}),
	}
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	for i := 0; i < 100; i++ {
		x.win = xFindWindow(x, cname)
		if x.win != 0 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if x.win == 0 {
		C.XCloseDisplay(dpy)
		return nil
	}
	// Watch property changes instead of polling: selecting PropertyChangeMask
	// on the private connection makes every property write to the window wake
	// the watcher at once. XSync applies the mask before the watcher starts,
	// so no early change is missed.
	C.XSelectInput(dpy, x.win, C.PropertyChangeMask)
	C.XSync(dpy, 0)
	go x.watch(int(C.XConnectionNumber(dpy)))
	return x
}

// xIntern interns an atom, freeing the C string it allocated.
func xIntern(dpy *C.Display, s string) C.Atom {
	cs := C.CString(s)
	defer C.free(unsafe.Pointer(cs))
	return C.XInternAtom(dpy, cs, 0) // X's Bool is int; pass 0 (only_if_exists)
}

// reveal clears SKIP_TASKBAR and HIDDEN and maps the window so it returns to
// the screen with its taskbar entry. The state removals go out as EWMH
// ClientMessages so KWin acts on them, but KWin does not de-iconify on a state
// removal alone — the window stays IsUnMapped — so an explicit XMapWindow is
// sent on this private connection to make the WM map it back. GLFW's own
// ShowWindow also maps, but its visibility check reads map_state and can skip
// the map when it races the WM's iconify; asserting the map here is what makes
// a single tray click reliably restore the window. Mapping an already-mapped
// window is a no-op, so this is safe on every show.
func (x *xctl) reveal() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closed {
		return
	}
	uiTrace("reveal: enter map_state=%d", x.mapState())
	C.sh_send_state(x.dpy, x.win, x.stateAt, 0, x.skipAt)
	C.sh_send_state(x.dpy, x.win, x.stateAt, 0, x.hiddenAt)
	C.XMapWindow(x.dpy, x.win)
	C.XFlush(x.dpy)
	uiTrace("reveal: sent state-removals + XMapWindow")
}

// mapState returns the window's current X map_state (0 = IsUnMapped,
// 2 = IsViewable), or -1 if the attributes could not be read. Used by the
// trace to confirm whether the window was unmapped when reveal ran.
func (x *xctl) mapState() int {
	var wa C.XWindowAttributes
	if C.XGetWindowAttributes(x.dpy, x.win, &wa) == 0 {
		return -1
	}
	return int(wa.map_state)
}

// watch reacts to minimize. It waits on the private connection's socket: a
// PropertyNotify (any property write to the window) wakes it immediately,
// while the bounded timeout re-checks the stop channel and re-reads the state
// so a dropped event self-heals within one tick. Whenever _NET_WM_STATE shows
// HIDDEN without SKIP_TASKBAR it adds SKIP_TASKBAR via an EWMH ClientMessage
// — a plain iconified window keeps its taskbar button, so the button only
// disappears once SKIP_TASKBAR is set — then calls onHidden.
//
// Draining must use XPending, not QLength: QLength only counts events Xlib
// has already buffered and never reads the socket, so select would report the
// fd readable forever. KWin also stamps foreign properties on new windows
// (_KDE_NET_WM_USER_CREATION_TIME); those events are consumed and ignored —
// the state read is what decides.
func (x *xctl) watch(fd int) {
	// One immediate read covers a window the WM iconified while the attach
	// loop was still looking for it.
	x.checkState()
	// select's fd_set holds 1024 descriptors. The connection fd sits far
	// below that in practice, but degrade to timer ticks rather than set an
	// out-of-range bit if the process ever runs with a higher fd limit.
	useSelect := fd >= 0 && fd < 1024
	for {
		if useSelect {
			var rset unix.FdSet
			rset.Zero()
			rset.Set(fd)
			tv := unix.Timeval{Sec: 0, Usec: 500000}
			n, err := unix.Select(fd+1, &rset, nil, nil, &tv)
			if err != nil {
				if err == syscall.EINTR {
					continue // a signal (e.g. the open-window SIGUSR1) hit
				}
				return // the connection went away (closed or server hiccup)
			}
			if n > 0 {
				x.mu.Lock()
				if x.closed {
					x.mu.Unlock()
					return
				}
				// Consume the queued events so the socket goes quiet again;
				// checkState below decides what matters.
				for C.XPending(x.dpy) > 0 {
					var ev C.XEvent
					C.XNextEvent(x.dpy, &ev)
				}
				x.mu.Unlock()
			}
		} else {
			time.Sleep(500 * time.Millisecond)
		}
		select {
		case <-x.stop:
			return
		default:
		}
		x.checkState()
	}
}

// checkState reads _NET_WM_STATE once and re-asserts SKIP_TASKBAR (via the
// EWMH ClientMessage KWin honors) when the window is iconified but still
// shows a taskbar entry, then calls onHidden. onHidden runs outside the lock:
// it marshals to the GL thread and must not deadlock against property calls.
//
// The allowHide gate is evaluated before the lock is taken: it reads app
// state under a different mutex, and keeping the two locks unordered avoids
// any lock-order coupling. A stale gate read is harmless — the next tick
// re-evaluates. With no tray host the window is left in the WM's ordinary
// iconified state (taskbar button intact, window reachable) instead of being
// hidden with SKIP_TASKBAR, which would strand the user.
func (x *xctl) checkState() {
	allow := x.allowHide == nil || x.allowHide()
	x.mu.Lock()
	if x.closed {
		x.mu.Unlock()
		return
	}
	hidden, skip := false, false
	for _, a := range x.atoms() {
		hidden = hidden || a == x.hiddenAt
		skip = skip || a == x.skipAt
	}
	need := hidden && !skip && allow
	if need {
		C.sh_send_state(x.dpy, x.win, x.stateAt, 1, x.skipAt)
	}
	x.mu.Unlock()
	if need && x.onHidden != nil {
		x.onHidden()
	}
}

// close stops the watcher and closes the private connection (idempotent).
func (x *xctl) close() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closed {
		return
	}
	x.closed = true
	close(x.stop)
	if x.dpy != nil {
		C.XCloseDisplay(x.dpy)
		x.dpy = nil
	}
}

// xFindWindow returns the id of the first top-level window whose _NET_WM_NAME
// or WM_NAME equals name (0 when none matches).
func xFindWindow(x *xctl, cname *C.char) C.Window {
	root := C.XDefaultRootWindow(x.dpy)
	var par C.Window
	var kids *C.Window
	var nk C.uint
	if C.XQueryTree(x.dpy, root, &root, &par, &kids, &nk) == 0 {
		return 0
	}
	defer C.XFree(unsafe.Pointer(kids))
	want := C.GoString(cname)
	for _, w := range unsafe.Slice(kids, int(nk)) {
		for _, ta := range []C.Atom{x.nameAt, C.XA_WM_NAME} {
			// Request with AnyPropertyType so both UTF8_STRING (_NET_WM_NAME)
			// and STRING (WM_NAME) properties are returned as format-8 bytes.
			s, rfmt := xPropBytes(x.dpy, w, ta, 0, 256)
			if rfmt == 8 && string(s) == want {
				return w
			}
		}
	}
	return 0
}

// xPropBytes reads a window property as raw bytes. Format 8 yields nitems
// bytes; format 32 yields nitems * sizeof(long) bytes (libX11 expands each
// 4-byte wire atom to an 8-byte long).
func xPropBytes(dpy *C.Display, w C.Window, prop, reqType C.Atom, maxLen C.long) ([]byte, C.int) {
	var rtype C.Atom
	var rfmt C.int
	var nitems C.ulong
	var bytesAfter C.ulong
	var data *C.uchar
	if C.XGetWindowProperty(dpy, w, prop, 0, maxLen, 0, reqType,
		&rtype, &rfmt, &nitems, &bytesAfter, &data) != 0 || data == nil {
		return nil, 0
	}
	defer C.XFree(unsafe.Pointer(data))
	n := int(nitems)
	switch rfmt {
	case 32:
		n *= int(unsafe.Sizeof(C.Atom(0)))
	case 16:
		n *= 2
	}
	return C.GoBytes(unsafe.Pointer(data), C.int(n)), rfmt
}

// atoms returns the window's current _NET_WM_STATE. libX11 returns format-32
// data as an Atom* (8-byte stride); we decode nitems entries and copy them so
// the result outlives the Xlib buffer.
func (x *xctl) atoms() []C.Atom {
	var rtype C.Atom
	var rfmt C.int
	var nitems C.ulong
	var bytesAfter C.ulong
	var data *C.uchar
	if C.XGetWindowProperty(x.dpy, x.win, x.stateAt, 0, 64, 0, C.XA_ATOM,
		&rtype, &rfmt, &nitems, &bytesAfter, &data) != 0 || data == nil {
		return nil
	}
	defer C.XFree(unsafe.Pointer(data))
	if rfmt != 32 || nitems == 0 {
		return nil
	}
	// libX11 returns format-32 data as an Atom* (8-byte stride); decode nitems.
	slice := unsafe.Slice((*C.Atom)(unsafe.Pointer(data)), int(nitems))
	return append([]C.Atom{}, slice...)
}
