package daemon

import (
	"strings"
	"testing"

	"strikehub/internal/hidpp"
)

// fakeDevice builds a hermetic discovery candidate: no open file (every HID++
// call fails fast with an invalid-argument error, so nothing can hang or touch
// real hardware) with the identity fields Discover fills from sysfs.
func fakeDevice(name string, vid, pid uint16) *hidpp.Device {
	return &hidpp.Device{Name: name, VendorID: vid, ProductID: pid}
}

// daemonWithLineup returns a silent daemon whose discovery yields the given
// fake lineup (review H1 acceptance: fake lineups, no hardware).
func daemonWithLineup(t *testing.T, devs ...*hidpp.Device) *Daemon {
	t.Helper()
	d := silentDaemon(t)
	d.discover = func() ([]*hidpp.Device, bool, error) {
		return devs, false, nil
	}
	return d
}

// TestFindMouseIdentityGate pins review H1: the genuine Superstrike wins over
// unrelated devices, and the sysfs identity — not the name or the feature
// set — decides. The impostor carries a Superstrike-like kernel name (the old
// +6 name score would have ranked it highly); the unrelated mouse stands in
// for the review's "unrelated mouse with onboard profiles" — the new gate
// never consults features, so feature-based qualification is structurally
// impossible. The receiver must never qualify either.
func TestFindMouseIdentityGate(t *testing.T) {
	genuine := fakeDevice("Logitech X2 SUPERSTRIKE", 0x046D, 0x40BD)
	impostor := fakeDevice("Logitech G PRO X2 SUPERSTRIKE", 0x046D, 0xC0B5)
	unrelated := fakeDevice("Logitech G502 HERO", 0x046D, 0xC08C)
	receiver := fakeDevice("Logitech USB Receiver", 0x046D, 0xC54D)

	d := daemonWithLineup(t, receiver, unrelated, impostor, genuine)
	dev, err := d.findMouse()
	if err != nil {
		t.Fatalf("findMouse with genuine device present: %v", err)
	}
	if dev != genuine {
		t.Errorf("findMouse selected %04x:%04x %q, want the identity-verified 046d:40bd device",
			dev.VendorID, dev.ProductID, dev.Name)
	}
}

// TestFindMouseWiredIdentity pins the wired half of the identity table:
// 046d:c0a8 qualifies on its own (kernel journal capture 2026-12-15).
func TestFindMouseWiredIdentity(t *testing.T) {
	wired := fakeDevice("Logitech PRO X2 SUPERSTRIKE", 0x046D, 0xC0A8)
	d := daemonWithLineup(t, wired)
	dev, err := d.findMouse()
	if err != nil {
		t.Fatalf("findMouse with wired device: %v", err)
	}
	if dev != wired {
		t.Errorf("findMouse selected %v, want the wired 046d:c0a8 device", dev.Name)
	}
}

// TestFindMouseUnrelatedAloneNoWrites pins the second half of H1's
// acceptance: an unrelated mouse alone is rejected, the error reports what
// was looked for (fail closed), and connectAsync publishes nothing — so no
// policy write can reach the unrelated device.
func TestFindMouseUnrelatedAloneNoWrites(t *testing.T) {
	unrelated := fakeDevice("Logitech G502 HERO", 0x046D, 0xC08C)
	d := daemonWithLineup(t, unrelated)

	dev, err := d.findMouse()
	if err == nil {
		t.Fatalf("findMouse accepted an unrelated mouse (%04x:%04x %q)",
			unrelated.VendorID, unrelated.ProductID, unrelated.Name)
	}
	if dev != nil {
		t.Errorf("findMouse returned a device alongside the error: %v", dev)
	}
	low := strings.ToLower(err.Error())
	for _, want := range []string{"40bd", "c0a8", "identity"} {
		if !strings.Contains(low, want) {
			t.Errorf("error should mention %q (fail closed, report what is missing), got: %v", want, err)
		}
	}

	// End to end through connectAsync: nothing is published, so the apply
	// engine has no device to write to.
	d.connectAsync()
	d.mu.Lock()
	connected, published, lastErr := d.connected, d.dev, d.lastErr
	d.mu.Unlock()
	if connected || published != nil {
		t.Errorf("unrelated mouse alone must never be published (connected=%v, dev=%v)", connected, published)
	}
	if !strings.Contains(lastErr, "identity") {
		t.Errorf("lastErr should explain the rejection, got %q", lastErr)
	}
}

