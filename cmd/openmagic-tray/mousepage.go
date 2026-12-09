package main

// The page of one mouse: its name and tray icon, scrolling, clicks and gestures, the zones
// of the touch surface and the filter, with a picture of the zones and, while the
// service's monitor answers, this mouse's fingers right now.

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

const (
	wmSetFocus    = 0x0007
	wmKillFocus   = 0x0008
	wmGetDlgCode  = 0x0087
	wmKeyDown     = 0x0100
	wmLButtonDown = 0x0201

	dlgcWantArrows = 0x0001

	vkEnd   = 0x23
	vkHome  = 0x24
	vkLeft  = 0x25
	vkUp    = 0x26
	vkRight = 0x27
	vkDown  = 0x28

	tpmRightAlign = 0x0008

	// Sensor units per millimetre of finger travel (see config.Settings.Deadzone: ~45 = 1 mm).
	unitsPerMM = 45.0

	// The "Copy settings from…" menu.
	cmdCopyDefault = 999
	cmdSaveDefault = 998
	cmdCopyMouse   = 1000 // + index in w.mice
)

// swipeModes are config.Settings.Swipe's values in the order of the swipe drop-down.
var swipeModes = []string{"back_forward", "desktops", "off"}

// Surface extent drawn in the picture: the sensor window's Y range, and its X range
// mirrored around the centre line (zones are |x| from it).
const (
	surfMinX, surfMaxX = -1150.0, 1150.0
	surfMinY, surfMaxY = -1450.0, -50.0
)

// Zone colours of the picture.
var (
	colScroll = color{30, 120, 255}
	colFree   = color{20, 160, 80}
	colMiddle = color{235, 120, 20}
	colBody   = color{246, 246, 248}
)

// slider is one tunable value: a caption, the value text, a trackbar and a hint.
type slider struct {
	label, value, track, hint uintptr
	lo, hi                    int     // trackbar range in steps
	step                      float64 // setting units per trackbar step
	caption, hintText         string
	get                       func(*config.Settings) float64
	set                       func(*config.Settings, float64)
	format                    func(float64) string
}

func (sl *slider) pos(s *config.Settings) int {
	p := int(math.Round(sl.get(s) / sl.step))
	return max(sl.lo, min(sl.hi, p))
}

type rowKind int

const (
	rowHead rowKind = iota
	rowCheck
	rowRadio
	rowCombo // a drop-down list under its label
	rowLabel
	rowHint
	rowSlider
)

type row struct {
	kind rowKind
	h    uintptr
	text string
	sl   *slider
}

type mousePage struct {
	s       config.Settings
	saveErr string
	pending bool // changed, not saved yet
	noFile  bool
	syncing bool // the controls are being set from s: not a user change

	left, mid []row
	head      uintptr // picture heading
	hints     map[uintptr]bool
	sliders   []*slider

	nameLabel, name, iconLabel, picture uintptr
	pickBtn, picker                     uintptr // ▾ and the symbol grid it opens (a popup, 0 when closed)
	preview                             uintptr // its tray icon, 1× and 2×
	model, about                        uintptr // its drawing; what Windows knows about it
	cell                                int32   // icon picker cell size

	// The banner: who drives this mouse right now.
	banner, bannerBtn, unlockBtn uintptr
	// unlocked: the settings of a mouse openmagic doesn't drive may be edited. Never
	// remembered: every visit to a mouse page starts locked again.
	unlocked    bool
	bannerRect  rect
	bannerTextW int32
	bannerState mouseState
	bannerBrush uintptr

	invert, inertia, zoneCenter, zoneAnywhere, middle uintptr
	swipe, swipeUp                                    uintptr // swipe: a drop-down of swipeModes

	speed, inertiaLen, scrollStrip, freeStrip, middleStrip *slider
	palm, deadzone, swipeDist                              *slider

	feed *sensorFeed
}

func fmtNum(v float64, prec int) string {
	return strings.Replace(strconv.FormatFloat(v, 'f', prec, 64), ".", tr.Decimal, 1)
}

// fmtMM shows a length in sensor units as approximate millimetres.
func fmtMM(units float64) string {
	mm := units / unitsPerMM
	if units <= 0 {
		return tr.None
	}
	prec := 0
	if mm < 9.95 {
		prec = 1
	}
	return "≈ " + fmtNum(mm, prec) + " " + tr.MM
}

// fmtWidth: zones are |x| from the centre line, so the band is twice as wide.
func fmtWidth(units float64) string { return fmtMM(2 * units) }

func rangeSteps(lo, hi, step float64) (int, int) {
	return int(math.Ceil(lo/step - 1e-9)), int(math.Floor(hi/step + 1e-9))
}

func intSlider(caption, hint string, r [2]int, step float64, field func(*config.Settings) *int, format func(float64) string) *slider {
	lo, hi := rangeSteps(float64(r[0]), float64(r[1]), step)
	return &slider{lo: lo, hi: hi, step: step, caption: caption, hintText: hint, format: format,
		get: func(s *config.Settings) float64 { return float64(*field(s)) },
		set: func(s *config.Settings, v float64) { *field(s) = int(math.Round(v)) }}
}

func floatSlider(caption, hint string, r [2]float64, step float64, field func(*config.Settings) *float64, format func(float64) string) *slider {
	lo, hi := rangeSteps(r[0], r[1], step)
	return &slider{lo: lo, hi: hi, step: step, caption: caption, hintText: hint, format: format,
		get: func(s *config.Settings) float64 { return *field(s) },
		set: func(s *config.Settings, v float64) { *field(s) = math.Round(v*1000) / 1000 }}
}

