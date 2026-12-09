package main

// The mice the tray knows about: paired with Windows (the registry), connected (their
// battery answers over HID), or only remembered in settings.json. Everything is keyed by
// the Bluetooth address, which survives unpairing and pairing again.

import (
	"errors"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/PetukhovAlexey/openmagic/internal/config"
	"github.com/PetukhovAlexey/openmagic/internal/device"
	"github.com/PetukhovAlexey/openmagic/internal/sdp"
)

const defaultMouseName = "Magic Mouse"

// readOnly: never write settings.json (snapshots).
var readOnly bool

type mouseEntry struct {
	Addr      string // "00:11:22:33:44:55"
	Paired    bool   // paired with Windows (or connected right now)
	Connected bool   // its battery answers over HID
	Served    bool   // the openmagic service handles it right now
	Legacy    bool   // the first Magic Mouse (2009): not supported
	St        batteryState
	Info      device.Info   // model, colour, firmware… from Windows' Bluetooth cache
	Left      time.Duration // battery forecast (LeftOK: there is one)
	LeftOK    bool
}

// Who drives a mouse right now.
type mouseState int

const (
	stateOff       mouseState = iota // not connected
	stateWindows                     // connected, but Windows' own driver: a plain mouse
	stateOpenmagic                   // served by openmagic: scrolling, gestures, settings
)

func (m mouseEntry) state() mouseState {
	switch {
	case m.Served:
		return stateOpenmagic
	case m.Connected:
		return stateWindows
	}
	return stateOff
}

// serviceState is what the openmagic service reports: the mice it serves, and whether it
// runs at all (status.json may be left over from a crash).
type serviceState struct {
	running bool
	served  map[string]bool
	problem string // what keeps it from serving the adapter (a config.Problem* code), "" = nothing
}

// readServiceState reads status.json and asks the service manager whether the service
// runs (and is the process that wrote the file). One small file and one SCM query.
func readServiceState() serviceState {
	st := serviceState{served: map[string]bool{}}
	if snapshotMice != nil {
		_, _, served := snapshotMice()
		for _, a := range served {
			st.served[a] = true
		}
		st.running = true
		return st
	}
	pid, running := servicePID()
	st.running = running
	if !running {
		return st
	}
	s, err := config.LoadStatus()
	if err != nil || (s.PID != 0 && pid != 0 && uint32(s.PID) != pid) {
		return st // missing, half-written, or from an earlier run
	}
	st.problem = strings.TrimSpace(s.Problem)
	for _, a := range s.Mice {
		if n, ok := config.NormAddr(a); ok {
			st.served[n] = true
		}
	}
	return st
}

// servicePID returns the process ID of the running openmagic service.
func servicePID() (uint32, bool) {
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return 0, false
	}
	defer windows.CloseServiceHandle(m)
	h, err := windows.OpenService(m, utf16(config.ServiceName), windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return 0, false
	}
	defer windows.CloseServiceHandle(h)
	var p windows.SERVICE_STATUS_PROCESS
	var need uint32
	if err := windows.QueryServiceStatusEx(h, windows.SC_STATUS_PROCESS_INFO, (*byte)(unsafe.Pointer(&p)),
		uint32(unsafe.Sizeof(p)), &need); err != nil {
		return 0, false
	}
	return p.ProcessId, p.CurrentState == windows.SERVICE_RUNNING
}

// stateText is the state for the list's second line and the tooltip.
func stateText(s mouseState, tooltip bool) string {
	switch {
	case s == stateOpenmagic:
		return "openmagic"
	case s == stateWindows && tooltip:
		return tr.TipWindows
	case s == stateWindows:
		return "Windows"
	}
	return tr.MouseOff
}

// problemText is the service's problem in words, after a "Service:" label ("" = none).
// A code this version does not know is shown as it came.
func problemText(code string) string {
	if code == "" {
		return ""
	}
	text := code
	switch code {
	case config.ProblemPortBusy:
		text = tr.ProblemPortBusy
	case config.ProblemNotUp:
		text = tr.ProblemNotUp
	case config.ProblemPipeFailing:
		text = tr.ProblemPipeFailing
	}
	return tr.ServiceProblem + text
}

