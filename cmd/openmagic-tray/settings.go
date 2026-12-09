package main

// Settings window: a list on the left — every Magic Mouse, the Bluetooth adapter, general
// options — and the chosen page on the right (mousepage.go, adapter.go, general below).
// A mouse's settings are saved at once (debounced a little while a slider is dragged) into
// its own entry of settings.json; the service re-reads the file every second.

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/PetukhovAlexey/openmagic/internal/config"
	"github.com/PetukhovAlexey/openmagic/internal/device"
)

const (
	wmUser            = 0x0400
	wmHScroll         = 0x0114
	wmCtlColorBtn     = 0x0135
	wmCtlColorListBox = 0x0134
	wmDrawItem        = 0x002B
	wmMeasureItem     = 0x002C
	wmNotify          = 0x004E
	wmCtlColorEdit    = 0x0133
	wmVScroll         = 0x0115
	wmMouseWheel      = 0x020A
	wmMouseHWheel     = 0x020E
	wmSetRedraw       = 0x000B
	sizeMinimized     = 1

	sbVert         = 1
	sbLineUp       = 0
	sbLineDown     = 1
	sbPageUp       = 2
	sbPageDown     = 3
	sbThumbTrack   = 5
	sbTop          = 6
	sbBottom       = 7
	sifRange       = 0x0001
	sifPage        = 0x0002
	sifPos         = 0x0004
	sifTrackPos    = 0x0010
	smCxVScroll    = 2
	rdwInvalidate  = 0x0001
	rdwErase       = 0x0004
	rdwAllChildren = 0x0080
	rdwFrame       = 0x0400

	bsAutoCheckbox = 0x0003
	bsAutoRadio    = 0x0009
	bsMultiline    = 0x2000
	bmGetCheck     = 0x00F0
	bmSetCheck     = 0x00F1
	bnClicked      = 0
	ssRight        = 0x0002

	tbsNoTicks         = 0x0010
	tbsTransparentBkgd = 0x1000
	tbmGetPos          = wmUser
	tbmSetPos          = wmUser + 5
	tbmSetRange        = wmUser + 6
	tbmSetPageSize     = wmUser + 21
	tbmSetLineSize     = wmUser + 23

	iccBarClasses = 0x0004

	cbsDropDownList   = 0x0003
	cbAddString       = 0x0143
	cbGetCurSel       = 0x0147
	cbSetCurSel       = 0x014E
	cbGetDroppedState = 0x0157
	cbnSelChange      = 1
	cbnKillFocus      = 4
	cbnCloseUp        = 8
	cbnSelEndOK       = 9

	lbsOwnerDrawVariable = 0x0020
	lbsHasStrings        = 0x0040
	lbSetItemHeight      = 0x01A0

	esAutoHScroll  = 0x0080
	emLimitText    = 0x00C5
	emSetCueBanner = 0x1501
	enChange       = 0x0300

	odsSelected    = 0x0001
	odsFocus       = 0x0010
	odsNoFocusRect = 0x0200

	diNormal = 0x0003

	spiSetWorkArea = 0x002F // WM_SETTINGCHANGE: the work area changed (the taskbar moved or resized)

	mbYesNo        = 0x0004
	mbIconQuestion = 0x0020
	mbDefButton2   = 0x0100
	idYes          = 6

	timerSettingsSave = 1
	timerSettingsLive = 2
	timerSettingsLang = 3 // a language picked with the keyboard (list closed) applies after a pause
	timerSettingsSvc  = 4 // re-read which mice the service serves
	svcCheckMs        = 2000
	langDelayMs       = 1500
	saveDelayMs       = 250
	nameDelayMs       = 700 // typing a name: save after a pause
	liveFrameMs       = 33  // ~30 fps at most

	settingsStyle   = wsCaption | wsSysMenu | wsMinimizeBox | wsClipChildren // erasing never paints over a control
	settingsExStyle = wsExCtrlParent
)

// Pages.
const (
	pageMouse   = iota // one mouse's settings
	pageNoMice         // how to pair a mouse (no mouse known yet)
	pageAdapter        // the Bluetooth adapter
	pageGeneral        // language, start with Windows
)

// navTarget is what to show: a page and, for pageMouse, which mouse ("" = the first).
type navTarget struct {
	page int
	addr string
}

// Control IDs.
const (
	idInvert = 300 + iota
	idInertia
	idZoneCenter
	idZoneAnywhere
	idMiddle
	idSwipe
	idSwipeUp
	idAutostart
	idDefaults
	idSettingsClose
	idLanguage
	idNav
	idName
	idCopyFrom
	idBannerAction
	idPickIcon
	idSensor
	idUnlock
)

type settingsWindow struct {
	hwnd          uintptr
	font, bold    uintptr
	glyphs        uintptr // icon font for the adapter and general entries
	dpi, fixedDpi uint32
	sideBrush     uintptr
	marks         map[markKey]uintptr // mark icons for the list and the picker, at w.dpi
	markSize      int32               // mark size in the list

	// Navigation.
	nav     uintptr
	items   []navTarget
	mice    []mouseEntry
	file    config.File
	svc     serviceState
	page    int
	addr    string
	navW    int32
	lineH   int32 // a line of w.font
	footerY int32
	pageX   int32 // left edge of the pages

	// The pages live in host, a child window right of the list and above the footer. The
	// window keeps the size of the largest page; where that is taller than the monitor's
	// work area, the window is cut to it and host scrolls (the footer stays in view).
	host      uintptr
	hostX     int32
	scrollY   int32 // scroll position of the pages
	scrollMax int32 // 0: everything fits, no scroll bar
	focus     uintptr
	saved     uintptr // the control that had the keyboard focus when the window was deactivated
	mon       uintptr // the monitor the layout was made for
	stale     bool    // the work area changed while minimized: lay out again when restored

	live      bool // a real window (not a snapshot): show live touches while they can be seen
	minimized bool

	mp mousePage
	ad adapterPage

	// The pairing hint.
	hintHead, hintText uintptr

	// General page.
	genHead, langLabel, lang, autostart uintptr
	autostartNote                       uintptr // the installer's autostart entry is missing
	autostartMissing                    bool
	langCodes                           []string
	langPending                         bool // timerSettingsLang runs: a choice not saved yet
	restarting                          bool

	// Footer.
	status, copyFrom, defaults, sensor, use, release, close uintptr
}

var (
	setWin            *settingsWindow
	settingsClassOnce sync.Once
	settingsClass     *uint16
	surfaceClass      *uint16
	pickerClass       *uint16
	previewClass      *uint16
	hostClass         *uint16
	wheelSubclass     uintptr // forwardWheel's subclass procedure
)

func registerSettingsClass() {
	settingsClassOnce.Do(func() {
		if pInitCommonControlsEx.Find() == nil {
			icc := struct{ Size, ICC uint32 }{8, iccBarClasses}
			call(pInitCommonControlsEx, uintptr(unsafe.Pointer(&icc)))
		}
		reg := func(name string, proc func(hwnd, msgID, wp, lp uintptr) uintptr, bg uintptr) *uint16 {
			cls := utf16(name)
			wc := wndClassEx{
				WndProc:    windows.NewCallback(proc),
				Instance:   moduleHandle(),
				Cursor:     call(pLoadCursorW, 0, idcArrow),
				Background: bg,
				ClassName:  cls,
			}
			wc.Size = uint32(unsafe.Sizeof(wc))
			call(pRegisterClassExW, uintptr(unsafe.Pointer(&wc)))
			return cls
		}
		settingsClass = reg("openmagic.settings", settingsWndProc, colorWindow+1) // icon: setAppIcons
		hostClass = reg("openmagic.settings.pages", hostWndProc, 0)
		surfaceClass = reg("openmagic.settings.surface", surfaceWndProc, 0)
		pickerClass = reg("openmagic.settings.icons", pickerWndProc, 0)
		previewClass = reg("openmagic.settings.preview", pictureWndProc, 0)
		wheelSubclass = windows.NewCallback(wheelSubclassProc)
	})
}