// createMousePage creates the page's controls, hidden.
func (w *settingsWindow) createMousePage(child func(class, text string, style, id uintptr) uintptr) {
	p := &w.mp
	head := func(col *[]row, text string) {
		*col = append(*col, row{kind: rowHead, h: child("STATIC", text, ssLeft|ssNoPrefix, 0), text: text})
	}
	label := func(col *[]row, text string) {
		*col = append(*col, row{kind: rowLabel, h: child("STATIC", text, ssLeft|ssNoPrefix, 0), text: text})
	}
	hint := func(col *[]row, text string) {
		h := child("STATIC", text, ssLeft|ssNoPrefix, 0)
		p.hints[h] = true
		*col = append(*col, row{kind: rowHint, h: h, text: text})
	}
	check := func(col *[]row, text string, id uintptr) uintptr {
		h := child("BUTTON", text, wsTabStop|wsGroup|bsAutoCheckbox|bsMultiline, id)
		*col = append(*col, row{kind: rowCheck, h: h, text: text})
		return h
	}
	radio := func(col *[]row, text string, id uintptr, first bool) uintptr {
		style := uintptr(bsAutoRadio | bsMultiline)
		if first {
			style |= wsTabStop | wsGroup
		}
		h := child("BUTTON", text, style, id)
		*col = append(*col, row{kind: rowRadio, h: h, text: text})
		return h
	}
	combo := func(col *[]row, id uintptr, items ...string) uintptr {
		h := child("COMBOBOX", "", wsTabStop|wsGroup|wsVScroll|cbsDropDownList, id)
		forwardWheel(h)
		for _, it := range items {
			call(pSendMessageW, h, cbAddString, 0, uintptr(unsafe.Pointer(utf16(it))))
		}
		*col = append(*col, row{kind: rowCombo, h: h, text: strings.Join(items, "\n")})
		return h
	}
	addSlider := func(col *[]row, sl *slider) *slider {
		sl.label = child("STATIC", sl.caption, ssLeft|ssNoPrefix, 0)
		sl.value = child("STATIC", "", ssRight|ssNoPrefix, 0)
		sl.track = child("msctls_trackbar32", "", wsTabStop|wsGroup|tbsNoTicks|tbsTransparentBkgd, 0)
		forwardWheel(sl.track)
		sl.hint = child("STATIC", sl.hintText, ssLeft|ssNoPrefix, 0)
		p.hints[sl.hint] = true
		call(pSendMessageW, sl.track, tbmSetRange, 0, uintptr(sl.lo)|uintptr(sl.hi)<<16)
		call(pSendMessageW, sl.track, tbmSetLineSize, 0, 1)
		call(pSendMessageW, sl.track, tbmSetPageSize, 0, uintptr(max(1, (sl.hi-sl.lo)/10)))
		p.sliders = append(p.sliders, sl)
		*col = append(*col, row{kind: rowSlider, sl: sl})
		return sl
	}
	times := func(v float64) string { return fmtNum(v, 1) + "×" }

	p.banner = child("STATIC", "", ssLeft|ssNoPrefix, 0)
	p.bannerBtn = child("BUTTON", tr.ChooseAdapter, wsTabStop|wsGroup|bsPush, idBannerAction)
	p.unlockBtn = child("BUTTON", tr.EditAnyway, wsTabStop|bsPush, idUnlock)

	// The mouse itself: name and tray icon (top of the right column, first in Tab order).
	p.nameLabel = child("STATIC", tr.MouseName, ssLeft|ssNoPrefix, 0)
	p.name = call(pCreateWindowExW, wsExClientEdge, uintptr(unsafe.Pointer(utf16("EDIT"))), 0,
		wsChild|wsTabStop|wsGroup|esAutoHScroll, 0, 0, 10, 10, w.host, idName, moduleHandle(), 0)
	call(pSendMessageW, p.name, emLimitText, 40, 0)
	call(pSendMessageW, p.name, emSetCueBanner, 1, uintptr(unsafe.Pointer(utf16(defaultMouseName))))
	p.iconLabel = child("STATIC", tr.MouseIcon, ssLeft|ssNoPrefix, 0)
	p.pickBtn = child("BUTTON", "\u25BE", wsTabStop|wsGroup|bsPush, idPickIcon) // ▾: opens the symbol grid
	p.preview = child(windows.UTF16PtrToString(previewClass), "", 0, 0)
	p.model = child(windows.UTF16PtrToString(previewClass), "", 0, 0)
	p.about = child("STATIC", "", ssLeft|ssNoPrefix, 0)
	p.hints[p.about] = true

	// Left column: scrolling, clicks and gestures.
	L := &p.left
	head(L, tr.HeadScroll)
	p.speed = addSlider(L, floatSlider(tr.Speed, tr.SpeedHint, config.ScrollSpeedRange, 0.1,
		func(s *config.Settings) *float64 { return &s.ScrollSpeed }, times))
	p.invert = check(L, tr.Invert, idInvert)
	hint(L, tr.InvertHint)
	p.inertia = check(L, tr.Inertia, idInertia)
	hint(L, tr.InertiaHint)
	p.inertiaLen = addSlider(L, floatSlider(tr.InertiaLen, tr.InertiaLenHint, config.InertiaLengthRange, 0.05,
		func(s *config.Settings) *float64 { return &s.InertiaLength },
		func(v float64) string { return fmtNum(v, 2) + " " + tr.Sec }))
	label(L, tr.ScrollZone)
	p.zoneCenter = radio(L, tr.ZoneCenter, idZoneCenter, true)
	p.zoneAnywhere = radio(L, tr.ZoneAnywhere, idZoneAnywhere, false)

	head(L, tr.HeadGestures)
	p.middle = check(L, tr.MiddleClick, idMiddle)
	hint(L, tr.MiddleClickHint)
	label(L, tr.Swipe)
	p.swipe = combo(L, idSwipe, tr.SwipeBackForward, tr.SwipeDesktops, tr.SwipeOff)
	p.swipeUp = check(L, tr.SwipeUp, idSwipeUp)

	// Middle column: zones and the filter.
	M := &p.mid
	head(M, tr.HeadZones)
	p.scrollStrip = addSlider(M, intSlider(tr.ScrollStrip, tr.ScrollStripHint, config.ScrollStripRange, 10,
		func(s *config.Settings) *int { return &s.ScrollStrip }, fmtWidth))
	p.freeStrip = addSlider(M, intSlider(tr.FreeStrip, tr.FreeStripHint, config.FreeStripRange, 10,
		func(s *config.Settings) *int { return &s.FreeStrip }, fmtWidth))
	p.middleStrip = addSlider(M, intSlider(tr.MiddleStrip, tr.MiddleStripHint, config.MiddleStripRange, 10,
		func(s *config.Settings) *int { return &s.MiddleStrip }, fmtWidth))
	head(M, tr.HeadFilter)
	p.palm = addSlider(M, floatSlider(tr.PalmRatio, tr.PalmRatioHint, config.PalmRatioRange, 0.1,
		func(s *config.Settings) *float64 { return &s.PalmRatio }, times))
	p.deadzone = addSlider(M, intSlider(tr.Deadzone, tr.DeadzoneHint, config.DeadzoneRange, 5,
		func(s *config.Settings) *int { return &s.Deadzone }, fmtMM))
	p.swipeDist = addSlider(M, intSlider(tr.SwipeDistance, tr.SwipeDistanceHint, config.SwipeDistanceRange, 10,
		func(s *config.Settings) *int { return &s.SwipeDistance }, fmtMM))

	// Right column, under the name and icon: the picture.
	p.head = child("STATIC", tr.HeadSurface, ssLeft|ssNoPrefix, 0)
	p.picture = child(windows.UTF16PtrToString(surfaceClass), "", 0, 0)
}

func (w *settingsWindow) mouseControls() []uintptr {
	p := &w.mp
	list := []uintptr{p.banner, p.bannerBtn, p.unlockBtn, p.nameLabel, p.name, p.iconLabel, p.pickBtn, p.preview, p.model, p.about}
	for _, col := range [][]row{p.left, p.mid} {
		for _, r := range col {
			if r.sl != nil {
				list = append(list, r.sl.label, r.sl.value, r.sl.track, r.sl.hint)
			} else {
				list = append(list, r.h)
			}
		}
	}
	return append(list, p.head, p.picture)
}

func (p *mousePage) isHead(h uintptr) bool {
	if h == p.head {
		return true
	}
	for _, col := range [][]row{p.left, p.mid} {
		for _, r := range col {
			if r.kind == rowHead && r.h == h {
				return true
			}
		}
	}
	return false
}

