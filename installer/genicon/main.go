// genicon draws the openmagic icon (a mouse seen from above with the scroll strip)
// and writes openmagic.ico (PNG-compressed, 16..256 px) and logo.png.
//
//	go run ./installer/genicon installer
package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
)

func draw(size int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	s := float64(size)
	// Body: a stadium (rounded rectangle) 0.56 wide, 0.9 tall.
	w, h := 0.56*s, 0.9*s
	cx, cy := s/2, s/2
	r := w / 2
	body := color.NRGBA{0xF2, 0xF2, 0xF5, 0xFF}
	edge := color.NRGBA{0x55, 0x5B, 0x66, 0xFF}
	strip := color.NRGBA{0x2F, 0x6F, 0xEB, 0xFF}
	const ss = 4 // supersampling per axis
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var in, inner, band int
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					px := float64(x) + (float64(sx)+0.5)/ss
					py := float64(y) + (float64(sy)+0.5)/ss
					d := stadium(px-cx, py-cy, r, h/2-r)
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
			n := ss * ss
			if in == 0 {
				continue
			}
			c := mix(edge, body, float64(inner)/float64(in))
			c = mix(c, strip, float64(band)/float64(n))
			c.A = uint8(255 * in / n)
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

// stadium: signed distance to a vertical stadium of radius r and half-length l.
func stadium(x, y, r, l float64) float64 {
	y = math.Abs(y) - l
	if y < 0 {
		y = 0
	}
	return math.Hypot(x, y) - r
}

func mix(a, b color.NRGBA, t float64) color.NRGBA {
	f := func(x, y uint8) uint8 { return uint8(float64(x)*(1-t) + float64(y)*t) }
	return color.NRGBA{f(a.R, b.R), f(a.G, b.G), f(a.B, b.B), 0xFF}
}

func main() {
	dir := "."
	if len(os.Args) > 1 {
		dir = os.Args[1]
	}
	sizes := []int{16, 24, 32, 48, 64, 256}
	var images [][]byte
	for _, sz := range sizes {
		var b bytes.Buffer
		png.Encode(&b, draw(sz))
		images = append(images, b.Bytes())
	}
	var ico bytes.Buffer
	binary.Write(&ico, binary.LittleEndian, []uint16{0, 1, uint16(len(sizes))})
	offset := 6 + 16*len(sizes)
	for i, sz := range sizes {
		d := byte(sz)
		if sz >= 256 {
			d = 0
		}
		ico.Write([]byte{d, d, 0, 0})
		binary.Write(&ico, binary.LittleEndian, []uint16{1, 32})
		binary.Write(&ico, binary.LittleEndian, []uint32{uint32(len(images[i])), uint32(offset)})
		offset += len(images[i])
	}
	for _, b := range images {
		ico.Write(b)
	}
	must(os.WriteFile(filepath.Join(dir, "openmagic.ico"), ico.Bytes(), 0o644))
	f, err := os.Create(filepath.Join(dir, "logo.png"))
	must(err)
	must(png.Encode(f, draw(64)))
	must(f.Close())
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
