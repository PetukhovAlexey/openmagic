package main

// Battery level of the Magic Mouse over HID: input report 0x90 (Battery System page 0x85,
// usage 0x65 AbsoluteStateOfCharge), the same way Linux hid-magicmouse.c does it.

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

type batteryState struct {
	Found    bool
	Percent  int
	Charging bool
	Full     bool
	Error    string
	Serial   string // the mouse's Bluetooth address, as Windows reports it for Bluetooth HID
}

func (s batteryState) ok() bool { return s.Found && s.Error == "" }

var (
	appleVIDs = []uint16{0x004C, 0x05AC} // Bluetooth SIG / USB
	mousePIDs = []uint16{0x0269, 0x0323} // Lightning / USB-C
)

const (
	pageBattery       = 0x85
	usageCharge       = 0x65
	usageCharging     = 0x44
	usageFull         = 0x46
	batteryReportID   = 0x90
	hidpStatusSuccess = 0x00110000
	hidpInput         = 0

	digcfPresent         = 0x02
	digcfDeviceInterface = 0x10
)

type spDeviceInterfaceData struct {
	Size     uint32
	Class    windows.GUID
	Flags    uint32
	Reserved uintptr
}

type hiddAttributes struct {
	Size      uint32
	VendorID  uint16
	ProductID uint16
	Version   uint16
}

type hidpCaps struct {
	Usage, UsagePage, InputReportByteLength, OutputReportByteLength, FeatureReportByteLength uint16
	Reserved                                                                                 [17]uint16
	NumberLinkCollectionNodes, NumberInputButtonCaps, NumberInputValueCaps, NumberInputDataIndices,
	NumberOutputButtonCaps, NumberOutputValueCaps, NumberOutputDataIndices, NumberFeatureButtonCaps,
	NumberFeatureValueCaps, NumberFeatureDataIndices uint16
}

// readBatteries returns one entry per connected Magic Mouse.
func readBatteries() (list []batteryState, errText string) {
	defer func() {
		if r := recover(); r != nil {
			list, errText = nil, tr.InternalError
		}
	}()
	if err := hid.Load(); err != nil {
		return nil, err.Error()
	}
	var g windows.GUID
	call(pHidDGetHidGuid, uintptr(unsafe.Pointer(&g)))
	set := call(pSetupDiGetClassDevsW, uintptr(unsafe.Pointer(&g)), 0, 0, digcfPresent|digcfDeviceInterface)
	if set == 0 || set == uintptr(windows.InvalidHandle) {
		return nil, ""
	}
	defer call(pSetupDiDestroyInfoList, set)

	seen := map[string]bool{}
	d := spDeviceInterfaceData{}
	d.Size = uint32(unsafe.Sizeof(d))
	for i := uintptr(0); call(pSetupDiEnumDevIfaces, set, 0, uintptr(unsafe.Pointer(&g)), i, uintptr(unsafe.Pointer(&d))) != 0; i++ {
		path := interfacePath(set, &d)
		if path == "" {
			continue
		}
		// Zero access: even collections owned by the system can be opened this way.
		h, err := openHID(path, 0)
		if err != nil {
			continue
		}
		if isMagicMouse(h) {
			serial := serialOf(h)
			var st batteryState
			// Each mouse has several collections; the battery is in one of them.
			if !seen[serial] && tryReadBattery(path, &st) {
				st.Serial = serial
				seen[serial] = true
				list = append(list, st)
			}
		}
		windows.CloseHandle(h)
	}
	return list, ""
}

func serialOf(h windows.Handle) string {
	buf := make([]uint16, 64)
	if call(pHidDGetSerialNumber, uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2)) == 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
}

func openHID(path string, access uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(p, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_EXISTING, 0, 0)
}

func interfacePath(set uintptr, d *spDeviceInterfaceData) string {
	var req uint32
	call(pSetupDiGetIfaceDetailW, set, uintptr(unsafe.Pointer(d)), 0, 0, uintptr(unsafe.Pointer(&req)), 0)
	if req < 8 {
		return ""
	}
	buf := make([]uint64, (req+7)/8)        // 8-byte aligned SP_DEVICE_INTERFACE_DETAIL_DATA_W
	*(*uint32)(unsafe.Pointer(&buf[0])) = 8 // cbSize on 64-bit
	if unsafe.Sizeof(uintptr(0)) == 4 {
		*(*uint32)(unsafe.Pointer(&buf[0])) = 6
	}
	if call(pSetupDiGetIfaceDetailW, set, uintptr(unsafe.Pointer(d)), uintptr(unsafe.Pointer(&buf[0])), uintptr(req), uintptr(unsafe.Pointer(&req)), 0) == 0 {
		return ""
	}
	chars := unsafe.Slice((*uint16)(unsafe.Add(unsafe.Pointer(&buf[0]), 4)), (int(req)-4)/2)
	return windows.UTF16ToString(chars)
}

func isMagicMouse(h windows.Handle) bool {
	a := hiddAttributes{}
	a.Size = uint32(unsafe.Sizeof(a))
	if call(pHidDGetAttributes, uintptr(h), uintptr(unsafe.Pointer(&a))) == 0 {
		return false
	}
	return contains(appleVIDs, a.VendorID) && contains(mousePIDs, a.ProductID)
}

func contains(list []uint16, v uint16) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func tryReadBattery(path string, st *batteryState) bool {
	h, err := openHID(path, windows.GENERIC_READ|windows.GENERIC_WRITE)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var pp uintptr
	if call(pHidDGetPreparsedData, uintptr(h), uintptr(unsafe.Pointer(&pp))) == 0 {
		return false
	}
	defer call(pHidDFreePreparsedData, pp)

	var c hidpCaps
	call(pHidPGetCaps, pp, uintptr(unsafe.Pointer(&c)))
	if c.InputReportByteLength == 0 {
		return false
	}
	report := make([]byte, c.InputReportByteLength)
	report[0] = batteryReportID
	rl := uintptr(len(report))
	var value uint32
	// A collection without report 0x90 fails to parse it: keep looking.
	if uint32(call(pHidPGetUsageValue, hidpInput, pageBattery, 0, usageCharge, uintptr(unsafe.Pointer(&value)), pp, uintptr(unsafe.Pointer(&report[0])), rl)) != hidpStatusSuccess {
		return false
	}
	st.Found = true
	if call(pHidDGetInputReport, uintptr(h), uintptr(unsafe.Pointer(&report[0])), rl) == 0 {
		st.Error = tr.NoAnswer
		return true
	}
	value = 0
	call(pHidPGetUsageValue, hidpInput, pageBattery, 0, usageCharge, uintptr(unsafe.Pointer(&value)), pp, uintptr(unsafe.Pointer(&report[0])), rl)
	st.Percent = int(min(value, 100))
	usages := make([]uint16, 8)
	n := uint32(len(usages))
	if uint32(call(pHidPGetUsages, hidpInput, pageBattery, 0, uintptr(unsafe.Pointer(&usages[0])), uintptr(unsafe.Pointer(&n)), pp, uintptr(unsafe.Pointer(&report[0])), rl)) == hidpStatusSuccess {
		for _, u := range usages[:min(int(n), len(usages))] {
			if u == usageCharging {
				st.Charging = true
			}
			if u == usageFull {
				st.Full = true
			}
		}
	}
	return true
}
