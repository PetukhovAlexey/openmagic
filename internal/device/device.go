//go:build windows

// Package device reads what Windows knows about a paired Magic Mouse: model, colour,
// firmware, Bluetooth version, when it was paired and last connected. Everything comes
// from Windows' Bluetooth cache (readable by normal users); nothing is asked of the mouse.
package device

import (
	"fmt"
	"strings"
	"time"

	"golang.org/x/sys/windows/registry"
)

// Colour of the mouse's shell, as far as it can be told (see ColorFromEIR).
type Colour string

const (
	White Colour = "white"
	Black Colour = "black"
)

type Info struct {
	Addr     string // "00:11:22:33:44:55"
	Name     string // as the mouse names itself ("Magic Mouse")
	Model    string // "Magic Mouse 2", "Magic Mouse (USB-C)"
	Port     string // charging port: "Lightning", "USB-C"
	PID      uint16
	Firmware uint16 // Device ID version, e.g. 0x0192
	Colour   Colour
	ColourID int    // Apple's colour code, -1 if unknown
	BT       string // Bluetooth version of the mouse's radio, e.g. "3.0"

	LastConnected time.Time // zero if unknown
}

// FirmwareString: the Device ID version as is ("0192"); how Apple maps it to its own
// firmware numbering is not known, so it is not reinterpreted.
func (i Info) FirmwareString() string {
	if i.Firmware == 0 {
		return ""
	}
	return fmt.Sprintf("%04X", i.Firmware)
}

var models = map[uint16][2]string{
	0x0269: {"Magic Mouse 2", "Lightning"},
	0x0323: {"Magic Mouse (USB-C)", "USB-C"},
}

// LMP version → Bluetooth core version.
var btVersions = map[uint32]string{3: "2.0", 4: "2.1", 5: "3.0", 6: "4.0", 7: "4.1", 8: "4.2", 9: "5.0", 10: "5.1", 11: "5.2", 12: "5.3", 13: "5.4"}

const devicesKey = `SYSTEM\CurrentControlSet\Services\BTHPORT\Parameters\Devices\`

// Read returns what Windows' Bluetooth cache holds for the mouse at addr (any common
// spelling). Fields Windows doesn't have stay empty.
func Read(addr string) (Info, error) {
	hex := strings.ToLower(strings.NewReplacer(":", "", "-", "").Replace(addr))
	info := Info{ColourID: -1, Colour: White}
	if len(hex) == 12 {
		info.Addr = strings.ToUpper(hex[0:2] + ":" + hex[2:4] + ":" + hex[4:6] + ":" + hex[6:8] + ":" + hex[8:10] + ":" + hex[10:12])
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, devicesKey+hex, registry.QUERY_VALUE)
	if err != nil {
		return info, err
	}
	defer k.Close()
	if b, _, err := k.GetBinaryValue("Name"); err == nil {
		info.Name = strings.TrimRight(string(b), "\x00")
	}
	if v, _, err := k.GetIntegerValue("PID"); err == nil {
		info.PID = uint16(v)
	}
	if v, _, err := k.GetIntegerValue("Version"); err == nil {
		info.Firmware = uint16(v)
	}
	if m, ok := models[info.PID]; ok {
		info.Model, info.Port = m[0], m[1]
	}
	if v, _, err := k.GetIntegerValue("LmpVersion"); err == nil {
		info.BT = btVersions[uint32(v)]
	}
	if v, _, err := k.GetIntegerValue("LastConnected"); err == nil && v > 0 {
		info.LastConnected = filetime(v)
	}
	if eir, _, err := k.GetBinaryValue("EirData"); err == nil {
		info.Colour, info.ColourID = ColorFromEIR(eir, info.PID)
		if info.Firmware == 0 {
			info.Firmware = firmwareFromEIR(eir)
		}
	}
	return info, nil
}

func filetime(v uint64) time.Time {
	// 100-ns intervals since 1601-01-01.
	const epochDiff = 116444736000000000
	if v < epochDiff {
		return time.Time{}
	}
	return time.Unix(0, int64(v-epochDiff)*100)
}

// eirFields walks the EIR AD structures: length, type, data.
func eirFields(eir []byte, fn func(typ byte, data []byte)) {
	for i := 0; i < len(eir); {
		n := int(eir[i])
		if n == 0 || i+1+n > len(eir) {
			return
		}
		fn(eir[i+1], eir[i+2:i+1+n])
		i += 1 + n
	}
}

// ColorFromEIR reads Apple's colour code from the mouse's EIR data.
//
// HYPOTHESIS, verified only on one white Magic Mouse 2: Apple accessories put
// manufacturer-specific data (type 0xFF, company 0x004C) in their EIR; on the white
// mouse it is 4C 00 03 00, and the last byte is taken to be the colour code macOS shows
// as "ColorID". On macOS a black Magic Mouse reports ColorID 34 (0x22), and for the
// USB-C model 0x05 and 0x09 also map to the black picture
// (https://lunille.com/blog/magic-mouse-colour). Anything else is shown as white.
func ColorFromEIR(eir []byte, pid uint16) (Colour, int) {
	id := -1
	eirFields(eir, func(typ byte, data []byte) {
		if typ == 0xFF && len(data) >= 4 && data[0] == 0x4C && data[1] == 0x00 && data[2] == 0x03 {
			id = int(data[3])
		}
	})
	switch id {
	case 0x22, 0x05, 0x09:
		return Black, id
	}
	return White, id
}

// firmwareFromEIR: the Device ID record in EIR (type 0x10): source, VID, PID, version.
func firmwareFromEIR(eir []byte) uint16 {
	var v uint16
	eirFields(eir, func(typ byte, data []byte) {
		if typ == 0x10 && len(data) >= 8 {
			v = uint16(data[6]) | uint16(data[7])<<8
		}
	})
	return v
}
