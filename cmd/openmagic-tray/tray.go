package main

import (
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

const (
	runKey  = `Software\Microsoft\Windows\CurrentVersion\Run`
	runName = "openmagic-tray"

	pollMs    = 2 * 60 * 1000
	retryMs   = 60 * 1000
	devicesMs = 2500 // after devices change: let a (dis)connected mouse settle first

	wmTrayIcon     = wmApp + 1 // notify icon callback (wParam = icon ID)
	wmBattery      = wmApp + 2 // battery read finished in the background
	wmRestart      = wmApp + 3 // the language changed: start a new instance and exit
	wmShowSettings = wmApp + 4 // another start of the tray (Start menu, Run): open the settings window

	asfwAny = ^uintptr(0) // ASFW_ANY: any process may take the foreground

	wmSettingChange    = 0x001A
	wmDeviceChange     = 0x0219
	dbtDevNodesChanged = 0x0007

	timerPoll    = 1
	timerClick   = 2 // single left click → menu, unless a double click follows
	timerDevices = 3

	// The icon shown when no mouse is connected. A mouse's icon has an ID made from its
	// address, so Windows remembers where the user put it (taskbar or overflow).
	placeholderID = 1
)

// Menu command IDs.
const (
	cmdRefresh = 1 + iota
	cmdSettings
	cmdExit
)

// trayIcon is one notification area icon: a connected mouse, or the placeholder.
type trayIcon struct {
	id    uint32
	addr  string // "" for the placeholder
	hicon uintptr
	tip   string
}

// readResult is one background read: connected mice with their batteries, paired mice.
type readResult struct {
	list    []batteryState
	errText string
	paired  []string
	svc     serviceState // which mice the openmagic service serves
}

type trayApp struct {
	hwnd           uintptr
	taskbarCreated uint32
	dark           bool // dark taskbar: white digits

	icons   []*trayIcon
	file    config.File // names and icons of the mice
	last    readResult
	warned  map[string]bool // low battery already announced (this discharge)
	lastPct map[string]int  // the previous reading: a rise means it was charged
	clickID uint32

	mu         sync.Mutex
	refreshing bool
	again      bool // asked to refresh while a read ran: read once more after it
	result     readResult
}

var app *trayApp

type trayOptions struct {
	afterRestart bool // started by restart(): the old instance is still exiting
	openSettings bool // open the settings window (on its General page) right away
	showSettings bool // started from the Start menu: open the settings window
	autostart    bool // started with Windows (the HKLM Run entry): never opens a window
}

// singleInstance takes the tray mutex; after a restart it waits up to ~5 s for the old
// instance to release it. 0: another instance runs.
func singleInstance(wait bool) windows.Handle {
	name, _ := windows.UTF16PtrFromString("openmagic.tray")
	deadline := time.Now().Add(5 * time.Second)
	for {
		m, err := windows.CreateMutex(nil, false, name)
		if m != 0 && err != windows.ERROR_ALREADY_EXISTS {
			return m
		}
		if m != 0 {
			windows.CloseHandle(m)
		}
		// ERROR_ACCESS_DENIED: a tray started elevated (by the installer) made the mutex,
		// and this one may not open it. That one runs all the same: treated alike.
		if !wait || time.Now().After(deadline) {
			return 0
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func runTray(opts trayOptions) int {
	m := singleInstance(opts.afterRestart)
	if m == 0 {
		// Already running: started again from the Start menu, the running tray opens its
		// settings window (this process may hand it the foreground). A second start
		// without --settings (autostart of another session) stays silent. An elevated
		// tray lets the message through (see the filter below).
		if h := call(pFindWindowW, uintptr(unsafe.Pointer(utf16("openmagic.tray.window"))), 0); opts.showSettings && h != 0 {
			if pAllowSetForegroundWindow.Find() == nil {
				call(pAllowSetForegroundWindow, asfwAny)
			}
			call(pPostMessageW, h, wmShowSettings, 0, 0)
		}
		return 0
	}
	defer windows.CloseHandle(m)

	app = &trayApp{warned: map[string]bool{}, lastPct: map[string]int{}, dark: darkTaskbar()}
	app.taskbarCreated = uint32(call(pRegisterWindowMessageW, uintptr(unsafe.Pointer(utf16("TaskbarCreated")))))

	cls := utf16("openmagic.tray.window")
	wc := wndClassEx{
		Style:     csDblClks,
		WndProc:   windows.NewCallback(trayWndProc),
		Instance:  moduleHandle(),
		ClassName: cls,
	}
	wc.Size = uint32(unsafe.Sizeof(wc))
	if call(pRegisterClassExW, uintptr(unsafe.Pointer(&wc))) == 0 {
		return 1
	}
	// A hidden top-level window (not message-only): only those receive the TaskbarCreated,
	// WM_SETTINGCHANGE and WM_DEVICECHANGE broadcasts.
	app.hwnd = call(pCreateWindowExW, 0, uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(utf16("openmagic"))),
		0, 0, 0, 0, 0, 0, 0, moduleHandle(), 0)
	if app.hwnd == 0 {
		return 1
	}
	// Run elevated (the installer starts it so), the window would not get these from
	// Explorer or from a second, normal start of the tray (Start menu → wmShowSettings).
	if pChangeWindowMessageFilterEx.Find() == nil {
		call(pChangeWindowMessageFilterEx, app.hwnd, uintptr(app.taskbarCreated), msgfltAllow, 0)
		call(pChangeWindowMessageFilterEx, app.hwnd, wmShowSettings, msgfltAllow, 0)
	}
	app.file = loadMiceFile(nil)
	app.updateIcons()
	app.refresh()
	// The settings window opens by itself once: the first start without an adapter (the
	// installer starts the tray with --settings anyway). Never at logon.
	firstRun := !opts.autostart && adapterMissing() && !firstRunShown()
	switch {
	case opts.openSettings:
		showSettings(navTarget{page: pageGeneral})
	case opts.showSettings || firstRun:
		if adapterMissing() {
			showSettings(navTarget{page: pageAdapter}) // nothing works without one yet
		} else {
			showSettings(navTarget{page: pageMouse})
		}
	}
	if setWin != nil && !firstRunShown() {
		setUserFlag(firstRunValue, true)
	}
	return messageLoop()
}

func messageLoop() int {
	var m msg
	for {
		r := int32(call(pGetMessageW, uintptr(unsafe.Pointer(&m)), 0, 0, 0))
		if r == 0 || r == -1 {
			return int(m.WParam)
		}
		if settingsDialogMessage(&m) {
			continue
		}
		call(pTranslateMessage, uintptr(unsafe.Pointer(&m)))
		call(pDispatchMessageW, uintptr(unsafe.Pointer(&m)))
	}
}

func trayWndProc(hwnd, msgID, wp, lp uintptr) uintptr {
	a := app
	switch uint32(msgID) {
	case wmTrayIcon:
		switch uint32(lp & 0xFFFF) {
		case wmLButtonUp:
			a.clickID = uint32(wp)
			call(pSetTimer, hwnd, timerClick, call(pGetDoubleClickTime), 0)
		case wmLButtonDblClk:
			call(pKillTimer, hwnd, timerClick)
			showSettings(navTarget{page: pageMouse, addr: a.addrOf(uint32(wp))})
		case wmRButtonUp:
			call(pKillTimer, hwnd, timerClick)
			a.showMenu(uint32(wp))
		}
		return 0
	case wmTimer:
		call(pKillTimer, hwnd, wp)
		switch wp {
		case timerClick:
			a.showMenu(a.clickID)
		case timerPoll, timerDevices:
			a.refresh()
		}
		return 0
	case wmBattery:
		a.mu.Lock()
		r, again := a.result, a.again
		a.refreshing, a.again = false, false
		a.mu.Unlock()
		a.apply(r)
		if again {
			a.refresh()
		}
		return 0
	case wmShowSettings:
		showSettings(navTarget{page: pageMouse})
		return 0
	case wmRestart:
		a.restart()
		return 0
	case wmDeviceChange:
		if wp == dbtDevNodesChanged { // a mouse (dis)connected, among other things
			call(pSetTimer, hwnd, timerDevices, devicesMs, 0)
		}
		return 1
	case wmSettingChange:
		if lp != 0 && windows.UTF16PtrToString(fromLParam[uint16](lp)) == "ImmersiveColorSet" {
			if d := darkTaskbar(); d != a.dark {
				a.dark = d
				a.updateIcons()
			}
		}
		return 0
	case wmQueryEndSession:
		flushSettings() // logoff or shutdown: the process may end without WM_DESTROY
		return 1
	case wmEndSession:
		if wp != 0 {
			flushSettings()
		}
		return 0
	case wmDestroy:
		// Also closed from outside (WM_CLOSE from the installer, taskkill): the windows
		// save what is pending as they close.
		closeSettings()
		closeSensor()
		for _, ic := range a.icons {
			a.notify(nimDelete, ic, 0)
			call(pDestroyIcon, ic.hicon)
		}
		a.icons = nil
		call(pPostQuitMessage, 0)
		return 0
	}
	if a != nil && a.taskbarCreated != 0 && uint32(msgID) == a.taskbarCreated {
		for _, ic := range a.icons { // Explorer restarted: the old icons are gone
			a.notify(nimAdd, ic, nifMessage|nifIcon|nifTip)
		}
		return 0
	}
	return call(pDefWindowProcW, hwnd, msgID, wp, lp)
}

// refresh reads the batteries in the background (HID calls may block for a moment while
// a mouse wakes up) and posts wmBattery when done.
func (a *trayApp) refresh() {
	a.mu.Lock()
	if a.refreshing {
		a.again = true
		a.mu.Unlock()
		return
	}
	a.refreshing = true
	a.mu.Unlock()
	go func() {
		var r readResult
		r.list, r.errText = readBatteries()
		r.paired = pairedMice()
		r.svc = readServiceState()
		a.mu.Lock()
		a.result = r
		a.mu.Unlock()
		call(pPostMessageW, a.hwnd, wmBattery, 0, 0)
	}()
}

func (a *trayApp) apply(r readResult) {
	a.last = r
	a.file = loadMiceFile(knownAddrs(r.paired, r.list))
	now := time.Now()
	for _, st := range r.list {
		recordBattery(batteryAddr(st), st, now)
	}
	a.updateIcons()

	// Warn once per discharge: at lowPercent, or when the forecast says under two days.
	allOK := r.errText == ""
	for _, st := range r.list {
		addr := batteryAddr(st)
		if !st.ok() {
			allOK = false
			continue
		}
		prev, seen := a.lastPct[addr]
		a.lastPct[addr] = st.Percent
		if st.Charging || seen && st.Percent > prev {
			delete(a.warned, addr) // charged: a new discharge begins
		}
		left, leftOK := forecast(addr)
		if lowSoon(st, left, leftOK) && !a.warned[addr] {
			text := fmt.Sprintf(tr.LowBattery, st.Percent)
			if st.Percent > lowPercent {
				text = fmt.Sprintf(tr.LowSoon, leftText(left))
			}
			if ic := a.iconOf(addr); ic != nil {
				a.balloon(ic, a.name(addr), text)
			}
			a.warned[addr] = true
		}
	}
	interval := uintptr(retryMs)
	if allOK {
		interval = pollMs
	}
	call(pSetTimer, a.hwnd, timerPoll, interval, 0) // same ID: restarts the timer
	if setWin != nil {
		setWin.miceChanged()
	}
}

// settingsSaved: a mouse's name or icon may have changed in the settings window.
func (a *trayApp) settingsSaved() {
	a.file = loadMiceFile(knownAddrs(a.last.paired, a.last.list))
	a.updateIcons()
}

// several: more than one mouse to tell apart by name.
func (a *trayApp) several() bool {
	return len(knownAddrs(a.last.paired, a.last.list)) > 1
}

func (a *trayApp) name(addr string) string { return mouseName(a.file, addr, a.several()) }

// line is a mouse's tooltip and menu line: "<name>: 73% · openmagic" or "… · Windows, no
// scrolling" (connected, but not through openmagic).
func (a *trayApp) line(st batteryState) string {
	addr := batteryAddr(st)
	s := stateWindows
	if a.last.svc.served[addr] {
		s = stateOpenmagic
	}
	line := a.name(addr) + ": " + batteryText(st)
	if left, ok := forecast(addr); ok && st.ok() && !st.Charging {
		line += " · " + leftText(left)
	}
	return line + " · " + stateText(s, true)
}

func iconIDFor(addr string, i int) uint32 {
	if addr == "" {
		return 0x20000 + uint32(i)
	}
	h := fnv.New32a()
	h.Write([]byte(addr))
	return h.Sum32() | 0x10000 // never placeholderID
}

func (a *trayApp) iconOf(addr string) *trayIcon {
	for _, ic := range a.icons {
		if ic.addr == addr && addr != "" {
			return ic
		}
	}
	return nil
}

func (a *trayApp) addrOf(id uint32) string {
	for _, ic := range a.icons {
		if ic.id == id {
			return ic.addr
		}
	}
	return ""
}

// updateIcons shows one icon per connected mouse (or the placeholder) as of a.last and
// a.file: removes the icons of mice that went away, adds and redraws the others.
func (a *trayApp) updateIcons() {
	size := trayIconSize()
	var want []*trayIcon
	for i, st := range a.last.list {
		addr := batteryAddr(st)
		s := a.file.For(addr)
		ic := &trayIcon{id: iconIDFor(addr, i), addr: addr}
		ic.hicon = makeIcon(size, batterySpec(s.Icon, st, a.dark))
		ic.tip = a.line(st)
		want = append(want, ic)
	}
	if len(want) == 0 {
		ic := &trayIcon{id: placeholderID, tip: tr.NotConnected}
		if a.last.errText != "" {
			ic.tip = defaultMouseName + ": " + a.last.errText
		}
		ic.hicon = makeIcon(size, iconSpec{dark: a.dark})
		want = append(want, ic)
	}
	if p := problemText(a.last.svc.problem); p != "" {
		for _, ic := range want { // last: a tooltip is cut at 127 characters
			ic.tip += "\n" + p
		}
	}
	for _, old := range a.icons {
		gone := true
		for _, n := range want {
			if n.id == old.id {
				gone = false
			}
		}
		if gone {
			a.notify(nimDelete, old, 0)
		}
	}
	for _, n := range want {
		existed := false
		for _, old := range a.icons {
			if old.id == n.id {
				existed = true
			}
		}
		if !existed || !a.notify(nimModify, n, nifMessage|nifIcon|nifTip) {
			a.notify(nimAdd, n, nifMessage|nifIcon|nifTip)
		}
	}
	for _, old := range a.icons {
		call(pDestroyIcon, old.hicon)
	}
	a.icons = want
}

func (a *trayApp) nid(ic *trayIcon, flags uint32) *notifyIconData {
	n := &notifyIconData{Wnd: a.hwnd, ID: ic.id, Flags: flags, CallbackMessage: wmTrayIcon, Icon: ic.hicon}
	n.Size = uint32(unsafe.Sizeof(*n))
	tip := ic.tip
	if trRTL {
		tip = "‏" + strings.ReplaceAll(tip, "\n", "\n‏")
	}
	setUTF16(n.Tip[:], tip)
	return n
}

func (a *trayApp) notify(op uintptr, ic *trayIcon, flags uint32) bool {
	return call(pShellNotifyIconW, op, uintptr(unsafe.Pointer(a.nid(ic, flags)))) != 0
}

func (a *trayApp) balloon(ic *trayIcon, title, text string) {
	n := a.nid(ic, nifInfo)
	if trRTL { // right-to-left mark: the shell then lays the balloon text out right to left
		text, title = "‏"+text, "‏"+title
	}
	setUTF16(n.Info[:], text)
	setUTF16(n.InfoTitle[:], title)
	n.InfoFlags = niifWarn
	n.TimeoutVersion = 10000
	call(pShellNotifyIconW, nimModify, uintptr(unsafe.Pointer(n)))
}

// ---- menu ----

// appendItem adds a menu item. No item has a mnemonic: "&" (in a mouse name) is shown as is.
func appendItem(menu uintptr, flags, id uintptr, text string) {
	call(pAppendMenuW, menu, flags, id, uintptr(unsafe.Pointer(utf16(strings.ReplaceAll(text, "&", "&&")))))
}

func settingsExist() bool {
	_, err := os.Stat(config.SettingsPath())
	return err == nil
}

// showMenu: the battery of every mouse (click = read again), Settings…, Exit. id is the
// icon clicked: "Settings…" opens that mouse's page.
func (a *trayApp) showMenu(id uint32) {
	menu := call(pCreatePopupMenu)
	switch {
	case len(a.last.list) > 0:
		for _, st := range a.last.list {
			appendItem(menu, mfString, cmdRefresh, a.line(st))
		}
	case a.last.errText != "":
		appendItem(menu, mfString, cmdRefresh, defaultMouseName+": "+a.last.errText)
	default:
		appendItem(menu, mfString, cmdRefresh, tr.NotConnected)
	}
	appendItem(menu, mfSeparator, 0, "")
	appendItem(menu, mfString, cmdSettings, tr.Settings)
	appendItem(menu, mfSeparator, 0, "")
	appendItem(menu, mfString, cmdExit, tr.Exit)
	call(pSetMenuDefaultItem, menu, cmdSettings, 0) // bold: what a double click opens

	var pt point
	call(pGetCursorPos, uintptr(unsafe.Pointer(&pt)))
	// Per MS docs: foreground first, so the menu closes when the user clicks elsewhere…
	call(pSetForegroundWindow, a.hwnd)
	flags := uintptr(tpmRightButton | tpmReturnCmd | tpmNoNotify)
	if trRTL {
		flags |= tpmLayoutRTL
	}
	cmd := call(pTrackPopupMenu, menu, flags,
		uintptr(pt.X), uintptr(pt.Y), 0, a.hwnd, 0)
	// …and a dummy message after, so a second click opens it again right away.
	call(pPostMessageW, a.hwnd, wmNull, 0, 0)
	call(pDestroyMenu, menu)
	a.command(cmd, a.addrOf(id))
}

// restart starts a new instance (which waits for this one's mutex and reopens the settings
// window) and exits this one, so every window comes up in the newly chosen language.
func (a *trayApp) restart() {
	exe, err := os.Executable()
	if err != nil {
		return // the new language applies at the next start
	}
	cmd := exec.Command(exe, "--after-restart", "--open-settings")
	if err := cmd.Start(); err != nil {
		return
	}
	if pAllowSetForegroundWindow.Find() == nil {
		call(pAllowSetForegroundWindow, uintptr(cmd.Process.Pid)) // so its settings window comes to the front
	}
	cmd.Process.Release()
	a.command(cmdExit, "")
}

func (a *trayApp) command(cmd uintptr, addr string) {
	switch cmd {
	case cmdRefresh:
		a.refresh()
	case cmdSettings:
		showSettings(navTarget{page: pageMouse, addr: addr})
	case cmdExit:
		closeSettings()
		closeSensor()
		call(pDestroyWindow, a.hwnd)
	}
}

// ---- autostart ----

// The installer registers the tray for all users (HKLM Run) as `openmagic-tray.exe
// --autostart`. Each user switches it on or off with a flag of their own: started that
// way, the tray exits at once while the flag is 0. Explorer's StartupApproved list is no
// help here: for HKLM entries it only honours the machine-wide one under HKLM.
const (
	autostartValue = "Autostart" // DWORD under HKCU\Software\openmagic; missing = on
	firstRunValue  = "FirstRunShown"

	// Where versions before the flag switched autostart off (ignored by Explorer).
	approvedKey = `Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run`
)

// isAutostart: the tray is registered to start with Windows, and this user hasn't
// switched that off.
func isAutostart() bool {
	return autostartRegistered() && autostartWanted()
}

// autostartRegistered: the installer's HKLM Run entry is there.
func autostartRegistered() bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	_, _, err = k.GetStringValue(runName)
	return err == nil
}

// autostartWanted is this user's flag (missing = on).
func autostartWanted() bool {
	on, _ := autostartFlag()
	return on
}

// autostartFlag is this user's flag and whether it is set at all (a choice was made).
func autostartFlag() (on, set bool) {
	k, err := registry.OpenKey(registry.CURRENT_USER, langKey, registry.QUERY_VALUE)
	if err != nil {
		return true, false
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue(autostartValue)
	if err != nil {
		return true, false
	}
	return v != 0, true
}

func setAutostart(on bool) error {
	return setUserFlag(autostartValue, on)
}

func setUserFlag(name string, on bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, langKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetDWordValue(name, uint32(boolArg(on)))
}

// migrateAutostart takes over a choice made by an older version (a StartupApproved entry
// that Explorer ignored: "off" becomes the flag) and removes that entry, so Task Manager
// doesn't show a state of its own for it. A flag already set is the user's newer choice
// and is never overwritten. Best effort; a no-op once the entry is gone.
func migrateAutostart() {
	k, err := registry.OpenKey(registry.CURRENT_USER, approvedKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	v, _, err := k.GetBinaryValue(runName)
	if err != nil {
		return
	}
	if _, set := autostartFlag(); !set && len(v) > 0 && v[0]&1 != 0 { // 3 = switched off
		if setAutostart(false) != nil {
			return // keep the old entry until the choice is saved
		}
	}
	k.DeleteValue(runName)
}

// firstRunShown: the settings window already opened by itself once for this user.
func firstRunShown() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, langKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue(firstRunValue)
	return err == nil && v != 0
}
