//go:build linux

// Tray-first window control: the StrikeHub window lives in the tray icon and
// only appears on screen when opened from there. X11 (XWayland) gives us the
// two levers we need: _NET_WM_STATE_SKIP_TASKBAR hides the window's taskbar
// entry, and the window manager's minimize (which sets _NET_WM_STATE_HIDDEN and
// unmaps the window) is converted into "hidden without a taskbar entry".
//
// Fyne/GLFW exposes no minimize callback, so a private X connection polls the
// window's _NET_WM_STATE and, when the WM iconifies it, adds SKIP_TASKBAR.
// State changes must be delivered as EWMH _NET_WM_STATE ClientMessages: KWin
// (Wayland) ignores a raw XChangeProperty on _NET_WM_STATE for taskbar
// purposes. Reading still decodes libX11's format-32 Atom* (8-byte stride)
// array per entry (wire format verified in probe6/interop.c).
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
	"time"
	"unsafe"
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
	stop     chan struct{}
	closed   bool
}

// startXctl attaches to the top-level window named name and starts the
// minimize watcher. It returns nil when no X display or no such window is
// available, in which case the caller falls back to plain show/hide. onHidden
// is invoked after the watcher re-asserts SKIP_TASKBAR so the caller can stop
// rendering (Fyne Hide) and complete the hide-to-tray transition.
//
// The window must already exist (Fyne creates the X window lazily on the first
// Show), so this is called right after the first show.
func startXctl(name string, onHidden func()) *xctl {
	dpy := C.XOpenDisplay(nil)
	if dpy == nil {
		return nil
	}
	x := &xctl{
		dpy:      dpy,
		stateAt:  xIntern(dpy, "_NET_WM_STATE"),
		skipAt:   xIntern(dpy, "_NET_WM_STATE_SKIP_TASKBAR"),
		hiddenAt: xIntern(dpy, "_NET_WM_STATE_HIDDEN"),
		nameAt:   xIntern(dpy, "_NET_WM_NAME"),
		utf8At:   xIntern(dpy, "UTF8_STRING"),
		onHidden: onHidden,
		stop:     make(chan struct{}),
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
	go x.watch()
	return x
}

// xIntern interns an atom, freeing the C string it allocated.
func xIntern(dpy *C.Display, s string) C.Atom {
	cs := C.CString(s)
	defer C.free(unsafe.Pointer(cs))
	return C.XInternAtom(dpy, cs, 0) // X's Bool is int; pass 0 (only_if_exists)
}

// reveal clears SKIP_TASKBAR and HIDDEN so the taskbar entry returns and the WM
// de-iconifies the window. The caller is responsible for mapping and focusing.
// The removals go out as EWMH ClientMessages so KWin actually acts on them.
func (x *xctl) reveal() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closed {
		return
	}
	C.sh_send_state(x.dpy, x.win, x.stateAt, 0, x.skipAt)
	C.sh_send_state(x.dpy, x.win, x.stateAt, 0, x.hiddenAt)
}

// watch polls _NET_WM_STATE; when the WM iconifies the window (HIDDEN set) it
// adds SKIP_TASKBAR via an EWMH ClientMessage — a plain iconified window keeps
// its taskbar button, so the button only disappears once SKIP_TASKBAR is set —
// then calls onHidden.
func (x *xctl) watch() {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-x.stop:
			return
		case <-t.C:
		}
		x.mu.Lock()
		if x.closed {
			x.mu.Unlock()
			return
		}
		need := x.hasAtom(x.hiddenAt) && !x.hasAtom(x.skipAt)
		if need {
			C.sh_send_state(x.dpy, x.win, x.stateAt, 1, x.skipAt)
		}
		x.mu.Unlock()
		if need && x.onHidden != nil {
			x.onHidden()
		}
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

func (x *xctl) hasAtom(a C.Atom) bool {
	for _, cur := range x.atoms() {
		if cur == a {
			return true
		}
	}
	return false
}
