//go:build windows

package device

import "testing"

// The EIR data of a real white Magic Mouse 2, as Windows cached it.
var whiteEIR = []byte{0x02, 0x0a, 0x06, 0x09, 0x10, 0x01, 0x00, 0x4c, 0x00, 0x69, 0x02, 0x92, 0x01,
	0x05, 0xff, 0x4c, 0x00, 0x03, 0x00, 0x0c, 0x09, 0x4d, 0x61, 0x67, 0x69, 0x63, 0x20, 0x4d, 0x6f,
	0x75, 0x73, 0x65, 0x00, 0x00, 0x00, 0x00}

func TestEIR(t *testing.T) {
	if c, id := ColorFromEIR(whiteEIR, 0x0269); c != White || id != 0 {
		t.Fatalf("white mouse: %v %#x", c, id)
	}
	black := append([]byte(nil), whiteEIR...)
	black[18] = 0x22
	if c, id := ColorFromEIR(black, 0x0269); c != Black || id != 0x22 {
		t.Fatalf("black mouse: %v %#x", c, id)
	}
	if c, id := ColorFromEIR(nil, 0x0269); c != White || id != -1 {
		t.Fatalf("no data: %v %#x", c, id)
	}
	if v := firmwareFromEIR(whiteEIR); v != 0x0192 {
		t.Fatalf("firmware %#x", v)
	}
	if s := (Info{Firmware: 0x0192}).FirmwareString(); s != "0192" {
		t.Fatalf("firmware string %q", s)
	}
}
