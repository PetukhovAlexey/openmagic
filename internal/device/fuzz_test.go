package device

import "testing"

// FuzzEIR: the EIR data is whatever the mouse advertised.
func FuzzEIR(f *testing.F) {
	f.Add(whiteEIR)
	f.Add([]byte{5, 0xFF, 0x4C, 0x00, 0x03})
	f.Add([]byte{0xFF})
	f.Fuzz(func(t *testing.T, eir []byte) {
		if c, id := ColorFromEIR(eir, 0x0269); c == Black && id < 0 {
			t.Fatalf("black without a colour code")
		}
		firmwareFromEIR(eir)
	})
}
