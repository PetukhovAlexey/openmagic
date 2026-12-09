package main

// Two small pictures on the mouse page: the drawing of the mouse (its model and colour)
// and, beside the icon picker, its tray icon exactly as the taskbar shows it (real size,
// on the taskbar's colour) and twice as large, pixel for pixel.

import "unsafe"

// previewSize is the tray icon preview's size at the window's DPI.
func (w *settingsWindow) previewSize() (int32, int32) {
	s := w.s96
	t := int32(trayIconSize())
	pad := s(4)
	return (t + 2*pad) + s(6) + (2*t + 2*pad), 2*t + 2*pad
}

// pixmap is a BGRA picture drawn in Go and put on a DC in one call.
type pixmap struct {
	w, h int
	pix  []byte
}

func newPixmap(w, h int, bg color) *pixmap {
	p := &pixmap{w, h, make([]byte, w*h*4)}
	p.fill(0, 0, w, h, bg)
	return p
}

func (p *pixmap) fill(x0, y0, x1, y1 int, c color) {
	for y := max(0, y0); y < min(p.h, y1); y++ {
		for x := max(0, x0); x < min(p.w, x1); x++ {
			i := (y*p.w + x) * 4
			p.pix[i], p.pix[i+1], p.pix[i+2] = c.B, c.G, c.R
		}
	}
}

// blit puts a size×size straight-alpha BGRA picture at (x0, y0), magnified zoom times.
func (p *pixmap) blit(icon []byte, size, x0, y0, zoom int) {
	for y := 0; y < size*zoom; y++ {
		for x := 0; x < size*zoom; x++ {
			xx, yy := x0+x, y0+y
			if xx < 0 || yy < 0 || xx >= p.w || yy >= p.h {
				continue
			}
			sp := icon[((y/zoom)*size+x/zoom)*4:]
			d := p.pix[(yy*p.w+xx)*4:]
			a := int(sp[3])
			for c := 0; c < 3; c++ {
				d[c] = byte((int(sp[c])*a + int(d[c])*(255-a) + 127) / 255)
			}
		}
	}
}

func (p *pixmap) draw(dc uintptr) {
	bi := bitmapInfo{Header: bitmapInfoHeader{Width: int32(p.w), Height: int32(-p.h), Planes: 1, BitCount: 32}}
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	call(pSetDIBitsToDevice, dc, 0, 0, uintptr(p.w), uintptr(p.h), 0, 0, 0, uintptr(p.h),
		uintptr(unsafe.Pointer(&p.pix[0])), uintptr(unsafe.Pointer(&bi)), 0)
}

// pictureWndProc paints the preview and the model drawing (both plain pixels).
func pictureWndProc(hwnd, msgID, wp, lp uintptr) uintptr {
	w := setWin
	switch uint32(msgID) {
	case wmEraseBkgnd:
		return 1
	case wmPaint:
		var ps paintStruct
		dc := call(pBeginPaint, hwnd, uintptr(unsafe.Pointer(&ps)))
		unmirror(dc) // pixels, not layout: drawn as they are
		var rc rect
		call(pGetClientRect, hwnd, uintptr(unsafe.Pointer(&rc)))
		if w != nil && rc.Right > 0 && rc.Bottom > 0 {
			p := newPixmap(int(rc.Right), int(rc.Bottom), sysColor(colorWindow))
			switch hwnd {
			case w.mp.preview:
				w.paintPreview(p)
			case w.mp.model:
				w.paintModel(p)
			}
			p.draw(dc)
		}
		call(pEndPaint, hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	}
	return call(pDefWindowProcW, hwnd, msgID, wp, lp)
}

func (w *settingsWindow) paintPreview(p *pixmap) {
	s := w.s96
	sym, st := w.mp.s.Icon, batteryState{Found: true, Percent: 73}
	if m := w.mouse(); m != nil && m.Connected && m.St.ok() {
		st = m.St
	}
	t, pad := trayIconSize(), int(s(4))
	dark := darkTaskbar()
	bar := color{243, 243, 243}
	if dark {
		bar = color{32, 32, 32}
	}
	icon := renderIcon(t, batterySpec(sym, st, dark))
	x, y := 0, (p.h-(t+2*pad))/2
	p.fill(x, y, x+t+2*pad, y+t+2*pad, bar)
	p.blit(icon, t, x+pad, y+pad, 1)
	x += t + 2*pad + int(s(6))
	y = (p.h - (2*t + 2*pad)) / 2
	p.fill(x, y, x+2*t+2*pad, y+2*t+2*pad, bar)
	p.blit(icon, t, x+pad, y+pad, 2)
}

// paintModel draws the mouse being edited, centred, as tall as the control.
func (w *settingsWindow) paintModel(p *pixmap) {
	look := lookWhite
	if m := w.mouse(); m != nil {
		look = lookOf(*m)
	}
	size := p.h
	p.blit(renderModel(size, look), size, (p.w-size)/2, 0, 1)
}
