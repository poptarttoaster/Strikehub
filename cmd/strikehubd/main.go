// Command strikehubd is the StrikeHub background daemon: it keeps the
// Logitech PRO X2 SUPERSTRIKE configured (onboard or software mode), serves
// a local JSON API over a Unix socket, and owns the tray icon.
//
// Usage:
//
//	strikehubd [-socket /path/to/strikehub.sock] [-version]
//
// The daemon exits cleanly on SIGINT/SIGTERM, on "Quit" from the tray or the
// API, and refuses to start twice: an OS-held instance lock (flock, fixed
// per-user path) is taken before anything else starts, so a second daemon —
// even one with a custom -socket path — exits with an error instead of
// racing a live one's socket. The lock is held until the device shutdown
// finishes (API stop → hardware shutdown → lock release), so a replacement
// is refused even while shutdown is still running. A stale socket file left
// by a crash is cleaned up under that lock.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"strikehub/internal/api"
	"strikehub/internal/daemon"
	"strikehub/internal/store"
)

const version = "0.1.0"

func main() {
	socketFlag := flag.String("socket", api.SocketPath(), "Unix socket path for the control API")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("strikehubd " + version)
		return
	}

	logger := log.New(os.Stderr, "strikehubd: ", log.LstdFlags)

	cfg, note, err := store.LoadConfigWithRecovery()
	if err != nil {
		logger.Printf("config load failed (%v) — using defaults", err)
		cfg = store.DefaultConfig()
	} else if note != "" {
		logger.Printf("config recovery: %s", note)
	}

	d := daemon.New(cfg, logger.Printf)

	// Bind the API socket before touching the tray or the device: Serve takes
	// the instance lock first, so if another daemon already owns this user's
	// instance nothing has been started here yet. On every error path Serve
	// releases the lock itself, so a failed start never wedges the next one.
	_, stopAPI, releaseLock, err := api.Serve(*socketFlag, d.Handle)
	if err != nil {
		if errors.Is(err, api.ErrAlreadyRunning) {
			// A refused second start is a failed start: exit nonzero so
			// scripts and service managers can tell it apart from a clean
			// run (review H3).
			fmt.Fprintf(os.Stderr, "strikehubd: %v\n", err)
			os.Exit(1)
		}
		logger.Fatalf("api: %v", err)
	}
	logger.Printf("listening on %s", *socketFlag)

	d.AttachTray()
	d.Start()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case s := <-sig:
		logger.Printf("received %v — shutting down", s)
	case <-d.Done():
		logger.Printf("shutdown requested via tray/API")
	}

	shutdownOrder(stopAPI, d.Shutdown, releaseLock)
	logger.Printf("bye")
}

// shutdownOrder tears the daemon down in the one order that keeps the
// instance lock until the hardware is fully shut down (review M-instance-lock):
// stop API work first, then shut the device down (close its handle, stop its
// loops), and only then release the instance lock. A replacement daemon that
// starts while hardware shutdown is still running is refused with
// ErrAlreadyRunning instead of opening the same mouse underneath us; a
// replacement that arrives after the lock is handed over finds the socket
// already gone and binds cleanly.
//
// On the tray/API quit path the device shutdown already ran on the requester's
// goroutine before main woke (Daemon.Shutdown closes done only after the
// device is closed and the tray stopped), so shutdownHardware here is a
// sync.Once no-op and the order is unchanged. On the signal path this is the
// only shutdown.
func shutdownOrder(stopAPI, shutdownHardware, releaseLock func()) {
	stopAPI()
	shutdownHardware()
	releaseLock()
}
