// Command strikehubd is the StrikeHub background daemon: it keeps the
// Logitech PRO X2 SUPERSTRIKE configured (onboard or software mode), serves
// a local JSON API over a Unix socket, and owns the tray icon.
//
// Usage:
//
//	strikehubd [-socket /path/to/strikehub.sock] [-version]
//
// The daemon exits cleanly on SIGINT/SIGTERM, on "Quit" from the tray or the
// API, and refuses to start twice: the API socket is probed before binding,
// so a second daemon exits quietly instead of stealing the socket from a
// live one (a stale socket file left by a crash is cleaned up instead).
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

	// Bind the API socket before touching the tray or the device: if another
	// daemon already owns the socket we must not have started anything yet.
	_, shutdownAPI, err := api.Serve(*socketFlag, d.Handle)
	if err != nil {
		if errors.Is(err, api.ErrAlreadyRunning) {
			fmt.Fprintf(os.Stderr, "strikehubd is already running (socket %s)\n", *socketFlag)
			os.Exit(0)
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

	shutdownAPI()
	d.Shutdown()
	logger.Printf("bye")
}