package polltest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeFile writes a sysfs-style file (content plus the trailing newline the
// kernel adds).
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content+"\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// mkNode creates one fake sysfs input node: root/<name>/id/{bustype,vendor,
// product} plus an optional eventNN child directory. Empty identity fields
// are simply not written (missing-file cases).
func mkNode(t *testing.T, root, name, bus, vid, pid, event string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Join(dir, "id"), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if bus != "" {
		writeFile(t, filepath.Join(dir, "id", "bustype"), bus)
	}
	if vid != "" {
		writeFile(t, filepath.Join(dir, "id", "vendor"), vid)
	}
	if pid != "" {
		writeFile(t, filepath.Join(dir, "id", "product"), pid)
	}
	if event != "" {
		if err := os.MkdirAll(filepath.Join(dir, event), 0o755); err != nil {
			t.Fatalf("mkdir %s/%s: %v", dir, event, err)
		}
	}
	return dir
}

func TestDiscoverFindsNodesWithIdentities(t *testing.T) {
	root := t.TempDir()
	mkNode(t, root, "input10", "0003", "046d", "40bd", "event11") // X2 wireless
	writeFile(t, filepath.Join(root, "input10", "name"), "Logitech X2 SUPERSTRIKE")
	mkNode(t, root, "input11", "0003", "3710", "5406", "event9")  // unrelated mouse
	mkNode(t, root, "input12", "0003", "046d", "c54d", "event10") // LIGHTSPEED receiver

	cands, err := Discover(root, "/dev/input")
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(cands) != 3 {
		t.Fatalf("candidates = %d, want 3", len(cands))
	}

	var x2 *Candidate
	for i := range cands {
		if cands[i].Vendor == 0x046D && cands[i].Product == 0x40BD {
			x2 = &cands[i]
		}
	}
	if x2 == nil {
		t.Fatal("X2 wireless candidate not found")
	}
	if x2.Input != "input10" {
		t.Errorf("input = %q, want input10", x2.Input)
	}
	if x2.Event != "event11" {
		t.Errorf("event = %q, want event11", x2.Event)
	}
	if x2.Path != "/dev/input/event11" {
		t.Errorf("path = %q, want /dev/input/event11", x2.Path)
	}
	if x2.Bus != 0x0003 {
		t.Errorf("bus = %04x, want 0003", x2.Bus)
	}
	if x2.Name != "Logitech X2 SUPERSTRIKE" {
		t.Errorf("name = %q", x2.Name)
	}
	want := `event11 (046d:40bd "Logitech X2 SUPERSTRIKE")`
	if got := x2.Describe(); got != want {
		t.Errorf("Describe() = %q, want %q", got, want)
	}
}

func TestDiscoverDefaultDevRoot(t *testing.T) {
	root := t.TempDir()
	mkNode(t, root, "input5", "0003", "046d", "c0a8", "event5") // wired identity

	cands, err := Discover(root, "")
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("candidates = %d, want 1", len(cands))
	}
	if cands[0].Path != "/dev/input/event5" {
		t.Errorf("path = %q, want /dev/input/event5", cands[0].Path)
	}
}

func TestDiscoverSkipsUnusableNodes(t *testing.T) {
	root := t.TempDir()
	mkNode(t, root, "input10", "0003", "046d", "40bd", "event11")           // the only good node
	mkNode(t, root, "input11::capslock", "0003", "046d", "40bd", "event12") // virtual sub-device
	mkNode(t, root, "input12", "0003", "zzzz", "40bd", "event13")           // malformed vendor
	mkNode(t, root, "input13", "0003", "046d", "99999", "event14")          // product out of range
	mkNode(t, root, "input14", "0003", "046d", "", "event15")               // missing product file
	mkNode(t, root, "input15", "0003", "046d", "40bd", "")                  // no event node
	if err := os.MkdirAll(filepath.Join(root, "input16"), 0o755); err != nil {
		t.Fatal(err)
	} // no id directory at all

	cands, err := Discover(root, "/dev/input")
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("candidates = %d, want 1 (only the well-formed node)", len(cands))
	}
	if cands[0].Input != "input10" || cands[0].Event != "event11" {
		t.Errorf("candidate = %+v, want input10/event11", cands[0])
	}
}

func TestSelectX2PicksSupportedIdentities(t *testing.T) {
	wireless := Candidate{Event: "event11", Vendor: 0x046D, Product: 0x40BD}
	wired := Candidate{Event: "event5", Vendor: 0x046D, Product: 0xC0A8}

	c, err := SelectX2([]Candidate{wireless})
	if err != nil || c.Event != "event11" {
		t.Errorf("wireless: c = %+v, err = %v", c, err)
	}
	c, err = SelectX2([]Candidate{wired})
	if err != nil || c.Event != "event5" {
		t.Errorf("wired: c = %+v, err = %v", c, err)
	}
}

func TestSelectX2RejectsReceiverAndUnrelated(t *testing.T) {
	cands := []Candidate{
		{Event: "event10", Vendor: 0x046D, Product: 0xC54D}, // LIGHTSPEED receiver
		{Event: "event9", Vendor: 0x3710, Product: 0x5406},  // unrelated mouse
	}
	_, err := SelectX2(cands)
	if err == nil {
		t.Fatal("SelectX2 accepted receiver/unrelated devices")
	}
	if !strings.Contains(err.Error(), "no PRO X2 SUPERSTRIKE") {
		t.Errorf("err = %v, want the not-found message", err)
	}
}

func TestSelectX2Ambiguous(t *testing.T) {
	cands := []Candidate{
		{Event: "event11", Vendor: 0x046D, Product: 0x40BD},
		{Event: "event12", Vendor: 0x046D, Product: 0x40BD},
	}
	_, err := SelectX2(cands)
	if err == nil {
		t.Fatal("SelectX2 accepted an ambiguous set")
	}
	msg := err.Error()
	if !strings.Contains(msg, "ambiguous") ||
		!strings.Contains(msg, "event11") ||
		!strings.Contains(msg, "event12") {
		t.Errorf("err = %v, want an ambiguity message naming both nodes", err)
	}
}

func TestSelectX2NoneScanned(t *testing.T) {
	_, err := SelectX2(nil)
	if err == nil || !strings.Contains(err.Error(), "scanned 0") {
		t.Errorf("err = %v, want the scanned-0 message", err)
	}
}

// TestDiscoverSelectWithUnrelatedMice is the end-to-end selection case from
// the requirements: a desk full of unrelated devices (including the LIGHTSPEED
// receiver, which must never qualify) and exactly one SUPERSTRIKE node.
func TestDiscoverSelectWithUnrelatedMice(t *testing.T) {
	root := t.TempDir()
	mkNode(t, root, "input10", "0003", "3710", "5406", "event9")  // Pulsar
	mkNode(t, root, "input11", "0003", "3151", "5030", "event10") // MonsGeek
	mkNode(t, root, "input12", "0003", "046d", "c54d", "event11") // receiver — never qualifies
	mkNode(t, root, "input13", "0003", "3142", "0c33", "event12") // fifine
	mkNode(t, root, "input25", "0003", "046d", "40bd", "event20") // the X2

	cands, err := Discover(root, "/dev/input")
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	c, err := SelectX2(cands)
	if err != nil {
		t.Fatalf("SelectX2: %v", err)
	}
	if c.Event != "event20" || c.Input != "input25" {
		t.Errorf("selected %+v, want input25/event20", c)
	}
}
