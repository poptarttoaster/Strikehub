package hits

import (
	"encoding/base64"
	"strings"
	"testing"
)

// official codes and their published table values from
// https://www-gaming.logitech.com/en-sg/discover/learn/superstrike-hits-codes
// Columns: Actuation-L, Actuation-R, RapidTrigger-L, RapidTrigger-R,
// ClickHaptic-L, ClickHaptics-R. "Disabled"/"Off" map to RapidROff / 0.
//
// canonDigits is what a canonical re-encode produces. It differs from the
// published code where Logitech's own page carries a quirk or typo:
//   - KSCERATO: published flag byte is 0x11 although RT-R is disabled;
//     canonical uses 0x10.
//   - Doki: published b7=55 (typo for 05); canonical uses 05.
//   - Coach Joe: published b6=04 although the table shows haptics L=3; the
//     code is authoritative, so the decoded value is 4 and canonical keeps it.
//   - Lucid: published code encodes actR=01 although the table shows 5; the
//     code is authoritative, so the decoded value is 1.
var official = []struct {
	name        string
	code        string
	want        Settings
	canonDigits string
}{
	{"INS-CS2", "MDAwNDA1MDMwNTEwMDQwMw==",
		Settings{4, 5, 3, 0, true, 4, 3}, "0004050305100403"},
	{"CoachJoe-Valorant", "MDAwMjAyMDIwMjExMDQwMw==",
		Settings{2, 2, 2, 2, false, 4, 3}, "0002020202110403"},
	{"KSCERATO-CS2", "MDAwMjAyMDMwMjExMDMwMw==",
		Settings{2, 2, 3, 0, true, 3, 3}, "0002020302100303"},
	{"Siwoo-LoL", "MDAwMjAyMDEwMTExMDMwMw==",
		Settings{2, 2, 1, 1, false, 3, 3}, "0002020101110303"},
	{"Lucid-LoL", "MDAwNTAxMDEwMTExMDMwMw==",
		// Page table shows actR=5 but the code encodes 01 — another Logitech
		// inconsistency (cf. Coach Joe b6, Doki b7). The code is authoritative.
		Settings{5, 1, 1, 1, false, 3, 3}, "0005010101110303"},
	{"ShowMaker-LoL", "MDAwMjAyMDEwMTExMDIwMg==",
		Settings{2, 2, 1, 1, false, 2, 2}, "0002020101110202"},
	{"Smash-LoL", "MDAwMjAyMDIwMjExMDEwMQ==",
		Settings{2, 2, 2, 2, false, 1, 1}, "0002020202110101"},
	{"Career-LoL", "MDAwMjAyMDIwMjExMDQwNA==",
		Settings{2, 2, 2, 2, false, 4, 4}, "0002020202110404"},
	{"McFaliN-Valorant", "MDAwNDA1MDIwMjExMDMwNQ==",
		Settings{4, 5, 2, 2, false, 3, 5}, "0004050202110305"},
	{"Yetujey-Valorant", "MDAwNDA0MDMwMzExMDIwMg==",
		Settings{4, 4, 3, 3, false, 2, 2}, "0004040303110202"},
	{"Blaz-R6", "MDAwNjA2MDMwMzExMDAwMA==",
		Settings{6, 6, 3, 3, false, 0, 0}, "0006060303110000"},
	{"Doki-R6", "MDAwNjA2MDEwMTExMDU1NQ==",
		Settings{6, 6, 1, 1, false, 5, 5}, "0006060101110505"},
}