// forwardWheel makes a slider or a drop-down list ignore the wheel: it scrolls the pages
// instead (or nothing), never the value. A Magic Mouse scrolls at the slightest touch, and
// a setting changed by it goes unnoticed; the keyboard and the pointer still change it.
func forwardWheel(h uintptr) {
	if pSetWindowSubclass.Find() == nil {
		call(pSetWindowSubclass, h, wheelSubclass, 1, 0)
	}
}

func wheelSubclassProc(hwnd, msgID, wp, lp, id, data uintptr) uintptr {
	switch uint32(msgID) {
	case wmMouseWheel, wmMouseHWheel:
		if call(pSendMessageW, hwnd, cbGetDroppedState, 0, 0) != 0 {
			break // an open drop-down list scrolls itself (a slider answers 0 here)
		}
		if w := setWin; w != nil && uint32(msgID) == wmMouseWheel {
			call(pSendMessageW, w.host, msgID, wp, lp)
		}
		return 0
	case wmNcDestroy:
		call(pRemoveWindowSubclass, hwnd, wheelSubclass, id)
	}
	return call(pDefSubclassProc, hwnd, msgID, wp, lp)
}

// showSettings opens the single settings window on a page, or brings it to the front there.
func showSettings(t navTarget) {
	if setWin != nil && call(pIsWindow, setWin.hwnd) != 0 {
		if call(pIsIconic, setWin.hwnd) != 0 {
			call(pShowWindow, setWin.hwnd, swRestore)
		}
		setWin.navigate(t)
		call(pSetForegroundWindow, setWin.hwnd)
		return
	}
	w := createSettings(0, 0, t)
	if w == nil {
		return
	}
	w.live = true
	w.updateLive()
	call(pSetTimer, w.hwnd, timerSettingsSvc, svcCheckMs, 0)
	call(pShowWindow, w.hwnd, swShow)
	call(pSetForegroundWindow, w.hwnd)
}

func closeSettings() {
	if setWin != nil && call(pIsWindow, setWin.hwnd) != 0 {
		call(pDestroyWindow, setWin.hwnd)
	}
}

// flushSettings saves at once what the settings window would save a moment later (a
// mouse's change, a language picked with the keyboard): the session is ending. A new
// language applies at the next start.
func flushSettings() {
	if w := setWin; w != nil && call(pIsWindow, w.hwnd) != 0 {
		w.saveNow()
		if w.langPending {
			w.applyLanguage(false)
		}
	}
}

// settingsDialogMessage gives the settings window keyboard navigation (Tab, arrows, Esc).
func settingsDialogMessage(m *msg) bool {
	w := setWin
	if w == nil || call(pIsDialogMessageW, w.hwnd, uintptr(unsafe.Pointer(m))) == 0 {
		return false
	}
	if f := call(pGetFocus); f != w.focus { // Tab may have moved to a control scrolled out of view
		w.focus = f
		w.scrollIntoView(f)
	}
	return true
}

// createSettings creates the window hidden. owner is 0 except for the off-screen snapshot;
// dpi forces a layout DPI (snapshot only), 0 = the window's own.
func createSettings(owner uintptr, dpi uint32, t navTarget) *settingsWindow {
	registerSettingsClass()
	w := &settingsWindow{fixedDpi: dpi, marks: map[markKey]uintptr{}}
	w.mp.hints = map[uintptr]bool{}
	w.mp.noFile = !settingsExist()
	setWin = w
	hwnd := call(pCreateWindowExW, rtlExStyle(settingsExStyle), uintptr(unsafe.Pointer(settingsClass)),
		uintptr(unsafe.Pointer(utf16(tr.SettingsTitle))), settingsStyle,
		cwUseDefault, cwUseDefault, 800, 600, owner, 0, moduleHandle(), 0)
	if hwnd == 0 {
		setWin = nil
		return nil
	}
	w.hwnd = hwnd
	var parent uintptr
	child := func(class, text string, style, id uintptr) uintptr {
		return call(pCreateWindowExW, 0, uintptr(unsafe.Pointer(utf16(class))), uintptr(unsafe.Pointer(utf16(text))),
			wsChild|style, 0, 0, 10, 10, parent, id, moduleHandle(), 0)
	}
	// Creation order is the Tab order: the list, the pages (in host), the footer.
	parent = hwnd
	w.nav = child("LISTBOX", "", wsVisible|wsTabStop|wsGroup|wsVScroll|lbsNotify|lbsNoIntegralHeight|lbsOwnerDrawVariable|lbsHasStrings, idNav)
	// Clipping its controls: erasing the pages must not paint over sliders that are not
	// invalidated with them (they stayed blank until something else repainted them).
	w.host = call(pCreateWindowExW, wsExCtrlParent, uintptr(unsafe.Pointer(hostClass)), 0,
		wsChild|wsVisible|wsClipChildren, 0, 0, 10, 10, hwnd, 0, moduleHandle(), 0)
	parent = w.host
	w.createMousePage(child)
	w.hintHead = child("STATIC", defaultMouseName, ssLeft|ssNoPrefix, 0)
	w.hintText = child("STATIC", tr.NoMiceHint, ssLeft|ssNoPrefix, 0)
	w.createAdapterPage(child)
	w.genHead = child("STATIC", tr.NavGeneral, ssLeft|ssNoPrefix, 0)
	w.langLabel = child("STATIC", tr.Language, ssLeft|ssNoPrefix, 0)
	w.lang = child("COMBOBOX", "", wsTabStop|wsGroup|wsVScroll|cbsDropDownList, idLanguage)
	forwardWheel(w.lang)
	w.fillLanguages()
	w.autostart = child("BUTTON", tr.Autostart, wsTabStop|wsGroup|bsAutoCheckbox, idAutostart)
	w.autostartNote = child("STATIC", tr.AutostartMissing, ssLeft|ssNoPrefix, 0)
	w.mp.hints[w.autostartNote] = true
	w.updateAutostart()

	parent = hwnd
	w.status = child("STATIC", "", wsVisible|ssLeft|ssNoPrefix, 0)
	w.use = child("BUTTON", tr.WizardUse, wsTabStop|wsGroup|bsPush, idUse)
	w.release = child("BUTTON", tr.WizardRelease, wsTabStop|bsPush, idRelease)
	w.copyFrom = child("BUTTON", tr.CopyFrom, wsTabStop|wsGroup|bsPush, idCopyFrom)
	w.defaults = child("BUTTON", tr.Defaults, wsTabStop|bsPush, idDefaults)
	w.sensor = child("BUTTON", tr.Sensor, wsTabStop|bsPush, idSensor)
	w.close = child("BUTTON", tr.SettingsClose, wsVisible|wsTabStop|wsGroup|bsPush, idSettingsClose)

	w.loadMice()
	w.fillNav()
	if dpi == 0 {
		dpi = dpiForWindow(hwnd)
	}
	w.applyDpi(dpi)
	w.navigate(t)
	setAppIcons(hwnd, dpi)
	// Centre on the monitor's work area.
	var wr rect
	call(pGetWindowRect, hwnd, uintptr(unsafe.Pointer(&wr)))
	ww, wh := wr.Right-wr.Left, wr.Bottom-wr.Top
	var mi monitorInfo
	mi.Size = uint32(unsafe.Sizeof(mi))
	if mon := call(pMonitorFromWindow, hwnd, monitorDefaultToNearest); mon != 0 && call(pGetMonitorInfoW, mon, uintptr(unsafe.Pointer(&mi))) != 0 {
		x := mi.Work.Left + max(0, (mi.Work.Right-mi.Work.Left-ww)/2)
		y := mi.Work.Top + max(0, (mi.Work.Bottom-mi.Work.Top-wh)/2)
		call(pSetWindowPos, hwnd, 0, uintptr(x), uintptr(y), 0, 0, swpNoZOrder|swpNoActivate|swpNoSize)
	}
	w.mon = call(pMonitorFromWindow, hwnd, monitorDefaultToNearest)
	return w
}

