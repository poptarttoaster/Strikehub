// Package hits implements the HITS code format used by Logitech G HUB for the
// PRO X2 SUPERSTRIKE. A HITS code is base64 of 16 ASCII digits; those digits
// form eight two-digit decimal bytes:
//
//	b0  always 00
//	b1  actuation point, left button   (1..10 on device; G HUB pages show 1..6)
//	b2  actuation point, right button
//	b3  rapid trigger, left button     (1..5)
//	b4  rapid trigger, right button    (see quirk below when disabled)
//	b5  flag byte: 0x11 normally, 0x10 when right rapid trigger is disabled
//	b6  click haptics, left button     (0 = Off, 1..6)
//	b7  click haptics, right button
//
// Quirks observed in the official Logitech HITS code page (verified against
// all 12 published codes):
//
//   - When "Rapid Trigger R" is Disabled, G HUB writes the *actuation R*
//     value into b4 instead of the rapid-trigger value (INS: actR=5 → b4=05;
//     KSCERATO: actR=2 → b4=02). The flag byte is then 0x10 (INS) — but one
//     code (KSCERATO) still carries 0x11, so the decoder also treats
//     b4==actR && b4!=rtL as "disabled".
//   - Doki's code ends in b7=55 where 05 was intended (page typo); the
//     decoder sanitises two-digit values >6 by taking their tens digit.
//   - Lucid's code encodes actR=01 although the page table shows 5, and
//     Coach Joe's code carries b6=04 although the table shows haptics L=3:
//     the code bytes are authoritative, the table prose is not.
//
// The encoder reproduces the canonical G HUB layout (flag 0x10 + b4=actR
// when RT-R is disabled) so codes stay interchangeable with G HUB.
//
// The record layout, level-to-byte mappings, and value ranges were
// cross-checked against public G HUB captures documented by kazehana99k's
// superstrike-hits; see the README credits.
package hits

import (
	"encoding/base64"
	"fmt"
	"strings"
)

// Flag-byte values as they appear in the decimal digit pairs of the code:
// the published codes carry the pair "11" (normal) or "10" (RT-R disabled).
// Note these are decimal pair values (11, 10), not hex 0x11/0x10.
const (
	flagNormal      = 11
	flagRTRDisabled = 10
)

// Limits accepted by the device firmware (feature 0x1B0C caps) and by the
// G HUB UI.
const (
	MinActuation = 1
	MaxActuation = 10 // device caps: max raw 0x28 = level 10
	MinRapid     = 1
	MaxRapid     = 5
	MinHaptics   = 0 // 0 = Off
	MaxHaptics   = 6
)

// Settings is the logical state encoded by one HITS code.
type Settings struct {
	ActuationL int
	ActuationR int
	RapidL     int
	RapidR     int // ignored when RapidROff
	RapidROff  bool
	HapticsL   int // 0 = Off
	HapticsR   int // 0 = Off
}

// Decode parses a HITS code. It accepts the base64 form (with or without
// trailing '=' padding, with or without whitespace) and also the raw 16-digit
// form for convenience.
func Decode(code string) (Settings, error) {
	code = strings.TrimSpace(code)
	code = strings.ReplaceAll(code, " ", "")
	code = strings.ReplaceAll(code, "\t", "")

	// A HITS payload is always 16 bytes, so its base64 form is always 24
	// characters (with or without "==" padding). The bare 16-digit form is
	// accepted too; length therefore disambiguates the two representations.
	digits := code
	if len(code) != 16 {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimRight(code, "=") + pad(code))
		if err != nil {
			raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(code, "="))
			if err != nil {
				return Settings{}, fmt.Errorf("hits: invalid base64: %w", err)
			}
		}
		digits = string(raw)
	}
	if len(digits) != 16 {
		return Settings{}, fmt.Errorf("hits: expected 16 digits, got %d chars", len(digits))
	}
	for i := 0; i < 16; i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return Settings{}, fmt.Errorf("hits: non-digit %q at position %d", digits[i], i)
		}
	}
	pair := func(i int) int { return int(digits[i*2]-'0')*10 + int(digits[i*2+1]-'0') }

	b0, b1, b2, b3, b4, b5, b6, b7 := pair(0), pair(1), pair(2), pair(3), pair(4), pair(5), pair(6), pair(7)
	if b0 != 0 {
		return Settings{}, fmt.Errorf("hits: unexpected leading byte %02d (want 00)", b0)
	}

	s := Settings{
		ActuationL: sanitizeLevel(b1, MinActuation, MaxActuation),
		ActuationR: sanitizeLevel(b2, MinActuation, MaxActuation),
		RapidL:     sanitizeLevel(b3, MinRapid, MaxRapid),
	}
	// Right rapid trigger disabled? G HUB quirk: flag 0x10 marks it, but one
	// published code keeps 0x11 and instead writes actR into b4. Detect both:
	// disabled iff flag==0x10, or b4 equals actR while differing from rtL
	// (a genuine enabled rtR equal to actR would also equal rtL in the
	// ambiguous case, which we accept as enabled).
	s.RapidROff = b5 == flagRTRDisabled || (b4 == b2 && b4 != b3)
	if !s.RapidROff {
		s.RapidR = sanitizeLevel(b4, MinRapid, MaxRapid)
	} else {
		s.RapidR = 0
	}
	s.HapticsL = sanitizeHaptics(b6)
	s.HapticsR = sanitizeHaptics(b7)
	return s, nil
}

