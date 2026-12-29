//go:build windows

// Package setup finds USB Bluetooth adapters and switches them between Windows'
// Bluetooth driver and WinUSB, which lets the proxy own them.
package setup

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

// ErrRestartRequired means Windows has not finished restoring the adapter. It must
// not be treated as confirmation that the adapter is back on a working driver.
var ErrRestartRequired = errors.New("restart Windows to finish restoring the adapter")

var (
	classUSBDevice = windows.GUID{Data1: 0x88BAE032, Data2: 0x5A81, Data3: 0x49F0,
		Data4: [8]byte{0xBC, 0x3D, 0xA4, 0xFF, 0x13, 0x82, 0x16, 0xD6}}
	classBluetooth = windows.GUID{Data1: 0xE0CBF06C, Data2: 0xCD8B, Data3: 0x4647,
		Data4: [8]byte{0xBB, 0x8A, 0x26, 0x3B, 0x43, 0xF0, 0xF9, 0x74}}
	devpkeyParent = windows.DEVPROPKEY{FmtID: windows.DEVPROPGUID{Data1: 0x4340a6c5, Data2: 0x93fa, Data3: 0x4706,
		Data4: [8]byte{0x97, 0x2c, 0x7b, 0x64, 0x80, 0x08, 0xa5, 0xa7}}, PID: 8}

	modnewdev           = windows.NewLazySystemDLL("newdev.dll")
	procDiInstallDevice = modnewdev.NewProc("DiInstallDevice")
)

// Adapter is a physical USB Bluetooth adapter.
type Adapter struct {
	Instance string
	Name     string
	WinUSB   bool // bound to WinUSB (by its device class): owned by openmagic
	// Started: the device runs (DN_STARTED, no problem code). An adapter bound to
	// WinUSB but not started can't be opened; Problem says why (CM_PROB_*).
	Started bool
	Problem uint32
}

// devNodeStarted reads a device node's state: started and its problem code.
func devNodeStarted(inst windows.DEVINST) (bool, uint32) {
	var status, problem uint32
	if windows.CM_Get_DevNode_Status(&status, &problem, inst, 0) != nil {
		return false, 0
	}
	return problem == 0 && status&0x8 != 0, problem // DN_STARTED
}

// Started reports whether a present adapter runs (see Adapter.Started).
func Started(instance string) (bool, uint32) {
	list, _ := Adapters()
	for _, a := range list {
		if strings.EqualFold(a.Instance, instance) {
			return a.Started, a.Problem
		}
	}
	return false, 0
}

// Adapters lists present USB Bluetooth adapters (class E0/01/01), skipping the
// virtual one usbip-win2 creates.
func Adapters() ([]Adapter, error) {
	set, err := windows.SetupDiGetClassDevsEx(nil, "USB", 0, windows.DIGCF_ALLCLASSES|windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil, err
	}
	defer set.Close()
	var out []Adapter
	for i := 0; ; i++ {
		data, err := set.EnumDeviceInfo(i)
		if err != nil {
			break
		}
		compat, _ := set.DeviceRegistryProperty(data, windows.SPDRP_COMPATIBLEIDS)
		ids, _ := compat.([]string)
		if !hasPrefix(ids, `USB\Class_E0&SubClass_01&Prot_01`) {
			continue
		}
		id, err := set.DeviceInstanceID(data)
		if err != nil || isVirtual(set, data) {
			continue
		}
		name, _ := set.DeviceRegistryProperty(data, windows.SPDRP_FRIENDLYNAME)
		if name == nil {
			name, _ = set.DeviceRegistryProperty(data, windows.SPDRP_DEVICEDESC)
		}
		n, _ := name.(string)
		started, problem := devNodeStarted(data.DevInst)
		out = append(out, Adapter{Instance: id, Name: n, WinUSB: data.ClassGUID == classUSBDevice,
			Started: started, Problem: problem})
	}
	return out, nil
}