// ---- the mouse list ----

// loadMice reads the paired mice and the tray's latest battery state.
func (w *settingsWindow) loadMice() {
	paired := pairedMice()
	var bats []batteryState
	if app != nil {
		bats = app.last.list
	} else if snapshotMice != nil {
		paired, bats, _ = snapshotMice()
	}
	w.svc = readServiceState()
	w.file = loadMiceFile(knownAddrs(paired, bats))
	w.mice = buildMice(paired, bats, w.file, w.svc)
}

// checkService re-reads the service's state (timer, every few seconds while the window is
// open) and redraws the list and the banner when a mouse changed hands.
func (w *settingsWindow) checkService() {
	svc := readServiceState()
	same := svc.running == w.svc.running && svc.problem == w.svc.problem && len(svc.served) == len(w.svc.served)
	for a := range svc.served {
		same = same && w.svc.served[a]
	}
	if same {
		return
	}
	w.loadMice()
	w.fillNav()
	if w.page == pageMouse {
		w.layout() // the status card may have changed size
	}
}

// fillNav puts the list entries in the list box: the mice (or the pairing hint), the
// adapter, general.
func (w *settingsWindow) fillNav() {
	var items []navTarget
	for _, m := range w.mice {
		items = append(items, navTarget{pageMouse, m.Addr})
	}
	if len(items) == 0 {
		items = append(items, navTarget{page: pageNoMice})
	}
	items = append(items, navTarget{page: pageAdapter}, navTarget{page: pageGeneral})
	same := len(items) == len(w.items)
	for i := 0; same && i < len(items); i++ {
		same = items[i] == w.items[i]
	}
	if same {
		call(pInvalidateRect, w.nav, 0, 1)
		return
	}
	w.items = items
	call(pSendMessageW, w.nav, lbResetContent, 0, 0)
	for i := range items {
		title, _ := w.itemText(i)
		call(pSendMessageW, w.nav, lbAddString, 0, uintptr(unsafe.Pointer(utf16(title))))
	}
	w.selectNav()
}

func (w *settingsWindow) selectNav() {
	for i, it := range w.items {
		if it.page == w.page && (it.page != pageMouse || it.addr == w.addr) {
			call(pSendMessageW, w.nav, lbSetCurSel, uintptr(i), 0)
			return
		}
	}
}

// miceChanged: the tray read the batteries again (a mouse may have come or gone).
func (w *settingsWindow) miceChanged() {
	w.loadMice()
	w.fillNav()
	if w.page == pageMouse {
		w.layout() // the status card and the about lines
	}
	if w.page == pageMouse && w.mouse() == nil || w.page == pageNoMice && len(w.mice) > 0 {
		w.navigate(navTarget{page: pageMouse})
	}
}

func (w *settingsWindow) mouse() *mouseEntry {
	for i := range w.mice {
		if w.mice[i].Addr == w.addr {
			return &w.mice[i]
		}
	}
	return nil
}

func (w *settingsWindow) several() bool { return len(w.mice) > 1 }

// itemText is an entry's lines: the title and one or (for a mouse) two in gray — the
// address, charge and forecast, then who drives it.
func (w *settingsWindow) itemText(i int) (string, []string) {
	it := w.items[i]
	switch it.page {
	case pageNoMice:
		return defaultMouseName, []string{tr.NoMice}
	case pageAdapter:
		if adapterMissing() {
			return tr.NavAdapter, []string{tr.AdapterNotSetUp}
		}
		if n := w.ad.selectedName(); n != "" {
			return tr.NavAdapter, []string{n}
		}
		return tr.NavAdapter, []string{tr.AdapterSetUp}
	case pageGeneral:
		return tr.NavGeneral, []string{tr.GeneralSub}
	}
	name := nameOf(w.file, it.addr)
	if name == "" {
		name = defaultMouseName
	}
	sub, state := shortAddr(it.addr), ""
	for _, m := range w.mice {
		if m.Addr != it.addr {
			continue
		}
		switch {
		case m.Legacy:
			state = tr.NotSupported
		case m.state() != stateOff:
			if m.Connected && m.St.ok() {
				sub += " · " + strconv.Itoa(m.St.Percent) + "%"
				if m.LeftOK {
					sub += " · " + leftText(m.Left)
				}
			}
			state = stateText(m.state(), false)
		case m.Paired:
			state = tr.MouseOff
		default:
			state = tr.MouseUnpaired
		}
	}
	return name, []string{sub, state}
}

// stateColor is the accent of a mouse's state: green (openmagic), amber (Windows), gray.
func stateColor(s mouseState) color {
	switch s {
	case stateOpenmagic:
		return color{16, 140, 60}
	case stateWindows:
		return color{215, 125, 0}
	}
	return color{150, 150, 150}
}

// mouseIcon is a mouse drawn in its colour with its symbol (kind 0), or a symbol alone
// (kind 1, the picker), at the given size, cached for this DPI.
func (w *settingsWindow) mouseIcon(kind, symbol int, look mouseLook, faded bool, size int32) uintptr {
	key := markKey{kind, symbol, look, faded, size}
	if h, ok := w.marks[key]; ok {
		return h
	}
	ink := inkColor(windowIsDark())
	pix := renderSymbol(int(size), symbol, ink)
	if kind == 0 {
		pix = renderModelIcon(int(size), look, symbol, ink, faded)
	}
	h := makeIconPixels(int(size), pix)
	w.marks[key] = h
	return h
}

// windowIsDark: the window background is dark (a dark high-contrast theme).
func windowIsDark() bool {
	c := sysColor(colorWindow)
	return int(c.R)*299+int(c.G)*587+int(c.B)*114 < 128*1000
}

type markKey struct {
	kind, symbol int
	look         mouseLook
	faded        bool
	size         int32
}

func (w *settingsWindow) dropMarks() {
	for _, h := range w.marks {
		call(pDestroyIcon, h)
	}
	clear(w.marks)
}

type drawItemStruct struct {
	CtlType, CtlID, ItemID, ItemAction, ItemState uint32
	HwndItem, DC                                  uintptr
	RcItem                                        rect
	ItemData                                      uintptr
}

type measureItemStruct struct {
	CtlType, CtlID, ItemID, ItemWidth, ItemHeight uint32
	ItemData                                      uintptr
}

