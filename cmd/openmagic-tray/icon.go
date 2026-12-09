package main

// Tray icons: the battery percentage first, as large and crisp as the icon allows, in the
// system font (Segoe UI Semibold): black on a light taskbar, white on a dark one, red at
// lowPercent and below. A mouse can carry a small symbol badge (star, heart, …: one of
// config.IconCount-1, 0 = none) in the top right corner to tell several mice apart; while
// charging a bolt sits in the top left corner. With a badge the digits move down and get
// a little smaller; a 1-px gap is knocked out around every badge.
//
// Shapes are drawn here in Go (supersampled vector predicates); the digits are rendered by
// GDI with grayscale antialiasing and used as coverage.

import (
	"math"
	"strconv"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

type color struct{ R, G, B uint8 }

const lowPercent = 20

type iconSpec struct {
	symbol   int    // badge: 0 = none, 1..config.IconCount-1
	label    string // digits, "?" or "full"; "" = nothing connected (an empty battery)
	charging bool   // the bolt badge
	low      bool   // the label in red
	dark     bool   // dark taskbar: white instead of black
}

func labelColor(sp iconSpec) color {
	switch {
	case sp.low && sp.dark:
		return color{255, 90, 90}
	case sp.low:
		return color{200, 0, 0}
	case sp.dark:
		return color{255, 255, 255}
	}
	return color{0, 0, 0}
}

// inkColor is the plain glyph colour for a background: black, or white on a dark one.
func inkColor(dark bool) color {
	if dark {
		return color{255, 255, 255}
	}
	return color{0, 0, 0}
}

// ---- canvas ----

// cover is a coverage map (0..1) of an n×n icon.
type cover []float64

// canvas accumulates premultiplied colour.
type canvas struct {
	n          int
	r, g, b, a []float64
}

func newCanvas(n int) *canvas {
	return &canvas{n, make([]float64, n*n), make([]float64, n*n), make([]float64, n*n), make([]float64, n*n)}
}

// paint puts colour c with coverage cv over the canvas.
func (cv *canvas) paint(c color, alpha float64, k cover) {
	for i, a := range k {
		a *= alpha
		if a <= 0 {
			continue
		}
		a = math.Min(a, 1)
		cv.r[i] = float64(c.R)*a + cv.r[i]*(1-a)
		cv.g[i] = float64(c.G)*a + cv.g[i]*(1-a)
		cv.b[i] = float64(c.B)*a + cv.b[i]*(1-a)
		cv.a[i] = a + cv.a[i]*(1-a)
	}
}

// bgra returns straight-alpha BGRA pixels, top-down (what CreateIconIndirect expects).
func (cv *canvas) bgra() []byte {
	pix := make([]byte, cv.n*cv.n*4)
	for i := range cv.a {
		a := cv.a[i]
		if a <= 0.002 {
			continue
		}
		to := func(v float64) byte { return byte(math.Max(0, math.Min(255, math.Round(v/a)))) }
		pix[i*4], pix[i*4+1], pix[i*4+2], pix[i*4+3] = to(cv.b[i]), to(cv.g[i]), to(cv.r[i]), byte(math.Round(a*255))
	}
	return pix
}

func clamp01(v float64) float64 { return math.Max(0, math.Min(1, v)) }

// shape is a figure in the unit square: inside(u, v), u to the right, v down.
type shape func(u, v float64) bool

// rasterize covers the box (x, y, w, h) of an n×n icon with a shape, 5×5 samples a pixel.
func rasterize(n int, f shape, x, y, w, h float64) cover {
	k := make(cover, n*n)
	const ss = 5
	for py := max(0, int(y)); py < min(n, int(math.Ceil(y+h))); py++ {
		for px := max(0, int(x)); px < min(n, int(math.Ceil(x+w))); px++ {
			hit := 0
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					u := (float64(px) + (float64(sx)+0.5)/ss - x) / w
					v := (float64(py) + (float64(sy)+0.5)/ss - y) / h
					if u >= 0 && u < 1 && v >= 0 && v < 1 && f(u, v) {
						hit++
					}
				}
			}
			k[py*n+px] = float64(hit) / ss / ss
		}
	}
	return k
}