// layoutColumn places a column's rows from the top and returns the bottom edge.
func (w *settingsWindow) layoutColumn(rows []row, x, y, width, valueW int32) int32 {
	s := w.s96
	_, lineH := w.measure("Ag", 0, w.font)
	box := s(22) // check box / radio glyph and the gap after it
	for i, r := range rows {
		switch r.kind {
		case rowHead:
			if i > 0 {
				y += s(10)
			}
			h := fitText(w.hwnd, r.h, w.bold, r.text, width)
			place(r.h, x, y, width, h)
			y += h + s(6)
		case rowCheck, rowRadio:
			h := fitText(w.hwnd, r.h, w.font, r.text, width-box)
			h = max(h, lineH) + s(3)
			place(r.h, x, y, width, h)
			y += h
			if i+1 < len(rows) && rows[i+1].kind != rowHint {
				y += s(3)
			}
		case rowCombo:
			cw := int32(0)
			for _, it := range strings.Split(r.text, "\n") {
				tw, _ := w.measure(it, 0, w.font)
				cw = max(cw, tw)
			}
			// A drop-down list's height includes its open list; its closed height follows the font.
			place(r.h, x, y, min(width, cw+s(36)), s(200))
			var cr rect
			call(pGetWindowRect, r.h, uintptr(unsafe.Pointer(&cr)))
			y += cr.Bottom - cr.Top + s(6)
		case rowLabel:
			h := fitText(w.hwnd, r.h, w.font, r.text, width)
			place(r.h, x, y, width, h)
			y += h + s(3)
		case rowHint:
			h := fitText(w.hwnd, r.h, w.font, r.text, width-box)
			place(r.h, x+box, y, width-box, h)
			y += h + s(6)
		case rowSlider:
			sl := r.sl
			lw := width - valueW - s(8)
			lh := max(lineH, fitText(w.hwnd, sl.label, w.font, sl.caption, lw)) // long captions wrap
			place(sl.label, x, y, lw, lh)
			place(sl.value, x+width-valueW, y, valueW, lineH)
			y += lh
			th := max(s(20), lineH)
			place(sl.track, x-s(4), y, width+s(8), th)
			y += th
			h := fitText(w.hwnd, sl.hint, w.font, sl.hintText, width)
			place(sl.hint, x, y, width, h)
			y += h + s(8)
		}
	}
	return y
}

// layoutMouse places the mouse page at (x, y) and returns its right and bottom edges.
func (w *settingsWindow) layoutMouse(x, y int32) (int32, int32) {
	p := &w.mp
	s := w.s96
	_, lineH := w.measure("Ag", 0, w.font)
	colW, colGap, picW := s(325), s(20), s(295)

	valueW := int32(0)
	for _, sl := range p.sliders {
		for _, v := range []int{sl.lo, sl.hi, (sl.lo + sl.hi) / 2} {
			tw, _ := w.measure(sl.format(float64(v)*sl.step), 0, w.font)
			valueW = max(valueW, tw)
		}
	}
	valueW += s(4)

	x1 := x
	x2 := x1 + colW + colGap
	x3 := x2 + colW + colGap
	bottom := max(w.layoutColumn(p.left, x1, y, colW, valueW), w.layoutColumn(p.mid, x2, y, colW, valueW))

	// Right column: the mouse (drawing, name, what Windows knows about it), the status card
	// (who drives it), the tray icon, and the touch surface in whatever height is left —
	// the columns on the left set the window's height.
	ry := y
	dw, dh := s(58), s(104)
	tw := picW - dw - s(12)
	tx := x3 + dw + s(12)
	h := fitText(w.hwnd, p.nameLabel, w.font, tr.MouseName, tw)
	place(p.nameLabel, tx, ry, tw, h)
	ty := ry + h + s(3)
	eh := lineH + s(8)
	place(p.name, tx, ty, tw, eh)
	ty += eh + s(6)
	ah := fitText(w.hwnd, p.about, w.font, w.aboutText(), tw)
	place(p.about, tx, ty, tw, ah)
	ty += ah
	place(p.model, x3, ry, dw, dh)
	ry = max(ry+dh, ty) + s(10)

	text, _, choose, unlock := w.bannerNow()
	pad := s(8)
	p.bannerTextW = picW - s(4) - 2*s(10)
	_, cardH := w.measure(text, p.bannerTextW, w.font)
	if _, _, bh := w.bannerButtons(choose, unlock, p.bannerTextW); bh > 0 {
		cardH += s(8) + bh
	}
	p.bannerRect = rect{x3, ry, x3 + picW, ry + cardH + 2*pad}
	ry = p.bannerRect.Bottom + s(10)

	// The label, the tray icon 1× and 2×, and the button that opens the symbol grid.
	pw, prh := w.previewSize()
	bw := max(s(28), lineH+s(12))
	lw := picW - pw - bw - s(14)
	h = fitText(w.hwnd, p.iconLabel, w.font, tr.MouseIcon, lw)
	rowH := max(h, prh)
	place(p.iconLabel, x3, ry+(rowH-h)/2, lw, h)
	place(p.preview, x3+picW-pw-bw-s(6), ry+(rowH-prh)/2, pw, prh)
	place(p.pickBtn, x3+picW-bw, ry+(rowH-bw)/2, bw, bw)
	ry += rowH + s(10)
	p.cell = s(30)

	hh := fitText(w.hwnd, p.head, w.bold, tr.HeadSurface, picW)
	place(p.head, x3, ry, picW, hh)
	py := ry + hh + s(6)
	// A long status card may leave the picture little: the mouse in it stays at least
	// ~110 px tall over the legend (its longest texts), and the column grows instead.
	legendH := int32(0)
	for _, first := range []string{tr.ScrollStrip, tr.LegendAnywhere} {
		for _, last := range []string{tr.LegendTouches, tr.LiveOff} {
			_, h := w.legendSlots([]string{first, tr.FreeStrip, tr.MiddleStrip, last}, picW)
			legendH = max(legendH, h)
		}
	}
	ph := max(lineH+s(4)+s(110)+legendH+s(12), bottom-s(8)-py)
	place(p.picture, x3, py, picW, ph)
	bottom = max(bottom, py+ph+s(8))
	return x3 + picW, bottom
}

// aboutText: what Windows knows about the mouse, in secondary lines.
func (w *settingsWindow) aboutText() string {
	m := w.mouse()
	if m == nil {
		return ""
	}
	info := m.Info
	var lines []string
	model := info.Model
	switch {
	case m.Legacy:
		model = "Magic Mouse (2009)"
	case model == "":
		model = defaultMouseName
	}
	if info.Port != "" {
		model += " · " + fmt.Sprintf(tr.AboutCharges, info.Port)
	}
	lines = append(lines, model)
	colour := tr.ColourWhite
	if lookOf(*m) == lookBlack {
		colour = tr.ColourBlack
	}
	addr := m.Addr
	if trRTL { // keep the address left to right inside right-to-left text
		addr = "\u202a" + addr + "\u202c"
	}
	lines = append(lines, colour+" · "+addr)
	var tech []string
	if fw := info.FirmwareString(); fw != "" {
		tech = append(tech, fmt.Sprintf(tr.AboutFirmware, fw))
	}
	if info.BT != "" {
		tech = append(tech, "Bluetooth "+info.BT)
	}
	if len(tech) > 0 {
		lines = append(lines, strings.Join(tech, " · "))
	}
	switch {
	case m.Connected:
		s := fmt.Sprintf(tr.AboutBattery, m.St.Percent)
		if m.LeftOK {
			s += " · " + leftText(m.Left)
		}
		lines = append(lines, s)
	case !info.LastConnected.IsZero():
		lines = append(lines, fmt.Sprintf(tr.AboutLast, agoText(info.LastConnected, time.Now())))
	}
	return strings.Join(lines, "\n")
}