// drawNavItem paints one list entry: icon, name, a second line in gray.
func (w *settingsWindow) drawNavItem(d *drawItemStruct) {
	i := int(int32(d.ItemID))
	if i < 0 || i >= len(w.items) {
		return
	}
	s := w.s96
	dc, r := d.DC, d.RcItem
	side := w.sideColor()
	fillRect(dc, r, side)
	it := w.items[i]
	if i > 0 && it.page == pageAdapter { // a line between the mice and the rest
		fillRect(dc, rect{r.Left + s(12), r.Top, r.Right - s(12), r.Top + max(1, s(1))}, blend(side, sysColor(colorBtnShadow), 120))
	}
	if d.ItemState&odsSelected != 0 {
		sel := rect{r.Left + s(4), r.Top + s(3), r.Right - s(4), r.Bottom - s(3)}
		br := call(pCreateSolidBrush, blend(side, sysColor(colorHighlight), 45).ref())
		oldBr := call(pSelectObject, dc, br)
		oldPen := call(pSelectObject, dc, call(pGetStockObject, nullPen))
		call(pRoundRect, dc, uintptr(sel.Left), uintptr(sel.Top), uintptr(sel.Right+1), uintptr(sel.Bottom+1), uintptr(s(8)), uintptr(s(8)))
		call(pSelectObject, dc, oldBr)
		call(pSelectObject, dc, oldPen)
		call(pDeleteObject, br)
		pill := (sel.Bottom - sel.Top) * 3 / 10
		fillRect(dc, rect{sel.Left, sel.Top + pill, sel.Left + max(2, s(3)), sel.Bottom - pill}, sysColor(colorHighlight))
		if d.ItemState&odsFocus != 0 && d.ItemState&odsNoFocusRect == 0 {
			fr := rect{sel.Left + 1, sel.Top + 1, sel.Right - 1, sel.Bottom - 1}
			call(pDrawFocusRect, dc, uintptr(unsafe.Pointer(&fr)))
		}
	}
	title, sub := w.itemText(i)
	faded := false
	ix := r.Left + s(16)
	iy := r.Top + (r.Bottom-r.Top-w.markSize)/2
	switch it.page {
	case pageAdapter, pageGeneral:
		glyph := "" // Bluetooth
		if it.page == pageGeneral {
			glyph = "" // Settings
		}
		old := call(pSelectObject, dc, w.glyphs)
		call(pSetBkMode, dc, transparent)
		call(pSetTextColor, dc, sysColor(colorWindowText).ref())
		drawText(dc, glyph, rect{ix, iy, ix + w.markSize, iy + w.markSize}, dtCenter|dtVCenter|dtSingleLine|dtNoPrefix)
		call(pSelectObject, dc, old)
	default:
		symbol, look := 0, lookWhite
		if it.page == pageMouse {
			symbol = w.file.For(it.addr).Icon
			for _, m := range w.mice {
				if m.Addr == it.addr {
					faded, look = !m.Paired || m.Legacy, lookOf(m)
				}
			}
		}
		call(pDrawIconEx, dc, uintptr(ix), uintptr(iy), w.mouseIcon(0, symbol, look, faded, w.markSize), uintptr(w.markSize), uintptr(w.markSize), 0, 0, diNormal)
		if it.page == pageMouse {
			// State badge on the mark's lower corner, ringed in the background colour; the
			// second line says the same in words.
			st := stateOff
			for _, m := range w.mice {
				if m.Addr == it.addr {
					st = m.state()
				}
			}
			bg := side
			if d.ItemState&odsSelected != 0 {
				bg = blend(side, sysColor(colorHighlight), 45)
			}
			b := s(11)
			x0, y0 := ix+w.markSize-b+s(3), iy+w.markSize-b+s(1)
			br := call(pCreateSolidBrush, stateColor(st).ref())
			pen := call(pCreatePen, psSolid, uintptr(max(2, s(2))), bg.ref())
			oldBr, oldPen := call(pSelectObject, dc, br), call(pSelectObject, dc, pen)
			call(pEllipse, dc, uintptr(x0), uintptr(y0), uintptr(x0+b), uintptr(y0+b))
			call(pSelectObject, dc, oldBr)
			call(pSelectObject, dc, oldPen)
			call(pDeleteObject, br)
			call(pDeleteObject, pen)
		}
	}
	tx := ix + w.markSize + s(10)
	_, lineH := w.measure("Ag", 0, w.font)
	ty := r.Top + (r.Bottom-r.Top-int32(1+len(sub))*lineH)/2
	oldFont := call(pSelectObject, dc, w.font)
	call(pSetBkMode, dc, transparent)
	tc := sysColor(colorWindowText)
	if faded {
		tc = sysColor(colorGrayText)
	}
	call(pSetTextColor, dc, tc.ref())
	const dtEndEllipsis = 0x8000
	drawText(dc, title, rect{tx, ty, r.Right - s(10), ty + lineH}, rtlText(dtSingleLine|dtNoPrefix|dtEndEllipsis))
	call(pSetTextColor, dc, sysColor(colorGrayText).ref())
	for _, line := range sub {
		ty += lineH
		drawText(dc, line, rect{tx, ty, r.Right - s(10), ty + lineH}, rtlText(dtSingleLine|dtNoPrefix|dtEndEllipsis))
	}
	call(pSelectObject, dc, oldFont)
}

// itemHeight: a mouse has three lines, the other entries two.
func (w *settingsWindow) itemHeight(i int) int32 {
	lines := int32(2)
	if i >= 0 && i < len(w.items) && w.items[i].page == pageMouse {
		lines = 3
	}
	return max(w.markSize+w.s96(16), lines*max(w.lineH, 15)+w.s96(14))
}

// sideColor is the list's background: a shade between the window and the button face.
func (w *settingsWindow) sideColor() color {
	return blend(sysColor(colorWindow), sysColor(colorBtnFace), 150)
}

// ---- pages ----

// navigate shows a page; a mouse's pending changes are saved first.
func (w *settingsWindow) navigate(t navTarget) {
	w.saveNow()
	if t.page == pageMouse {
		found := false
		for _, m := range w.mice {
			found = found || m.Addr == t.addr
		}
		switch {
		case found:
		case len(w.mice) > 0:
			t.addr = w.mice[0].Addr
		case adapterMissing():
			t = navTarget{page: pageAdapter}
		default:
			t = navTarget{page: pageGeneral}
		}
	}
	if t.page != pageMouse {
		t.addr = ""
	}
	// The keyboard focus on a control about to be hidden (the banner's button that leads
	// here) would be lost: the list holds it meanwhile, then the new page's first control.
	refocus := false
	if f := call(pGetFocus); t.page != w.page && f != 0 && call(pIsChild, w.host, f) != 0 {
		call(pSetFocus, w.nav)
		refocus = true
	}
	if t.page != w.page || t.addr != w.addr {
		w.mp.unlocked = false // every visit to a mouse starts locked
		w.scrollY = 0
	}
	w.page, w.addr = t.page, t.addr
	if w.page == pageMouse {
		w.mp.s = w.file.For(w.addr)
		w.mp.s.Name = cleanName(w.mp.s.Name) // shown cleaned, saved cleaned with the next change
		w.syncMouse()
	}
	show := func(on bool, hs ...uintptr) {
		for _, h := range hs {
			if on {
				call(pShowWindow, h, swShowNoActivate)
			} else {
				call(pShowWindow, h, swHide)
			}
		}
	}
	show(w.page == pageMouse, w.mouseControls()...)
	show(w.page == pageMouse, w.copyFrom, w.defaults, w.sensor)
	show(w.page == pageNoMice, w.hintHead, w.hintText)
	show(w.page == pageAdapter, w.adapterControls()...)
	show(w.page == pageAdapter, w.use, w.release)
	show(w.page == pageGeneral, w.genHead, w.langLabel, w.lang, w.autostart)
	show(w.page == pageGeneral && w.autostartMissing, w.autostartNote)
	w.selectNav()
	if w.page == pageAdapter && !w.ad.loaded && !w.ad.loading {
		w.adapterReload()
	}
	w.layout()
	if w.page == pageAdapter {
		w.adapterUpdate() // list and empty state: shown or not
	}
	call(pInvalidateRect, w.hwnd, 0, 1)
	call(pInvalidateRect, w.host, 0, 1)
	w.updateLive()
	if refocus {
		call(pSetFocus, w.firstControl())
	}
}

// firstControl is where the keyboard goes on the page shown: its first control that can
// take it, else the list.
func (w *settingsWindow) firstControl() uintptr {
	var list []uintptr
	switch w.page {
	case pageMouse:
		list = []uintptr{w.mp.bannerBtn, w.mp.unlockBtn, w.mp.name}
	case pageAdapter:
		list = []uintptr{w.ad.list}
	case pageGeneral:
		list = []uintptr{w.lang, w.autostart}
	}
	for _, h := range list {
		if call(pIsWindowVisible, h) != 0 && call(pIsWindowEnabled, h) != 0 {
			return h
		}
	}
	return w.nav
}

