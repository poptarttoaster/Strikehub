// Command strikehubd is the StrikeHub background daemon: it keeps the
// Logitech PRO X2 SUPERSTRIKE configured (onboard or software mode), serves a
// local JSON API over a Unix socket, and owns the tray icon.
//
// Usage:
//
//	strikehubd [-socket /path/to/strikehub.sock] [-version]
//
// The daemon exits cleanly on SIGINT/SIGTERM, on "Quit" from the tray or the
// API, and refuses to start twice (single-instance via the API socket).
package main

import (
	"bytes"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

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

	if daemonAlive(*socketFlag) {
		fmt.Fprintf(os.Stderr, "strikehubd is already running (socket %s)\n", *socketFlag)
		os.Exit(0)
	}

	cfg, err := store.LoadConfig()
	if err != nil {
		log.Printf("config load failed (%v) — using defaults", err)
		cfg = store.DefaultConfig()
	}

	logger := log.New(os.Stderr, "strikehubd: ", log.LstdFlags)
	d := daemon.New(cfg, logger.Printf)
	d.AttachTray()
	d.Start()

	_, shutdownAPI, err := api.Serve(*socketFlag, d.Handle)
	if err != nil {
		logger.Fatalf("api: %v", err)
	}
	logger.Printf("listening on %s", *socketFlag)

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

// daemonAlive probes an existing API socket with a Ping call. A short timeout
// keeps startup snappy when no daemon is running.
func daemonAlive(socket string) bool {
	conn, err := net.DialTimeout("unix", socket, 400*time.Millisecond)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetWriteDeadline(time.Now().Add(400 * time.Millisecond))
	_, err = conn.Write([]byte("POST /Ping HTTP/1.1\r\nHost: localhost\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
	if err != nil {
		return false
	}
	buf := make([]byte, 512)
	_ = conn.SetReadDeadline(time.Now().Add(600 * time.Millisecond))
	n, _ := conn.Read(buf)
	return bytes.Contains(buf[:n], []byte(`"ok": true`))
}