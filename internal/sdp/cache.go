//go:build windows

package sdp

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows/registry"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

const (
	devicesKey = `SYSTEM\CurrentControlSet\Services\BTHPORT\Parameters\Devices`
	bthenumKey = `SYSTEM\CurrentControlSet\Enum\BTHENUM`
	hidService = "{00001124-0000-1000-8000-00805f9b34fb}"
)

// Magic Mouse 2 (Lightning) and Magic Mouse with USB-C speak the same protocol.
var mousePIDs = []string{"PID&0269", "PID&0323"}

// Mouse is a paired Magic Mouse.
type Mouse struct {
	Addr     [6]byte // little endian, as in HCI events
	Instance string  // BTHENUM instance of its HID service
}

func (m Mouse) Key() string { // as in the registry: 001122334455
	return fmt.Sprintf("%02x%02x%02x%02x%02x%02x", m.Addr[5], m.Addr[4], m.Addr[3], m.Addr[2], m.Addr[1], m.Addr[0])
}

// Mice lists Magic Mice paired with Windows (their HID service instances).
func Mice() ([]Mouse, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, bthenumKey, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil, err
	}
	defer k.Close()
	services, err := k.ReadSubKeyNames(-1)
	if err != nil {
		return nil, err
	}
	var mice []Mouse
	for _, svc := range services {
		up := strings.ToUpper(svc)
		if !strings.HasPrefix(strings.ToLower(svc), hidService) ||
			!(strings.Contains(up, "VID&0001004C") || strings.Contains(up, "VID&000205AC")) || !hasAny(up, mousePIDs) {
			continue
		}
		sk, err := registry.OpenKey(k, svc, registry.ENUMERATE_SUB_KEYS)
		if err != nil {
			continue
		}
		instances, _ := sk.ReadSubKeyNames(-1)
		sk.Close()
		for _, inst := range instances {
			// ...&0&001122334455_C00000000
			i := strings.LastIndex(inst, "_")
			if i < 12 {
				continue
			}
			raw, err := hex.DecodeString(inst[i-12 : i])
			if err != nil {
				continue
			}
			var m Mouse
			for j := 0; j < 6; j++ {
				m.Addr[j] = raw[5-j]
			}
			m.Instance = `BTHENUM\` + svc + `\` + inst
			mice = append(mice, m)
		}
	}
	return mice, nil
}

func hasAny(s string, subs []string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

// hidRecord finds the value holding the mouse's HID SDP record.
func hidRecord(k registry.Key) (string, []byte, error) {
	names, err := k.ReadValueNames(-1)
	if err != nil {
		return "", nil, err
	}
	for _, n := range names {
		v, _, err := k.GetBinaryValue(n)
		if err != nil {
			continue
		}
		if _, err := Descriptor(v); err == nil {
			return n, v, nil
		}
	}
	return "", nil, fmt.Errorf("no HID record in the SDP cache")
}

func cacheKey(m Mouse, access uint32) (registry.Key, error) {
	return registry.OpenKey(registry.LOCAL_MACHINE, devicesKey+`\`+m.Key()+`\CachedServices`, access)
}

func backupPath(m Mouse, name string) string {
	return filepath.Join(config.Dir(), "sdp-"+m.Key()+"-"+name+".bin")
}

// Ensure puts the patched descriptor into the mouse's cached SDP record.
// true: it was patched now and the mouse's HID device must be restarted.
// A record that is neither Apple's original nor ours is left alone.
func Ensure(m Mouse) (bool, error) {
	k, err := cacheKey(m, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return false, err
	}
	defer k.Close()
	name, record, err := hidRecord(k)
	if err != nil {
		return false, err
	}
	desc, _ := Descriptor(record)
	switch {
	case bytes.Equal(desc, Patched):
		return false, nil
	case !bytes.Equal(desc, Original):
		return false, fmt.Errorf("%s: unknown HID descriptor (%d bytes), not touching it", m.Key(), len(desc))
	}
	patched, err := WithDescriptor(record, Patched)
	if err != nil {
		return false, err
	}
	os.MkdirAll(config.Dir(), 0o755)
	if b := backupPath(m, name); !exists(b) {
		if err := os.WriteFile(b, record, 0o644); err != nil {
			return false, err
		}
	}
	return true, k.SetBinaryValue(name, patched)
}

// IsPatched reports whether the mouse's cached record holds openmagic's descriptor.
func IsPatched(m Mouse) (bool, error) {
	k, err := cacheKey(m, registry.QUERY_VALUE)
	if err != nil {
		return false, err
	}
	defer k.Close()
	_, record, err := hidRecord(k)
	if err != nil {
		return false, err
	}
	desc, _ := Descriptor(record)
	return bytes.Equal(desc, Patched), nil
}

// Restore puts Apple's descriptor back.
func Restore(m Mouse) (bool, error) {
	k, err := cacheKey(m, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return false, err
	}
	defer k.Close()
	name, record, err := hidRecord(k)
	if err != nil {
		return false, err
	}
	if desc, _ := Descriptor(record); !bytes.Equal(desc, Patched) {
		return false, nil
	}
	original, err := WithDescriptor(record, Original)
	if err != nil {
		return false, err
	}
	if err := k.SetBinaryValue(name, original); err != nil {
		return false, err
	}
	os.Remove(backupPath(m, name))
	return true, nil
}

// RestartDevice restarts a device instance so Windows re-reads it (pnputil, Windows 10 2004+).
func RestartDevice(instance string) error {
	c := exec.Command(config.System32("pnputil.exe"), "/restart-device", instance)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	out, err := c.CombinedOutput()
	if err != nil {
		return fmt.Errorf("pnputil /restart-device %s: %v: %s", instance, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
