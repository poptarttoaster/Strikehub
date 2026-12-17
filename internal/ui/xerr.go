//go:build linux

// X error tolerance for the GUI process. libX11's default error handler
// prints the error and exit()s the process; on this stack (KWin + Fyne's GL
// teardown) that default turns ordinary teardown races into instant deaths:
// closing the window surfaces async X errors at arbitrary points — BadWindow
// from the tray watcher's _NET_WM_STATE reads once the window is gone,
// GLXBadDrawable from MakeCurrent on a freed drawable — and whichever Xlib
// call delivers the error first kills the process. That can happen before
// Fyne dispatches the window-close callback, stranding the daemon (and its
// tray icon) when the user asked the X button for a full quit.
//
// This file replaces the default handler with one that forwards a one-line
// description through a pipe to a drainer goroutine (stderr) and lets the
// process continue. libX11 keeps a single error handler per process, so this
// covers both the tray watcher's private connection (xtray.go) and the
// Fyne/GLFW main connection. Genuine protocol bugs stay visible in the log;
// only the fatal exit is gone.
package ui

/*
#cgo LDFLAGS: -lX11
#include <X11/Xlib.h>
#include <stdio.h>
#include <unistd.h>

// strikehubXErrFd is the write end of the drain pipe; -1 until
// installXErrorHandler runs. The handler must never block and never exit:
// a full pipe drops the line (O_NONBLOCK write) rather than stalling X.
static int strikehubXErrFd = -1;

static int strikehubXErr(Display *dpy, XErrorEvent *ev) {
	(void)dpy;
	if (strikehubXErrFd < 0) {
		return 0;
	}
	char buf[192];
	int n = snprintf(buf, sizeof buf,
			"type=%d serial=%u resource=0x%x request=%d.%d error=%d\n",
			(int)ev->type, (unsigned int)ev->serial,
			(unsigned int)ev->resourceid, (int)ev->request_code,
			(int)ev->minor_code, (int)ev->error_code);
	if (n > 0) {
		ssize_t rc = write(strikehubXErrFd, buf, (size_t)n);
		(void)rc;
	}
	return 0;
}

static void strikehubInstallXErr(int fd) {
	strikehubXErrFd = fd;
	XSetErrorHandler(strikehubXErr);
}
*/
import "C"

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

var xErrOnce sync.Once

// xErrW keeps the pipe's write end alive for the process lifetime: the C
// handler writes to its raw fd, and os.File's finalizer must not close it
// from under us once the installing function returns.
var xErrW *os.File

// installXErrorHandler swaps libX11's default (print-and-exit) error handler
// for the tolerant pipe-forwarding one above. Call it before any X
// connection is opened; repeated calls are no-ops. Best-effort: if the pipe
// cannot be created, or the write descriptor cannot be made non-blocking,
// the default handler stays and teardown races keep their old fatal
// behaviour.
func installXErrorHandler() {
	xErrOnce.Do(func() {
		r, w, err := os.Pipe()
		if err != nil {
			return
		}
		// Capture the write descriptor once and make it non-blocking: a
		// full pipe must never stall an X call — the drainer drops lines
		// instead. The same captured descriptor goes to C: on the
		// go1.27.5 toolchain a second os.File.Fd() call restores blocking
		// mode on the descriptor (verified: F_GETFL drops O_NONBLOCK),
		// which would let the X error callback block during window
		// teardown.
		wfd := w.Fd()
		if err := unix.SetNonblock(int(wfd), true); err != nil {
			r.Close()
			w.Close()
			return
		}
		xErrW = w
		C.strikehubInstallXErr(C.int(wfd))
		go func() {
			buf := make([]byte, 512)
			for {
				n, err := r.Read(buf)
				if n > 0 {
					line := strings.TrimRight(string(buf[:n]), "\n")
					fmt.Fprintf(os.Stderr, "strikehub-ui xerr: %s\n", line)
				}
				if err != nil {
					return
				}
			}
		}()
	})
}
