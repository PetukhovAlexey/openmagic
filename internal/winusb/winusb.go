//go:build windows

// Package winusb is a minimal binding to the Windows WinUSB API (winusb.dll):
// enough to own a USB Bluetooth adapter and pass its traffic through.
package winusb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modwinusb                      = windows.NewLazySystemDLL("winusb.dll")
	procInitialize                 = modwinusb.NewProc("WinUsb_Initialize")
	procFree                       = modwinusb.NewProc("WinUsb_Free")
	procGetAssociatedInterface     = modwinusb.NewProc("WinUsb_GetAssociatedInterface")
	procGetDescriptor              = modwinusb.NewProc("WinUsb_GetDescriptor")
	procQueryDeviceInformation     = modwinusb.NewProc("WinUsb_QueryDeviceInformation")
	procControlTransfer            = modwinusb.NewProc("WinUsb_ControlTransfer")
	procReadPipe                   = modwinusb.NewProc("WinUsb_ReadPipe")
	procWritePipe                  = modwinusb.NewProc("WinUsb_WritePipe")
	procResetPipe                  = modwinusb.NewProc("WinUsb_ResetPipe")
	procAbortPipe                  = modwinusb.NewProc("WinUsb_AbortPipe")
	procSetCurrentAlternateSetting = modwinusb.NewProc("WinUsb_SetCurrentAlternateSetting")
	procSetPipePolicy              = modwinusb.NewProc("WinUsb_SetPipePolicy")
)

// GUID_DEVINTERFACE_USB_DEVICE: every USB device registers it, WinUSB ones included.
var guidUSBDevice = windows.GUID{Data1: 0xA5DCBF10, Data2: 0x6530, Data3: 0x11D2,
	Data4: [8]byte{0x90, 0x1F, 0x00, 0xC0, 0x4F, 0xB9, 0x51, 0xED}}

// ErrGone means the device was unplugged, reset or handed to another driver.
var ErrGone = errors.New("winusb: device is gone")

// Device is an open WinUSB device: interface 0 and the interfaces associated with it.
type Device struct {
	file   windows.Handle
	iface  uintptr
	assoc  map[uint8]uintptr // interface number -> associated WinUSB handle
	Desc   DeviceDescriptor
	Config []byte // full configuration descriptor
	Speed  uint8  // 1 low, 2 full, 3 high (WinUSB DEVICE_SPEED)
	EPType map[uint8]uint8
	Ifaces []Interface
}

type DeviceDescriptor struct {
	BcdUSB, IDVendor, IDProduct, BcdDevice uint16
	Class, SubClass, Protocol, NumConfigs  uint8
}

type Interface struct {
	Number, Class, SubClass, Protocol uint8
}

// Endpoint transfer types (bmAttributes & 3).
const (
	Control     = 0
	Isochronous = 1
	Bulk        = 2
	Interrupt   = 3
)

func call(p *windows.LazyProc, args ...uintptr) error {
	r, _, err := p.Call(args...)
	if r != 0 {
		return nil
	}
	return mapErr(err)
}

func mapErr(err error) error {
	var errno windows.Errno
	if errors.As(err, &errno) {
		switch errno {
		case windows.ERROR_DEVICE_NOT_CONNECTED, windows.ERROR_BAD_COMMAND, windows.ERROR_INVALID_HANDLE,
			windows.ERROR_FILE_NOT_FOUND, windows.ERROR_NO_SUCH_DEVICE, windows.ERROR_DEV_NOT_EXIST:
			return fmt.Errorf("%w (%v)", ErrGone, errno)
		}
	}
	return err
}