// dilate grows a coverage map by one pixel (the knock-out gap around a badge).
func dilate(n int, k cover) cover {
	out := make(cover, len(k))
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			m := 0.0
			for dy := -1; dy <= 1; dy++ {
				for dx := -1; dx <= 1; dx++ {
					if xx, yy := x+dx, y+dy; xx >= 0 && yy >= 0 && xx < n && yy < n {
						m = math.Max(m, k[yy*n+xx])
					}
				}
			}
			out[y*n+x] = m
		}
	}
	return out
}

// ---- shapes ----

func disc(cx, cy, r float64) shape {
	return func(u, v float64) bool { return (u-cx)*(u-cx)+(v-cy)*(v-cy) <= r*r }
}

func poly(pts ...[2]float64) shape {
	return func(u, v float64) bool {
		in := false
		for i, j := 0, len(pts)-1; i < len(pts); j, i = i, i+1 {
			xi, yi, xj, yj := pts[i][0], pts[i][1], pts[j][0], pts[j][1]
			if (yi > v) != (yj > v) && u < (xj-xi)*(v-yi)/(yj-yi)+xi {
				in = !in
			}
		}
		return in
	}
}

func box(x0, y0, x1, y1 float64) shape {
	return func(u, v float64) bool { return u >= x0 && u <= x1 && v >= y0 && v <= y1 }
}

func union(fs ...shape) shape {
	return func(u, v float64) bool {
		for _, f := range fs {
			if f(u, v) {
				return true
			}
		}
		return false
	}
}

func minus(a, b shape) shape { return func(u, v float64) bool { return a(u, v) && !b(u, v) } }

func star() shape {
	var pts [][2]float64
	for i := 0; i < 10; i++ {
		r := 0.52
		if i%2 == 1 {
			r = 0.23
		}
		a := -math.Pi/2 + float64(i)*math.Pi/5
		pts = append(pts, [2]float64{0.5 + r*math.Cos(a), 0.55 + r*math.Sin(a)})
	}
	return poly(pts...)
}

func sun() shape {
	rays := []shape{disc(0.5, 0.5, 0.24)}
	for i := 0; i < 8; i++ {
		a := float64(i) * math.Pi / 4
		c, s := math.Cos(a), math.Sin(a)
		rays = append(rays, func(u, v float64) bool {
			x, y := u-0.5, v-0.5
			along, across := x*c+y*s, -x*s+y*c
			return along > 0.33 && along < 0.5 && math.Abs(across) < 0.07
		})
	}
	return union(rays...)
}