// TestFindMouseAmbiguousFailsClosed pins the tie rule: two identity-verified
// candidates (e.g. wireless and wired enumerating at the same time — not
// observed in the captures, but possible) are ambiguous; the daemon refuses
// to guess instead of picking arbitrarily.
func TestFindMouseAmbiguousFailsClosed(t *testing.T) {
	wireless := fakeDevice("Logitech X2 SUPERSTRIKE", 0x046D, 0x40BD)
	wired := fakeDevice("Logitech PRO X2 SUPERSTRIKE", 0x046D, 0xC0A8)
	d := daemonWithLineup(t, wireless, wired)
	dev, err := d.findMouse()
	if err == nil {
		t.Fatal("findMouse guessed between two identity-verified candidates")
	}
	if dev != nil {
		t.Errorf("findMouse returned a device alongside the ambiguity error: %v", dev)
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("error should say ambiguous, got: %v", err)
	}
}

// TestConnectAsyncGenuineWins pins that the published device is the
// identity-verified candidate: everything the daemon writes goes to the
// genuine fake, never to an impostor or the receiver in the same lineup.
func TestConnectAsyncGenuineWins(t *testing.T) {
	genuine := fakeDevice("Logitech X2 SUPERSTRIKE", 0x046D, 0x40BD)
	impostor := fakeDevice("Logitech G PRO X2 SUPERSTRIKE", 0x046D, 0xC0B5)
	d := daemonWithLineup(t, impostor, genuine)
	d.connectAsync()
	d.mu.Lock()
	connected, published := d.connected, d.dev
	d.mu.Unlock()
	if !connected {
		t.Fatal("genuine device present: daemon should connect")
	}
	if published != genuine {
		t.Errorf("published device is %v, want the identity-verified genuine device", published.Name)
	}
}

// TestFindMouseNarrowRulePermDeniedWithMouse pins the daemon-side guarantee
// behind review M5's narrow udev rule: when the rule grants access only to
// the mouse, the receiver's hidraw nodes stay inaccessible and discovery
// skips them with permDenied set — but a verified mouse on an accessible
// node must still be found and published. permDenied is consulted only
// when nothing at all was discovered.
func TestFindMouseNarrowRulePermDeniedWithMouse(t *testing.T) {
	genuine := fakeDevice("Logitech X2 SUPERSTRIKE", 0x046D, 0x40BD)
	d := silentDaemon(t)
	d.discover = func() ([]*hidpp.Device, bool, error) {
		return []*hidpp.Device{genuine}, true, nil
	}

	dev, err := d.findMouse()
	if err != nil {
		t.Fatalf("findMouse with the mouse accessible and receiver nodes denied: %v", err)
	}
	if dev != genuine {
		t.Errorf("findMouse selected %v, want the identity-verified 046d:40bd device", dev.Name)
	}

	d.connectAsync()
	d.mu.Lock()
	connected, published := d.connected, d.dev
	d.mu.Unlock()
	if !connected {
		t.Fatal("narrow-rule discovery with the mouse present: daemon should connect")
	}
	if published != genuine {
		t.Errorf("published device is %v, want the identity-verified genuine device", published.Name)
	}
}

// TestFindMousePermDeniedAloneNoWrites pins the complementary half of the
// narrow-rule contract: with no accessible node at all (rule missing, or
// numbered too late for 73-seat-late.rules), discovery reports the
// permission problem as a udev hint and nothing is published — so no write
// can reach any device.
func TestFindMousePermDeniedAloneNoWrites(t *testing.T) {
	d := silentDaemon(t)
	d.discover = func() ([]*hidpp.Device, bool, error) {
		return nil, true, nil
	}

	dev, err := d.findMouse()
	if err == nil {
		t.Fatal("findMouse accepted a permission-denied discovery with no devices")
	}
	if dev != nil {
		t.Errorf("findMouse returned a device alongside the error: %v", dev)
	}
	if !strings.Contains(err.Error(), "udev") {
		t.Errorf("error should point at the udev rule, got: %v", err)
	}

	d.connectAsync()
	d.mu.Lock()
	connected, published, lastErr := d.connected, d.dev, d.lastErr
	d.mu.Unlock()
	if connected || published != nil {
		t.Errorf("permission-denied discovery must publish nothing (connected=%v, dev=%v)", connected, published)
	}
	if !strings.Contains(lastErr, "udev") {
		t.Errorf("lastErr should mention the udev rule, got %q", lastErr)
	}
}