func TestDecodeOfficial(t *testing.T) {
	for _, tc := range official {
		got, err := Decode(tc.code)
		if err != nil {
			t.Errorf("%s: decode %q: %v", tc.name, tc.code, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: decode %q = %+v, want %+v", tc.name, tc.code, got, tc.want)
		}
	}
}

func TestEncodeCanonical(t *testing.T) {
	for _, tc := range official {
		s, err := Decode(tc.code)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got, err := Encode(s)
		if err != nil {
			t.Errorf("%s: encode: %v", tc.name, err)
			continue
		}
		if digits := decodeToDigits(t, got); digits != tc.canonDigits {
			t.Errorf("%s: canonical digits = %q, want %q", tc.name, digits, tc.canonDigits)
		}
		// Re-decoding the canonical code must round-trip to the same settings.
		again, err := Decode(got)
		if err != nil || again != s {
			t.Errorf("%s: roundtrip mismatch: %+v vs %+v (err %v)", tc.name, again, s, err)
		}
	}
}

// TestBase64Form pins the base64 encoding of a known code so the digit-level
// tests above cannot drift away from the published format.
func TestBase64Form(t *testing.T) {
	s := Settings{4, 5, 3, 0, true, 4, 3}
	got, err := Encode(s)
	if err != nil {
		t.Fatal(err)
	}
	if got != "MDAwNDA1MDMwNTEwMDQwMw==" {
		t.Errorf("base64 form = %q, want %q", got, "MDAwNDA1MDMwNTEwMDQwMw==")
	}
}

func decodeToDigits(t *testing.T, code string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(strings.TrimRight(code, "="))
	if err != nil {
		// try unpadded form
		raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(code, "="))
		if err != nil {
			t.Fatalf("b64 %q: %v", code, err)
		}
	}
	return string(raw)
}

func TestDecodeRawDigits(t *testing.T) {
	s, err := Decode("0004050305100403")
	if err != nil {
		t.Fatal(err)
	}
	want := Settings{4, 5, 3, 0, true, 4, 3}
	if s != want {
		t.Errorf("raw digits = %+v, want %+v", s, want)
	}
}

func TestDecodeErrors(t *testing.T) {
	type tc struct {
		in  string
		bad bool
	}
	cases := []tc{
		{"", true},
		{"MDAwNDA1MDMwNTEwMDQw", true}, // truncated base64
		{"000405030510040x", true},     // non-digit
		{"0104050305100403", true},     // wrong leading byte
		{"MDAwNDA1MDMwNTEwMDQwMw==", false},
		{"  MDAwNDA1MDMwNTEwMDQwMw==  ", false}, // whitespace trimmed
	}
	for i, c := range cases {
		_, err := Decode(c.in)
		if c.bad && err == nil {
			t.Errorf("case %d (%q): expected error", i, c.in)
		}
		if !c.bad && err != nil {
			t.Errorf("case %d (%q): unexpected error %v", i, c.in, err)
		}
	}
}

func TestValidate(t *testing.T) {
	good := Settings{5, 5, 2, 2, false, 3, 3}
	if err := good.Validate(); err != nil {
		t.Errorf("valid settings rejected: %v", err)
	}
	bad := []Settings{
		{0, 5, 2, 2, false, 3, 3},  // actuation below min
		{11, 5, 2, 2, false, 3, 3}, // actuation above max
		{5, 5, 6, 2, false, 3, 3},  // rapid above max
		{5, 5, 2, 2, false, 7, 3},  // haptics above max
		{5, 5, 2, 2, false, -1, 3}, // haptics negative
	}
	for i, b := range bad {
		if err := b.Validate(); err == nil {
			t.Errorf("case %d (%+v): expected error", i, b)
		}
	}
}

func TestEncodeRoundTripExtremes(t *testing.T) {
	// Note: an enabled rtR that happens to equal actR (and differ from rtL)
	// is indistinguishable from G HUB's disabled-RT-R quirk encoding; such
	// cases are deliberately avoided here (see package doc).
	extremes := []Settings{
		{1, 10, 1, 5, false, 0, 6},
		{10, 1, 5, 2, false, 6, 0},
		{6, 6, 3, 0, true, 0, 0},
	}
	for _, s := range extremes {
		code, err := Encode(s)
		if err != nil {
			t.Fatalf("%+v: %v", s, err)
		}
		got, err := Decode(code)
		if err != nil {
			t.Errorf("%+v: decode %q: %v", s, code, err)
			continue
		}
		if got != s {
			t.Errorf("roundtrip %+v → %q → %+v", s, code, got)
		}
	}
}