// symbols are the badges a mouse can be given, 1..config.IconCount-1 (index 0 = none).
// Simple, solid shapes: they must read at 6 px. No bolt (it means charging).
var symbols = []shape{
	nil,
	star(), // 1
	union(disc(0.29, 0.34, 0.25), disc(0.71, 0.34, 0.25), poly([2]float64{0.06, 0.45}, [2]float64{0.94, 0.45}, [2]float64{0.5, 0.94})), // 2 heart
	disc(0.5, 0.5, 0.44), // 3 dot
	func(u, v float64) bool { d := math.Hypot(u-0.5, v-0.5); return d <= 0.48 && d >= 0.27 }, // 4 ring
	box(0.1, 0.1, 0.9, 0.9), // 5 square
	poly([2]float64{0.5, 0.04}, [2]float64{0.98, 0.92}, [2]float64{0.02, 0.92}),                            // 6 triangle
	func(u, v float64) bool { return math.Abs(u-0.5)+math.Abs(v-0.5) <= 0.52 },                             // 7 diamond
	minus(disc(0.46, 0.5, 0.46), disc(0.7, 0.36, 0.38)),                                                    // 8 moon
	union(box(0.36, 0.02, 0.64, 0.98), box(0.02, 0.36, 0.98, 0.64)),                                        // 9 plus
	union(disc(0.5, 0.64, 0.34), poly([2]float64{0.5, 0}, [2]float64{0.19, 0.55}, [2]float64{0.81, 0.55})), // 10 drop
	union(disc(0.29, 0.56, 0.23), disc(0.71, 0.56, 0.23), poly([2]float64{0.06, 0.52}, [2]float64{0.94, 0.52}, [2]float64{0.5, 0.02}),
		poly([2]float64{0.5, 0.55}, [2]float64{0.28, 1}, [2]float64{0.72, 1})), // 11 spade
	union(disc(0.5, 0.27, 0.23), disc(0.25, 0.6, 0.23), disc(0.75, 0.6, 0.23), poly([2]float64{0.5, 0.45}, [2]float64{0.28, 1}, [2]float64{0.72, 1})), // 12 club
	poly([2]float64{0.04, 0.9}, [2]float64{0.04, 0.2}, [2]float64{0.3, 0.48}, [2]float64{0.5, 0.08}, [2]float64{0.7, 0.48},
		[2]float64{0.96, 0.2}, [2]float64{0.96, 0.9}), // 13 crown
	union(box(0.08, 0.02, 0.26, 0.98), poly([2]float64{0.26, 0.02}, [2]float64{0.96, 0.28}, [2]float64{0.26, 0.56})), // 14 flag
	union(func(u, v float64) bool { x, y := (u-0.33)/0.3, (v-0.76)/0.22; return x*x+y*y <= 1 },
		box(0.5, 0.06, 0.63, 0.76), poly([2]float64{0.63, 0.06}, [2]float64{0.96, 0.3}, [2]float64{0.63, 0.36})), // 15 note
	func(u, v float64) bool {
		return math.Hypot(u-0.98, v-0.98) <= 0.86 && math.Hypot(u-0.02, v-0.02) <= 0.86
	}, // 16 leaf
	union(disc(0.3, 0.62, 0.24), disc(0.56, 0.44, 0.3), disc(0.78, 0.64, 0.21), box(0.3, 0.62, 0.78, 0.86)), // 17 cloud
	func(u, v float64) bool {
		x, y := u-0.5, v-0.5
		return (math.Abs(x-y) < 0.2 || math.Abs(x+y) < 0.2) && math.Abs(x) < 0.48 && math.Abs(y) < 0.48
	}, // 18 cross
	sun(), // 19
}

// none is the picker's "no symbol" cell: a slashed ring.
var none = func(u, v float64) bool {
	d := math.Hypot(u-0.5, v-0.5)
	return (d <= 0.46 && d >= 0.34) || (d <= 0.46 && math.Abs((u-0.5)+(v-0.5)) < 0.06)
}

var boltShape = poly([2]float64{0.66, 0}, [2]float64{0.08, 0.58}, [2]float64{0.46, 0.58}, [2]float64{0.34, 1},
	[2]float64{0.92, 0.4}, [2]float64{0.54, 0.4})

// battery is a battery lying on its side, nub on the right; filled or empty.
func batteryShape(w, h, t float64, full bool) shape {
	nub := 0.1
	return func(u, v float64) bool {
		x, y := u*w, v*h
		bw := w * (1 - nub)
		if x > bw { // the nub
			return y > h*0.3 && y < h*0.7
		}
		edge := x < t || x > bw-t || y < t || y > h-t
		if edge {
			return true
		}
		return full && x > 2*t && x < bw-2*t && y > 2*t && y < h-2*t
	}
}

// ---- digits ----

// ink is text coverage cropped to its glyphs.
type ink struct {
	w, h int
	cov  []float64
}

type textMetric struct {
	Height, Ascent, Descent, InternalLeading, ExternalLeading int32
	AveCharWidth, MaxCharWidth, Weight, Overhang              int32
	DigitizedAspectX, DigitizedAspectY                        int32
	Rest                                                      [16]byte
}

// systemFace is the face of the system message font (Segoe UI on every current Windows).
func systemFace() string {
	var m nonClientMetrics
	m.Size = uint32(unsafe.Sizeof(m))
	if call(pSystemParametersInfoW, spiGetNonClientMetrics, uintptr(m.Size), uintptr(unsafe.Pointer(&m)), 0) != 0 {
		if f := windows.UTF16ToString(m.MessageFont.FaceName[:]); f != "" {
			return f
		}
	}
	return "Segoe UI"
}

var (
	digitFaceOnce sync.Once
	digitFace     string
	digitWeight   uintptr
)

