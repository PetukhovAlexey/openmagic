//go:build windows

package setup

import (
	"encoding/binary"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"github.com/PetukhovAlexey/openmagic/internal/winusb"
)

// Support levels of an adapter.
const (
	Tested       = "tested"       // verified with openmagic
	Likely       = "likely"       // runs from ROM firmware: should work
	Experimental = "experimental" // the vendor driver loads firmware at start-up; may not work
)

type vendorInfo struct {
	name, support, note string
}

// By USB vendor ID. Through openmagic, Windows drives the adapter with its generic
// Bluetooth driver, which does not load vendor firmware patches. Adapters that work
// from their ROM firmware (Broadcom, CSR) are fine; Intel, Realtek, MediaTek and
// Qualcomm parts usually need a patch from their vendor driver.
var vendors = map[uint16]vendorInfo{
	0x0A5C: {"Broadcom", Likely, "Works from ROM firmware with Windows' generic Bluetooth driver."},
	0x0A12: {"CSR / Qualcomm", Likely, "CSR8510-class adapters work from ROM firmware."},
	0x8087: {"Intel", Experimental, "Intel adapters load firmware through Intel's driver; the generic path may fail. openmagic checks and reverts automatically."},
	0x0BDA: {"Realtek", Experimental, "Realtek adapters usually need a firmware patch from Realtek's driver; basic features may still work from ROM. Checked and reverted automatically if not."},
	0x2357: {"TP-Link (Realtek)", Experimental, "Usually a Realtek chip: see Realtek."},
	0x0E8D: {"MediaTek", Experimental, "MediaTek adapters load firmware through MediaTek's driver; the generic path may fail."},
	0x0CF3: {"Qualcomm Atheros", Experimental, "May need firmware from the vendor driver."},
	0x13D3: {"IMC Networks", Experimental, "Laptop module of varying make (often Realtek/MediaTek)."},
	0x0489: {"Foxconn", Experimental, "Laptop module of varying make (often MediaTek/Qualcomm)."},
	0x04CA: {"Lite-On", Experimental, "Laptop module of varying make."},
}

// tested adapters: VID<<16 | PID.
var tested = map[uint32]bool{0x0A5C218C: true}

// Support classifies an adapter by its instance ID.
func Support(instance string) (vendor, support, note string) {
	vid, pid, ok := winusb.VIDPID(instance)
	if !ok {
		return "unknown", Experimental, "Not a USB adapter."
	}
	v, known := vendors[vid]
	if !known {
		v = vendorInfo{fmt.Sprintf("vendor %04X", vid), Experimental, "Unknown adapter: openmagic checks it and reverts automatically if it does not come up."}
	}
	if tested[uint32(vid)<<16|uint32(pid)] {
		return v.name, Tested, "Tested with openmagic."
	}
	return v.name, v.support, v.note
}

// HCIInfo is what the adapter reports about itself.
type HCIInfo struct {
	HCIVersion, LMPVersion uint8
	Manufacturer           uint16
}

// Probe checks that the adapter (bound to WinUSB, not in use) answers basic HCI
// commands on its own — i.e. without a vendor driver having loaded firmware.
func Probe(instance string) (HCIInfo, error) {
	var info HCIInfo
	dev, err := winusb.Open(instance)
	if err != nil {
		return info, err
	}
	defer dev.Close()
	dev.SetTimeout(0x81, 2000)
	cmd := func(op uint16, params ...byte) ([]byte, error) {
		p := append([]byte{byte(op), byte(op >> 8), byte(len(params))}, params...)
		if _, err := dev.Control([8]byte{0x20, 0, 0, 0, 0, 0, byte(len(p)), 0}, p); err != nil {
			return nil, fmt.Errorf("HCI command %04x: %w", op, err)
		}
		buf := make([]byte, 260)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			n, err := dev.Read(0x81, buf)
			if err != nil {
				return nil, fmt.Errorf("HCI command %04x: no answer: %w", op, err)
			}
			// Command Complete for our opcode.
			if n >= 6 && buf[0] == 0x0E && binary.LittleEndian.Uint16(buf[3:]) == op {
				if buf[5] != 0 {
					return nil, fmt.Errorf("HCI command %04x failed: status %#x", op, buf[5])
				}
				return append([]byte(nil), buf[6:n]...), nil
			}
		}
		return nil, fmt.Errorf("HCI command %04x: no answer", op)
	}
	if _, err := cmd(0x0C03); err != nil { // HCI_Reset
		return info, err
	}
	r, err := cmd(0x1001) // HCI_Read_Local_Version_Information
	if err != nil {
		return info, err
	}
	if len(r) >= 7 {
		info.HCIVersion, info.LMPVersion = r[0], r[3]
		info.Manufacturer = binary.LittleEndian.Uint16(r[4:])
	}
	return info, nil
}

// VirtualAdapterUp reports whether Windows runs the virtual adapter usbip-win2
// created (present, started, no problem code).
func VirtualAdapterUp() bool {
	set, err := windows.SetupDiGetClassDevsEx(&classBluetooth, "USB", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return false
	}
	defer set.Close()
	for i := 0; ; i++ {
		data, err := set.EnumDeviceInfo(i)
		if err != nil {
			return false
		}
		if !isVirtual(set, data) {
			continue
		}
		var status, problem uint32
		if windows.CM_Get_DevNode_Status(&status, &problem, data.DevInst, 0) == nil &&
			problem == 0 && status&0x8 != 0 { // DN_STARTED
			return true
		}
	}
}

// Name returns a readable name for an adapter instance.
func Name(instance string) string {
	list, _ := Adapters()
	for _, a := range list {
		if strings.EqualFold(a.Instance, instance) {
			return a.Name
		}
	}
	return instance
}