// restoreFocus gives the keyboard back to the control that had it when the window was
// deactivated, or to the page's first control when that one is gone or hidden by now.
func (w *settingsWindow) restoreFocus() {
	f := w.saved
	if f == 0 || call(pIsWindow, f) == 0 || call(pIsChild, w.hwnd, f) == 0 ||
		call(pIsWindowVisible, f) == 0 || call(pIsWindowEnabled, f) == 0 {
		f = w.firstControl()
	}
	call(pSetFocus, f)
	w.focus = f
	w.scrollIntoView(f)
}

// relayout lays the window out again for its monitor's work area as it is now (another
// monitor, resolution or taskbar); a minimized window does it once restored.
func (w *settingsWindow) relayout() {
	w.mon = call(pMonitorFromWindow, w.hwnd, monitorDefaultToNearest)
	if w.minimized {
		w.stale = true
		return
	}
	w.layout()
}

// updateLive runs the live touches (the monitor feed and the redraw timer) only while
// they can be seen: on a mouse page of a window that is not minimized.
func (w *settingsWindow) updateLive() {
	on := w.live && w.page == pageMouse && !w.minimized
	switch {
	case on && w.mp.feed == nil:
		w.mp.feed = startFeed()
		call(pSetTimer, w.hwnd, timerSettingsLive, liveFrameMs, 0)
	case !on && w.mp.feed != nil:
		call(pKillTimer, w.hwnd, timerSettingsLive)
		w.mp.feed.stop()
		w.mp.feed = nil
	}
}

// ---- layout ----

func (w *settingsWindow) applyDpi(dpi uint32) {
	w.dpi = dpi
	oldFont, oldBold, oldGlyphs := w.font, w.bold, w.glyphs
	w.font = uiFont(dpi)
	w.bold = uiFontStyled(dpi, fwBold, 1.1)
	w.dropMarks()
	w.markSize = w.s96(24)
	w.glyphs = glyphFont(int32(float64(w.markSize) * 0.8))
	for _, c := range w.allControls() {
		f := w.font
		if w.isHead(c) {
			f = w.bold
		}
		call(pSendMessageW, c, wmSetFont, f, 1)
	}
	for _, f := range []uintptr{oldFont, oldBold, oldGlyphs} {
		if f != 0 {
			call(pDeleteObject, f)
		}
	}
	_, lineH := w.measure("Ag", 0, w.font)
	w.lineH = lineH
	for i := range w.items {
		call(pSendMessageW, w.nav, lbSetItemHeight, uintptr(i), uintptr(w.itemHeight(i)))
	}
	w.layout()
}

// glyphFont is the icon font of Windows 11 (Segoe Fluent Icons) or 10 (Segoe MDL2 Assets).
func glyphFont(px int32) uintptr {
	for _, face := range []string{"Segoe Fluent Icons", "Segoe MDL2 Assets"} {
		f := createFontFace(face, px, false, antialiasedQuality)
		if fontIs(f, face) {
			return f
		}
		call(pDeleteObject, f)
	}
	return createFontFace("Segoe MDL2 Assets", px, false, antialiasedQuality)
}

// fontIs: GDI gave the font face asked for (not a substitute).
func fontIs(font uintptr, face string) bool {
	dc := call(pCreateCompatibleDC, 0)
	defer call(pDeleteDC, dc)
	old := call(pSelectObject, dc, font)
	defer call(pSelectObject, dc, old)
	buf := make([]uint16, 64)
	call(pGetTextFaceW, dc, uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])))
	return windows.UTF16ToString(buf) == face
}

func (w *settingsWindow) allControls() []uintptr {
	list := append([]uintptr{w.nav}, w.mouseControls()...)
	list = append(list, w.hintHead, w.hintText)
	list = append(list, w.adapterControls()...)
	return append(list, w.genHead, w.langLabel, w.lang, w.autostart, w.autostartNote,
		w.status, w.use, w.release, w.copyFrom, w.defaults, w.sensor, w.close)
}

func (w *settingsWindow) isHead(h uintptr) bool {
	return h == w.hintHead || h == w.genHead || h == w.ad.head || w.mp.isHead(h)
}

// measure returns the size of text wrapped to width (0 = single line) in the given font.
func (w *settingsWindow) measure(text string, width int32, font uintptr) (int32, int32) {
	if text == "" {
		text = " "
	}
	dc := call(pGetDC, w.hwnd)
	old := call(pSelectObject, dc, font)
	r := rect{0, 0, width, 0}
	measureText(dc, text, &r)
	call(pSelectObject, dc, old)
	call(pReleaseDC, w.hwnd, dc)
	return r.Right - r.Left, r.Bottom - r.Top
}

func (w *settingsWindow) s96(v float64) int32 { return int32(v*float64(w.dpi)/96 + 0.5) }

func place(h uintptr, x, y, wd, ht int32) {
	call(pSetWindowPos, h, 0, uintptr(x), uintptr(y), uintptr(wd), uintptr(ht), swpNoZOrder|swpNoActivate)
}

func (w *settingsWindow) statusText() string {
	if w.page != pageMouse {
		return ""
	}
	switch {
	case w.mp.saveErr != "":
		return tr.SaveFailed + w.mp.saveErr
	case w.mp.noFile:
		return tr.NotSetUp
	}
	return ""
}

// navWidth fits the widest entry, within limits (longer names are cut with an ellipsis).
func (w *settingsWindow) navWidth() int32 {
	s := w.s96
	widest := int32(0)
	for i := range w.items {
		a, lines := w.itemText(i)
		wa, _ := w.measure(a, 0, w.font)
		widest = max(widest, wa)
		for _, l := range lines {
			wb, _ := w.measure(l, 0, w.font)
			widest = max(widest, wb)
		}
	}
	return max(s(190), min(s(215), s(16)+w.markSize+s(10)+widest+s(14)))
}