// Encode renders settings as a canonical HITS code (base64 form).
func Encode(s Settings) (string, error) {
	if err := s.Validate(); err != nil {
		return "", err
	}
	b := [8]int{0, s.ActuationL, s.ActuationR, s.RapidL, 0, flagNormal, s.HapticsL, s.HapticsR}
	if s.RapidROff {
		b[4] = s.ActuationR // G HUB quirk: disabled RT-R slot carries actR
		b[5] = flagRTRDisabled
	} else {
		b[4] = s.RapidR
	}
	var sb strings.Builder
	for _, v := range b {
		sb.WriteString(fmt.Sprintf("%02d", v))
	}
	return base64.StdEncoding.EncodeToString([]byte(sb.String())), nil
}

// Validate checks the logical ranges of the settings.
func (s Settings) Validate() error {
	if s.ActuationL < MinActuation || s.ActuationL > MaxActuation {
		return fmt.Errorf("hits: actuation L %d out of range %d..%d", s.ActuationL, MinActuation, MaxActuation)
	}
	if s.ActuationR < MinActuation || s.ActuationR > MaxActuation {
		return fmt.Errorf("hits: actuation R %d out of range %d..%d", s.ActuationR, MinActuation, MaxActuation)
	}
	if s.RapidL < MinRapid || s.RapidL > MaxRapid {
		return fmt.Errorf("hits: rapid trigger L %d out of range %d..%d", s.RapidL, MinRapid, MaxRapid)
	}
	if !s.RapidROff && (s.RapidR < MinRapid || s.RapidR > MaxRapid) {
		return fmt.Errorf("hits: rapid trigger R %d out of range %d..%d", s.RapidR, MinRapid, MaxRapid)
	}
	if s.HapticsL < MinHaptics || s.HapticsL > MaxHaptics {
		return fmt.Errorf("hits: haptics L %d out of range %d..%d (0=Off)", s.HapticsL, MinHaptics, MaxHaptics)
	}
	if s.HapticsR < MinHaptics || s.HapticsR > MaxHaptics {
		return fmt.Errorf("hits: haptics R %d out of range %d..%d (0=Off)", s.HapticsR, MinHaptics, MaxHaptics)
	}
	return nil
}

// sanitizeLevel clamps a decoded level into [lo,hi], mapping obviously broken
// two-digit values (e.g. the Doki "55" typo) to their tens digit.
func sanitizeLevel(v, lo, hi int) int {
	if v >= lo && v <= hi {
		return v
	}
	if t := v / 10; t >= lo && t <= hi {
		return t
	}
	if v < lo {
		return lo
	}
	return hi
}

// sanitizeHaptics handles the haptics scale where 0 means Off and values
// above MaxHaptics are treated like sanitizeLevel (Doki typo: 55 → 5).
func sanitizeHaptics(v int) int {
	if v == 0 {
		return 0
	}
	return sanitizeLevel(v, 1, MaxHaptics)
}

func pad(s string) string {
	switch len(s) % 4 {
	case 2:
		return "=="
	case 3:
		return "="
	}
	return ""
}
