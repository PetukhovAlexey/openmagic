//go:build windows

package main

import "testing"

func TestMaskIDs(t *testing.T) {
	for in, want := range map[string]string{
		"Mouse 001122334455: Apple descriptor":                                                               "Mouse XXXXXXXX4455: Apple descriptor",
		"Settings of 00:11:22:33:44:55: {}":                                                                  "Settings of XX:XX:XX:XX:44:55: {}",
		`  * TP-Link  USB\VID_2357&PID_0604\0011223344AA  [WinUSB]`:                                          `  * TP-Link  USB\VID_2357&PID_0604\XXXXXXXX44AA  [WinUSB]`,
		`USB\VID_0A12&PID_0001\5&2B8A16E1&0&3`:                                                               `USB\VID_0A12&PID_0001\X&XXXXXXXX&0&3`,
		`BTHENUM\{00001124-0000-1000-8000-00805f9b34fb}_VID&0001004c_PID&0269\7&1f&0&001122334455_C00000000`: `BTHENUM\{00001124-0000-1000-8000-00805f9b34fb}_VID&0001004c_PID&0269\7&1f&0&XXXXXXXX4455_C00000000`,
		"aa-bb-cc-dd-ee-ff and 112233445566,a1b2c3d4e5f6":                                                    "XX-XX-XX-XX-ee-ff and XXXXXXXX5566,XXXXXXXXe5f6",
		"build 26100, HCI 12":                                                                                "build 26100, HCI 12",
		`C:\ProgramData\openmagic\sdp-001122334455-0001.bin`:                                                 `C:\ProgramData\openmagic\sdp-XXXXXXXX4455-0001.bin`,
		"{6c7a1d2e-0b1c-4d2e-9f3a-00805f9b34fb} 0123456789abcdef0 abcd-112233445566":                         "{6c7a1d2e-0b1c-4d2e-9f3a-00805f9b34fb} 0123456789abcdef0 abcd-112233445566",
	} {
		if got := maskIDs(in); got != want {
			t.Errorf("%q:\n got %q\nwant %q", in, got, want)
		}
	}
}