// pairedMice lists the addresses of Magic Mice paired with Windows, sorted; a mouse can
// have several HID service instances.
func pairedMice() []string {
	list, _ := sdp.Mice()
	seen := map[string]bool{}
	var out []string
	for _, m := range list {
		if a, ok := config.NormAddr(m.Key()); ok && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	sort.Strings(out)
	return out
}

// batteryAddr is the address of a connected mouse ("" if Windows did not report it).
func batteryAddr(st batteryState) string {
	a, _ := config.NormAddr(st.Serial)
	return a
}

// knownAddrs: paired and connected mice, sorted, without duplicates.
func knownAddrs(paired []string, bats []batteryState) []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range paired {
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	for _, st := range bats {
		if a := batteryAddr(st); a != "" && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	sort.Strings(out)
	return out
}

// buildMice: paired or connected mice first (by address), then mice that are no longer
// paired but still have settings.
func buildMice(paired []string, bats []batteryState, f config.File, svc serviceState) []mouseEntry {
	var out []mouseEntry
	seen := map[string]bool{}
	for a := range svc.served {
		paired = append(paired, a)
	}
	for _, a := range knownAddrs(paired, bats) {
		e := mouseEntry{Addr: a, Paired: true, Served: svc.served[a]}
		for _, st := range bats {
			if batteryAddr(st) == a {
				e.Connected, e.St = true, st
			}
		}
		seen[a] = true
		out = append(out, e)
	}
	var kept []string
	for a := range f.Mice {
		if !seen[a] {
			kept = append(kept, a)
		}
	}
	sort.Strings(kept)
	for _, a := range kept {
		out = append(out, mouseEntry{Addr: a})
	}
	for _, a := range legacyMice() {
		if !seen[a] {
			out = append(out, mouseEntry{Addr: a, Paired: true, Legacy: true})
		}
	}
	for i := range out {
		out[i].Info, out[i].Left, out[i].LeftOK = mouseDetails(out[i].Addr)
	}
	return out
}

// assignNew gives every mouse without settings of its own the defaults and a free icon,
// in address order, so two new mice never share an icon. Reports whether it added any.
func assignNew(f *config.File, addrs []string) bool {
	changed := false
	for _, a := range addrs {
		if _, ok := f.Mice[a]; !ok {
			f.Set(a, f.For(a))
			changed = true
		}
	}
	return changed
}

// loadMiceFile reads settings.json with every known mouse in it. New mice are written
// to the file when it exists (so their icons stay put); without a file (nothing changed
// yet) the same assignment is made in memory, the same way every time.
func loadMiceFile(addrs []string) config.File {
	f, err := config.LoadFile()
	if assignNew(&f, addrs) && err == nil && !readOnly {
		config.SaveFile(f) // best effort: the icons are the same either way
	}
	return f
}

// updateFile applies change to settings.json as it is on disk right now, so a save never
// drops what another window (or user) wrote for other mice.
func updateFile(change func(*config.File)) error {
	if readOnly {
		return nil
	}
	f, err := config.LoadFile()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		time.Sleep(60 * time.Millisecond) // the service or another window may be writing it
		if f, err = config.LoadFile(); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	change(&f)
	return config.SaveFile(f)
}

// shortAddr is the end of an address, enough to tell two mice apart: "44:55".
func shortAddr(addr string) string {
	if len(addr) < 5 {
		return addr
	}
	return addr[len(addr)-5:]
}

// cleanName drops control characters (a NUL, line breaks…) from a mouse name: the file
// may have been edited by hand, and such a name would break the list, menus and tooltips.
func cleanName(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
}

// nameOf is the user's name for a mouse, cleaned ("" = none).
func nameOf(f config.File, addr string) string { return cleanName(f.For(addr).Name) }

// mouseName is the user's name for a mouse, else "Magic Mouse" (with the end of its
// address when there are several mice to tell apart).
func mouseName(f config.File, addr string, several bool) string {
	if n := nameOf(f, addr); n != "" {
		return n
	}
	if several && addr != "" {
		return defaultMouseName + " " + shortAddr(addr)
	}
	return defaultMouseName
}

// batteryText: "73%", "73%, charging", or the error.
func batteryText(st batteryState) string {
	if st.Error != "" {
		return st.Error
	}
	s := strconv.Itoa(st.Percent) + "%"
	if st.Full {
		s += tr.Charged
	} else if st.Charging {
		s += tr.Charging
	}
	return s
}
