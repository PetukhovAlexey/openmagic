package main

// What else the tray knows about a mouse: its model, colour and firmware from Windows'
// Bluetooth cache (internal/device), and its battery history with a forecast of how long
// the charge lasts (internal/battery, one file per mouse in %LocalAppData%\openmagic).

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows/registry"

	"github.com/PetukhovAlexey/openmagic/internal/battery"
	"github.com/PetukhovAlexey/openmagic/internal/config"
	"github.com/PetukhovAlexey/openmagic/internal/device"
)

// historyPath is the battery history file of a mouse.
func historyPath(addr string) string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "openmagic", "battery-"+strings.ReplaceAll(addr, ":", "")+".json")
}

// histories caches the tray's histories, so a read only touches the disk when it adds a
// sample (History.Add throttles to one per 10 minutes unless the charge changed).
var histories = map[string]battery.History{}

// recordBattery adds a battery reading to the mouse's history (tray, main thread).
func recordBattery(addr string, st batteryState, now time.Time) battery.History {
	if addr == "" || !st.ok() || readOnly {
		return nil
	}
	h, ok := histories[addr]
	if !ok {
		h = battery.Load(historyPath(addr))
	}
	n := len(h)
	h = h.Add(battery.Sample{T: now, Percent: st.Percent, Charging: st.Charging})
	histories[addr] = h
	if len(h) != n || (n > 0 && h[n-1].T != h[len(h)-1].T) {
		os.MkdirAll(filepath.Dir(historyPath(addr)), 0o755)
		h.Save(historyPath(addr))
	}
	return h
}

// forecast is how long the mouse's charge lasts, from its history.
func forecast(addr string) (time.Duration, bool) {
	h, ok := histories[addr]
	if !ok {
		h = battery.Load(historyPath(addr))
	}
	return h.Forecast(time.Now())
}

// snapshotDetails, when set, replaces Windows' cache and the histories in snapshots.
var snapshotDetails func(addr string) (device.Info, time.Duration, bool)

// mouseDetails reads a mouse's model, colour… and its battery forecast.
func mouseDetails(addr string) (device.Info, time.Duration, bool) {
	if snapshotDetails != nil {
		return snapshotDetails(addr)
	}
	info, _ := device.Read(addr)
	left, ok := forecast(addr)
	return info, left, ok
}

// legacyMice lists paired first-generation Magic Mice (2009, AA batteries, PID 030D):
// they speak another protocol, so openmagic only says it does not support them.
func legacyMice() []string {
	if snapshotDetails != nil {
		return nil
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Enum\BTHENUM`, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil
	}
	defer k.Close()
	services, _ := k.ReadSubKeyNames(-1)
	seen := map[string]bool{}
	var out []string
	for _, svc := range services {
		up := strings.ToUpper(svc)
		if !strings.HasPrefix(up, "{00001124-0000-1000-8000-00805F9B34FB}") || !strings.Contains(up, "PID&030D") ||
			!(strings.Contains(up, "VID&0001004C") || strings.Contains(up, "VID&000205AC")) {
			continue
		}
		sk, err := registry.OpenKey(k, svc, registry.ENUMERATE_SUB_KEYS)
		if err != nil {
			continue
		}
		instances, _ := sk.ReadSubKeyNames(-1)
		sk.Close()
		for _, inst := range instances {
			i := strings.LastIndex(inst, "_")
			if i < 12 {
				continue
			}
			if a, ok := config.NormAddr(inst[i-12 : i]); ok && !seen[a] {
				seen[a] = true
				out = append(out, a)
			}
		}
	}
	return out
}

// leftText: "≈ 5 days left", "≈ 9 h left" (under a day and a half: hours).
func leftText(d time.Duration) string {
	if d < 36*time.Hour {
		return fmt.Sprintf(tr.LeftHours, max(1, int(d.Hours()+0.5)))
	}
	return fmt.Sprintf(tr.LeftDays, int(d.Hours()/24+0.5))
}

// agoText: "now", "25 min ago", "3 h ago", or the date.
func agoText(t, now time.Time) string {
	switch d := now.Sub(t); {
	case d < 2*time.Minute:
		return tr.JustNow
	case d < time.Hour:
		return fmt.Sprintf(tr.MinutesAgo, int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf(tr.HoursAgo, int(d.Hours()))
	}
	return t.Format("2006-01-02")
}

// lowSoon: time to charge — at lowPercent or below, or less than two days left.
func lowSoon(st batteryState, left time.Duration, leftOK bool) bool {
	return st.ok() && !st.Charging && (st.Percent <= lowPercent || leftOK && left < 48*time.Hour)
}