// layout places every page (the window keeps the size of the largest one, cut to the
// work area), the list and the footer of the current page.
func (w *settingsWindow) layout() {
	s := w.s96
	margin, gap := s(16), s(8)
	_, lineH := w.measure("Ag", 0, w.font)
	w.navW = w.navWidth()
	w.hostX = w.navW + max(1, s(1))
	w.pageX = w.hostX + s(20)
	// The pages in host's coordinates, moved up by the scroll position.
	x, top := w.pageX-w.hostX, margin-w.scrollY
	right, bottom := w.layoutMouse(x, top)
	pageW := right - x
	bottom = max(bottom, w.layoutHint(x, top, pageW))
	bottom = max(bottom, w.layoutAdapter(x, top, pageW))
	bottom = max(bottom, w.layoutGeneral(x, top, pageW))
	contentH := bottom + w.scrollY + s(4) // host's height when nothing scrolls
	cw := right + w.hostX + margin

	// Footer: the status on the left, the page's buttons and Close on the right. The
	// window is wide enough for the buttons of every page.
	btnH := max(s(26), lineH+s(10))
	type button struct {
		h    uintptr
		text string
		wd   int32
	}
	mk := func(list ...button) ([]button, int32) {
		total := int32(0)
		for i := range list {
			tw, _ := w.measure(list[i].text, 0, w.font)
			list[i].wd = max(s(88), tw+s(24))
			total += list[i].wd + gap
		}
		return list, total
	}
	closeB := button{h: w.close, text: tr.SettingsClose}
	mouseBtns, mouseW := mk(closeB, button{h: w.defaults, text: tr.Defaults}, button{h: w.copyFrom, text: tr.CopyFrom}, button{h: w.sensor, text: tr.Sensor})
	adapterBtns, adapterW := mk(closeB, button{h: w.release, text: tr.WizardRelease}, button{h: w.use, text: tr.WizardUse})
	otherBtns, otherW := mk(closeB)
	cw = max(cw, margin+s(160)+max(mouseW, adapterW)+margin)
	btns, btnsW := otherBtns, otherW
	switch w.page {
	case pageMouse:
		btns, btnsW = mouseBtns, mouseW
	case pageAdapter:
		btns, btnsW = adapterBtns, adapterW
	}
	status := w.statusText()
	sh := max(lineH, fitText(w.hwnd, w.status, w.font, status, cw-margin-btnsW-margin))
	rowH := max(btnH, sh)
	footerH := s(10) + rowH + s(10)

	// Taller than the work area: host gets what is left above the footer, and a scroll bar.
	hostH := contentH
	work := w.workArea()
	workH := work.Bottom - work.Top
	if _, wh := windowSizeForStyle(cw, contentH+footerH, w.dpi, settingsStyle, rtlExStyle(settingsExStyle)); workH > 0 && wh > workH {
		hostH = max(s(160), contentH-(wh-workH))
	}
	if scrollMax := contentH - hostH; w.scrollY > scrollMax {
		w.scrollY = max(0, scrollMax)
		w.layout() // the pages again, at the new position
		return
	}
	w.scrollMax = contentH - hostH
	if w.scrollMax > 0 {
		cw += w.metric(smCxVScroll)
	}
	w.footerY = hostH
	y := w.footerY + s(10)
	statusW := cw - margin - btnsW - margin
	place(w.status, margin, y+(rowH-sh)/2, statusW, sh)
	x = cw - margin
	for _, b := range btns {
		x -= b.wd
		place(b.h, x, y+(rowH-btnH)/2, b.wd, btnH)
		x -= gap
	}
	y += rowH + s(10)

	place(w.nav, 0, 0, w.navW, w.footerY)
	place(w.host, w.hostX, 0, cw-w.hostX, hostH)
	si := scrollInfo{Mask: sifRange | sifPage | sifPos, Max: contentH - 1, Page: uint32(hostH), Pos: w.scrollY}
	si.Size = uint32(unsafe.Sizeof(si))
	call(pSetScrollInfo, w.host, sbVert, uintptr(unsafe.Pointer(&si)), 1) // a page as large as the range hides the bar
	ww, wh := windowSizeForStyle(cw, y, w.dpi, settingsStyle, rtlExStyle(settingsExStyle))
	call(pSetWindowPos, w.hwnd, 0, 0, 0, uintptr(ww), uintptr(wh), swpNoZOrder|swpNoActivate|swpNoMove)
	// Grown past the bottom of the work area (a longer status, another DPI): move it up.
	var wr rect
	call(pGetWindowRect, w.hwnd, uintptr(unsafe.Pointer(&wr)))
	if workH > 0 && wr.Bottom > work.Bottom && w.fixedDpi == 0 {
		call(pSetWindowPos, w.hwnd, 0, uintptr(wr.Left), uintptr(max(work.Top, work.Bottom-wh)), 0, 0, swpNoZOrder|swpNoActivate|swpNoSize)
	}
	call(pInvalidateRect, w.hwnd, 0, 1)
	call(pInvalidateRect, w.host, 0, 1)
	w.updateBanner()
}

type scrollInfo struct {
	Size, Mask uint32
	Min, Max   int32
	Page       uint32
	Pos        int32
	TrackPos   int32
}

// workArea is the work area of the window's monitor (empty if unknown).
func (w *settingsWindow) workArea() rect {
	var mi monitorInfo
	mi.Size = uint32(unsafe.Sizeof(mi))
	if mon := call(pMonitorFromWindow, w.hwnd, monitorDefaultToNearest); mon == 0 || call(pGetMonitorInfoW, mon, uintptr(unsafe.Pointer(&mi))) == 0 {
		return rect{}
	}
	return mi.Work
}

// metric is a system metric at the window's DPI.
func (w *settingsWindow) metric(i uintptr) int32 {
	if pGetSystemMetricsForDpi.Find() == nil {
		if v := int32(call(pGetSystemMetricsForDpi, i, uintptr(w.dpi))); v > 0 {
			return v
		}
	}
	return int32(call(pGetSystemMetrics, i))
}

// scrollTo scrolls the pages to y (clamped) and lays them out there.
func (w *settingsWindow) scrollTo(y int32) {
	y = max(0, min(w.scrollMax, y))
	if y == w.scrollY {
		return
	}
	w.scrollY = y
	call(pSendMessageW, w.host, wmSetRedraw, 0, 0)
	w.layout()
	call(pSendMessageW, w.host, wmSetRedraw, 1, 0)
	call(pRedrawWindow, w.host, 0, 0, rdwInvalidate|rdwErase|rdwAllChildren|rdwFrame)
}

// scrollIntoView scrolls a control of the pages that got the focus into view.
func (w *settingsWindow) scrollIntoView(h uintptr) {
	if w.scrollMax == 0 || h == 0 || call(pGetParent, h) != w.host {
		return
	}
	var hr, cr rect
	call(pGetWindowRect, w.host, uintptr(unsafe.Pointer(&hr)))
	call(pGetWindowRect, h, uintptr(unsafe.Pointer(&cr)))
	top, bottom, pad := cr.Top-hr.Top, cr.Bottom-hr.Top, w.s96(8)
	switch {
	case top < 0:
		w.scrollTo(w.scrollY + top - pad)
	case bottom > w.footerY:
		w.scrollTo(w.scrollY + min(top-pad, bottom-w.footerY+pad))
	}
}

// hostWndProc is the pages' parent: it hands their notifications to the window, paints
// their background and scrolls them.
func hostWndProc(hwnd, msgID, wp, lp uintptr) uintptr {
	w := setWin
	if w == nil || w.host != hwnd {
		return call(pDefWindowProcW, hwnd, msgID, wp, lp)
	}
	switch uint32(msgID) {
	case wmCommand, wmHScroll, wmNotify, wmDrawItem, wmMeasureItem,
		wmCtlColorStatic, wmCtlColorBtn, wmCtlColorListBox, wmCtlColorEdit:
		return settingsWndProc(w.hwnd, msgID, wp, lp)
	case wmEraseBkgnd:
		var rc rect
		call(pGetClientRect, hwnd, uintptr(unsafe.Pointer(&rc)))
		fillRect(wp, rc, sysColor(colorWindow))
		if w.page == pageMouse {
			b := w.mp.bannerRect
			fillRect(wp, b, w.bannerColor())
			fillRect(wp, rect{b.Left, b.Top, b.Left + max(3, w.s96(4)), b.Bottom}, stateColor(w.mp.bannerState))
		}
		return 1
	case wmVScroll:
		line := w.lineH * 2
		switch wp & 0xFFFF {
		case sbLineUp:
			w.scrollTo(w.scrollY - line)
		case sbLineDown:
			w.scrollTo(w.scrollY + line)
		case sbPageUp:
			w.scrollTo(w.scrollY - (w.footerY - line))
		case sbPageDown:
			w.scrollTo(w.scrollY + (w.footerY - line))
		case sbTop:
			w.scrollTo(0)
		case sbBottom:
			w.scrollTo(w.scrollMax)
		case sbThumbTrack:
			si := scrollInfo{Mask: sifTrackPos}
			si.Size = uint32(unsafe.Sizeof(si))
			call(pGetScrollInfo, hwnd, sbVert, uintptr(unsafe.Pointer(&si)))
			w.scrollTo(si.TrackPos)
		}
		return 0
	case wmMouseWheel:
		if w.scrollMax > 0 {
			w.scrollTo(w.scrollY - int32(int16(wp>>16))*3*w.lineH/120)
			return 0
		}
	}
	return call(pDefWindowProcW, hwnd, msgID, wp, lp)
}