// bannerTexts lists what the banner may say in a state (Windows: one text per cause).
func (w *settingsWindow) bannerTexts(st mouseState) []string {
	switch st {
	case stateOpenmagic:
		return []string{tr.BannerOpenmagic}
	case stateWindows:
		return []string{
			tr.BannerWindows + "\n" + tr.BannerNoAdapter,
			tr.BannerWindows + "\n" + tr.BannerNoService,
			tr.BannerWindows + "\n" + tr.BannerOtherAdapter,
		}
	}
	return []string{tr.BannerOff}
}

// locked: Windows drives the mouse right now, so its settings don't apply; they stay
// read-only unless the user asked to edit them anyway. A mouse that is not connected is
// edited freely (the settings apply when it comes back through openmagic); the first
// Magic Mouse is never supported.
func (w *settingsWindow) locked() bool {
	m := w.mouse()
	return m != nil && (m.Legacy || m.state() == stateWindows && !w.mp.unlocked)
}

// bannerNow is what the status card says for the mouse being edited, its state, and
// whether it offers the way to the adapter page. A battery running low adds how to charge.

func (w *settingsWindow) bannerNow() (text string, st mouseState, choose, unlock bool) {
	st = stateOff
	m := w.mouse()
	if m != nil {
		st = m.state()
	}
	texts := w.bannerTexts(st)
	text = texts[0]
	if st == stateWindows {
		switch {
		case adapterMissing():
			choose = true
		case !w.svc.running:
			text = texts[1]
		default:
			text = texts[2]
		}
	}
	if m != nil && m.Legacy {
		text = tr.NotSupportedLong
	}
	if p := problemText(w.svc.problem); p != "" {
		text += "\n" + p
	}
	if m != nil && m.Connected && lowSoon(m.St, m.Left, m.LeftOK) {
		port := m.Info.Port
		if port == "" {
			port = "Lightning"
		}
		text += "\n" + fmt.Sprintf(tr.ChargeHint, port)
	}
	unlock = w.locked() && (m == nil || !m.Legacy)
	if unlock {
		text += "\n" + tr.SettingsLocked
	}
	return text, st, choose, unlock
}

// bannerButtons: the card's buttons and where they go (left to right, wrapping),
// relative to the button area; and the area's height.
func (w *settingsWindow) bannerButtons(choose, unlock bool, maxW int32) (hs []uintptr, rs []rect, height int32) {
	s := w.s96
	_, lineH := w.measure("Ag", 0, w.font)
	btnH := max(s(26), lineH+s(10))
	var x, y int32
	add := func(h uintptr, text string) {
		tw, _ := w.measure(text, 0, w.font)
		bw := min(maxW, max(s(88), tw+s(24)))
		if x > 0 && x+bw > maxW {
			x, y = 0, y+btnH+s(6)
		}
		hs = append(hs, h)
		rs = append(rs, rect{x, y, x + bw, y + btnH})
		x += bw + s(8)
		height = y + btnH
	}
	if choose {
		add(w.mp.bannerBtn, tr.ChooseAdapter)
	}
	if unlock {
		add(w.mp.unlockBtn, tr.EditAnyway)
	}
	return hs, rs, height
}

// updateBanner shows who drives the mouse being edited: openmagic, Windows (and why,
// with a way to the adapter page when none is chosen yet), or nobody. The card's place
// and size come from the layout.
func (w *settingsWindow) updateBanner() {
	p := &w.mp
	if w.page != pageMouse {
		return
	}
	text, st, choose, unlock := w.bannerNow()
	p.bannerState = st
	if p.bannerBrush != 0 {
		call(pDeleteObject, p.bannerBrush)
	}
	p.bannerBrush = call(pCreateSolidBrush, w.bannerColor().ref())
	r := p.bannerRect
	s := w.s96
	h := fitText(w.hwnd, p.banner, w.font, text, p.bannerTextW)
	place(p.banner, r.Left+s(14), r.Top+s(8), p.bannerTextW, h)
	hs, rs, _ := w.bannerButtons(choose, unlock, p.bannerTextW)
	w.updateEnabled()
	// The keyboard focus on a button that goes away ("Edit anyway", once pressed) moves on
	// to the settings it unlocked, else to the name, before the button is hidden.
	if f := call(pGetFocus); (f == p.bannerBtn || f == p.unlockBtn) && !slices.Contains(hs, f) {
		next := p.name
		if call(pIsWindowEnabled, p.speed.track) != 0 {
			next = p.speed.track
		}
		call(pSetFocus, next)
	}
	call(pShowWindow, p.bannerBtn, swHide)
	call(pShowWindow, p.unlockBtn, swHide)
	for i, b := range hs {
		x, y := r.Left+s(14)+rs[i].Left, r.Top+s(8)+h+s(8)+rs[i].Top
		place(b, x, y, rs[i].Right-rs[i].Left, rs[i].Bottom-rs[i].Top)
		call(pShowWindow, b, swShowNoActivate)
	}
	call(pInvalidateRect, w.host, uintptr(unsafe.Pointer(&r)), 1)
	call(pInvalidateRect, p.banner, 0, 1)
	call(pInvalidateRect, p.model, 0, 0)
	call(pInvalidateRect, p.preview, 0, 0)
}

// bannerColor is the banner's background: the state's accent, faint.
func (w *settingsWindow) bannerColor() color {
	return blend(sysColor(colorWindow), stateColor(w.mp.bannerState), 32)
}

func setCheck(h uintptr, on bool) { call(pSendMessageW, h, bmSetCheck, boolArg(on), 0) }
func checked(h uintptr) bool      { return call(pSendMessageW, h, bmGetCheck, 0, 0) == 1 }

// syncMouse puts the mouse's settings into every control.
func (w *settingsWindow) syncMouse() {
	p := &w.mp
	s := &p.s
	p.syncing = true
	call(pSetWindowTextW, p.name, uintptr(unsafe.Pointer(utf16(s.Name))))
	p.syncing = false
	setCheck(p.invert, s.Invert)
	setCheck(p.inertia, s.Inertia)
	setCheck(p.zoneCenter, s.ScrollZone != "anywhere")
	setCheck(p.zoneAnywhere, s.ScrollZone == "anywhere")
	setCheck(p.middle, s.MiddleClick)
	sel := 0
	for i, m := range swipeModes {
		if s.Swipe == m {
			sel = i
		}
	}
	call(pSendMessageW, p.swipe, cbSetCurSel, uintptr(sel), 0)
	setCheck(p.swipeUp, s.SwipeUp == "task_view")
	for _, sl := range p.sliders {
		call(pSendMessageW, sl.track, tbmSetPos, 1, uintptr(sl.pos(s)))
		w.showValue(sl)
	}
	w.updateEnabled()
	call(pInvalidateRect, p.preview, 0, 0)
	call(pInvalidateRect, p.picture, 0, 0)
}

func (w *settingsWindow) showValue(sl *slider) {
	call(pSetWindowTextW, sl.value, uintptr(unsafe.Pointer(utf16(sl.format(sl.get(&w.mp.s))))))
}