// Path returns the device interface path of a device instance, e.g. USB\VID_0A5C&PID_218C\...
func Path(instanceID string) (string, error) {
	paths, err := windows.CM_Get_Device_Interface_List(instanceID, &guidUSBDevice, windows.CM_GET_DEVICE_INTERFACE_LIST_PRESENT)
	if err != nil {
		return "", err
	}
	for _, p := range paths {
		if p != "" {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: %w", instanceID, ErrGone)
}

// Open opens a device bound to WinUSB by its instance ID and reads its descriptors.
func Open(instanceID string) (*Device, error) {
	path, err := Path(instanceID)
	if err != nil {
		return nil, err
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	file, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", instanceID, err)
	}
	d := &Device{file: file, assoc: map[uint8]uintptr{}, EPType: map[uint8]uint8{}}
	if err := call(procInitialize, uintptr(file), uintptr(unsafe.Pointer(&d.iface))); err != nil {
		windows.CloseHandle(file)
		return nil, fmt.Errorf("WinUsb_Initialize %s (is the adapter bound to WinUSB?): %w", instanceID, err)
	}
	if err := d.readDescriptors(); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (d *Device) Close() {
	for _, h := range d.assoc {
		procFree.Call(h)
	}
	d.assoc = map[uint8]uintptr{}
	if d.iface != 0 {
		procFree.Call(d.iface)
		d.iface = 0
	}
	if d.file != 0 {
		windows.CloseHandle(d.file)
		d.file = 0
	}
}

func (d *Device) descriptor(kind uint8, length int) ([]byte, error) {
	if length <= 0 || length > 0xFFFF {
		// A broken adapter (wTotalLength 0) must not crash the service on every open.
		return nil, fmt.Errorf("descriptor %#x: bad length %d", kind, length)
	}
	buf := make([]byte, length)
	var n uint32
	if err := call(procGetDescriptor, d.iface, uintptr(kind), 0, 0,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&n))); err != nil {
		return nil, err
	}
	return buf[:n], nil
}

func (d *Device) readDescriptors() error {
	dd, err := d.descriptor(1, 18)
	if err != nil || len(dd) < 18 {
		return fmt.Errorf("device descriptor: %v", err)
	}
	d.Desc = DeviceDescriptor{
		BcdUSB: binary.LittleEndian.Uint16(dd[2:]), Class: dd[4], SubClass: dd[5], Protocol: dd[6],
		IDVendor: binary.LittleEndian.Uint16(dd[8:]), IDProduct: binary.LittleEndian.Uint16(dd[10:]),
		BcdDevice: binary.LittleEndian.Uint16(dd[12:]), NumConfigs: dd[17],
	}
	head, err := d.descriptor(2, 9)
	if err != nil || len(head) < 9 {
		return fmt.Errorf("configuration descriptor: %v", err)
	}
	if d.Config, err = d.descriptor(2, int(binary.LittleEndian.Uint16(head[2:]))); err != nil {
		return fmt.Errorf("configuration descriptor: %v", err)
	}
	seen := map[uint8]bool{}
	for off := 0; off+2 <= len(d.Config) && d.Config[off] > 0; off += int(d.Config[off]) {
		b := d.Config[off:]
		switch {
		case b[1] == 4 && len(b) >= 9 && !seen[b[2]]: // interface (first alternate setting)
			seen[b[2]] = true
			d.Ifaces = append(d.Ifaces, Interface{Number: b[2], Class: b[5], SubClass: b[6], Protocol: b[7]})
		case b[1] == 5 && len(b) >= 7: // endpoint
			if _, ok := d.EPType[b[2]]; !ok {
				d.EPType[b[2]] = b[3] & 3
			}
		}
	}
	// Associated interfaces are opened up front: the map is read-only afterwards,
	// so pipes of different interfaces can be used from several goroutines.
	for _, it := range d.Ifaces {
		if it.Number > 0 {
			d.openAssociated(it.Number)
		}
	}
	var speed uint8
	n := uint32(1)
	if call(procQueryDeviceInformation, d.iface, 1, uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&speed))) == nil {
		d.Speed = speed
	}
	if d.Speed == 0 {
		d.Speed = 2
	}
	return nil
}

// ConfigValue is bConfigurationValue of the (only) configuration.
func (d *Device) ConfigValue() uint8 {
	if len(d.Config) > 5 {
		return d.Config[5]
	}
	return 1
}

// Control performs a control transfer on endpoint 0. For IN transfers data is the
// buffer to fill; the number of bytes transferred is returned.
func (d *Device) Control(setup [8]byte, data []byte) (int, error) {
	var n uint32
	var p uintptr
	if len(data) > 0 {
		p = uintptr(unsafe.Pointer(&data[0]))
	}
	// WINUSB_SETUP_PACKET is 8 bytes and is passed by value: one register on amd64/arm64.
	packed := binary.LittleEndian.Uint64(setup[:])
	err := call(procControlTransfer, d.iface, uintptr(packed), p, uintptr(len(data)), uintptr(unsafe.Pointer(&n)), 0)
	return int(n), err
}

// handle returns the WinUSB handle that owns an endpoint's interface.
func (d *Device) handle(iface uint8) (uintptr, error) {
	if iface == 0 {
		return d.iface, nil
	}
	if h, ok := d.assoc[iface]; ok {
		return h, nil
	}
	return 0, fmt.Errorf("winusb: interface %d is not available", iface)
}

