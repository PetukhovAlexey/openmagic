// openmagic-tray: the user-facing part of openmagic. Shows each connected Magic Mouse's
// battery level in the notification area (one icon per mouse, with the mark the user chose
// for it), edits every mouse's settings (settings.json), the Bluetooth adapter and general
// options in its settings window, and shows the touch sensor live.
//
// Hidden flags for testing without a screen:
//
//	--once                      print the battery state to stdout and exit
//	--snapshot <file.png|.bmp>  render the sensor window off-screen after ~1.5 s and save it
//	--port <n>                  (with --snapshot) read the sensor stream from another port
//	--settings-snapshot <file.png|.bmp> <lang> [dpi] [mouse|mice|adapter|general]
//	                            render the settings window off-screen on a page (dpi forces the
//	                            layout DPI, 0 = the monitor's; the adapter page shows a made-up
//	                            adapter list; the list shows made-up mice when none is paired,
//	                            or always with "mice")
//	--icons-snapshot <file.png|.bmp> [zoom] [size] [symbols]
//	                            render tray icons (16/20/24/32 px or one size, several charges,
//	                            symbols as a comma list or a default few, then every symbol;
//	                            light and dark taskbar) into one sheet
//	--models-snapshot <file.png|.bmp>
//	                            draw every Magic Mouse model and colour scheme into one sheet
//	--lang <code>               override the UI language (normally the choice in the settings
//	                            window, else the Windows UI language): en, ru, de, zh-Hans, ...
//
// Flags of the restart after a language change in the settings window:
//
//	--after-restart             wait (up to ~5 s) for the previous instance to exit
//	--open-settings             open the settings window (General page) once started
//
// The Start menu shortcut and the installer:
//
//	--settings                  open the settings window: in this instance, or in the running one
//
// The HKLM Run entry (every user's logon):
//
//	--autostart                 exit at once if this user switched "Start with Windows" off;
//	                            never opens the settings window by itself
//
// Every start of the tray takes over an autostart choice an older version left behind
// (see migrateAutostart).
package main

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

func init() {
	// All windows live on the main OS thread.
	runtime.LockOSThread()
}

func main() {
	setDpiAwareness()
	enableVisualStyles()
	args := os.Args[1:]
	lang := ""
	var opts trayOptions
	for i := 0; i < len(args); {
		n := 2 // flag and its value
		switch {
		case args[i] == "--port" && i+1 < len(args):
			if p, err := strconv.Atoi(args[i+1]); err == nil && p > 0 && p < 65536 {
				monitorPort = p
			}
		case args[i] == "--lang" && i+1 < len(args):
			lang = args[i+1]
		case args[i] == "--after-restart":
			opts.afterRestart, n = true, 1
		case args[i] == "--open-settings":
			opts.openSettings, n = true, 1
		case args[i] == "--settings":
			opts.showSettings, n = true, 1
		case args[i] == "--autostart":
			opts.autostart, n = true, 1
		default:
			i++
			continue
		}
		args = append(args[:i:i], args[i+n:]...)
	}
	if len(args) == 0 { // a start of the tray (not one of the test flags below)
		migrateAutostart()
	}
	if opts.autostart && !autostartWanted() {
		return // this user switched autostart off: nothing to start
	}
	initLang(lang)
	switch {
	case len(args) > 1 && args[0] == "--snapshot":
		attachConsole()
		if err := snapshot(args[1]); err != nil {
			fmt.Fprintln(os.Stderr, "snapshot:", err)
			os.Exit(1)
		}
		return
	case len(args) > 2 && args[0] == "--settings-snapshot":
		attachConsole()
		initLang(args[2])
		dpi, page := 0, ""
		if len(args) > 3 {
			dpi, _ = strconv.Atoi(args[3])
		}
		if len(args) > 4 {
			page = args[4]
		}
		if err := settingsSnapshot(args[1], uint32(max(0, dpi)), page); err != nil {
			fmt.Fprintln(os.Stderr, "settings-snapshot:", err)
			os.Exit(1)
		}
		return
	case len(args) > 1 && args[0] == "--icons-snapshot":
		attachConsole()
		zoom := 1
		var sizes []int
		if len(args) > 2 {
			zoom, _ = strconv.Atoi(args[2])
		}
		if len(args) > 3 {
			if s, err := strconv.Atoi(args[3]); err == nil && s > 0 && s <= 256 {
				sizes = []int{s}
			}
		}
		var syms []int
		if len(args) > 4 {
			for _, f := range strings.Split(args[4], ",") {
				if v, err := strconv.Atoi(f); err == nil && v >= 0 && v < config.IconCount {
					syms = append(syms, v)
				}
			}
		}
		if err := iconsSnapshot(args[1], zoom, sizes, syms); err != nil {
			fmt.Fprintln(os.Stderr, "icons-snapshot:", err)
			os.Exit(1)
		}
		return
	case len(args) > 1 && args[0] == "--models-snapshot":
		attachConsole()
		if err := modelsSnapshot(args[1]); err != nil {
			fmt.Fprintln(os.Stderr, "models-snapshot:", err)
			os.Exit(1)
		}
		return
	case len(args) > 0 && args[0] == "--once":
		attachConsole()
		list, errText := readBatteries()
		if errText != "" {
			fmt.Println("error:", errText)
		}
		for _, st := range list {
			fmt.Printf("%s: found=%v percent=%d charging=%v full=%v error=%s\n", batteryAddr(st), st.Found, st.Percent, st.Charging, st.Full, st.Error)
		}
		return
	}
	os.Exit(runTray(opts))
}

// attachConsole makes stdout/stderr usable in a -H=windowsgui build: inherited handles
// (redirection to a file or pipe) are kept, otherwise the parent console is attached.
func attachConsole() {
	if validStd(windows.STD_OUTPUT_HANDLE) && validStd(windows.STD_ERROR_HANDLE) {
		return
	}
	if call(pAttachConsole, attachParentProcess) == 0 {
		return
	}
	name, _ := windows.UTF16PtrFromString("CONOUT$")
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return
	}
	con := os.NewFile(uintptr(h), "CONOUT$")
	if !validStd(windows.STD_OUTPUT_HANDLE) {
		os.Stdout = con
	}
	if !validStd(windows.STD_ERROR_HANDLE) {
		os.Stderr = con
	}
}

func validStd(which uint32) bool {
	h, err := windows.GetStdHandle(which)
	if err != nil || h == 0 || h == windows.InvalidHandle {
		return false
	}
	t, err := windows.GetFileType(h)
	return err == nil && t != windows.FILE_TYPE_UNKNOWN
}
