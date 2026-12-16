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

// relX2Bitmap is the live-verified capabilities/rel value of the X2's mouse
// node (REL_X, REL_Y, REL_HWHEEL, REL_WHEEL, and the hi-res wheel bits).
const relX2Bitmap = "1943"

// mkNode creates one fake sysfs input node: root/<name>/id/{bustype,vendor,
// product}, a capabilities/rel motion bitmap, and an optional eventNN child
// directory. Empty identity fields are simply not written (missing-file
// cases). The REL bitmap defaults to relX2Bitmap; use mkNodeRel to vary it.
func mkNode(t *testing.T, root, name, bus, vid, pid, event string) string {
	t.Helper()
	return mkNodeRel(t, root, name, bus, vid, pid, event, relX2Bitmap)
}

// mkNodeRel is mkNode with an explicit capabilities/rel value: "" writes no
// capabilities directory at all (the node then has to fall back to EVIOCGBIT,
// which fails closed when the event node cannot be opened).
func mkNodeRel(t *testing.T, root, name, bus, vid, pid, event, rel string) string {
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
	if rel != "" {
		if err := os.MkdirAll(filepath.Join(dir, "capabilities"), 0o755); err != nil {
			t.Fatalf("mkdir %s/capabilities: %v", dir, err)
		}
		writeFile(t, filepath.Join(dir, "capabilities", "rel"), rel)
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

// TestDiscoverRequiresMotionCapability is the regression test for the review
// finding: a VID/PID match alone must not qualify a node. One USB device can
// present several input nodes under the same identity — the live desk shows
// this even for unrelated hardware (a keyboard exposing a "Mouse" child with
// REL bits and a "Consumer Control" child without) — and only nodes whose REL
// bitmap carries REL_X or REL_Y may become candidates.
func TestDiscoverRequiresMotionCapability(t *testing.T) {
	root := t.TempDir()
	dev := t.TempDir()                                                       // empty: the EVIOCGBIT fallback must fail closed here
	mkNode(t, root, "input10", "0003", "046d", "40bd", "event11")            // X2 mouse node
	mkNodeRel(t, root, "input11", "0003", "046d", "40bd", "event12", "0")    // same identity, no motion
	mkNodeRel(t, root, "input12", "0003", "046d", "40bd", "event13", "4")    // REL_Z only, no X/Y
	mkNodeRel(t, root, "input13", "0003", "046d", "40bd", "event14", "1040") // live consumer-control value
	mkNode(t, root, "input14", "0003", "3710", "5406", "event15")            // unrelated mouse

	cands, err := Discover(root, dev)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("candidates = %d, want 2 (only the motion-capable nodes)", len(cands))
	}
	for _, c := range cands {
		if c.Input == "input11" || c.Input == "input12" || c.Input == "input13" {
			t.Errorf("node %s has no REL_X/REL_Y but qualified", c.Input)
		}
	}

	// With the motion filter, the same-identity pair is no longer ambiguous:
	// SelectX2 sees exactly one SUPERSTRIKE node and picks the mouse.
	c, err := SelectX2(cands)
	if err != nil {
		t.Fatalf("SelectX2: %v", err)
	}
	if c.Input != "input10" || c.Event != "event11" {
		t.Errorf("selected %+v, want input10/event11", c)
	}
}

// TestDiscoverNoRelFileFailsClosed covers the fallback path's failure mode: a
// node without a capabilities/rel file falls back to EVIOCGBIT on its event
// node, and when that node cannot be opened the node is invisible rather than
// qualified by guesswork.
func TestDiscoverNoRelFileFailsClosed(t *testing.T) {
	root := t.TempDir()
	dev := t.TempDir() // empty: no eventNN exists here, so the fallback open fails
	mkNodeRel(t, root, "input10", "0003", "046d", "40bd", "event11", "")

	cands, err := Discover(root, dev)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(cands) != 0 {
		t.Fatalf("candidates = %d, want 0 (capability undeterminable → invisible)", len(cands))
	}
}

// TestParseRelBitmap checks the sysfs bitmap decoder against the kernel's
// printed format (input_print_bitmap: hex words, highest first, "0" when the
// bitmap is empty) and the REL_MAX single-word invariant.
func TestParseRelBitmap(t *testing.T) {
	cases := []struct {
		data string
		want bool
	}{
		{"1943\n", true},            // the live X2 mouse node
		{"0\n", false},              // no relative axes at all
		{"1", true},                 // REL_X only
		{"2", true},                 // REL_Y only
		{"4", false},                // REL_Z only: not pointer motion
		{"1040\n", false},           // live consumer-control node value
		{"  1943  \n", true},        // whitespace tolerance
		{"ffffffffffffffe\n", true}, // key-style low word: bits 0..63 minus bit 0
	}
	for _, tc := range cases {
		got, err := parseRelBitmap([]byte(tc.data))
		if err != nil {
			t.Errorf("parseRelBitmap(%q): %v", tc.data, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseRelBitmap(%q) = %v, want %v", tc.data, got, tc.want)
		}
	}

	for _, bad := range []string{"", "  \n", "zzzz", "194340bd194340bd194340bd194340bd194340bd1"} {
		if _, err := parseRelBitmap([]byte(bad)); err == nil {
			t.Errorf("parseRelBitmap(%q): want an error, got nil", bad)
		}
	}
}

// TestEvioCgbitRelNumber pins the EVIOCGBIT request number: the _IOC encoding
// is architecture-independent, so the constant must be exactly
// _IOC(_IOC_READ, 'E', 0x20+EV_REL, 8) = 0x80084522 on every platform.
func TestEvioCgbitRelNumber(t *testing.T) {
	const want = uint64(0x80084522)
	if uint64(eviocgbitRel) != want {
		t.Errorf("eviocgbitRel = %#x, want %#x", uint64(eviocgbitRel), want)
	}
}
