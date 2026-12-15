// Package api implements StrikeHub's local control plane: a small JSON API
// served over a Unix domain socket. The daemon hosts it; the GUI (and curl,
// for debugging) talks to it. Every call is an HTTP-style POST (or GET) to
// /<Method> with a JSON body of parameters; the reply is
//
//	{"ok": true,  "result": <any>}   or   {"ok": false, "error": "<msg>"}
//
// The socket is created 0600 in $XDG_RUNTIME_DIR (falling back to the config
// dir), so only the same user can reach it.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Handler processes one API call. params is the raw JSON request body (may be
// nil for parameterless methods). The returned value is marshalled as "result".
type Handler func(method string, params json.RawMessage) (any, error)

type response struct {
	OK     bool `json:"ok"`
	Result any  `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// SocketPath returns the default socket path for the current user.
func SocketPath() string {
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		return filepath.Join(rt, "strikehub.sock")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "strikehub.sock")
	}
	return filepath.Join(home, ".config", "strikehub", "strikehub.sock")
}

// ErrAlreadyRunning is returned by Serve when the socket path is held by a
// live daemon. Callers should exit quietly rather than treat it as a failure.
var ErrAlreadyRunning = errors.New("API socket is held by a live StrikeHub daemon")

// ProbeAlive reports whether a live API server answers a Ping on socket.
// It is used to tell "another daemon is running" apart from "a stale socket
// file was left behind by a crash": only the latter may be removed and
// rebound. Short timeouts keep daemon startup snappy.
func ProbeAlive(socket string) bool {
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

// Serve starts the API server on a Unix socket. It returns the server and a
// shutdown function that stops it and removes the socket file.
//
// Single-instance handling: if the path is already in use the socket is
// probed first. A live daemon answers → ErrAlreadyRunning (we never steal a
// socket from a running instance). A dead one left a stale file → it is
// removed and the bind retried once.
func Serve(socketPath string, h Handler) (*http.Server, func(), error) {
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		return nil, nil, err
	}
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		if !errors.Is(err, syscall.EADDRINUSE) {
			return nil, nil, err
		}
		if ProbeAlive(socketPath) {
			return nil, nil, ErrAlreadyRunning
		}
		// Stale socket file from a previous run that died without cleanup.
		if rerr := os.Remove(socketPath); rerr != nil && !os.IsNotExist(rerr) {
			return nil, nil, rerr
		}
		if ln, err = net.Listen("unix", socketPath); err != nil {
			return nil, nil, err
		}
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		ln.Close()
		return nil, nil, err
	}
	// Remember the inode we bound so shutdown only removes our own socket
	// file, never a replacement another process may have created meanwhile.
	ourInode := inodeOf(socketPath)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		method := strings.Trim(r.URL.Path, "/")
		if method == "" || !validMethod(method) {
			writeJSON(w, response{OK: false, Error: "unknown method: " + method})
			return
		}
		var params json.RawMessage
		if r.Body != nil {
			// Read one byte beyond the limit so an oversized body is
			// reported as oversized instead of being silently truncated
			// into a confusing "not valid JSON" parse error.
			const maxBodyBytes = 1 << 20
			body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
			if err != nil {
				writeJSON(w, response{OK: false, Error: "read body: " + err.Error()})
				return
			}
			if len(body) > maxBodyBytes {
				writeJSON(w, response{OK: false, Error: fmt.Sprintf("request body too large (max %d bytes)", maxBodyBytes)})
				return
			}
			if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 {
				if !json.Valid(trimmed) {
					writeJSON(w, response{OK: false, Error: "params are not valid JSON"})
					return
				}
				params = trimmed
			}
		}
		result, err := h(method, params)
		if err != nil {
			writeJSON(w, response{OK: false, Error: err.Error()})
			return
		}
		writeJSON(w, response{OK: true, Result: result})
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "strikehub api: %v\n", err)
		}
	}()

	shutdown := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
		if cur := inodeOf(socketPath); cur != 0 && cur == ourInode {
			os.Remove(socketPath)
		}
	}
	return srv, shutdown, nil
}

// inodeOf returns the inode of path (0 when stat fails), used to verify that
// the socket file still belongs to us before removing it at shutdown.
func inodeOf(path string) uint64 {
	st, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		return sys.Ino
	}
	return 0
}

func validMethod(m string) bool {
	if m == "" || len(m) > 40 {
		return false
	}
	for i := 0; i < len(m); i++ {
		c := m[i]
		if !(c >= 'A' && c <= 'Z') && !(c >= 'a' && c <= 'z') {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// Client is a thin typed wrapper around the Unix-socket API.
type Client struct {
	socket string
	hc     *http.Client
}

// NewClient returns a client for the socket at path (or the default path when
// path is empty).
func NewClient(path string) *Client {
	if path == "" {
		path = SocketPath()
	}
	return &Client{
		socket: path,
		hc: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", path)
				},
			},
		},
	}
}

// Call invokes method with params (may be nil) and, when out is non-nil,
// unmarshals the result into it.
func (c *Client) Call(method string, params any, out any) error {
	var body io.Reader
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(http.MethodPost, "http://localhost/"+method, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("strikehub daemon not reachable (%s): %w", c.socket, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	var r response
	if err := json.Unmarshal(data, &r); err != nil {
		return fmt.Errorf("bad API response: %s", firstN(string(data), 200))
	}
	if !r.OK {
		return errors.New(r.Error)
	}
	if out != nil {
		if err := json.Unmarshal(mustMarshal(r.Result), out); err != nil {
			return fmt.Errorf("bad result: %w", err)
		}
	}
	return nil
}

func mustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("null")
	}
	return b
}

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}