func (w *settingsWindow) layoutHint(x, y, pageW int32) int32 {
	width := min(pageW, w.s96(560))
	h := fitText(w.hwnd, w.hintHead, w.bold, defaultMouseName, width)
	place(w.hintHead, x, y, width, h)
	y += h + w.s96(10)
	h = fitText(w.hwnd, w.hintText, w.font, tr.NoMiceHint, width)
	place(w.hintText, x, y, width, h)
	return y + h
}

func (w *settingsWindow) layoutGeneral(x, y, pageW int32) int32 {
	s := w.s96
	_, lineH := w.measure("Ag", 0, w.font)
	width := min(pageW, s(560))
	h := fitText(w.hwnd, w.genHead, w.bold, tr.NavGeneral, width)
	place(w.genHead, x, y, width, h)
	y += h + s(12)
	lh := fitText(w.hwnd, w.langLabel, w.font, tr.Language, width)
	place(w.langLabel, x, y, width, lh)
	y += lh + s(4)
	langW := int32(0)
	for _, t := range w.languageNames() {
		tw, _ := w.measure(t, 0, w.font)
		langW = max(langW, tw)
	}
	langW = min(width, langW+s(36)) // the drop-down arrow and padding
	// A drop-down list's height includes its open list; its closed height follows the font.
	place(w.lang, x, y, langW, s(320))
	var lr rect
	call(pGetWindowRect, w.lang, uintptr(unsafe.Pointer(&lr)))
	y += lr.Bottom - lr.Top + s(16)
	box := s(22) // check box glyph and the gap after it
	ch := max(lineH+s(4), fitText(w.hwnd, w.autostart, w.font, tr.Autostart, width-box))
	place(w.autostart, x, y, width, ch)
	y += ch
	nh := fitText(w.hwnd, w.autostartNote, w.font, tr.AutostartMissing, width-box)
	place(w.autostartNote, x+box, y, width-box, nh)
	return y + nh
}

// updateAutostart shows this user's choice. Without the installer's Run entry there is
// nothing to switch on: the box stays unticked and disabled, and a note says why.
func (w *settingsWindow) updateAutostart() {
	w.autostartMissing = !autostartRegistered()
	setCheck(w.autostart, !w.autostartMissing && autostartWanted())
	call(pEnableWindow, w.autostart, boolArg(!w.autostartMissing))
	if w.page == pageGeneral {
		call(pShowWindow, w.autostartNote, boolArg(w.autostartMissing)*swShowNoActivate)
	}
}

// ---- window procedure ----

func (w *settingsWindow) command(id, code, lp uintptr) {
	switch id {
	case idNav:
		if code == lbnSelChange {
			if i := int(int32(call(pSendMessageW, w.nav, lbGetCurSel, 0, 0))); i >= 0 && i < len(w.items) {
				w.navigate(w.items[i])
			}
		}
		return
	case idLanguage:
		w.languageCommand(code)
		return
	case idName:
		if code == enChange {
			w.nameChanged()
		}
		return
	case idList:
		if code == lbnSelChange {
			w.updateNote()
		}
		return
	case idSwipe:
		if code == cbnSelChange && w.page == pageMouse {
			w.mouseCommand(id)
		}
		return
	}
	if code != bnClicked {
		return
	}
	switch id {
	case idAutostart:
		if err := setAutostart(checked(w.autostart)); err != nil {
			messageBox(w.hwnd, tr.AutostartFailed+err.Error(), tr.SettingsTitle, mbOK|mbIconWarning)
		}
		w.updateAutostart()
	case idOK: // Enter
		switch {
		case w.page == pageMouse:
			w.saveNow()
		case w.page == pageAdapter && call(pGetFocus) == w.ad.list:
			w.adapterCommand(idUse)
		}
	case idUse, idRelease:
		w.adapterCommand(id)
	case idSettingsClose, idCancel:
		if !w.ad.busy {
			call(pDestroyWindow, w.hwnd)
		}
	default:
		if w.page == pageMouse {
			w.mouseCommand(id)
		}
	}
}

func settingsWndProc(hwnd, msgID, wp, lp uintptr) uintptr {
	w := setWin
	if w == nil || w.hwnd != hwnd {
		return call(pDefWindowProcW, hwnd, msgID, wp, lp)
	}
	switch uint32(msgID) {
	case wmCommand:
		w.command(wp&0xFFFF, (wp>>16)&0xFFFF, lp)
		return 0
	case wmHScroll:
		if lp != 0 {
			w.onSlider(lp)
		}
		return 0
	case wmMeasureItem:
		m := fromLParam[measureItemStruct](lp)
		m.ItemHeight = uint32(w.itemHeight(int(m.ItemID)))
		return 1
	case wmDrawItem:
		d := fromLParam[drawItemStruct](lp)
		if d.CtlID == idNav {
			w.drawNavItem(d)
		}
		return 1
	case wmTimer:
		switch wp {
		case timerSettingsSave:
			w.saveNow()
		case timerSettingsLang:
			w.applyLanguage(true)
		case timerSettingsSvc:
			if !w.minimized {
				w.checkService()
			}
		case timerSettingsLive:
			if w.page == pageMouse && w.mp.feed != nil && w.mp.feed.takeChanged(w.addr) && call(pIsIconic, hwnd) == 0 {
				call(pInvalidateRect, w.mp.picture, 0, 0)
			}
		}
		return 0
	case wmAdapters:
		if wp == w.ad.gen {
			w.ad.mu.Lock()
			list, err := w.ad.pending.list, w.ad.pending.err
			w.ad.mu.Unlock()
			w.setAdapters(list, err)
		}
		return 0
	case wmSetupDone:
		w.setupDone(uint32(wp), lp != 0)
		return 0
	case wmEraseBkgnd:
		var rc rect
		call(pGetClientRect, hwnd, uintptr(unsafe.Pointer(&rc)))
		line := blend(sysColor(colorBtnFace), sysColor(colorBtnShadow), 110)
		fillRect(wp, rect{0, 0, w.navW, w.footerY}, w.sideColor())
		fillRect(wp, rect{w.navW, 0, w.navW + max(1, w.s96(1)), w.footerY}, line)
		fillRect(wp, rect{w.navW + max(1, w.s96(1)), 0, rc.Right, w.footerY}, sysColor(colorWindow))
		fillRect(wp, rect{0, w.footerY, rc.Right, rc.Bottom}, sysColor(colorBtnFace))
		fillRect(wp, rect{0, w.footerY, rc.Right, w.footerY + 1}, line)
		return 1
	case wmCtlColorListBox:
		if lp == w.nav {
			if w.sideBrush == 0 {
				w.sideBrush = call(pCreateSolidBrush, w.sideColor().ref())
			}
			return w.sideBrush
		}
	case wmCtlColorStatic, wmCtlColorBtn:
		if (lp == w.mp.banner || lp == w.mp.bannerBtn) && w.mp.bannerBrush != 0 {
			call(pSetBkColor, wp, w.bannerColor().ref())
			call(pSetTextColor, wp, sysColor(colorWindowText).ref())
			return w.mp.bannerBrush
		}
		if call(pGetParent, lp) == w.hwnd { // the footer: the status and the buttons
			call(pSetBkColor, wp, sysColor(colorBtnFace).ref())
			return call(pGetSysColorBrush, colorBtnFace)
		}
		call(pSetBkColor, wp, sysColor(colorWindow).ref()) // the pages, in host
		if w.mp.hints[lp] || lp == w.ad.note {
			call(pSetTextColor, wp, sysColor(colorGrayText).ref())
		}
		return call(pGetSysColorBrush, colorWindow)
	case wmSize:
		if minimized := wp == sizeMinimized; minimized != w.minimized {
			w.minimized = minimized
			w.updateLive()
			if !minimized {
				w.checkService() // not polled while minimized
				if w.stale {
					w.stale = false
					w.layout()
				}
			}
		}
		return 0
	case wmActivate:
		switch {
		case wp&0xFFFF == 0: // deactivated: remember where the keyboard was
			if f := call(pGetFocus); f != 0 && call(pIsChild, hwnd, f) != 0 {
				w.saved = f
			}
		case wp>>16&0xFFFF == 0: // activated, not minimized
			w.restoreFocus()
		}
		return 0
	case wmExitSizeMove: // moved to another monitor (same DPI: no WM_DPICHANGED)
		if call(pMonitorFromWindow, hwnd, monitorDefaultToNearest) != w.mon {
			w.relayout()
		}
		return 0
	case wmDisplayChange:
		w.relayout()
		return 0
	case wmSettingChange:
		if wp == spiSetWorkArea {
			w.relayout()
		}
		return 0
	case wmClose:
		if !w.ad.busy {
			call(pDestroyWindow, hwnd)
		}
		return 0
	case wmDpiChanged:
		if w.fixedDpi == 0 {
			r := fromLParam[rect](lp)
			call(pSetWindowPos, hwnd, 0, uintptr(r.Left), uintptr(r.Top), 0, 0, swpNoZOrder|swpNoActivate|swpNoSize)
			w.applyDpi(uint32(wp & 0xFFFF))
			setAppIcons(hwnd, w.dpi)
		}
		return 0
	case wmDestroy:
		w.saveNow()
		if w.langPending { // closed before the pause ran out: keep the choice
			w.applyLanguage(false)
		}
		call(pKillTimer, hwnd, timerSettingsLive)
		call(pKillTimer, hwnd, timerSettingsLang)
		call(pKillTimer, hwnd, timerSettingsSvc)
		if w.mp.feed != nil {
			w.mp.feed.stop()
			w.mp.feed = nil
		}
		setAppIcons(hwnd, 0)
		for _, f := range []uintptr{w.font, w.bold, w.glyphs, w.sideBrush, w.mp.bannerBrush} {
			if f != 0 {
				call(pDeleteObject, f)
			}
		}
		w.font, w.bold, w.glyphs, w.sideBrush = 0, 0, 0, 0
		w.dropMarks()
		setWin = nil
		return 0
	}
	return call(pDefWindowProcW, hwnd, msgID, wp, lp)
}