// Phantoms lists USB Bluetooth adapters (class E0/01/01) that are not plugged in but
// whose device node is still on WinUSB: plugged in again, such an adapter would come
// back on WinUSB instead of Windows' Bluetooth driver. Removing the device node
// (ReleasePhantom) makes Windows install its own driver when it reappears.
func Phantoms() ([]Adapter, error) {
	// Without DIGCF_PRESENT: device nodes of unplugged devices too.
	set, err := windows.SetupDiGetClassDevsEx(nil, "USB", 0, windows.DIGCF_ALLCLASSES, 0, "")
	if err != nil {
		return nil, err
	}
	defer set.Close()
	var out []Adapter
	for i := 0; ; i++ {
		data, err := set.EnumDeviceInfo(i)
		if err != nil {
			break
		}
		if data.ClassGUID != classUSBDevice { // only WinUSB: what openmagic bound
			continue
		}
		var status, problem uint32
		if windows.CM_Get_DevNode_Status(&status, &problem, data.DevInst, 0) == nil {
			continue // present: Adapters and ReleaseToWindows handle it
		}
		compat, _ := set.DeviceRegistryProperty(data, windows.SPDRP_COMPATIBLEIDS)
		ids, _ := compat.([]string)
		if !hasPrefix(ids, `USB\Class_E0&SubClass_01&Prot_01`) {
			continue
		}
		id, err := set.DeviceInstanceID(data)
		if err != nil {
			continue
		}
		name, _ := set.DeviceRegistryProperty(data, windows.SPDRP_DEVICEDESC)
		n, _ := name.(string)
		out = append(out, Adapter{Instance: id, Name: n, WinUSB: true})
	}
	return out, nil
}

// ReleasePhantom removes the device node of an unplugged adapter (see Phantoms). No
// rescan: the device is not there to be found.
func ReleasePhantom(instance string) error {
	return pnputil("/remove-device", instance)
}

var runPnPUtil = func(args ...string) ([]byte, error) {
	c := exec.Command(config.System32("pnputil.exe"), args...)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return c.CombinedOutput()
}

