package main

import (
	"encoding/binary"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

// snapshot creates the sensor window without showing it, pumps messages for ~1.5 s while
// the reader collects frames, renders the window into a bitmap and saves it (PNG or BMP).
func snapshot(file string) error {
	w := createSensor()
	if w == nil {
		return errors.New(tr.NoWindow)
	}
	defer closeSensor()

	deadline := time.Now().Add(1500 * time.Millisecond)
	var m msg
	for time.Now().Before(deadline) {
		for call(pPeekMessageW, uintptr(unsafe.Pointer(&m)), 0, 0, 0, 1 /* PM_REMOVE */) != 0 {
			call(pTranslateMessage, uintptr(unsafe.Pointer(&m)))
			call(pDispatchMessageW, uintptr(unsafe.Pointer(&m)))
		}
		time.Sleep(20 * time.Millisecond)
	}

	var rc rect
	call(pGetClientRect, w.hwnd, uintptr(unsafe.Pointer(&rc)))
	width, height := rc.Right, rc.Bottom
	if width <= 0 || height <= 0 {
		return errors.New(tr.EmptyWindow)
	}
	screen := call(pGetDC, 0)
	defer call(pReleaseDC, 0, screen)
	dc := call(pCreateCompatibleDC, screen)
	defer call(pDeleteDC, dc)
	bmp := call(pCreateCompatibleBitmap, screen, uintptr(width), uintptr(height))
	defer call(pDeleteObject, bmp)
	old := call(pSelectObject, dc, bmp)
	w.render(dc, width, height, dpiForWindow(w.hwnd))
	call(pSelectObject, dc, old)
	return saveBitmap(dc, bmp, width, height, file, false)
}

// captureWindow shows a window far off-screen without activating it, lets it paint and
// saves it with PrintWindow(PW_RENDERFULLCONTENT).
func captureWindow(hwnd uintptr, file string) error {
	off := int32(-30000)
	call(pSetWindowPos, hwnd, 0, uintptr(off), uintptr(off), 0, 0, swpNoZOrder|swpNoActivate|swpNoSize)
	call(pShowWindow, hwnd, swShowNoActivate)
	deadline := time.Now().Add(400 * time.Millisecond)
	var m msg
	for time.Now().Before(deadline) {
		for call(pPeekMessageW, uintptr(unsafe.Pointer(&m)), 0, 0, 0, 1 /* PM_REMOVE */) != 0 {
			call(pTranslateMessage, uintptr(unsafe.Pointer(&m)))
			call(pDispatchMessageW, uintptr(unsafe.Pointer(&m)))
		}
		time.Sleep(20 * time.Millisecond)
	}
	var wr rect
	call(pGetWindowRect, hwnd, uintptr(unsafe.Pointer(&wr)))
	width, height := wr.Right-wr.Left, wr.Bottom-wr.Top
	screen := call(pGetDC, 0)
	defer call(pReleaseDC, 0, screen)
	dc := call(pCreateCompatibleDC, screen)
	defer call(pDeleteDC, dc)
	bmp := call(pCreateCompatibleBitmap, screen, uintptr(width), uintptr(height))
	defer call(pDeleteObject, bmp)
	old := call(pSelectObject, dc, bmp)
	call(pPrintWindow, hwnd, dc, pwRenderFullContent)
	call(pSelectObject, dc, old)
	// PrintWindow hands a mirrored (right-to-left) window over mirrored as a whole, glyphs
	// included: flip it back to what the screen shows.
	return saveBitmap(dc, bmp, width, height, file, trRTL)
}

// saveBitmap writes a (deselected) bitmap compatible with dc to a PNG or BMP file; flip
// mirrors it left to right.
func saveBitmap(dc, bmp uintptr, width, height int32, file string, flip bool) error {
	bi := bitmapInfo{Header: bitmapInfoHeader{Width: width, Height: -height, Planes: 1, BitCount: 32}}
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	pix := make([]byte, int(width*height*4))
	if call(pGetDIBits, dc, bmp, 0, uintptr(height), uintptr(unsafe.Pointer(&pix[0])), uintptr(unsafe.Pointer(&bi)), 0) == 0 {
		return errors.New(tr.GetDIBitsFailed)
	}
	if flip {
		for y := 0; y < int(height); y++ {
			row := pix[y*int(width)*4 : (y+1)*int(width)*4]
			for a, b := 0, int(width)-1; a < b; a, b = a+1, b-1 {
				for c := 0; c < 4; c++ {
					row[a*4+c], row[b*4+c] = row[b*4+c], row[a*4+c]
				}
			}
		}
	}
	return savePixels(pix, int(width), int(height), 1, file)
}

// savePixels writes top-down BGRA pixels, magnified zoom times, as PNG (or BMP).
func savePixels(pix []byte, width, height, zoom int, file string) error {
	if zoom > 1 {
		big := make([]byte, width*zoom*height*zoom*4)
		for y := 0; y < height*zoom; y++ {
			for x := 0; x < width*zoom; x++ {
				copy(big[(y*width*zoom+x)*4:][:4], pix[((y/zoom)*width+x/zoom)*4:][:4])
			}
		}
		pix, width, height = big, width*zoom, height*zoom
	}
	if strings.EqualFold(filepath.Ext(file), ".bmp") {
		return writeBMP(file, width, height, pix)
	}
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for i := 0; i < len(pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = pix[i+2], pix[i+1], pix[i], 255
	}
	out, err := os.Create(file)
	if err != nil {
		return err
	}
	if err := png.Encode(out, img); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// writeBMP saves top-down BGRA pixels as a 32-bit BMP.
func writeBMP(file string, width, height int, pix []byte) error {
	const headers = 14 + 40
	buf := make([]byte, headers, headers+len(pix))
	le := binary.LittleEndian
	buf[0], buf[1] = 'B', 'M'
	le.PutUint32(buf[2:], uint32(headers+len(pix)))
	le.PutUint32(buf[10:], headers)
	le.PutUint32(buf[14:], 40)
	le.PutUint32(buf[18:], uint32(width))
	le.PutUint32(buf[22:], uint32(int32(-height)))
	le.PutUint16(buf[26:], 1)
	le.PutUint16(buf[28:], 32)
	le.PutUint32(buf[34:], uint32(len(pix)))
	for i := 3; i < len(pix); i += 4 {
		pix[i] = 255
	}
	buf = append(buf, pix...)
	return os.WriteFile(file, buf, 0o644)
}

// iconsSnapshot draws tray icons on the light and dark taskbar colours: for each size, every
// battery state × the given symbols, then every symbol at the first size; magnified zoom
// times. sizes nil = 16, 20, 24, 32; symbols nil = none, star, heart, moon, crown.
func iconsSnapshot(file string, zoom int, sizes, syms []int) error {
	if len(sizes) == 0 {
		sizes = []int{16, 20, 24, 32}
	}
	if len(syms) == 0 {
		syms = []int{0, 1, 2, 8, 13}
	}
	states := []struct {
		name string
		st   batteryState
	}{
		{"73%", batteryState{Found: true, Percent: 73}},
		{"40%", batteryState{Found: true, Percent: 40}},
		{"20%", batteryState{Found: true, Percent: 20}},
		{"5%", batteryState{Found: true, Percent: 5}},
		{"100%", batteryState{Found: true, Percent: 100}},
		{"charging", batteryState{Found: true, Percent: 73, Charging: true}},
		{"unknown", batteryState{Found: true, Error: "x"}},
	}
	maxSize := 0
	for _, s := range sizes {
		maxSize = max(maxSize, s)
	}
	const labelW, headH, groupGap = 52, 20, 12
	cell := maxSize + 4
	groupW := len(syms)*cell + groupGap
	width := max(labelW+len(states)*groupW, labelW+config.IconCount*cell+cell+20) + 6
	sectionH := headH + 16
	for _, s := range sizes {
		sectionH += s + 8
	}
	sectionH += sizes[0] + 16
	height := 2 * sectionH

	screen := call(pGetDC, 0)
	dc := call(pCreateCompatibleDC, screen)
	call(pReleaseDC, 0, screen)
	defer call(pDeleteDC, dc)
	bi := bitmapInfo{Header: bitmapInfoHeader{Width: int32(width), Height: int32(-height), Planes: 1, BitCount: 32}}
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	var bits unsafe.Pointer
	bmp := call(pCreateDIBSection, dc, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 || bits == nil {
		return errors.New(tr.NoWindow)
	}
	defer call(pDeleteObject, bmp)
	pix := unsafe.Slice((*byte)(bits), width*height*4)
	old := call(pSelectObject, dc, bmp)
	font := createFont(11, false, cleartypeQuality)
	oldFont := call(pSelectObject, dc, font)
	call(pSetBkMode, dc, transparent)

	blit := func(icon []byte, size, x0, y0 int) {
		for y := 0; y < size; y++ {
			for x := 0; x < size; x++ {
				s := icon[(y*size+x)*4:]
				d := pix[((y0+y)*width+x0+x)*4:]
				a := int(s[3])
				for c := 0; c < 3; c++ {
					d[c] = byte((int(s[c])*a + int(d[c])*(255-a) + 127) / 255)
				}
			}
		}
	}
	text := func(s string, x, y, w, h int) {
		drawText(dc, s, rect{int32(x), int32(y), int32(x + w), int32(y + h)}, dtSingleLine|dtVCenter|dtNoPrefix)
	}
	y := 0
	for _, dark := range []bool{false, true} {
		bg, fg, title := color{243, 243, 243}, color{0, 0, 0}, "Light taskbar (#F3F3F3)"
		if dark {
			bg, fg, title = color{32, 32, 32}, color{255, 255, 255}, "Dark taskbar (#202020)"
		}
		fillRect(dc, rect{0, int32(y), int32(width), int32(y + sectionH)}, bg)
		call(pSetTextColor, dc, fg.ref())
		text(title, 6, y, width, headH)
		y += headH
		for i, st := range states {
			text(st.name, labelW+i*groupW, y, groupW, 14)
		}
		y += 16
		call(pGdiFlush)
		for _, size := range sizes {
			text(strconv.Itoa(size)+" px", 6, y, labelW, size)
			call(pGdiFlush)
			for i, st := range states {
				for j, sym := range syms {
					blit(renderIcon(size, batterySpec(sym, st.st, dark)), size, labelW+i*groupW+j*cell, y)
				}
			}
			y += size + 8
		}
		// Every symbol at the first size, and the "not connected" icon.
		size := sizes[0]
		text("all", 6, y, labelW, size)
		call(pGdiFlush)
		for i := 0; i < config.IconCount; i++ {
			blit(renderIcon(size, batterySpec(i, states[0].st, dark)), size, labelW+i*cell, y)
		}
		blit(renderIcon(size, iconSpec{dark: dark}), size, labelW+config.IconCount*cell+cell, y)
		y += size + 16
	}
	call(pSelectObject, dc, oldFont)
	call(pDeleteObject, font)
	call(pSelectObject, dc, old)
	call(pGdiFlush)
	out := make([]byte, len(pix))
	copy(out, pix)
	return savePixels(out, width, height, max(1, zoom), file)
}

// modelsSnapshot draws every Magic Mouse model and colour scheme the window knows, large,
// and small as in the list (with a symbol badge), on the window's background.
func modelsSnapshot(file string) error {
	type variant struct {
		name string
		look mouseLook
	}
	imac := func(c color) mouseLook { return mouseLook{top: lookWhite.top, base: c} }
	vs := []variant{
		{"Magic Mouse (2009)\nwhite / silver\nnot supported", lookGen1},
		{"Magic Mouse 2 (2015)\nUSB-C (2024)\nwhite / silver", lookWhite},
		{"Magic Mouse 2\n(2017–2021)\nspace grey", lookSpaceGrey},
		{"Magic Mouse 2 (2022)\nUSB-C (2024)\nblack / silver", lookBlack},
		{"2021 iMac\nblue", imac(color{86, 128, 196})},
		{"2021 iMac\ngreen", imac(color{88, 150, 110})},
		{"2021 iMac\npink", imac(color{228, 150, 160})},
		{"2021 iMac\nyellow", imac(color{232, 196, 92})},
		{"2021 iMac\norange", imac(color{236, 140, 84})},
		{"2021 iMac\npurple", imac(color{150, 128, 200})},
	}
	const big, cellW, labelH, top = 150, 150, 54, 8
	width := len(vs) * cellW
	height := top + big + labelH + 48 + 8
	p := newPixmap(width, height, color{255, 255, 255})
	for i, v := range vs {
		x := i * cellW
		p.blit(renderModel(big, v.look), big, x+(cellW-big)/2, top, 1)
		for j, size := range []int{24, 32} {
			p.blit(renderModelIcon(size, v.look, 1+i%3, color{0, 0, 0}, false), size, x+16+j*44, top+big+labelH+8, 1)
		}
	}
	screen := call(pGetDC, 0)
	dc := call(pCreateCompatibleDC, screen)
	call(pReleaseDC, 0, screen)
	defer call(pDeleteDC, dc)
	bi := bitmapInfo{Header: bitmapInfoHeader{Width: int32(width), Height: int32(-height), Planes: 1, BitCount: 32}}
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	var bits unsafe.Pointer
	bmp := call(pCreateDIBSection, dc, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 || bits == nil {
		return errors.New(tr.NoWindow)
	}
	defer call(pDeleteObject, bmp)
	pix := unsafe.Slice((*byte)(bits), width*height*4)
	copy(pix, p.pix)
	old := call(pSelectObject, dc, bmp)
	font := createFont(12, false, cleartypeQuality)
	oldFont := call(pSelectObject, dc, font)
	call(pSetBkMode, dc, transparent)
	call(pSetTextColor, dc, rgb(40, 40, 40))
	for i, v := range vs {
		x := int32(i * cellW)
		drawText(dc, v.name, rect{x + 4, top + big + 4, x + cellW - 4, top + big + labelH + 4}, dtCenter|dtNoPrefix)
	}
	call(pSelectObject, dc, oldFont)
	call(pDeleteObject, font)
	call(pSelectObject, dc, old)
	call(pGdiFlush)
	out := make([]byte, len(pix))
	copy(out, pix)
	return savePixels(out, width, height, 1, file)
}