func enableSlider(sl *slider, on bool) {
	for _, h := range []uintptr{sl.label, sl.value, sl.track, sl.hint} {
		call(pEnableWindow, h, boolArg(on))
	}
}

func (w *settingsWindow) updateEnabled() {
	p := &w.mp
	s := &p.s
	// Driven by Windows: everything that only openmagic applies is read-only. The name and
	// the tray symbol stay editable — the tray uses them either way.
	locked := w.locked()
	for _, col := range [][]row{p.left, p.mid} {
		for _, r := range col {
			if r.sl != nil {
				enableSlider(r.sl, !locked)
			} else if r.kind != rowHead {
				call(pEnableWindow, r.h, boolArg(!locked))
			}
		}
	}
	call(pEnableWindow, w.copyFrom, boolArg(!locked))
	call(pEnableWindow, w.defaults, boolArg(!locked))
	if locked {
		return
	}
	center := s.ScrollZone != "anywhere"
	enableSlider(p.inertiaLen, s.Inertia)
	enableSlider(p.scrollStrip, center)
	enableSlider(p.freeStrip, center)
	enableSlider(p.middleStrip, s.MiddleClick)
	enableSlider(p.swipeDist, s.Swipe != "off" || s.SwipeUp == "task_view")
}

// changed saves after delay ms and redraws the picture.
func (w *settingsWindow) changed(delay uintptr) {
	w.updateEnabled()
	w.mp.pending = true
	call(pSetTimer, w.hwnd, timerSettingsSave, delay, 0)
	call(pInvalidateRect, w.mp.picture, 0, 0)
}

// saveNow writes the mouse's pending changes into its entry of settings.json.
func (w *settingsWindow) saveNow() {
	call(pKillTimer, w.hwnd, timerSettingsSave)
	p := &w.mp
	if !p.pending || w.addr == "" {
		p.pending = false
		return
	}
	p.pending = false
	p.s = p.s.Valid()
	p.s.Name = cleanName(p.s.Name)
	old := w.statusText()
	before := w.file.For(w.addr)
	p.saveErr = ""
	addr, s := w.addr, p.s
	var known []string
	for _, m := range w.mice {
		known = append(known, m.Addr)
	}
	err := updateFile(func(f *config.File) {
		assignNew(f, known) // a first save also keeps the icons the other mice show now
		f.Set(addr, s)
	})
	if err != nil {
		p.saveErr = err.Error()
	} else {
		p.noFile = false
	}
	w.file.Set(addr, s)
	if before.Name != s.Name || before.Icon != s.Icon {
		call(pInvalidateRect, w.nav, 0, 1)
		if app != nil {
			app.settingsSaved()
		}
	}
	if w.statusText() != old {
		w.layout()
	}
}

func (w *settingsWindow) onSlider(track uintptr) {
	p := &w.mp
	var sl *slider
	for _, x := range p.sliders {
		if x.track == track {
			sl = x
		}
	}
	if sl == nil {
		return
	}
	v := int(int32(call(pSendMessageW, track, tbmGetPos, 0, 0)))
	old := sl.get(&p.s)
	sl.set(&p.s, float64(v)*sl.step)
	// The free middle lies inside the scroll strip.
	switch sl {
	case p.scrollStrip:
		if p.s.FreeStrip > p.s.ScrollStrip {
			p.s.FreeStrip = p.s.ScrollStrip
			call(pSendMessageW, p.freeStrip.track, tbmSetPos, 1, uintptr(p.freeStrip.pos(&p.s)))
			w.showValue(p.freeStrip)
		}
	case p.freeStrip:
		if p.s.FreeStrip > p.s.ScrollStrip {
			p.s.FreeStrip = p.s.ScrollStrip
			call(pSendMessageW, track, tbmSetPos, 1, uintptr(sl.pos(&p.s)))
		}
	}
	if sl.get(&p.s) == old {
		return
	}
	w.showValue(sl)
	w.changed(saveDelayMs)
}

