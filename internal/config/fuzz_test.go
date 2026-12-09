package config

import "testing"

// FuzzSettings: settings.json may be edited by hand. Whatever it holds, every mouse ends
// up with settings inside their ranges, and Valid changes nothing twice.
func FuzzSettings(f *testing.F) {
	f.Add([]byte(`{"default":{"scroll_speed":2,"swipe":"desktops"},"mice":{"00-11-22-33-44-55":{"scroll_strip":5000,"name":"a\nb"}}}`))
	f.Add([]byte(`{"scroll_speed":0.5,"invert":true}`))
	f.Add([]byte(`{"mice":{"001122334455":{"icon":-3,"scroll_zone":"left"}}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		file, err := parseFile(data)
		if err != nil {
			return
		}
		check := func(s Settings) {
			if s.Valid() != s {
				t.Fatalf("Valid is not idempotent: %+v → %+v", s, s.Valid())
			}
			in := func(v int, r [2]int) bool { return v >= r[0] && v <= r[1] }
			inF := func(v float64, r [2]float64) bool { return v >= r[0] && v <= r[1] }
			if !in(s.ScrollStrip, ScrollStripRange) || !in(s.FreeStrip, FreeStripRange) || s.FreeStrip > s.ScrollStrip ||
				!in(s.MiddleStrip, MiddleStripRange) || !in(s.Deadzone, DeadzoneRange) ||
				!in(s.SwipeDistance, SwipeDistanceRange) || s.Icon < 0 || s.Icon >= IconCount ||
				!inF(s.ScrollSpeed, ScrollSpeedRange) || !inF(s.PalmRatio, PalmRatioRange) ||
				!inF(s.InertiaLength, InertiaLengthRange) {
				t.Fatalf("out of range: %+v", s)
			}
		}
		check(file.Default)
		for addr, s := range file.Mice {
			if n, ok := NormAddr(addr); !ok || n != addr {
				t.Fatalf("key %q is not a normalised address", addr)
			}
			check(s)
			check(file.For(addr))
		}
		check(file.For("66:55:44:33:22:11"))
	})
}