func (d *Device) openAssociated(iface uint8) {
	var h uintptr
	// Associated interfaces are numbered from 0 for interface 1.
	if call(procGetAssociatedInterface, d.iface, uintptr(iface-1), uintptr(unsafe.Pointer(&h))) == nil {
		d.assoc[iface] = h
	}
}

// endpointInterface finds which interface an endpoint belongs to.
func (d *Device) endpointInterface(ep uint8) uint8 {
	var cur uint8
	for off := 0; off+2 <= len(d.Config) && d.Config[off] > 0; off += int(d.Config[off]) {
		b := d.Config[off:]
		if b[1] == 4 && len(b) >= 3 {
			cur = b[2]
		} else if b[1] == 5 && len(b) >= 3 && b[2] == ep {
			return cur
		}
	}
	return 0
}

// Read reads from an IN pipe (bulk or interrupt). It blocks until data or Abort.
func (d *Device) Read(ep uint8, buf []byte) (int, error) {
	h, err := d.handle(d.endpointInterface(ep))
	if err != nil {
		return 0, err
	}
	var n uint32
	err = call(procReadPipe, h, uintptr(ep), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&n)), 0)
	return int(n), err
}

// Write writes to an OUT pipe.
func (d *Device) Write(ep uint8, data []byte) (int, error) {
	h, err := d.handle(d.endpointInterface(ep))
	if err != nil {
		return 0, err
	}
	var n uint32
	var p uintptr
	if len(data) > 0 {
		p = uintptr(unsafe.Pointer(&data[0]))
	}
	err = call(procWritePipe, h, uintptr(ep), p, uintptr(len(data)), uintptr(unsafe.Pointer(&n)), 0)
	return int(n), err
}

// SetTimeout sets a pipe's transfer timeout (0: wait forever, the default).
func (d *Device) SetTimeout(ep uint8, ms uint32) error {
	h, err := d.handle(d.endpointInterface(ep))
	if err != nil {
		return err
	}
	const pipeTransferTimeout = 0x03
	return call(procSetPipePolicy, h, uintptr(ep), pipeTransferTimeout, 4, uintptr(unsafe.Pointer(&ms)))
}

// Abort cancels every pending transfer on a pipe.
func (d *Device) Abort(ep uint8) error {
	h, err := d.handle(d.endpointInterface(ep))
	if err != nil {
		return err
	}
	return call(procAbortPipe, h, uintptr(ep))
}

// ClearHalt clears a stall on a pipe (CLEAR_FEATURE(ENDPOINT_HALT)).
func (d *Device) ClearHalt(ep uint8) error {
	h, err := d.handle(d.endpointInterface(ep))
	if err != nil {
		return err
	}
	return call(procResetPipe, h, uintptr(ep))
}

// ResetPipes resets every bulk and interrupt pipe (WinUsb_ResetPipe: halt and data
// toggle cleared). WinUSB has no reset of the whole device; this is the closest.
func (d *Device) ResetPipes() error {
	var errs []error
	for ep, kind := range d.EPType {
		if kind == Bulk || kind == Interrupt {
			if err := d.ClearHalt(ep); err != nil {
				errs = append(errs, fmt.Errorf("pipe %#x: %w", ep, err))
			}
		}
	}
	return errors.Join(errs...)
}

// SetAltSetting selects an alternate setting of an interface (SET_INTERFACE).
func (d *Device) SetAltSetting(iface, alt uint8) error {
	h, err := d.handle(iface)
	if err != nil {
		return err
	}
	return call(procSetCurrentAlternateSetting, h, uintptr(alt))
}

// IsGone reports whether err means the device has disappeared.
func IsGone(err error) bool { return errors.Is(err, ErrGone) }

// VIDPID extracts vendor and product IDs from an instance ID like USB\VID_0A5C&PID_218C\...
func VIDPID(instanceID string) (vid, pid uint16, ok bool) {
	up := strings.ToUpper(instanceID)
	i, j := strings.Index(up, "VID_"), strings.Index(up, "PID_")
	if i < 0 || j < 0 || len(up) < j+8 || len(up) < i+8 {
		return 0, 0, false
	}
	var v, p uint16
	if _, err := fmt.Sscanf(up[i+4:i+8]+" "+up[j+4:j+8], "%04X %04X", &v, &p); err != nil {
		return 0, 0, false
	}
	return v, p, true
}