// ---- language ----

// languageNames: "As in Windows (<that language>)", then every language by its own name.
func (w *settingsWindow) languageNames() []string {
	auto := tr.LangAuto
	if l := languages[resolveLanguage("")]; l != nil {
		auto += " (" + l.Name + ")"
	}
	names := []string{auto}
	for _, c := range w.langCodes {
		names = append(names, languages[c].Name)
	}
	return names
}

func (w *settingsWindow) fillLanguages() {
	w.langCodes = languageCodes()
	sel, chosen := 0, chosenLanguage()
	for i, name := range w.languageNames() {
		call(pSendMessageW, w.lang, cbAddString, 0, uintptr(unsafe.Pointer(utf16(name))))
		if i > 0 && w.langCodes[i-1] == chosen {
			sel = i
		}
	}
	call(pSendMessageW, w.lang, cbSetCurSel, uintptr(sel), 0)
}

// selectedLanguage is the code picked in the list ("" = as in Windows).
func (w *settingsWindow) selectedLanguage() string {
	i := int(int32(call(pSendMessageW, w.lang, cbGetCurSel, 0, 0)))
	if i <= 0 || i > len(w.langCodes) {
		return ""
	}
	return w.langCodes[i-1]
}

func (w *settingsWindow) languageCommand(code uintptr) {
	switch code {
	case cbnSelChange:
		// Arrow keys on the closed list change the selection item by item: wait for a pause.
		if call(pSendMessageW, w.lang, cbGetDroppedState, 0, 0) == 0 {
			call(pSetTimer, w.hwnd, timerSettingsLang, langDelayMs, 0)
			w.langPending = true
		}
	case cbnCloseUp, cbnSelEndOK, cbnKillFocus:
		w.applyLanguage(true)
	}
}

// applyLanguage saves the picked language and, when the UI language changes with it and
// restart is set, restarts the tray (see trayApp.restart): every window then comes up in
// it. Without restart (the window closes, the session ends) it applies at the next start.
func (w *settingsWindow) applyLanguage(restart bool) {
	call(pKillTimer, w.hwnd, timerSettingsLang)
	w.langPending = false
	code := w.selectedLanguage()
	if w.restarting || code == chosenLanguage() {
		return
	}
	if err := setChosenLanguage(code); err != nil {
		if restart { // not over a window that is going away
			messageBox(w.hwnd, tr.SaveFailed+err.Error(), tr.SettingsTitle, mbOK|mbIconWarning)
		}
		return
	}
	if !restart || app == nil || resolveLanguage(code) == trCode {
		return
	}
	w.restarting = true
	call(pPostMessageW, app.hwnd, wmRestart, 0, 0)
}

// ---- snapshot ----

// snapshotMice, when set, replaces the real mice in a snapshot (paired, connected, served
// by openmagic).
var snapshotMice func() ([]string, []batteryState, []string)

// settingsSnapshot renders the settings window off-screen (no live feed, nothing saved) on
// a page ("mouse", "adapter", "general") and saves it. dpi forces the layout DPI (0 = the
// monitor's). Without a paired mouse, or with page "mice" (a mouse served by openmagic
// selected), "mice-windows" (one on Windows' own driver) or "mice-off" (not connected),
// the list shows three made-up mice, one in each state.
func settingsSnapshot(file string, dpi uint32, page string) error {
	readOnly = true
	if strings.HasPrefix(page, "mice") || len(pairedMice()) == 0 {
		snapshotMice = func() ([]string, []batteryState, []string) {
			return []string{"00:11:22:33:44:55", "00:11:22:33:44:66", "00:11:22:33:44:77"},
				[]batteryState{{Found: true, Percent: 73, Serial: "001122334455"},
					{Found: true, Percent: 18, Serial: "001122334477"}},
				[]string{"00:11:22:33:44:55"}
		}
		snapshotDetails = func(addr string) (device.Info, time.Duration, bool) {
			now := time.Now()
			switch addr {
			case "00:11:22:33:44:55":
				return device.Info{Addr: addr, Model: "Magic Mouse 2", Port: "Lightning", Firmware: 0x0192, BT: "3.0",
					Colour: device.White, LastConnected: now}, 5 * 24 * time.Hour, true
			case "00:11:22:33:44:77":
				return device.Info{Addr: addr, Model: "Magic Mouse (USB-C)", Port: "USB-C", Firmware: 0x0210, BT: "5.0",
					Colour: device.Black, LastConnected: now}, 30 * time.Hour, true
			}
			return device.Info{Addr: addr, Model: "Magic Mouse 2", Port: "Lightning", Firmware: 0x0192, BT: "3.0",
				Colour: device.White, LastConnected: now.Add(-3 * time.Hour)}, 0, false
		}
	}
	t := navTarget{page: pageMouse}
	switch page {
	case "mice-windows":
		t.addr = "00:11:22:33:44:77"
	case "mice-off":
		t.addr = "00:11:22:33:44:66"
	case "adapter":
		t.page = pageAdapter
		adapterSnapshot = true
	case "general":
		t.page = pageGeneral
	}
	owner := call(pCreateWindowExW, 0, uintptr(unsafe.Pointer(utf16("STATIC"))), 0, 0, 0, 0, 0, 0, 0, 0, moduleHandle(), 0)
	defer call(pDestroyWindow, owner)
	w := createSettings(owner, dpi, t)
	if w == nil {
		return errors.New(tr.NoWindow)
	}
	w.mp.pending = false // never write settings from a snapshot
	defer closeSettings()
	var wr rect
	call(pGetWindowRect, w.hwnd, uintptr(unsafe.Pointer(&wr)))
	fmt.Printf("%s: window %d x %d\n", file, wr.Right-wr.Left, wr.Bottom-wr.Top)
	return captureWindow(w.hwnd, file)
}
