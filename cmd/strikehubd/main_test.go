package main

import (
	"errors"
	"testing"

	"strikehub/internal/api"
)

// TestShutdownOrderHoldsLockUntilHardwareShutdownCompletes pins review
// M-instance-lock with a fake hardware shutdown blocked on a channel: while
// shutdownHardware is still running, a replacement daemon must be refused
// with ErrAlreadyRunning; only after hardware shutdown finishes and the lock
// is released may a replacement acquire it. The order stopAPI → hardware →
// lock is asserted directly. Hermetic: XDG_RUNTIME_DIR points at a temp dir,
// so the real instance-lock path is never touched and no hardware is needed.
func TestShutdownOrderHoldsLockUntilHardwareShutdownCompletes(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	releaseLock, err := api.AcquireInstanceLock()
	if err != nil {
		t.Fatalf("acquire instance lock: %v", err)
	}

	hardwareStarted := make(chan struct{})
	hardwareRelease := make(chan struct{})
	done := make(chan struct{})
	var order []string

	go func() {
		defer close(done)
		shutdownOrder(
			func() { order = append(order, "api") },
			func() {
				close(hardwareStarted)
				<-hardwareRelease // blocked fake hardware shutdown
				order = append(order, "hardware")
			},
			func() {
				order = append(order, "lock")
				releaseLock()
			},
		)
	}()

	<-hardwareStarted // hardware shutdown is in flight; the API stop already ran

	// A replacement daemon arriving now must be refused: the instance lock
	// is still held until hardware shutdown completes.
	if _, rerr := api.AcquireInstanceLock(); !errors.Is(rerr, api.ErrAlreadyRunning) {
		t.Errorf("replacement during hardware shutdown must be refused with ErrAlreadyRunning, got %v", rerr)
	}

	close(hardwareRelease)
	<-done

	if len(order) != 3 || order[0] != "api" || order[1] != "hardware" || order[2] != "lock" {
		t.Errorf("shutdown order must be api → hardware → lock, got %v", order)
	}

	// After the lock is released, a replacement acquires it cleanly.
	re2, err := api.AcquireInstanceLock()
	if err != nil {
		t.Fatalf("replacement after shutdown must succeed: %v", err)
	}
	re2()
}