func pnputil(args ...string) error {
	out, err := runPnPUtil(args...)
	if err != nil {
		var exit interface{ ExitCode() int }
		if errors.As(err, &exit) && exit.ExitCode() == int(windows.ERROR_SUCCESS_REBOOT_REQUIRED) {
			return fmt.Errorf("pnputil %s: %w (%v): %s", strings.Join(args, " "), ErrRestartRequired, err, strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("pnputil %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func hasPrefix(ids []string, p string) bool {
	for _, id := range ids {
		if strings.EqualFold(id, p) || strings.HasPrefix(strings.ToUpper(id), strings.ToUpper(p)) {
			return true
		}
	}
	return false
}

// isVirtual: the device hangs off a root-enumerated hub (usbip-win2's emulated controller).
func isVirtual(set windows.DevInfo, data *windows.DevInfoData) bool {
	parent, err := windows.SetupDiGetDeviceProperty(set, data, &devpkeyParent)
	if err != nil {
		return false
	}
	hub, _ := parent.(string)
	return strings.HasPrefix(strings.ToUpper(hubParent(hub)), `ROOT\`)
}

func hubParent(hub string) string {
	set, err := windows.SetupDiGetClassDevsEx(nil, "", 0, windows.DIGCF_ALLCLASSES|windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return ""
	}
	defer set.Close()
	for i := 0; ; i++ {
		data, err := set.EnumDeviceInfo(i)
		if err != nil {
			return ""
		}
		if id, _ := set.DeviceInstanceID(data); strings.EqualFold(id, hub) {
			p, _ := windows.SetupDiGetDeviceProperty(set, data, &devpkeyParent)
			s, _ := p.(string)
			return s
		}
	}
}

func open(instance string) (windows.DevInfo, *windows.DevInfoData, error) {
	set, err := windows.SetupDiGetClassDevsEx(nil, "USB", 0, windows.DIGCF_ALLCLASSES|windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return 0, nil, err
	}
	for i := 0; ; i++ {
		data, err := set.EnumDeviceInfo(i)
		if err != nil {
			set.Close()
			return 0, nil, fmt.Errorf("device %s not found", instance)
		}
		if id, _ := set.DeviceInstanceID(data); strings.EqualFold(id, instance) {
			return set, data, nil
		}
	}
}

// BindWinUSB installs Microsoft's WinUSB driver (winusb.inf, signed, in-box) on the
// adapter — what "Have Disk" in Device Manager does, but also changing the device
// class (Bluetooth -> USBDevice), which the wizard refuses to do. reboot: Windows
// says the driver takes effect only after a restart.
func BindWinUSB(instance string) (reboot bool, err error) {
	set, data, err := open(instance)
	if err != nil {
		return false, err
	}
	defer set.Close()
	if data.ClassGUID == classUSBDevice {
		return false, nil
	}
	old := data.ClassGUID
	// The driver list is filtered by the current class: change it first.
	if err := setClass(set, data, classUSBDevice); err != nil {
		return false, err
	}
	reboot, err = installFromInf(set, data, filepath.Join(windir(), "INF", "winusb.inf"))
	if err != nil {
		setClass(set, data, old)
		return false, err
	}
	return reboot, nil
}

// ReleaseToWindows gives the adapter back: removes the device node and rescans, so
// Windows picks its best driver again (Bluetooth or the vendor's). If a restart is
// required, it returns ErrRestartRequired instead of claiming restoration finished.
func ReleaseToWindows(instance string) error {
	for _, args := range [][]string{{"/remove-device", instance}, {"/scan-devices"}} {
		if err := pnputil(args...); err != nil {
			return err
		}
	}
	return nil
}

func windir() string {
	if d, err := windows.GetWindowsDirectory(); err == nil {
		return d
	}
	return `C:\Windows`
}

func setClass(set windows.DevInfo, data *windows.DevInfoData, class windows.GUID) error {
	s, _ := windows.UTF16FromString(strings.ToUpper(class.String()))
	b := unsafe.Slice((*byte)(unsafe.Pointer(&s[0])), len(s)*2)
	if err := set.SetDeviceRegistryProperty(data, windows.SPDRP_CLASSGUID, b); err != nil {
		return fmt.Errorf("changing the device class: %w", err)
	}
	data.ClassGUID = class
	return nil
}

// installFromInf installs the driver of inf on the device. reboot: DiInstallDevice
// says a restart of Windows is needed for it to take effect.
func installFromInf(set windows.DevInfo, data *windows.DevInfoData, inf string) (bool, error) {
	params, err := set.DeviceInstallParams(data)
	if err != nil {
		return false, err
	}
	params.Flags |= windows.DI_ENUMSINGLEINF
	params.FlagsEx |= windows.DI_FLAGSEX_ALLOWEXCLUDEDDRVS
	if err := params.SetDriverPath(inf); err != nil {
		return false, err
	}
	if err := set.SetDeviceInstallParams(data, params); err != nil {
		return false, err
	}
	if err := set.BuildDriverInfoList(data, windows.SPDIT_CLASSDRIVER); err != nil {
		return false, fmt.Errorf("reading %s: %w", inf, err)
	}
	// winusb.inf has a single generic model for the USBDevice class; its name is localized.
	drv, err := set.EnumDriverInfo(data, windows.SPDIT_CLASSDRIVER, 0)
	if err != nil {
		return false, fmt.Errorf("no driver in %s: %w", inf, err)
	}
	if err := set.SetSelectedDriver(data, drv); err != nil {
		return false, err
	}
	var reboot int32 // BOOL NeedReboot
	r, _, e := procDiInstallDevice.Call(0, uintptr(set), uintptr(unsafe.Pointer(data)), uintptr(unsafe.Pointer(drv)), 0, uintptr(unsafe.Pointer(&reboot)))
	if r == 0 {
		return false, fmt.Errorf("installing %s (%s): %w", drv.Description(), inf, e)
	}
	return reboot != 0, nil
}

// ForbidSuspend stops Windows from suspending the virtual adapter: through USB/IP it
// can't wake up again and the mouse freezes after ~10 s of idle. Stored per device
// instance, and every usbip port is its own instance, so this runs on every attach.
// Returns the instances whose settings changed: they apply after a device restart.
func ForbidSuspend() ([]string, error) {
	set, err := windows.SetupDiGetClassDevsEx(&classBluetooth, "USB", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil, err
	}
	defer set.Close()
	var changed []string
	for i := 0; ; i++ {
		data, err := set.EnumDeviceInfo(i)
		if err != nil {
			break
		}
		if !isVirtual(set, data) {
			continue
		}
		id, _ := set.DeviceInstanceID(data)
		base := `SYSTEM\CurrentControlSet\Enum\` + id + `\Device Parameters`
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, base, registry.QUERY_VALUE|registry.SET_VALUE)
		if err != nil {
			return changed, err
		}
		dirty := false
		if v, _, err := k.GetBinaryValue("SelectiveSuspendEnabled"); err != nil || len(v) != 1 || v[0] != 0 {
			k.SetBinaryValue("SelectiveSuspendEnabled", []byte{0})
			dirty = true
		}
		k.Close()
		w, _, err := registry.CreateKey(registry.LOCAL_MACHINE, base+`\WDF`, registry.QUERY_VALUE|registry.SET_VALUE)
		if err != nil {
			return changed, err
		}
		if v, _, err := w.GetIntegerValue("IdleInWorkingState"); err != nil || v != 0 {
			w.SetDWordValue("IdleInWorkingState", 0)
			dirty = true
		}
		w.Close()
		if dirty {
			changed = append(changed, id)
		}
	}
	return changed, nil
}
