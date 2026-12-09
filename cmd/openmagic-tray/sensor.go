package main

// "Сенсор" window: live touches on the mouse surface and what the service made of them.
// The service streams text lines on 127.0.0.1:config.MonitorPort while a client is connected:
//   F b=<mouse>/<windows> m=<dx>,<dy> a=<id|-> x=<v|h> w=<wheel>,<pan> z=<zone>,<free>|- t=<id>:<x>:<y>:<size>:<state>,...
//   E <event code>   middle | swipe left | swipe right | swipe up | swipe down (see eventText)

import (
	"bufio"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

const (
	middleZone   = 250 // dashed lines at x = ±250
	timerRepaint = 1
)

var monitorPort = config.MonitorPort

// sensorFeed is the background reader of the monitor stream. Frames of every connected
// mouse arrive interleaved, each tagged with its address (d=); the latest one of each is
// kept. The sensor view follows the mouse touched last (current); the settings window
// shows the mouse it edits.
type sensorFeed struct {
	mu        sync.Mutex
	frames    map[string]string // by address; "" = a service that does not tag frames
	current   string
	changed   map[string]bool // frames not drawn yet, by address (settings window)
	lastEvent string
	hasEvent  bool
	eventAt   time.Time
	conn      net.Conn

	connected atomic.Bool
	dirty     atomic.Bool
	closing   atomic.Bool
	done      chan struct{}
}

func startFeed() *sensorFeed {
	f := &sensorFeed{done: make(chan struct{}), frames: map[string]string{}, changed: map[string]bool{}}
	f.dirty.Store(true)
	go f.loop()
	return f
}

// frameField returns the value of key= in a frame line, without splitting the whole line.
func frameField(line, key string) string {
	i := strings.Index(line, " "+key+"=")
	if i < 0 {
		return ""
	}
	v := line[i+len(key)+2:]
	if j := strings.IndexByte(v, ' '); j >= 0 {
		v = v[:j]
	}
	return v
}

// frame returns the latest frame of the mouse the sensor view follows.
func (f *sensorFeed) frame() (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fr, ok := f.frames[f.current]
	return fr, ok
}

// frameOf returns the latest frame of one mouse (or of an untagged stream).
func (f *sensorFeed) frameOf(addr string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fr, ok := f.frames[addr]; ok {
		return fr, true
	}
	fr, ok := f.frames[""]
	return fr, ok
}

// takeChanged reports whether a mouse's picture needs drawing again, and clears that.
func (f *sensorFeed) takeChanged(addr string) bool {
	all := f.dirty.Swap(false) // connection state, or any frame: only the mouse's count
	if !all {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.changed[addr] || f.changed[""] || f.changed["*"]
	clear(f.changed)
	return c
}

func (f *sensorFeed) loop() {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(monitorPort))
	for !f.closing.Load() {
		f.session(addr)
		f.connected.Store(false)
		f.mu.Lock()
		f.changed["*"] = true
		f.mu.Unlock()
		f.dirty.Store(true)
		select {
		case <-f.done:
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (f *sensorFeed) session(addr string) {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return
	}
	f.mu.Lock()
	if f.closing.Load() {
		f.mu.Unlock()
		c.Close()
		return
	}
	f.conn = c
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.conn = nil
		f.mu.Unlock()
		c.Close()
	}()
	f.connected.Store(true)
	f.mu.Lock()
	f.changed["*"] = true
	f.mu.Unlock()
	f.dirty.Store(true)
	r := bufio.NewReaderSize(c, 16*1024)
	for !f.closing.Load() {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		f.mu.Lock()
		if strings.HasPrefix(line, "F ") {
			addr, _ := config.NormAddr(frameField(line, "d"))
			f.frames[addr] = line
			f.changed[addr] = true
			// Follow the mouse being touched; until then, whichever speaks first.
			if _, ok := f.frames[f.current]; !ok || frameField(line, "t") != "" {
				f.current = addr
			}
		} else if strings.HasPrefix(line, "E ") {
			f.lastEvent, f.hasEvent, f.eventAt = line[2:], true, time.Now()
		}
		f.mu.Unlock()
		f.dirty.Store(true)
	}
}

// stop closes the connection (the service then stops producing frames) and ends the goroutine.
func (f *sensorFeed) stop() {
	if f.closing.Swap(true) {
		return
	}
	close(f.done)
	f.mu.Lock()
	if f.conn != nil {
		f.conn.Close()
	}
	f.mu.Unlock()
}

type sensorWindow struct {
	hwnd uintptr
	feed *sensorFeed
	// Sensor coordinate bounds; they grow when a touch falls outside.
	minX, maxX, minY, maxY float64

	// Fonts of the drawing, made for fontDpi.
	small, bold, normal uintptr
	fontDpi             uint32
}

var (
	sensor          *sensorWindow
	sensorClassOnce sync.Once
	sensorClass     *uint16
)

func registerSensorClass() {
	sensorClassOnce.Do(func() {
		sensorClass = utf16("openmagic.sensor")
		wc := wndClassEx{
			Style:     csHRedraw | csVRedraw,
			WndProc:   windows.NewCallback(sensorWndProc),
			Instance:  moduleHandle(),
			Cursor:    call(pLoadCursorW, 0, idcArrow),
			ClassName: sensorClass, // icon: setAppIcons
		}
		wc.Size = uint32(unsafe.Sizeof(wc))
		call(pRegisterClassExW, uintptr(unsafe.Pointer(&wc)))
	})
}

// showSensor opens the single sensor window or brings it to the front.
func showSensor() {
	if sensor != nil && call(pIsWindow, sensor.hwnd) != 0 {
		if call(pIsIconic, sensor.hwnd) != 0 {
			call(pShowWindow, sensor.hwnd, swRestore)
		}
		call(pSetForegroundWindow, sensor.hwnd)
		return
	}
	if w := createSensor(); w != nil {
		call(pShowWindow, w.hwnd, swShow)
		call(pSetForegroundWindow, w.hwnd)
	}
}

func closeSensor() {
	if sensor != nil && call(pIsWindow, sensor.hwnd) != 0 {
		call(pDestroyWindow, sensor.hwnd)
	}
}

// createSensor creates the window hidden, sized 380x600 client (scaled by DPI) and centred
// on its monitor's work area.
func createSensor() *sensorWindow {
	registerSensorClass()
	w := &sensorWindow{minX: -1150, maxX: 1400, minY: -1450, maxY: -50}
	sensor = w
	hwnd := call(pCreateWindowExW, rtlExStyle(0), uintptr(unsafe.Pointer(sensorClass)), uintptr(unsafe.Pointer(utf16(tr.SensorTitle))),
		wsOverlappedWindow, cwUseDefault, cwUseDefault, 380, 600, 0, 0, moduleHandle(), 0)
	if hwnd == 0 {
		sensor = nil
		return nil
	}
	w.hwnd = hwnd
	dpi := dpiForWindow(hwnd)
	ww, wh := windowSizeFor(scale(380, dpi), scale(600, dpi), dpi)
	var mi monitorInfo
	mi.Size = uint32(unsafe.Sizeof(mi))
	x, y := int32(0), int32(0)
	if mon := call(pMonitorFromWindow, hwnd, monitorDefaultToNearest); mon != 0 && call(pGetMonitorInfoW, mon, uintptr(unsafe.Pointer(&mi))) != 0 {
		x = mi.Work.Left + (mi.Work.Right-mi.Work.Left-ww)/2
		y = mi.Work.Top + (mi.Work.Bottom-mi.Work.Top-wh)/2
	}
	call(pSetWindowPos, hwnd, 0, uintptr(x), uintptr(y), uintptr(ww), uintptr(wh), swpNoZOrder|swpNoActivate)
	setAppIcons(hwnd, dpi)
	w.feed = startFeed()
	call(pSetTimer, hwnd, timerRepaint, 16, 0)
	return w
}

func scale(v int32, dpi uint32) int32 { return int32(math.Round(float64(v) * float64(dpi) / 96)) }

func windowSizeFor(cw, ch int32, dpi uint32) (int32, int32) {
	return windowSizeForStyle(cw, ch, dpi, wsOverlappedWindow, rtlExStyle(0))
}

func sensorWndProc(hwnd, msgID, wp, lp uintptr) uintptr {
	w := sensor
	if w == nil || w.hwnd != hwnd {
		return call(pDefWindowProcW, hwnd, msgID, wp, lp)
	}
	switch uint32(msgID) {
	case wmTimer:
		if wp == timerRepaint && w.feed.dirty.Swap(false) {
			call(pInvalidateRect, hwnd, 0, 0)
		}
		return 0
	case wmEraseBkgnd:
		return 1
	case wmPaint:
		var ps paintStruct
		dc := call(pBeginPaint, hwnd, uintptr(unsafe.Pointer(&ps)))
		unmirror(dc) // the mouse as seen from above: left stays left
		var rc rect
		call(pGetClientRect, hwnd, uintptr(unsafe.Pointer(&rc)))
		w.paintBuffered(dc, rc.Right, rc.Bottom, dpiForWindow(hwnd))
		call(pEndPaint, hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	case wmGetMinMaxInfo:
		mmi := fromLParam[minMaxInfo](lp)
		dpi := dpiForWindow(hwnd)
		mw, mh := windowSizeFor(scale(260, dpi), scale(360, dpi), dpi)
		mmi.MinTrackSize = point{mw, mh}
		return 0
	case wmSize:
		// No redraws while minimized; the feed keeps reading, so the view is current again
		// right after.
		if w.feed == nil { // still being created
			break
		}
		if wp == sizeMinimized {
			call(pKillTimer, hwnd, timerRepaint)
		} else {
			call(pSetTimer, hwnd, timerRepaint, 16, 0)
			w.feed.dirty.Store(true)
		}
		return 0
	case wmDpiChanged:
		r := fromLParam[rect](lp)
		call(pSetWindowPos, hwnd, 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top),
			swpNoZOrder|swpNoActivate)
		setAppIcons(hwnd, uint32(wp&0xFFFF))
		w.feed.dirty.Store(true)
		return 0
	case wmDestroy:
		call(pKillTimer, hwnd, timerRepaint)
		w.feed.stop()
		setAppIcons(hwnd, 0)
		w.setFonts(0)
		sensor = nil
		return 0
	}
	return call(pDefWindowProcW, hwnd, msgID, wp, lp)
}

// setFonts makes the drawing's fonts for dpi (once per DPI); 0 only deletes them.
func (w *sensorWindow) setFonts(dpi uint32) {
	if dpi == w.fontDpi && dpi != 0 {
		return
	}
	for _, f := range []uintptr{w.small, w.bold, w.normal} {
		if f != 0 {
			call(pDeleteObject, f)
		}
	}
	w.small, w.bold, w.normal, w.fontDpi = 0, 0, 0, dpi
	if dpi == 0 {
		return
	}
	pt := func(points float64) int32 { return iround(points * float64(dpi) / 72) }
	w.small = textFont(pt(8), false)
	w.bold = createFont(pt(8), true, cleartypeQuality) // finger numbers
	w.normal = textFont(pt(9), false)
}

// paintBuffered renders into a memory bitmap and copies it in one BitBlt (no flicker).
func (w *sensorWindow) paintBuffered(dc uintptr, width, height int32, dpi uint32) {
	if width <= 0 || height <= 0 {
		return
	}
	mem := call(pCreateCompatibleDC, dc)
	unmirror(mem)
	bmp := call(pCreateCompatibleBitmap, dc, uintptr(width), uintptr(height))
	old := call(pSelectObject, mem, bmp)
	w.render(mem, width, height, dpi)
	call(pBitBlt, dc, 0, 0, uintptr(width), uintptr(height), mem, 0, 0, srcCopy)
	call(pSelectObject, mem, old)
	call(pDeleteObject, bmp)
	call(pDeleteDC, mem)
}

func parseFrame(line string) map[string]string {
	d := map[string]string{}
	if len(line) < 2 {
		return d
	}
	for _, part := range strings.Split(line[2:], " ") {
		if i := strings.IndexByte(part, '='); i > 0 {
			d[part[:i]] = part[i+1:]
		}
	}
	return d
}

func ints(s string) []int {
	parts := strings.Split(s, ",")
	r := make([]int, len(parts))
	for i, p := range parts {
		r[i], _ = strconv.Atoi(strings.TrimSpace(p))
	}
	return r
}

func buttons(mask string) string {
	m, _ := strconv.Atoi(mask)
	var s []string
	for _, b := range []struct {
		bit  int
		name string
	}{{1, tr.BtnLeft}, {2, tr.BtnRight}, {4, tr.BtnMiddle}, {8, tr.BtnBack}, {16, tr.BtnForward}} {
		if m&b.bit != 0 {
			s = append(s, b.name)
		}
	}
	if len(s) == 0 {
		return "—"
	}
	return strings.Join(s, " ")
}

// eventText translates a gesture event of the monitor stream (a language-neutral code);
// a code this version does not know is shown as it came.
func eventText(code string) string {
	switch code {
	case "middle":
		return tr.EvMiddle
	case "swipe left":
		return tr.EvSwipeLeft
	case "swipe right":
		return tr.EvSwipeRight
	case "swipe up":
		return tr.EvSwipeUp
	case "swipe down":
		return tr.EvSwipeDown
	}
	return code
}

// blend mixes fg over bg with opacity a/255 — GDI has no alpha brushes.
func blend(bg, fg color, a int) color {
	mix := func(b, f uint8) uint8 { return uint8((int(b)*(255-a) + int(f)*a + 127) / 255) }
	return color{mix(bg.R, fg.R), mix(bg.G, fg.G), mix(bg.B, fg.B)}
}

func (c color) ref() uintptr { return rgb(c.R, c.G, c.B) }

type touch struct{ id, x, y, size, state int }

// parseTouches reads the t= field of a frame: <id>:<x>:<y>:<size>:<state>,...
func parseTouches(t string) []touch {
	var touches []touch
	if t == "" {
		return nil
	}
	for _, p := range strings.Split(t, ",") {
		v := strings.Split(p, ":")
		if len(v) != 5 {
			continue
		}
		var a [5]int
		for i := range a {
			a[i], _ = strconv.Atoi(v[i])
		}
		touches = append(touches, touch{a[0], a[1], a[2], a[3], a[4]})
	}
	return touches
}

func fillRect(dc uintptr, r rect, c color) {
	br := call(pCreateSolidBrush, c.ref())
	call(pFillRect, dc, uintptr(unsafe.Pointer(&r)), br)
	call(pDeleteObject, br)
}

func iround(v float64) int32 { return int32(math.Round(v)) }

func (w *sensorWindow) render(dc uintptr, width, height int32, dpi uint32) {
	f := w.feed
	frame, hasFrame := f.frame()
	f.mu.Lock()
	ev, hasEvent, evAt := f.lastEvent, f.hasEvent, f.eventAt
	f.mu.Unlock()
	connected := f.connected.Load()
	d := map[string]string{}
	if hasFrame {
		d = parseFrame(frame)
	}

	touches := parseTouches(d["t"])
	for _, tc := range touches {
		w.minX = math.Min(w.minX, float64(tc.x-50))
		w.maxX = math.Max(w.maxX, float64(tc.x+50))
		w.minY = math.Min(w.minY, float64(tc.y-50))
		w.maxY = math.Max(w.maxY, float64(tc.y+50))
	}

	k := float64(dpi) / 96
	w.setFonts(dpi)
	small, bold, normal := w.small, w.bold, w.normal
	// Footer lines: as tall as the script's font needs (Devanagari and Arabic are taller).
	oldFont := call(pSelectObject, dc, normal)
	lr := rect{}
	measureText(dc, "Ag "+tr.Legend+tr.WaitingMouse, &lr)
	lineH := max(float64(lr.Bottom-lr.Top)+2*k, 18*k)
	call(pSelectObject, dc, small)
	measureText(dc, "Ag "+tr.Front, &lr)
	pad, footer, top := 20*k, 6*lineH+12*k, max(16*k, float64(lr.Bottom-lr.Top)+2*k)
	white := color{255, 255, 255}
	fillRect(dc, rect{0, 0, width, height}, white)

	aL, aT := pad, pad+top
	aW, aH := float64(width)-2*pad, float64(height)-2*pad-top-footer
	if aW < 10 {
		aW = 10
	}
	if aH < 10 {
		aH = 10
	}
	aR, aB := aL+aW, aT+aH
	X := func(x float64) float64 { return aL + (x-w.minX)/(w.maxX-w.minX)*aW }
	Y := func(y float64) float64 { return aT + (y-w.minY)/(w.maxY-w.minY)*aH }

	// Mouse outline: a "stadium" rounded rectangle.
	bodyCol := color{246, 246, 248}
	r := math.Min(aW, aH) * 0.45
	il, it, ir, ib, d2 := iround(aL), iround(aT), iround(aR), iround(aB), iround(2*r)
	body := call(pCreateSolidBrush, bodyCol.ref())
	oldBr := call(pSelectObject, dc, body)
	oldPen := call(pSelectObject, dc, call(pGetStockObject, nullPen))
	call(pRoundRect, dc, uintptr(il), uintptr(it), uintptr(ir+1), uintptr(ib+1), uintptr(d2), uintptr(d2))
	call(pSelectObject, dc, oldBr)
	call(pDeleteObject, body)

	rgn := call(pCreateRoundRectRgn, uintptr(il), uintptr(it), uintptr(ir+1), uintptr(ib+1), uintptr(d2), uintptr(d2))
	call(pSelectClipRgn, dc, rgn)
	// Scroll band: the edges are softly filtered, the middle is not filtered.
	blue := color{30, 120, 255}
	if z, okZ := d["z"]; okZ && z != "-" {
		zz := ints(z)
		if len(zz) >= 2 {
			outer := blend(bodyCol, blue, 40)
			inner := blend(outer, blue, 45)
			fillRect(dc, rect{iround(X(float64(-zz[0]))), it, iround(X(float64(zz[0]))), ib + 1}, outer)
			fillRect(dc, rect{iround(X(float64(-zz[1]))), it, iround(X(float64(zz[1]))), ib + 1}, inner)
		}
	}
	call(pSetBkMode, dc, transparent)
	dash := call(pCreatePen, psDash, 1, rgb(150, 150, 150))
	call(pSelectObject, dc, dash)
	for _, x := range []float64{-middleZone, middleZone} {
		xi := uintptr(iround(X(x)))
		call(pMoveToEx, dc, xi, uintptr(it), 0)
		call(pLineTo, dc, xi, uintptr(ib))
	}
	call(pSelectObject, dc, call(pGetStockObject, nullPen))
	call(pDeleteObject, dash)
	call(pSelectClipRgn, dc, 0)
	call(pDeleteObject, rgn)

	outline := call(pCreatePen, psSolid, uintptr(max(1, iround(2*k))), rgb(160, 160, 170))
	call(pSelectObject, dc, outline)
	call(pSelectObject, dc, call(pGetStockObject, nullBrush))
	call(pRoundRect, dc, uintptr(il), uintptr(it), uintptr(ir+1), uintptr(ib+1), uintptr(d2), uintptr(d2))
	call(pSelectObject, dc, call(pGetStockObject, nullPen))
	call(pDeleteObject, outline)

	call(pSelectObject, dc, small)
	call(pSetTextColor, dc, rgb(128, 128, 128))
	drawText(dc, tr.Front, rect{0, iround(pad - 2), width, iround(pad + top)}, rtlText(dtCenter|dtSingleLine|dtNoPrefix|dtNoClip))

	active, hasActive := d["a"]
	call(pSelectObject, dc, bold)
	call(pSetTextColor, dc, rgb(255, 255, 255))
	for _, t := range touches {
		rad := (7 + float64(t.size)*1.1) * k
		cx, cy := X(float64(t.x)), Y(float64(t.y))
		id := strconv.Itoa(t.id)
		isActive := hasActive && active == id
		var c color
		alpha := 160
		switch {
		case isActive:
			c, alpha = color{65, 105, 225}, 220 // RoyalBlue
		case t.state == 4:
			c = color{255, 140, 0} // DarkOrange
		default:
			c = color{192, 192, 192} // Silver
		}
		c = blend(bodyCol, c, alpha)
		br := call(pCreateSolidBrush, c.ref())
		call(pSelectObject, dc, br)
		call(pEllipse, dc, uintptr(iround(cx-rad)), uintptr(iround(cy-rad)), uintptr(iround(cx+rad)+1), uintptr(iround(cy+rad)+1))
		call(pSelectObject, dc, call(pGetStockObject, nullBrush))
		call(pDeleteObject, br)
		drawText(dc, id, rect{iround(cx - 40), iround(cy - 20), iround(cx + 40), iround(cy + 20)},
			dtCenter|dtVCenter|dtSingleLine|dtNoPrefix|dtNoClip)
	}

	// Footer.
	var lines []string
	switch {
	case !connected:
		lines = append(lines, fmt.Sprintf(tr.NoService, monitorPort))
	case !hasFrame:
		lines = append(lines, tr.WaitingMouse)
	default:
		b := []string{"0", "0"}
		if v, okB := d["b"]; okB {
			b = strings.Split(v, "/")
		}
		winButtons := "0"
		if len(b) > 1 {
			winButtons = b[1]
		}
		lines = append(lines, fmt.Sprintf(tr.ButtonsLine, buttons(b[0]), buttons(winButtons)))
		m := "0,0"
		if v, okM := d["m"]; okM {
			m = v
		}
		lines = append(lines, tr.MouseMove+m)
		wv := "0,0"
		if v, okW := d["w"]; okW {
			wv = v
		}
		wh := ints(wv)
		pan := 0
		if len(wh) > 1 {
			pan = wh[1]
		}
		s := fmt.Sprintf(tr.Wheel, wh[0], pan)
		if hasActive && active != "-" {
			axis := tr.AxisV
			if d["x"] == "h" {
				axis = tr.AxisH
			}
			s += fmt.Sprintf(tr.Leads, active, axis)
		}
		lines = append(lines, s)
	}
	age := time.Since(evAt)
	if hasEvent && age < 2*time.Second {
		lines = append(lines, tr.Gesture+eventText(ev))
	}
	lines = append(lines, tr.Legend)
	call(pSelectObject, dc, normal)
	call(pSetTextColor, dc, rgb(0, 0, 0))
	y := float64(height) - footer + 4*k
	textW := width - 2*iround(pad)
	for _, l := range lines {
		// A line too long for the window (all five buttons in a long language) wraps;
		// the footer has room for one extra line.
		m := rect{0, 0, textW, 0}
		measureText(dc, l, &m)
		h := max(lineH, float64(m.Bottom-m.Top))
		r := rect{iround(pad), iround(y), iround(pad) + textW, iround(y + h)}
		flags := uintptr(0x0010 /* DT_WORDBREAK */ | dtNoPrefix | dtNoClip)
		if trRTL { // the drawing is not mirrored (see unmirror): align the text by hand
			flags |= dtRight | dtRTLReading
		}
		drawText(dc, l, r, flags)
		y += h
	}
	call(pSelectObject, dc, oldFont)
	call(pSelectObject, dc, oldPen)
	if hasEvent && age < 2100*time.Millisecond {
		f.dirty.Store(true) // remove the gesture caption on time
	}
}
