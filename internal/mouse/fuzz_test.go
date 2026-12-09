package mouse

import (
	"io"
	"log"
	"math"
	"testing"
	"time"
)

// FuzzFilter feeds a connected mouse arbitrary traffic from both sides: what another
// adapter, another firmware or a misbehaving client could send. The filter must not
// panic, must not leave Windows a malformed packet it made itself, and its scrolling
// state must stay finite.
//
// The input is a sequence of [kind][length][bytes]: kind picks where the bytes go.
func FuzzFilter(f *testing.F) {
	touch := func(id, x, y, size, state int) []byte { return encodeTouch(id, x, y, size, state) }
	rep := func(buttons byte, touches ...[]byte) []byte {
		r := append([]byte{0x12, buttons, 0, 0, 0, 0}, make([]byte, 8)...)
		for _, t := range touches {
			r = append(r, t...)
		}
		return r
	}
	item := func(kind byte, b []byte) []byte { return append([]byte{kind, byte(len(b))}, b...) }
	// A scroll, a swipe, a middle click, a battery request, a disconnect.
	var seed []byte
	for i := range 6 {
		seed = append(seed, item(4, rep(0, touch(1, 0, -500+60*i, 10, 0x40)))...)
		seed = append(seed, item(8, []byte{10})...)
	}
	seed = append(seed, item(4, rep(0, touch(1, -400, -600, 10, 0x40), touch(2, -200, -600, 10, 0x40)))...)
	seed = append(seed, item(4, rep(1, touch(1, 0, -900, 14, 0x40)))...)
	seed = append(seed, item(6, []byte{hidpGetReport<<4 | 1, 0x90})...)
	seed = append(seed, item(5, []byte{hidpData<<4 | 1, 0x90, 0x47})...)
	seed = append(seed, item(0, []byte{0x13, 5, 1, 0x0b, 0, 2, 0})...)
	seed = append(seed, item(0, []byte{0x05, 4, 0, 0x0b, 0, 0x13})...)
	f.Add(seed)
	f.Add([]byte{3, 3, 0x03, 0x0C, 0})                                    // HCI_Reset
	f.Add(item(7, signal(6, 9, 0x41, 0x40)))                              // the mouse closes a channel
	f.Add(item(1, []byte{0x0b, 0x20, 4, 0, 0, 0, 0x43, 0}))               // empty L2CAP frame
	f.Add(item(4, []byte{0x12}))                                          // truncated report
	f.Add(item(0, append([]byte{0x03, 11, 0, 0x0b, 0}, mouseAddr[:]...))) // reconnect, same handle

	log.SetOutput(io.Discard) // the filter logs every connection
	f.Setenv("ProgramData", f.TempDir())
	f.Fuzz(func(t *testing.T, data []byte) {
		fl, s := connected()
		defer fl.Close()
		defer fl.Detach()
		fl.mu.Lock()
		l := fl.links[0x0b]
		host := l.hostCID
		mouse := l.mouseCID
		hc, hi, mc := host[psmControl], host[psmInterrupt], mouse[psmControl]
		fl.mu.Unlock()
		for len(data) >= 2 {
			kind, n := data[0], int(data[1])
			data = data[2:]
			n = min(n, len(data))
			b := append([]byte(nil), data[:n]...)
			data = data[n:]
			var in, out []byte
			switch kind % 10 {
			case 0:
				in, out = b, fl.OnEvent(b)
			case 1:
				in, out = b, fl.OnACLIn(b)
			case 2:
				in, out = b, fl.OnACLOut(b)
			case 3:
				fl.OnCommand(b)
			case 4: // an input report from the mouse
				in = acl(0x0b, hi, append([]byte{0xA1}, b...))
				out = fl.OnACLIn(in)
			case 5: // a reply on the control channel
				in = acl(0x0b, hc, b)
				out = fl.OnACLIn(in)
			case 6: // a request from Windows on the control channel
				in = acl(0x0b, mc, b)
				out = fl.OnACLOut(in)
			case 7: // signaling, from the mouse or from Windows
				in = acl(0x0b, 1, b)
				if len(b) > 0 && b[0]&1 != 0 {
					out = fl.OnACLOut(in)
				} else {
					out = fl.OnACLIn(in)
				}
			case 8: // time passes: up to 255 ms
				if len(b) > 0 {
					fl.mu.Lock()
					fl.epoch = fl.epoch.Add(-time.Duration(b[0]) * time.Millisecond)
					fl.mu.Unlock()
				}
			case 9: // our own command: the touch enable
				fl.enableTouch(l, 10)
			}
			if out != nil && kind%10 != 0 && kind%10 != 3 && !sameBytes(in, out) {
				if _, _, _, ok := parseACL(out); !ok {
					t.Fatalf("malformed ACL to the other side: %x (from %x)", out, in)
				}
			}
			if kind%10 == 0 && out != nil && !sameBytes(in, out) && len(out) != len(in) {
				t.Fatalf("event changed its length: %x → %x", in, out)
			}
		}
		fl.mu.Lock()
		defer fl.mu.Unlock()
		for _, p := range s.in {
			if _, _, _, ok := parseACL(p); !ok && !validEvent(p) {
				t.Fatalf("malformed packet injected towards Windows: %x", p)
			}
		}
		for _, p := range s.out {
			if _, _, _, ok := parseACL(p); !ok {
				t.Fatalf("malformed packet injected towards the mouse: %x", p)
			}
		}
		for _, l := range fl.links {
			for axis, v := range l.wheel {
				if math.IsNaN(v) || math.IsInf(v, 0) {
					t.Fatalf("wheel %c is %v", axis, v)
				}
			}
			if l.inertia != nil && (math.IsNaN(l.inertia.velocity) || math.IsInf(l.inertia.velocity, 0)) {
				t.Fatalf("inertia velocity %v", l.inertia.velocity)
			}
			if l.injected < 0 {
				t.Fatalf("injected %d", l.injected)
			}
		}
	})
}

func sameBytes(a, b []byte) bool { return string(a) == string(b) }

// validEvent: an HCI event whose parameter length matches.
func validEvent(p []byte) bool { return len(p) >= 2 && int(p[1]) == len(p)-2 }
