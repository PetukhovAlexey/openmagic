package main

// Drawings of the Magic Mouse models from above, in their colour schemes: our own vector
// line-art (not Apple's pictures). Facts (models, years, colours) are from public sources.
//
//   Magic Mouse (2009, A1296, AA batteries, PID 030D): white top, silver aluminium base.
//   Magic Mouse 2 (2015, A1657, Lightning, PID 0269): white/silver; space grey (2017–21,
//     dark base); black top with silver base (2022); 2021 iMac editions: white top on a
//     coloured base (only drawn if a colour code is ever mapped to them).
//   Magic Mouse USB-C (2024, A3204, PID 0323): white/silver, black/silver.
//
// The top is one seamless multi-touch shell (no button seam); the base shows as a rim
// around it; the charging port is underneath, so it is not drawn.

import (
	"math"

	"github.com/PetukhovAlexey/openmagic/internal/device"
)

// mouseLook is a colour scheme: top shell and base.
type mouseLook struct {
	top, base color
	gen1      bool // the 2009 mouse: a wider visible base
}

var (
	lookWhite     = mouseLook{top: color{250, 250, 251}, base: color{196, 199, 204}}
	lookBlack     = mouseLook{top: color{34, 34, 37}, base: color{196, 199, 204}}
	lookSpaceGrey = mouseLook{top: color{86, 88, 94}, base: color{70, 72, 78}}
	lookGen1      = mouseLook{top: color{250, 250, 251}, base: color{196, 199, 204}, gen1: true}
)

// lookOf is the scheme of a mouse: from its colour in Windows' cache; unknown = white.
func lookOf(m mouseEntry) mouseLook {
	switch {
	case m.Legacy:
		return lookGen1
	case m.Info.Colour == device.Black:
		return lookBlack
	}
	return lookWhite
}

func mix(a, b color, t float64) color {
	t = clamp01(t)
	f := func(x, y uint8) uint8 { return uint8(math.Round(float64(x)*(1-t) + float64(y)*t)) }
	return color{f(a.R, b.R), f(a.G, b.G), f(a.B, b.B)}
}

func lighten(c color, t float64) color { return mix(c, color{255, 255, 255}, t) }
func darken(c color, t float64) color  { return mix(c, color{0, 0, 0}, t) }

// luma of a colour, 0..1.
func luma(c color) float64 {
	return (0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)) / 255
}

// mouseOutline: the superellipse of the mouse from above, a bit narrower at the front
// (top). Returns its "radius" at (x, y) relative to the centre: < 1 inside.
func mouseOutline(x, y, a, b float64) float64 {
	ny := y / b
	aw := a * (1 - 0.07*math.Max(0, -ny)) // the front tapers
	nx := x / aw
	return math.Pow(math.Abs(nx), 3.2) + math.Pow(math.Abs(ny), 2.6)
}

// drawModel paints a mouse into cv's box (x, y, w, h) — w about half of h.
func drawModel(cv *canvas, x0, y0, w, h float64, look mouseLook, alpha float64) {
	n := cv.n
	a, b := w/2, h/2
	cx, cy := x0+a, y0+b
	topA, topB := 0.9, 0.975
	if look.gen1 {
		topA, topB = 0.84, 0.96
	}
	dark := luma(look.top) < 0.4
	const ss = 4
	shadow, base, top := make(cover, n*n), make([]color, n*n), make([]color, n*n)
	baseK, topK := make(cover, n*n), make(cover, n*n)
	for py := 0; py < n; py++ {
		for px := 0; px < n; px++ {
			var sh, bk, tk float64
			var br, bg, bb, tr_, tg, tb float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					x := float64(px) + (float64(sx)+0.5)/ss - cx
					y := float64(py) + (float64(sy)+0.5)/ss - cy
					// Soft shadow, a little below.
					if s := mouseOutline(x, y-h*0.025, a*1.02, b*1.01); s < 1.15 {
						sh += clamp01((1.15 - s) / 0.3)
					}
					s := mouseOutline(x, y, a, b)
					if s >= 1 {
						continue
					}
					// Base rim: lit from the upper left, a darker line at its outer edge.
					c := mix(lighten(look.base, 0.25), darken(look.base, 0.18), 0.5+0.5*(x/a)*0.8+0.2*(y/b))
					if s > 0.9 {
						c = darken(c, 0.22)
					}
					bk++
					br, bg, bb = br+float64(c.R), bg+float64(c.G), bb+float64(c.B)
					t := mouseOutline(x, y, a*topA, b*topB)
					if t >= 1 {
						continue
					}
					// Top shell: a soft dome, a highlight towards the front.
					c = mix(look.top, darken(look.top, 0.12), math.Pow(t, 3))
					hx, hy := x/a, y/b+0.42
					glow := math.Exp(-(hx*hx/0.12 + hy*hy/0.05))
					if dark {
						c = mix(c, lighten(look.top, 0.35), glow*0.6)
					} else {
						c = mix(c, color{255, 255, 255}, glow*0.8)
					}
					if t > 0.93 { // the shell's edge catches the light
						c = mix(c, lighten(look.top, 0.5), (t-0.93)/0.07*0.5)
					}
					tk++
					tr_, tg, tb = tr_+float64(c.R), tg+float64(c.G), tb+float64(c.B)
				}
			}
			i := py*n + px
			shadow[i] = sh / ss / ss
			if bk > 0 {
				baseK[i] = bk / ss / ss
				base[i] = color{uint8(br / bk), uint8(bg / bk), uint8(bb / bk)}
			}
			if tk > 0 {
				topK[i] = tk / ss / ss
				top[i] = color{uint8(tr_ / tk), uint8(tg / tk), uint8(tb / tk)}
			}
		}
	}
	cv.paint(color{0, 0, 0}, 0.22*alpha, shadow)
	cv.paintEach(base, baseK, alpha)
	cv.paintEach(top, topK, alpha)
}

// paintEach is paint with a colour per pixel.
func (cv *canvas) paintEach(cs []color, k cover, alpha float64) {
	for i, a := range k {
		a = math.Min(1, a*alpha)
		if a <= 0 {
			continue
		}
		c := cs[i]
		cv.r[i] = float64(c.R)*a + cv.r[i]*(1-a)
		cv.g[i] = float64(c.G)*a + cv.g[i]*(1-a)
		cv.b[i] = float64(c.B)*a + cv.b[i]*(1-a)
		cv.a[i] = a + cv.a[i]*(1-a)
	}
}

// renderModel draws a mouse filling a size×size picture (the mouse page).
func renderModel(size int, look mouseLook) []byte {
	cv := newCanvas(size)
	S := float64(size)
	h := S * 0.94
	w := h * 0.54
	drawModel(cv, (S-w)/2, (S-h)/2-S*0.01, w, h, look, 1)
	return cv.bgra()
}

// renderModelIcon: the mouse small, with its symbol badge in colour c (the list).
func renderModelIcon(size int, look mouseLook, symbol int, c color, faded bool) []byte {
	cv := newCanvas(size)
	S := float64(size)
	alpha := 1.0
	if faded {
		alpha = 0.45
	}
	h := S * 0.96
	w := h * 0.54
	drawModel(cv, S*0.08, (S-h)/2, w, h, look, alpha)
	if symbol > 0 && symbol < len(symbols) {
		b := math.Round(S * 0.42)
		cv.paint(c, alpha, rasterize(size, symbols[symbol], S-b, 0, b, b))
	}
	return cv.bgra()
}
