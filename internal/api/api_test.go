package api

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// testHandler answers Ping and Echo; everything else is an error.
func testHandler(method string, params json.RawMessage) (any, error) {
	switch method {
	case "Ping":
		return map[string]any{"pong": true}, nil
	case "Echo":
		return map[string]any{"echo": string(params)}, nil
	default:
		return nil, errors.New("unknown method: " + method)
	}
}

func serveTest(t *testing.T) (string, func()) {
	t.Helper()
	useTempRuntime(t) // lock + default paths stay inside the test's temp dir
	sock := filepath.Join(t.TempDir(), "strikehub-test.sock")
	_, stopAPI, releaseLock, err := Serve(sock, testHandler)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	return sock, func() { stopAPI(); releaseLock() }
}

func TestServeClientRoundTrip(t *testing.T) {
	sock, shutdown := serveTest(t)
	defer shutdown()

	c := NewClient(sock)
	var ping map[string]any
	if err := c.Call("Ping", nil, &ping); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if ping["pong"] != true {
		t.Errorf("unexpected Ping result: %v", ping)
	}

	var echo map[string]any
	params := map[string]any{"a": 1}
	if err := c.Call("Echo", params, &echo); err != nil {
		t.Fatalf("Echo: %v", err)
	}
	if echo["echo"] != `{"a":1}` {
		t.Errorf("Echo returned %v", echo["echo"])
	}

	if err := c.Call("Nonexistent", nil, nil); err == nil {
		t.Error("unknown method must fail")
	}
	if !ProbeAlive(sock) {
		t.Error("ProbeAlive must report the live server")
	}
}

// TestSingleInstance covers review finding 10 and H3: a second Serve — even
// against the same live socket — must report ErrAlreadyRunning instead of
// stealing the socket. With the instance lock it is refused at the lock,
// before the socket path is touched at all.
func TestSingleInstance(t *testing.T) {
	sock, shutdown := serveTest(t)
	defer shutdown()

	_, _, _, err := Serve(sock, testHandler)
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("second Serve on a live socket: want ErrAlreadyRunning, got %v", err)
	}
	// The original server must still work afterwards.
	if err := NewClient(sock).Call("Ping", nil, nil); err != nil {
		t.Errorf("original server broken after rejected second bind: %v", err)
	}
}

// TestStaleSocketReplaced covers the stale-socket cleanup: a leftover socket
// file (dead listener, or a plain file) must not wedge a new daemon.
func TestStaleSocketReplaced(t *testing.T) {
	t.Run("leftover socket file", func(t *testing.T) {
		useTempRuntime(t)
		dir := t.TempDir()
		sock := filepath.Join(dir, "stale.sock")
		// A plain file at the socket path makes bind fail with EADDRINUSE
		// while ProbeAlive's dial fails — the stale-file path.
		if err := os.WriteFile(sock, []byte("not a socket"), 0o600); err != nil {
			t.Fatal(err)
		}
		if ProbeAlive(sock) {
			t.Fatal("ProbeAlive must not report a plain file as alive")
		}
		_, stopAPI, releaseLock, err := Serve(sock, testHandler)
		if err != nil {
			t.Fatalf("Serve over a stale socket file: %v", err)
		}
		defer func() { stopAPI(); releaseLock() }()
		if err := NewClient(sock).Call("Ping", nil, nil); err != nil {
			t.Fatalf("server behind stale socket: %v", err)
		}
	})
	t.Run("closed listener file", func(t *testing.T) {
		useTempRuntime(t)
		dir := t.TempDir()
		sock := filepath.Join(dir, "dead.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		ln.Close() // leaves the socket file behind if the platform keeps it
		_, stopAPI, releaseLock, err := Serve(sock, testHandler)
		if err != nil {
			t.Fatalf("Serve over a closed listener's socket: %v", err)
		}
		defer func() { stopAPI(); releaseLock() }()
	})
}

func TestOversizedBodyRejected(t *testing.T) {
	sock, shutdown := serveTest(t)
	defer shutdown()

	c := NewClient(sock)
	blob := strings.Repeat("a", (1<<20)+64) // > 1 MiB limit
	err := c.Call("Echo", map[string]any{"blob": blob}, nil)
	if err == nil {
		t.Fatal("oversized body must be rejected")
	}
	if !strings.Contains(err.Error(), "too large") {
		t.Errorf("want an explicit oversize error, got: %v", err)
	}
	// The server must still be healthy afterwards.
	if err := c.Call("Ping", nil, nil); err != nil {
		t.Errorf("server broken after oversize request: %v", err)
	}
}

// TestStrictParams checks review finding 7 at the wire layer: malformed JSON
// and trailing data are rejected instead of being silently accepted.
func TestStrictParams(t *testing.T) {
	sock, shutdown := serveTest(t)
	defer shutdown()

	raw := func(t *testing.T, body string) string {
		t.Helper()
		conn, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		req := "POST /Echo HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: " +
			strconv.Itoa(len(body)) + "\r\nConnection: close\r\n\r\n" + body
		if _, err := conn.Write([]byte(req)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 4096)
		n, _ := conn.Read(buf)
		return string(buf[:n])
	}
	// json.Valid rejects trailing data, so the API layer answers before the
	// handler ever sees the body.
	if resp := raw(t, `{"a":1} trailing`); !strings.Contains(resp, "not valid JSON") {
		t.Errorf("trailing data must be rejected as invalid JSON, got: %s", resp)
	}
	if resp := raw(t, `{oops`); !strings.Contains(resp, "not valid JSON") {
		t.Errorf("malformed JSON must be rejected, got: %s", resp)
	}
	if resp := raw(t, `{"a":1}`); strings.Contains(resp, `"ok": false`) {
		t.Errorf("valid JSON must be accepted, got: %s", resp)
	}
}

func TestValidMethod(t *testing.T) {
	if !validMethod("Ping") || !validMethod("SetMode") {
		t.Error("plain method names must be valid")
	}
	for _, bad := range []string{"", "Ping/Pong", "ping pong", "Set-Mode", strings.Repeat("a", 41)} {
		if validMethod(bad) {
			t.Errorf("method %q must be invalid", bad)
		}
	}
	if !validMethod(strings.Repeat("a", 40)) {
		t.Error("40-char method name must be valid")
	}
}

func TestProbeAliveDead(t *testing.T) {
	dir := t.TempDir()
	if ProbeAlive(filepath.Join(dir, "missing.sock")) {
		t.Error("missing socket must not probe alive")
	}
	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(plain, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ProbeAlive(plain) {
		t.Error("plain file must not probe alive")
	}
}

// TestCallWithTimeoutAbortsStalledHandler checks the bounded call gives up
// at its deadline even when the handler never answers, so the window-close
// path can never stall on a wedged daemon.
func TestCallWithTimeoutAbortsStalledHandler(t *testing.T) {
	useTempRuntime(t)
	sock := filepath.Join(t.TempDir(), "strikehub-test.sock")
	release := make(chan struct{})
	hang := func(method string, params json.RawMessage) (any, error) {
		<-release // never answers until the test tears down
		return nil, errors.New("released")
	}
	_, stopAPI, releaseLock, err := Serve(sock, hang)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	t.Cleanup(func() {
		close(release) // unblock the handler before the server stops
		stopAPI()
		releaseLock()
	})

	c := NewClient(sock)
	start := time.Now()
	err = c.CallWithTimeout("Ping", nil, 150*time.Millisecond)
	if err == nil {
		t.Fatal("stalled handler: the deadline must abort the call")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("call took %v; the deadline should bound it far below the client ceiling", elapsed)
	}
}