// nameChanged: the user typed in the name box; saved after a pause.
func (w *settingsWindow) nameChanged() {
	p := &w.mp
	if p.syncing {
		return
	}
	n := int(call(pGetWindowTextLengthW, p.name))
	buf := make([]uint16, n+1)
	call(pGetWindowTextW, p.name, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	name := cleanName(windows.UTF16ToString(buf))
	if name == defaultMouseName {
		name = ""
	}
	if name == p.s.Name {
		return
	}
	p.s.Name = name
	w.changed(nameDelayMs)
}

// pickIcon: a mark chosen in the icon picker.
func (w *settingsWindow) pickIcon(i int) {
	if i < 0 || i >= config.IconCount || i == w.mp.s.Icon {
		return
	}
	w.mp.s.Icon = i
	call(pInvalidateRect, w.mp.picker, 0, 0)
	call(pInvalidateRect, w.mp.preview, 0, 0)
	w.changed(saveDelayMs)
}

// keep returns s with the name and icon of the mouse being edited.
func (w *settingsWindow) keep(s config.Settings) config.Settings {
	s.Name, s.Icon = w.mp.s.Name, w.mp.s.Icon
	return s
}

func (w *settingsWindow) mouseCommand(id uintptr) {
	s := &w.mp.s
	switch id {
	case idInvert:
		s.Invert = checked(w.mp.invert)
	case idInertia:
		s.Inertia = checked(w.mp.inertia)
	case idZoneCenter, idZoneAnywhere:
		s.ScrollZone = "center"
		if id == idZoneAnywhere {
			s.ScrollZone = "anywhere"
		}
		setCheck(w.mp.zoneCenter, id == idZoneCenter)
		setCheck(w.mp.zoneAnywhere, id == idZoneAnywhere)
	case idMiddle:
		s.MiddleClick = checked(w.mp.middle)
	case idSwipe:
		i := int(int32(call(pSendMessageW, w.mp.swipe, cbGetCurSel, 0, 0)))
		if i < 0 || i >= len(swipeModes) || s.Swipe == swipeModes[i] {
			return
		}
		s.Swipe = swipeModes[i]
	case idSwipeUp:
		s.SwipeUp = "off"
		if checked(w.mp.swipeUp) {
			s.SwipeUp = "task_view"
		}
	case idDefaults:
		if messageBox(w.hwnd, tr.ConfirmDefaults, tr.SettingsTitle, mbYesNo|mbIconQuestion|mbDefButton2) != idYes {
			return
		}
		w.replaceSettings(config.Defaults())
		return
	case idCopyFrom:
		w.copyMenu()
		return
	case idSensor:
		showSensor()
		return
	case idUnlock:
		w.mp.unlocked = true
		w.layout()
		return
	case idBannerAction:
		w.navigate(navTarget{page: pageAdapter})
		return
	case idPickIcon:
		w.openPicker()
		return
	default:
		return
	}
	w.changed(saveDelayMs)
}

// replaceSettings takes every setting from s except the name and icon, and saves.
func (w *settingsWindow) replaceSettings(s config.Settings) {
	w.mp.s = w.keep(s)
	w.syncMouse()
	w.changed(saveDelayMs)
	w.saveNow()
}

// copyMenu: "Copy settings from…" — another mouse, or the defaults for new mice; and
// "Use these settings for new mice".
func (w *settingsWindow) copyMenu() {
	menu := call(pCreatePopupMenu)
	defer call(pDestroyMenu, menu)
	// The menu runs a modal loop, during which the tray may rebuild w.mice: its commands
	// index this copy of the addresses.
	addrs := make([]string, len(w.mice))
	for i, m := range w.mice {
		addrs[i] = m.Addr
		if m.Addr == w.addr {
			continue
		}
		name := nameOf(w.file, m.Addr)
		if name == "" {
			name = defaultMouseName
		}
		appendItem(menu, mfString, uintptr(cmdCopyMouse+i), name+" ("+shortAddr(m.Addr)+")")
	}
	appendItem(menu, mfString, cmdCopyDefault, tr.CopyDefault)
	appendItem(menu, mfSeparator, 0, "")
	appendItem(menu, mfString, cmdSaveDefault, tr.SaveDefault)
	var r rect
	call(pGetWindowRect, w.copyFrom, uintptr(unsafe.Pointer(&r)))
	flags := uintptr(tpmReturnCmd | tpmNoNotify)
	x := r.Left
	if trRTL {
		flags |= tpmLayoutRTL | tpmRightAlign
		x = r.Right
	}
	cmd := int(call(pTrackPopupMenu, menu, flags, uintptr(x), uintptr(r.Bottom), 0, w.hwnd, 0))
	f, err := config.LoadFile()
	if err != nil && !errors.Is(err, fs.ErrNotExist) && (cmd == cmdCopyDefault || cmd >= cmdCopyMouse) {
		// Unreadable (not just missing: then the built-in defaults are right): copying the
		// built-in values instead would quietly be something else than asked for.
		messageBox(w.hwnd, tr.ReadFailed+err.Error(), tr.SettingsTitle, mbOK|mbIconWarning)
		return
	}
	switch {
	case cmd == cmdCopyDefault:
		w.replaceSettings(f.Default)
	case cmd == cmdSaveDefault:
		d := w.mp.s.Valid()
		d.Name, d.Icon = "", 0
		if err := updateFile(func(f *config.File) { f.Default = d }); err != nil {
			messageBox(w.hwnd, tr.SaveFailed+err.Error(), tr.SettingsTitle, mbOK|mbIconWarning)
		}
	case cmd >= cmdCopyMouse && cmd-cmdCopyMouse < len(addrs):
		addr := addrs[cmd-cmdCopyMouse]
		if _, ok := f.Mice[addr]; !ok {
			f = w.file // not in the file yet: what the window shows for it
		}
		w.replaceSettings(f.For(addr))
	}
}

// ---- the icon picker ----

// openPicker opens the symbol grid under the ▾ button: arrows move, a click, Enter, Space
// or Esc closes it, and so does clicking elsewhere. Every move applies at once.
func (w *settingsWindow) openPicker() {
	p := &w.mp
	if p.picker != 0 {
		return
	}
	var r rect
	call(pGetWindowRect, p.pickBtn, uintptr(unsafe.Pointer(&r)))
	cw, ch := p.cell*config.IconCount/2, p.cell*2
	ww, wh := windowSizeForStyle(cw, ch, w.dpi, wsPopup|wsBorder, rtlExStyle(wsExToolWindow))
	x := r.Right - ww // right-aligned under the button
	if trRTL {
		x = r.Left
	}
	h := call(pCreateWindowExW, rtlExStyle(wsExToolWindow), uintptr(unsafe.Pointer(pickerClass)), 0,
		wsPopup|wsBorder, uintptr(x), uintptr(r.Bottom+2), uintptr(ww), uintptr(wh), w.hwnd, 0, moduleHandle(), 0)
	if h == 0 {
		return
	}
	p.picker = h
	call(pShowWindow, h, swShow)
	call(pSetFocus, h)
}

func (w *settingsWindow) pickerCell(i int) rect {
	c := w.mp.cell
	col, rw := int32(i%(config.IconCount/2)), int32(i/(config.IconCount/2))
	return rect{col * c, rw * c, (col + 1) * c, (rw + 1) * c}
}

func pickerWndProc(hwnd, msgID, wp, lp uintptr) uintptr {
	w := setWin
	if w == nil || w.mp.picker != hwnd {
		return call(pDefWindowProcW, hwnd, msgID, wp, lp)
	}
	switch uint32(msgID) {
	case wmEraseBkgnd:
		return 1
	case wmPaint:
		var ps paintStruct
		dc := call(pBeginPaint, hwnd, uintptr(unsafe.Pointer(&ps)))
		w.paintPicker(dc, hwnd)
		call(pEndPaint, hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	case wmGetDlgCode:
		return dlgcWantArrows
	case wmSetFocus, wmKillFocus:
		call(pInvalidateRect, hwnd, 0, 0)
		return 0
	case wmActivate:
		if wp&0xFFFF == 0 { // clicked elsewhere: the popup closes
			call(pPostMessageW, hwnd, wmClose, 0, 0)
		}
		return 0
	case wmClose:
		call(pDestroyWindow, hwnd)
		return 0
	case wmDestroy:
		w.mp.picker = 0
		call(pSetFocus, w.mp.pickBtn)
		return 0
	case wmLButtonDown:
		x, y := int32(int16(lp&0xFFFF)), int32(int16((lp>>16)&0xFFFF))
		for i := 0; i < config.IconCount; i++ {
			if c := w.pickerCell(i); x >= c.Left && x < c.Right && y >= c.Top && y < c.Bottom {
				w.pickIcon(i)
				call(pPostMessageW, hwnd, wmClose, 0, 0)
			}
		}
		return 0
	case wmKeyDown:
		i, per := w.mp.s.Icon, config.IconCount/2
		left, right := vkLeft, vkRight
		if trRTL { // the picker is mirrored: the left arrow goes on along the row
			left, right = vkRight, vkLeft
		}
		switch wp {
		case uintptr(left):
			i--
		case uintptr(right):
			i++
		case vkUp:
			i -= per
		case vkDown:
			i += per
		case vkHome:
			i = 0
		case vkEnd:
			i = config.IconCount - 1
		case vkReturn, vkEscape, vkSpace:
			call(pPostMessageW, hwnd, wmClose, 0, 0)
			return 0
		default:
			return call(pDefWindowProcW, hwnd, msgID, wp, lp)
		}
		w.pickIcon(max(0, min(config.IconCount-1, i)))
		return 0
	}
	return call(pDefWindowProcW, hwnd, msgID, wp, lp)
}

func (w *settingsWindow) paintPicker(dc, hwnd uintptr) {
	s := w.s96
	var rc rect
	call(pGetClientRect, hwnd, uintptr(unsafe.Pointer(&rc)))
	bg := sysColor(colorWindow)
	fillRect(dc, rc, bg)
	size := w.mp.cell - s(8)
	focused := call(pGetFocus) == hwnd
	for i := 0; i < config.IconCount; i++ {
		c := w.pickerCell(i)
		if i == w.mp.s.Icon {
			hl := sysColor(colorHighlight)
			br := call(pCreateSolidBrush, blend(bg, hl, 40).ref())
			pen := call(pCreatePen, psSolid, uintptr(max(1, s(1))), hl.ref())
			oldBr, oldPen := call(pSelectObject, dc, br), call(pSelectObject, dc, pen)
			call(pRoundRect, dc, uintptr(c.Left+1), uintptr(c.Top+1), uintptr(c.Right-1), uintptr(c.Bottom-1), uintptr(s(6)), uintptr(s(6)))
			call(pSelectObject, dc, oldBr)
			call(pSelectObject, dc, oldPen)
			call(pDeleteObject, br)
			call(pDeleteObject, pen)
			if focused {
				fr := rect{c.Left + 3, c.Top + 3, c.Right - 3, c.Bottom - 3}
				call(pDrawFocusRect, dc, uintptr(unsafe.Pointer(&fr)))
			}
		}
		x := c.Left + (c.Right-c.Left-size)/2
		y := c.Top + (c.Bottom-c.Top-size)/2
		call(pDrawIconEx, dc, uintptr(x), uintptr(y), w.mouseIcon(1, i, lookWhite, false, size), uintptr(size), uintptr(size), 0, 0, diNormal)
	}
}

// ---- the picture ----

func surfaceWndProc(hwnd, msgID, wp, lp uintptr) uintptr {
	w := setWin
	switch uint32(msgID) {
	case wmEraseBkgnd:
		return 1
	case wmPaint:
		var ps paintStruct
		dc := call(pBeginPaint, hwnd, uintptr(unsafe.Pointer(&ps)))
		unmirror(dc) // the mouse as seen from above: left stays left
		if w != nil && w.mp.picture == hwnd {
			var rc rect
			call(pGetClientRect, hwnd, uintptr(unsafe.Pointer(&rc)))
			w.paintSurface(dc, rc.Right, rc.Bottom)
		}
		call(pEndPaint, hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	}
	return call(pDefWindowProcW, hwnd, msgID, wp, lp)
}

func (w *settingsWindow) paintSurface(dc uintptr, width, height int32) {
	if width <= 0 || height <= 0 {
		return
	}
	mem := call(pCreateCompatibleDC, dc)
	unmirror(mem)
	bmp := call(pCreateCompatibleBitmap, dc, uintptr(width), uintptr(height))
	old := call(pSelectObject, mem, bmp)
	w.renderSurface(mem, width, height)
	call(pBitBlt, dc, 0, 0, uintptr(width), uintptr(height), mem, 0, 0, srcCopy)
	call(pSelectObject, mem, old)
	call(pDeleteObject, bmp)
	call(pDeleteDC, mem)
}

type zoneBand struct {
	half   float64 // |x| from the centre line
	col    color
	hatch  bool
	active bool
}

// liveTouches returns the fingers of this mouse's latest frame, and whether the monitor answers.
func (w *settingsWindow) liveTouches() ([]touch, bool) {
	f := w.mp.feed
	if f == nil || !f.connected.Load() {
		return nil, false
	}
	frame, has := f.frameOf(w.addr)
	if !has {
		return nil, true
	}
	return parseTouches(frameField(frame, "t")), true
}

// legendSlot is where one legend entry goes, from the top of the legend.
type legendSlot struct{ x, w, y, h int32 }

// legendSlots lays out the picture's legend: the zone entries two to a row, the last
// (live) line across. Returns the entries' places and the legend's height.
func (w *settingsWindow) legendSlots(texts []string, width int32) ([]legendSlot, int32) {
	s := w.s96
	_, lineH := w.measure("Ag", 0, w.font)
	slots := make([]legendSlot, len(texts))
	hOf := func(i int, cw int32) int32 {
		_, h := w.measure(texts[i], cw-s(22), w.font)
		return max(h, lineH)
	}
	var legendH int32
	half := width / 2
	for i := 0; i < len(texts); {
		if i+1 < len(texts)-1 {
			h := max(hOf(i, half-s(4)), hOf(i+1, half))
			slots[i], slots[i+1] = legendSlot{0, half - s(4), legendH, h}, legendSlot{half, width - half, legendH, h}
			legendH += h + s(4)
			i += 2
			continue
		}
		h := hOf(i, width)
		slots[i] = legendSlot{0, width, legendH, h}
		legendH += h + s(4)
		i++
	}
	return slots, legendH
}

func (w *settingsWindow) renderSurface(dc uintptr, width, height int32) {
	s := w.s96
	ms := &w.mp.s
	bg := sysColor(colorWindow)
	fillRect(dc, rect{0, 0, width, height}, bg)
	call(pSetBkMode, dc, transparent)
	oldFont := call(pSelectObject, dc, w.font)
	_, lineH := w.measure("Ag", 0, w.font)
	center := ms.ScrollZone != "anywhere"
	touches, live := w.liveTouches()

	// Legend rows at the bottom.
	type legend struct {
		text   string
		col    color
		hatch  bool
		dot    bool
		active bool
	}
	legends := []legend{
		{tr.ScrollStrip, colScroll, false, false, true},
		{tr.FreeStrip, colFree, false, false, center},
		{tr.MiddleStrip, colMiddle, true, false, ms.MiddleClick},
	}
	if !center {
		legends[0].text = tr.LegendAnywhere
	}
	if live {
		legends = append(legends, legend{tr.LegendTouches, color{65, 105, 225}, false, true, true})
	} else {
		legends = append(legends, legend{tr.LiveOff, color{170, 170, 170}, false, true, false})
	}
	texts := make([]string, len(legends))
	for i, l := range legends {
		texts[i] = l.text
	}
	slots, legendH := w.legendSlots(texts, width)

	// The surface: same proportions as the sensor window's drawing area.
	frontH := lineH
	top := frontH + s(4)
	bottomLimit := height - legendH - s(12)
	aH := float64(bottomLimit - top)
	aW := float64(width) - 2
	const aspect = 0.62 // width / height
	if aW > aH*aspect {
		aW = aH * aspect
	} else {
		aH = aW / aspect
	}
	aL := (float64(width) - aW) / 2
	aT := float64(top)
	aR, aB := aL+aW, aT+aH
	X := func(x float64) float64 { return aL + (x-surfMinX)/(surfMaxX-surfMinX)*aW }
	Y := func(y float64) float64 { return aT + (y-surfMinY)/(surfMaxY-surfMinY)*aH }

	gray := sysColor(colorGrayText)
	call(pSetTextColor, dc, gray.ref())
	drawText(dc, tr.Front, rect{0, 0, width, frontH}, rtlText(dtCenter|dtSingleLine|dtNoPrefix))

	r := math.Min(aW, aH) * 0.45
	il, it, ir, ib, d2 := iround(aL), iround(aT), iround(aR), iround(aB), iround(2*r)
	body := call(pCreateSolidBrush, colBody.ref())
	oldBr := call(pSelectObject, dc, body)
	oldPen := call(pSelectObject, dc, call(pGetStockObject, nullPen))
	call(pRoundRect, dc, uintptr(il), uintptr(it), uintptr(ir+1), uintptr(ib+1), uintptr(d2), uintptr(d2))
	call(pSelectObject, dc, oldBr)
	call(pDeleteObject, body)

	rgn := call(pCreateRoundRectRgn, uintptr(il), uintptr(it), uintptr(ir+1), uintptr(ib+1), uintptr(d2), uintptr(d2))
	call(pSelectClipRgn, dc, rgn)

	// Filled bands: nested, so each segment between edges gets the blend of what covers it.
	scrollHalf := float64(ms.ScrollStrip)
	if !center {
		scrollHalf = surfMaxX
	}
	fills := []zoneBand{
		{scrollHalf, colScroll, false, true},
		{float64(ms.FreeStrip), colFree, false, center},
	}
	edges := []float64{0, surfMaxX}
	for _, z := range fills {
		if z.active {
			edges = append(edges, math.Min(z.half, surfMaxX))
		}
	}
	for i := 1; i < len(edges); i++ { // tiny insertion sort
		for j := i; j > 0 && edges[j] < edges[j-1]; j-- {
			edges[j], edges[j-1] = edges[j-1], edges[j]
		}
	}
	for i := 1; i < len(edges); i++ {
		a, b := edges[i-1], edges[i]
		if b <= a {
			continue
		}
		mid := (a + b) / 2
		c := colBody
		touched := false
		for _, z := range fills {
			if z.active && mid < z.half {
				c = blend(c, z.col, 60)
				touched = true
			}
		}
		if !touched {
			continue
		}
		fillRect(dc, rect{iround(X(a)), it, iround(X(b)), ib + 1}, c)
		fillRect(dc, rect{iround(X(-b)), it, iround(X(-a)), ib + 1}, c)
	}
	// Middle-click zone: hatched, so the bands under it stay visible.
	if ms.MiddleClick {
		w.hatch(dc, rect{iround(X(-float64(ms.MiddleStrip))), it, iround(X(float64(ms.MiddleStrip))), ib + 1}, colMiddle)
		call(pSelectClipRgn, dc, rgn)
	}
	// Edges of every band.
	edgeLines := fills
	edgeLines = append(edgeLines, zoneBand{float64(ms.MiddleStrip), colMiddle, true, ms.MiddleClick})
	for _, z := range edgeLines {
		if !z.active || z.half >= surfMaxX {
			continue
		}
		pen := call(pCreatePen, psSolid, uintptr(max(1, s(1))), blend(colBody, z.col, 220).ref())
		call(pSelectObject, dc, pen)
		for _, x := range []float64{-z.half, z.half} {
			xi := uintptr(iround(X(x)))
			call(pMoveToEx, dc, xi, uintptr(it), 0)
			call(pLineTo, dc, xi, uintptr(ib))
		}
		call(pSelectObject, dc, call(pGetStockObject, nullPen))
		call(pDeleteObject, pen)
	}
	// Centre line.
	dash := call(pCreatePen, psDash, 1, rgb(150, 150, 150))
	call(pSelectObject, dc, dash)
	cx := uintptr(iround(X(0)))
	call(pMoveToEx, dc, cx, uintptr(it), 0)
	call(pLineTo, dc, cx, uintptr(ib))
	call(pSelectObject, dc, call(pGetStockObject, nullPen))
	call(pDeleteObject, dash)

	// Live fingers.
	k := float64(w.dpi) / 96
	for _, t := range touches {
		rad := (5 + float64(t.size)*0.8) * k
		x, y := X(float64(t.x)), Y(float64(t.y))
		c := color{65, 105, 225}
		if t.state == 4 {
			c = color{255, 140, 0}
		}
		br := call(pCreateSolidBrush, blend(colBody, c, 210).ref())
		call(pSelectObject, dc, br)
		call(pEllipse, dc, uintptr(iround(x-rad)), uintptr(iround(y-rad)), uintptr(iround(x+rad)+1), uintptr(iround(y+rad)+1))
		call(pSelectObject, dc, call(pGetStockObject, nullBrush))
		call(pDeleteObject, br)
	}
	call(pSelectClipRgn, dc, 0)
	call(pDeleteObject, rgn)

	outline := call(pCreatePen, psSolid, uintptr(max(1, s(2))), rgb(160, 160, 170))
	call(pSelectObject, dc, outline)
	call(pSelectObject, dc, call(pGetStockObject, nullBrush))
	call(pRoundRect, dc, uintptr(il), uintptr(it), uintptr(ir+1), uintptr(ib+1), uintptr(d2), uintptr(d2))
	call(pSelectObject, dc, call(pGetStockObject, nullPen))
	call(pDeleteObject, outline)

	// Legend.
	sw := s(14)
	for i, l := range legends {
		sl := slots[i]
		x, y, cw, h := sl.x, height-legendH+sl.y, sl.w, sl.h
		if trRTL { // the picture is not mirrored (see unmirror): put the legend right to left by hand
			x = width - x - cw
		}
		sy := y + (lineH-sw)/2
		sq := rect{x, sy, x + sw, sy + sw}
		tr2 := rect{x + s(22), y, x + cw, y + h}
		tflags := uintptr(0x0010 /* DT_WORDBREAK */ | dtNoPrefix)
		if trRTL {
			sq = rect{x + cw - sw, sy, x + cw, sy + sw}
			tr2 = rect{x, y, x + cw - s(22), y + h}
			tflags |= dtRight | dtRTLReading
		}
		c := l.col
		if !l.active {
			c = color{200, 200, 200}
		}
		switch {
		case l.dot:
			br := call(pCreateSolidBrush, blend(bg, c, 210).ref())
			call(pSelectObject, dc, br)
			call(pEllipse, dc, uintptr(sq.Left+s(2)), uintptr(sq.Top+s(2)), uintptr(sq.Right-s(2)), uintptr(sq.Bottom-s(2)))
			call(pSelectObject, dc, call(pGetStockObject, nullBrush))
			call(pDeleteObject, br)
		case l.hatch:
			fillRect(dc, sq, colBody)
			w.hatch(dc, sq, c)
			call(pSelectClipRgn, dc, 0)
		default:
			fillRect(dc, sq, blend(colBody, c, 90))
		}
		if !l.dot {
			frame := call(pCreatePen, psSolid, 1, blend(bg, c, 220).ref())
			call(pSelectObject, dc, frame)
			call(pSelectObject, dc, call(pGetStockObject, nullBrush))
			call(pRectangle, dc, uintptr(sq.Left), uintptr(sq.Top), uintptr(sq.Right), uintptr(sq.Bottom))
			call(pSelectObject, dc, call(pGetStockObject, nullPen))
			call(pDeleteObject, frame)
		}
		tc := sysColor(colorWindowText)
		if !l.active {
			tc = gray
		}
		call(pSetTextColor, dc, tc.ref())
		drawText(dc, l.text, tr2, tflags)
	}
	call(pSelectObject, dc, oldFont)
	call(pSelectObject, dc, oldPen)
}

// hatch draws diagonal lines over r (GDI hatch brushes would paint their background too),
// leaving the clip region narrowed to r: the caller restores it.
func (w *settingsWindow) hatch(dc uintptr, r rect, c color) {
	call(pIntersectClipRect, dc, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right), uintptr(r.Bottom))
	pen := call(pCreatePen, psSolid, uintptr(max(1, w.s96(1))), blend(colBody, c, 200).ref())
	old := call(pSelectObject, dc, pen)
	h := r.Bottom - r.Top
	for x := r.Left - h; x < r.Right; x += max(4, w.s96(6)) {
		call(pMoveToEx, dc, uintptr(x), uintptr(r.Bottom), 0)
		call(pLineTo, dc, uintptr(x+h), uintptr(r.Top))
	}
	call(pSelectObject, dc, old)
	call(pDeleteObject, pen)
}
