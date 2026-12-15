//go:build linux

// Tray-first window control: the StrikeHub window lives in the tray icon and
// only appears on screen when opened from there. X11 (XWayland) gives us the
// two levers we need: _NET_WM_STATE_SKIP_TASKBAR hides the window's taskbar
// entry, and the window manager's minimize (which sets _NET_WM_STATE_HIDDEN and
// unmaps the window) is converted into "hidden without a taskbar entry".
//
// Fyne/GLFW exposes no minimize callback, so a private X connection polls the
// window's _NET_WM_STATE and re-asserts SKIP_TASKBAR when the WM iconifies it.
// libX11's format-32 atom encoding is verified (see probe6/interop.c): the wire
// format is 4-byte-dense, XChangeProperty reads nelements *longs* (so the Go
// side must pass an Atom[]/long[] with an 8-byte stride), and XGetWindowProperty
// returns an Atom* (8-byte stride) array that we decode per entry.
package ui

/*
#cgo LDFLAGS: -lX11
#include <X11/Xlib.h>
#include <X11/Xatom.h>
#include <stdlib.h>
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
func (x *xctl) reveal() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closed {
		return
	}
	var out []C.Atom
	for _, a := range x.atoms() {
		if a != x.skipAt && a != x.hiddenAt {
			out = append(out, a)
		}
	}
	x.setAtoms(out)
}

// watch polls _NET_WM_STATE; when the WM iconifies the window (HIDDEN set) it
// re-asserts SKIP_TASKBAR — a plain iconified window keeps its taskbar button,
// so the button only disappears once SKIP_TASKBAR is set — then calls onHidden.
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
			x.setAtoms(append(x.atoms(), x.skipAt))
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

// setAtoms replaces _NET_WM_STATE. XChangeProperty reads nelements *longs*, so
// passing the Atom[] directly (8-byte stride) is correct; libX11 writes each
// atom to the wire as a 4-byte value.
func (x *xctl) setAtoms(atoms []C.Atom) {
	var ptr unsafe.Pointer
	if len(atoms) > 0 {
		ptr = unsafe.Pointer(unsafe.SliceData(atoms))
	}
	C.XChangeProperty(x.dpy, x.win, x.stateAt, C.XA_ATOM, 32, C.PropModeReplace,
		(*C.uchar)(ptr), C.int(len(atoms)))
	C.XFlush(x.dpy)
}
