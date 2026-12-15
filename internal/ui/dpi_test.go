package ui

import "testing"

// TestDPIValue covers the typed-DPI entry parsing: the sensor accepts
// 100..44000 in multiples of 20 only (verified live — other values are
// rounded by the firmware), and entry text is trimmed before parsing.
func TestDPIValue(t *testing.T) {
	cases := []struct {
		in   string
		want int
		ok   bool
	}{
		{"2400", 2400, true},
		{" 1600 ", 1600, true}, // trimmed
		{"100", 100, true},
		{"44000", 44000, true},
		{"2350", 0, false},  // not a multiple of 20 — firmware would round it
		{"99", 0, false},    // below minimum
		{"44020", 0, false}, // above maximum
		{"", 0, false},      // empty
		{"abc", 0, false},   // not a number
		{"24.5", 0, false},  // not whole
	}
	for _, c := range cases {
		got, ok := dpiValue(c.in)
		if ok != c.ok || (c.ok && got != c.want) {
			t.Errorf("dpiValue(%q) = %d,%v; want %d,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}