// digitFont: the system font's semibold cut ("Segoe UI Semibold"), else the system font bold.
func digitFont(em int) uintptr {
	digitFaceOnce.Do(func() {
		digitFace, digitWeight = systemFace(), fwBold
		semi := digitFace + " Semibold"
		f := createFontFace(semi, 12, false, antialiasedQuality)
		if fontIs(f, semi) {
			digitFace, digitWeight = semi, 600
		}
		call(pDeleteObject, f)
	})
	return call(pCreateFontW, uintptr(-em), 0, 0, 0, digitWeight, 0, 0, 0,
		defaultCharset, 0, 0, antialiasedQuality, 0, uintptr(unsafe.Pointer(utf16(digitFace))))
}

// inkText renders label at em pixels with grayscale antialiasing and crops it to its glyphs.
func inkText(label string, em int) ink {
	W, H := em*4+8, em*2+8
	screen := call(pGetDC, 0)
	dc := call(pCreateCompatibleDC, screen)
	call(pReleaseDC, 0, screen)
	defer call(pDeleteDC, dc)
	bi := bitmapInfo{Header: bitmapInfoHeader{Width: int32(W), Height: int32(-H), Planes: 1, BitCount: 32}}
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	var bits unsafe.Pointer
	bmp := call(pCreateDIBSection, dc, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 || bits == nil {
		return ink{}
	}
	defer call(pDeleteObject, bmp)
	pix := unsafe.Slice((*byte)(bits), W*H*4)
	oldBmp := call(pSelectObject, dc, bmp)
	defer call(pSelectObject, dc, oldBmp)
	font := digitFont(em)
	old := call(pSelectObject, dc, font)
	call(pSetBkMode, dc, transparent)
	call(pSetTextColor, dc, rgb(255, 255, 255))
	drawText(dc, label, rect{4, 4, int32(W), int32(H)}, dtSingleLine|dtNoPrefix|dtNoClip)
	call(pSelectObject, dc, old)
	call(pDeleteObject, font)
	call(pGdiFlush) // the pixels are read directly below
	x0, y0, x1, y1 := W, H, -1, -1
	for y := 0; y < H; y++ {
		for x := 0; x < W; x++ {
			if max(pix[(y*W+x)*4], pix[(y*W+x)*4+1], pix[(y*W+x)*4+2]) > 6 {
				x0, y0, x1, y1 = min(x0, x), min(y0, y), max(x1, x), max(y1, y)
			}
		}
	}
	if x1 < 0 {
		return ink{}
	}
	k := ink{w: x1 - x0 + 1, h: y1 - y0 + 1}
	k.cov = make([]float64, k.w*k.h)
	for y := 0; y < k.h; y++ {
		for x := 0; x < k.w; x++ {
			p := pix[((y+y0)*W+x+x0)*4:]
			k.cov[y*k.w+x] = float64(max(p[0], p[1], p[2])) / 255
		}
	}
	return k
}

type emKey struct {
	size, maxH, maxW int
	label            string
}

var (
	emMu    sync.Mutex
	emCache = map[emKey]int{}
)

// fitEm is the largest font size at which label's glyphs fit maxW × maxH pixels.
func fitEm(label string, size, maxH, maxW int) int {
	key := emKey{size, maxH, maxW, label}
	emMu.Lock()
	defer emMu.Unlock()
	if em, ok := emCache[key]; ok {
		return em
	}
	em := int(float64(maxH)/0.7) + 2
	for ; em > 4; em-- {
		if k := inkText(label, em); k.h <= maxH && k.w <= maxW {
			break
		}
	}
	emCache[key] = em
	return em
}

// ---- icons ----

// renderIcon draws a tray icon of size×size pixels and returns straight-alpha BGRA, top-down.
func renderIcon(size int, sp iconSpec) []byte {
	cv := newCanvas(size)
	S := float64(size)
	tc := labelColor(sp)
	if sp.label == "" { // nothing connected: an empty battery, faint
		w, h := math.Round(S*0.9), math.Round(S*0.5)
		t := math.Max(1, math.Round(S/16))
		cv.paint(inkColor(sp.dark), 0.55, rasterize(size, batteryShape(w, h, t, false), math.Round((S-w)/2), math.Round((S-h)/2), w, h))
		return cv.bgra()
	}
	// Badges in the top corners: the symbol right, the charging bolt left.
	b := math.Round(S * 0.34) // 5 px at 16
	var badges cover
	addBadge := func(k cover) {
		cv.paint(inkColor(sp.dark), 1, k)
		if badges == nil {
			badges = make(cover, len(k))
		}
		for i := range k {
			badges[i] = math.Max(badges[i], k[i])
		}
	}
	if sp.symbol > 0 && sp.symbol < len(symbols) {
		addBadge(rasterize(size, symbols[sp.symbol], S-b, 0, b, b))
	}
	if sp.charging {
		addBadge(rasterize(size, boltShape, 0, 0, b, b))
	}
	maxH := size
	if badges != nil {
		maxH = size - int(b) - 1 // under the badges, a pixel apart
	}
	maxH = min(maxH, int(math.Round(S*0.75)))

	var digits cover
	place := func(k ink, bottom bool) {
		ox := (size - k.w) / 2
		oy := (size - k.h + 1) / 2
		if bottom {
			oy = size - k.h
		}
		digits = make(cover, size*size)
		for y := 0; y < k.h; y++ {
			for x := 0; x < k.w; x++ {
				if xx, yy := ox+x, oy+y; xx >= 0 && yy >= 0 && xx < size && yy < size {
					digits[yy*size+xx] = k.cov[y*k.w+x]
				}
			}
		}
	}
	em := fitEm("88", size, maxH, size)
	switch label := sp.label; {
	case label == "full" || label == "100":
		// Three digits never fit at the two-digit size; a full battery reads at every size
		// and keeps the icon looking the same from 16 to 32 px.
		w := S - 2
		h := math.Round(math.Min(S*0.56, float64(maxH)))
		y := math.Round((S - h) / 2)
		if badges != nil {
			y = S - h - 1
		}
		t := math.Max(1, math.Round(S/14))
		digits = rasterize(size, batteryShape(w, h, t, true), 1, y, w, h)
	default:
		place(inkText(label, em), badges != nil)
	}
	if badges != nil {
		gap := dilate(size, badges)
		for i := range digits {
			digits[i] *= 1 - gap[i]
		}
	}
	cv.paint(tc, 1, digits)
	return cv.bgra()
}

// renderSymbol draws a badge alone, filling the icon (the settings picker): 0 = "none".
func renderSymbol(size, symbol int, c color) []byte {
	cv := newCanvas(size)
	S := float64(size)
	f, alpha := none, 0.5
	if symbol > 0 && symbol < len(symbols) {
		f, alpha = symbols[symbol], 1
	}
	m := math.Round(S * 0.1)
	cv.paint(c, alpha, rasterize(size, f, m, m, S-2*m, S-2*m))
	return cv.bgra()
}

// makeIconPixels turns BGRA pixels into an HICON (0 on failure).
func makeIconPixels(size int, pix []byte) uintptr {
	screen := call(pGetDC, 0)
	dc := call(pCreateCompatibleDC, screen)
	call(pReleaseDC, 0, screen)
	defer call(pDeleteDC, dc)
	bi := bitmapInfo{Header: bitmapInfoHeader{Width: int32(size), Height: int32(-size), Planes: 1, BitCount: 32}}
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	var bits unsafe.Pointer
	bmp := call(pCreateDIBSection, dc, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 || bits == nil {
		return 0
	}
	defer call(pDeleteObject, bmp)
	copy(unsafe.Slice((*byte)(bits), len(pix)), pix)
	maskBits := make([]byte, (size+15)/16*2*size) // all zero: alpha decides; rows WORD-aligned
	mask := call(pCreateBitmap, uintptr(size), uintptr(size), 1, 1, uintptr(unsafe.Pointer(&maskBits[0])))
	defer call(pDeleteObject, mask)
	ii := iconInfo{FIcon: 1, HbmMask: mask, HbmColor: bmp}
	return call(pCreateIconIndirect, uintptr(unsafe.Pointer(&ii)))
}

// makeIcon renders a tray icon as an HICON.
func makeIcon(size int, sp iconSpec) uintptr { return makeIconPixels(size, renderIcon(size, sp)) }

// trayIconSize is the small icon size at the system DPI (the taskbar's).
func trayIconSize() int {
	size := 0
	if pGetSystemMetricsForDpi.Find() == nil {
		size = int(int32(call(pGetSystemMetricsForDpi, smCxSmIcon, uintptr(dpiForSystem()))))
	}
	if size <= 0 {
		size = int(int32(call(pGetSystemMetrics, smCxSmIcon)))
	}
	if size <= 0 {
		size = 16
	}
	return size
}

// darkTaskbar: the taskbar uses the dark theme (Windows' default "dark" system mode).
func darkTaskbar() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return true // no themes (old Windows): the taskbar is dark
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("SystemUsesLightTheme")
	return err != nil || v == 0
}

// batterySpec is the tray icon of one mouse in a given battery state.
func batterySpec(symbol int, st batteryState, dark bool) iconSpec {
	sp := iconSpec{symbol: symbol, dark: dark, label: "?"}
	if st.ok() {
		sp.label = strconv.Itoa(st.Percent)
		if st.Full || st.Percent >= 100 {
			sp.label = "full"
		}
		sp.charging = st.Charging && !st.Full
		sp.low = st.Percent <= lowPercent && !sp.charging && sp.label != "full"
	}
	return sp
}

// ---- the app icon ----

// renderAppIcon draws the openmagic icon (installer/genicon: a mouse seen from above with
// its scroll strip) as straight-alpha BGRA, top-down. The windows carry it: an .exe built
// without a resource compiler has no icon of its own to load.
func renderAppIcon(size int) []byte {
	s := float64(size)
	w, h := 0.56*s, 0.9*s
	cx, cy, r := s/2, s/2, w/2
	body, edge, strip := color{0xF2, 0xF2, 0xF5}, color{0x55, 0x5B, 0x66}, color{0x2F, 0x6F, 0xEB}
	// stadium: signed distance to a vertical stadium of radius r and half-length l.
	stadium := func(x, y float64) float64 {
		return math.Hypot(x, math.Max(0, math.Abs(y)-(h/2-r))) - r
	}
	pix := make([]byte, size*size*4)
	const ss = 4 // supersampling per axis
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var in, inner, band int
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					px := float64(x) + (float64(sx)+0.5)/ss
					py := float64(y) + (float64(sy)+0.5)/ss
					d := stadium(px-cx, py-cy)
					if d <= 0 {
						in++
					}
					if d <= -math.Max(1, s/40) {
						inner++
						if math.Abs(px-cx) < w*0.12 && py > cy-h*0.36 && py < cy+h*0.05 {
							band++
						}
					}
				}
			}
			if in == 0 {
				continue
			}
			c := mix(edge, body, float64(inner)/float64(in))
			c = mix(c, strip, float64(band)/(ss*ss))
			p := pix[(y*size+x)*4:]
			p[0], p[1], p[2], p[3] = c.B, c.G, c.R, uint8(255*in/(ss*ss))
		}
	}
	return pix
}

// setAppIcons gives a window the app icon at its small and large sizes for dpi; the
// window's previous icons (from an earlier call) are destroyed. Call with dpi 0 on
// WM_DESTROY to only destroy them.
func setAppIcons(hwnd uintptr, dpi uint32) {
	const (
		wmSetIcon = 0x0080
		iconSmall = 0
		iconBig   = 1
		smCxIcon  = 11
	)
	for _, kind := range []uintptr{iconSmall, iconBig} {
		var icon uintptr
		if dpi != 0 {
			metric := uintptr(smCxSmIcon)
			if kind == iconBig {
				metric = smCxIcon
			}
			size := 0
			if pGetSystemMetricsForDpi.Find() == nil {
				size = int(int32(call(pGetSystemMetricsForDpi, metric, uintptr(dpi))))
			}
			if size <= 0 {
				size = int(int32(call(pGetSystemMetrics, metric)))
			}
			if size <= 0 {
				size = 16 << kind
			}
			icon = makeIconPixels(size, renderAppIcon(size))
		}
		if old := call(pSendMessageW, hwnd, wmSetIcon, kind, icon); old != 0 {
			call(pDestroyIcon, old)
		}
	}
}
