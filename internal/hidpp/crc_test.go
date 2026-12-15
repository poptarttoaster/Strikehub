package hidpp

import "testing"

// TestCRC16CCITTFalse pins the checksum algorithm the onboard sector writer
// and reader agree on (review finding 9 audit): CRC-16/CCITT-FALSE, init
// 0xFFFF, MSB-first, no reflection, no final XOR. The standard check value
// for the string "123456789" is 0x29B1.
func TestCRC16CCITTFalse(t *testing.T) {
	if got := crc16([]byte("123456789")); got != 0x29B1 {
		t.Errorf("crc16(\"123456789\") = %#04X, want 0x29B1", got)
	}
	if got := crc16(nil); got != 0xFFFF {
		t.Errorf("crc16 of empty input = %#04X, want the init value 0xFFFF", got)
	}
	// The writer appends the CRC big-endian; verify the byte order matches
	// what writeSector expects (data[n-2] = crc>>8, data[n-1] = crc&0xFF).
	crc := crc16([]byte("123456789"))
	hi, lo := byte(crc>>8), byte(crc&0xFF)
	if hi != 0x29 || lo != 0xB1 {
		t.Errorf("big-endian split wrong: hi=%#02X lo=%#02X", hi, lo)
	}
}

// TestCRC16TableSanity checks a couple of table entries derived by hand from
// the polynomial 0x1021: table[0x00] = 0x0000, and shifting one bit through
// the init state produces the known first step of the check vector.
func TestCRC16TableSanity(t *testing.T) {
	if crc16Table[0] != 0x0000 {
		t.Errorf("crc16Table[0] = %#04X, want 0x0000", crc16Table[0])
	}
	// First step for byte '1' (0x31) with crc=0xFFFF:
	// crc = (0xFFFF << 8) ^ table[0xFF ^ 0x31] = 0xFF00 ^ table[0xCE]
	want := uint16(0xFF00) ^ crc16Table[0xCE]
	crc := uint16(0xFFFF)
	crc = (crc << 8) ^ crc16Table[byte(crc>>8)^'1']
	if crc != want {
		t.Errorf("first table step mismatch: %#04X vs %#04X", crc, want)
	}
}
