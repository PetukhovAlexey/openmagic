package mouse

import (
	"encoding/binary"
	"encoding/hex"
	"testing"
	"time"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

type fakeSession struct {
	in, out [][]byte
	full    bool // InjectOut refuses packets
}

func (s *fakeSession) InjectIn(_ uint8, d []byte) { s.in = append(s.in, d) }
func (s *fakeSession) InjectOut(d []byte) bool {
	if s.full {
		return false
	}
	s.out = append(s.out, d)
	return true
}

var mouseAddr = [6]byte{0x55, 0x44, 0x33, 0x22, 0x11, 0x00}

// encodeTouch is the inverse of parseTouch.
func encodeTouch(id, x, y, size, state int) []byte {
	xr, yr := x&0xFFF, (-y)&0xFFF
	return []byte{byte(xr), byte(xr>>8)&0x0F | byte(yr<<4), byte(yr >> 4), 0, 0,
		byte(id&3)<<6 | byte(size), byte(id >> 2), byte(state)}
}

func signal(code, id byte, body ...uint16) []byte {
	b := []byte{code, id, byte(2 * len(body)), 0}
	for _, v := range body {
		b = binary.LittleEndian.AppendUint16(b, v)
	}
	return b
}

func setup(t *testing.T) (*Filter, *fakeSession) {
	t.Setenv("ProgramData", t.TempDir())
	f, s := connected()
	t.Cleanup(f.Close)
	return f, s
}

// connected is a filter with a mouse connected on handle 0x0b and its HID channels open.
func connected() (*Filter, *fakeSession) {
	f := NewFilter()
	f.settings = config.File{Default: config.Defaults()}
	f.applySettings()
	f.IsMouse = func(a [6]byte) bool { return a == mouseAddr }
	s := &fakeSession{}
	f.Attach(s)
	ev := append([]byte{0x03, 11, 0, 0x0b, 0}, mouseAddr[:]...)
	f.OnEvent(append(ev, 1, 0))
	// The mouse opens control (0x41) and interrupt (0x42); Windows answers 0x40 / 0x43.
	f.OnACLIn(acl(0x0b, 1, signal(2, 5, psmControl, 0x41)))
	f.OnACLOut(acl(0x0b, 1, signal(3, 5, 0x40, 0x41, 0, 0)))
	f.OnACLIn(acl(0x0b, 1, signal(2, 6, psmInterrupt, 0x42)))
	f.OnACLOut(acl(0x0b, 1, signal(3, 6, 0x43, 0x42, 0, 0)))
	return f, s
}

func report(f *Filter, buttons byte, touches ...[]byte) string {
	r := append([]byte{0x12, buttons, 0, 0, 0, 0}, make([]byte, 8)...)
	for _, t := range touches {
		r = append(r, t...)
	}
	out := f.OnACLIn(acl(0x0b, 0x43, append([]byte{0xA1}, r...)))
	return hex.EncodeToString(out[9:])
}

func TestTouchRoundTrip(t *testing.T) {
	for _, c := range [][2]int{{100, -200}, {-600, -900}, {1350, -100}} {
		got := parseTouch(encodeTouch(5, c[0], c[1], 10, 0x40))
		if got.ID != 5 || got.X != c[0] || got.Y != c[1] || got.Size != 10 || got.State != 0x40 {
			t.Fatalf("round trip %v: %+v", c, got)
		}
	}
}

func TestChannelsAndTouchEnable(t *testing.T) {
	f, s := setup(t)
	l := f.links[0x0b]
	if l.hostCID[psmInterrupt] != 0x43 || l.mouseCID[psmControl] != 0x41 {
		t.Fatalf("channels: %+v %+v", l.hostCID, l.mouseCID)
	}
	time.Sleep(1100 * time.Millisecond)
	if len(s.out) == 0 || hex.EncodeToString(s.out[0]) != "0b2008000400410053f10201" {
		t.Fatalf("enable: %x", s.out)
	}
	if f.OnACLIn(acl(0x0b, 0x40, []byte{0x00})) != nil {
		t.Fatal("the mouse's answer to our command must not reach Windows")
	}
}

func TestClicks(t *testing.T) {
	f, _ := setup(t)
	cases := []struct {
		name    string
		touches [][]byte
		want    string
	}{
		{"left", [][]byte{encodeTouch(1, -500, -1000, 10, 0x40)}, "1201"},
		{"centre = middle", [][]byte{encodeTouch(1, 50, -1000, 10, 0x40)}, "1204"},
		{"two fingers = left", [][]byte{encodeTouch(1, -500, -1000, 10, 0x40), encodeTouch(2, 600, -1000, 10, 0x40)}, "1201"},
		{"centre with a resting finger = middle", [][]byte{encodeTouch(1, 50, -1000, 10, 0x40), encodeTouch(2, 600, -1000, 10, 0x40)}, "1204"},
		{"rim contact ignored", [][]byte{encodeTouch(1, -500, -1000, 10, 0x40), encodeTouch(2, 1350, -900, 1, 0x20)}, "1201"},
	}
	for _, c := range cases {
		if got := report(f, 1, c.touches...)[:4]; got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
		report(f, 0)
	}
}

func TestSwipes(t *testing.T) {
	f, s := setup(t)
	for k := 0; k < 12; k++ {
		report(f, 0, encodeTouch(3, -400+k*40, -800, 10, 0x40), encodeTouch(4, 300+k*40, -800, 10, 0x40))
	}
	report(f, 0)
	time.Sleep(80 * time.Millisecond)
	f.mu.Lock()
	if len(s.in) < 2 || hex.EncodeToString(s.in[0][8:]) != "a11208000000000000" {
		t.Errorf("swipe right should press Back: %x", s.in)
	}
	s.in = nil
	f.mu.Unlock()
	for k := 0; k < 12; k++ {
		// Up = towards the front of the mouse (y decreasing), as recorded.
		report(f, 0, encodeTouch(5, -300, -400-k*40, 10, 0x40), encodeTouch(6, 300, -400-k*40, 10, 0x40))
	}
	report(f, 0)
	time.Sleep(80 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(s.in) < 2 || hex.EncodeToString(s.in[0][8:]) != "a149082b" {
		t.Errorf("swipe up should press Win+Tab: %x", s.in)
	}
}

func TestScrollZone(t *testing.T) {
	type step struct{ x, y int }
	path := func(from, to step, n int) []step {
		var p []step
		for k := 0; k <= n; k++ {
			p = append(p, step{from.x + (to.x-from.x)*k/n, from.y + (to.y-from.y)*k/n})
		}
		return p
	}
	cases := []struct {
		name  string
		steps []step
		dx    int // mouse movement per report
		axes  string
	}{
		{"centre scrolls", path(step{0, -1200}, step{0, -900}, 10), 0, "v"},
		{"side does not", path(step{-600, -1200}, step{-600, -900}, 10), 0, ""},
		{"slid in from the side, then scrolls", append(path(step{-600, -1200}, step{0, -1200}, 10), path(step{0, -1175}, step{0, -900}, 11)...), 0, "v"},
		{"passing through the band", path(step{-600, -1200}, step{600, -1200}, 20), 0, ""},
		{"centre while the mouse moves", path(step{0, -1200}, step{0, -990}, 14), 30, "v"},
		{"index finger drifting while the mouse moves", path(step{-350, -1200}, step{-350, -990}, 14), 30, ""},
	}
	for _, c := range cases {
		s := NewScroller()
		s.Zone = scrollZone
		axes := map[byte]bool{}
		s.Emit = func(a byte, v float64) { axes[a] = true }
		for k, p := range c.steps {
			s.Feed([]Touch{{ID: 1, X: p.x, Y: p.y, State: touchStateDrag, Size: 10}}, float64(k)*0.011, c.dx, 10*sign(c.dx))
		}
		got := ""
		for _, a := range []byte{'v', 'h'} {
			if axes[a] {
				got += string(a)
			}
		}
		if got != c.axes {
			t.Errorf("%s: axes %q, want %q", c.name, got, c.axes)
		}
	}
}

func sign(v int) int {
	if v > 0 {
		return 1
	}
	return 0
}

// Two Magic Mice at once: each keeps its own scrolling, buttons and gestures.
func TestTwoMice(t *testing.T) {
	f, s := setup(t)
	second := [6]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66}
	f.IsMouse = func(a [6]byte) bool { return a == mouseAddr || a == second }
	ev := append([]byte{0x03, 11, 0, 0x0c, 0}, second[:]...)
	f.OnEvent(append(ev, 1, 0))
	f.OnACLIn(acl(0x0c, 1, signal(2, 5, psmControl, 0x51)))
	f.OnACLOut(acl(0x0c, 1, signal(3, 5, 0x50, 0x51, 0, 0)))
	f.OnACLIn(acl(0x0c, 1, signal(2, 6, psmInterrupt, 0x52)))
	f.OnACLOut(acl(0x0c, 1, signal(3, 6, 0x53, 0x52, 0, 0)))
	if len(f.links) != 2 || f.links[0x0c].hostCID[psmInterrupt] != 0x53 {
		t.Fatalf("second mouse channels: %+v", f.links[0x0c])
	}
	report2 := func(buttons byte, touches ...[]byte) string {
		r := append([]byte{0x12, buttons, 0, 0, 0, 0}, make([]byte, 8)...)
		for _, t := range touches {
			r = append(r, t...)
		}
		out := f.OnACLIn(acl(0x0c, 0x53, append([]byte{0xA1}, r...)))
		return hex.EncodeToString(out[9:])
	}
	// The first mouse scrolls in the centre while the second one is touched at the side:
	// the second finger must not take over the first mouse's scrolling.
	scrolled := false
	for k := 0; k <= 12; k++ {
		if r := report(f, 0, encodeTouch(1, 0, -1200+k*30, 10, 0x40)); r[12:14] != "00" {
			scrolled = true
		}
		if r := report2(0, encodeTouch(1, -600, -1200+k*30, 10, 0x40)); r[12:16] != "0000" {
			t.Fatalf("second mouse scrolled from the side: %s", r)
		}
	}
	if !scrolled {
		t.Fatal("first mouse did not scroll")
	}
	// A button held on one mouse is not seen on the other.
	if got := report(f, 1, encodeTouch(1, -500, -1000, 10, 0x40))[:4]; got != "1201" {
		t.Fatalf("first mouse click: %s", got)
	}
	if got := report2(0)[:4]; got != "1200" {
		t.Fatalf("second mouse sees the first one's button: %s", got)
	}
	report(f, 0)
	// A swipe on the second mouse is pressed on the second mouse's channel.
	for k := 0; k < 12; k++ {
		report2(0, encodeTouch(3, -400+k*40, -800, 10, 0x40), encodeTouch(4, 300+k*40, -800, 10, 0x40))
	}
	report2(0)
	time.Sleep(80 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	var back []byte
	for _, p := range s.in {
		if len(p) > 9 && hex.EncodeToString(p[8:]) == "a11208000000000000" {
			back = p
		}
	}
	if back == nil || binary.LittleEndian.Uint16(back)&0xFFF != 0x0c || binary.LittleEndian.Uint16(back[6:]) != 0x53 {
		t.Fatalf("Back must go to the second mouse: %x", s.in)
	}
	// One mouse leaving keeps the other.
	f.mu.Unlock()
	f.OnEvent([]byte{0x05, 4, 0, 0x0b, 0, 0x13})
	f.mu.Lock()
	if len(f.links) != 1 || f.links[0x0c] == nil {
		t.Fatalf("after the first mouse left: %v", f.links)
	}
}

// The settings' defaults are the values the filter was tuned with.
func TestSettingsDefaults(t *testing.T) {
	d := config.Defaults()
	if d.ScrollStrip != scrollZone || d.FreeStrip != freeZone || d.PalmRatio != fingerRatio ||
		d.Deadzone != deadzone || d.SwipeDistance != swipeDist {
		t.Fatalf("config defaults differ from the filter's: %+v", d)
	}
	bad := d
	bad.ScrollStrip, bad.FreeStrip, bad.PalmRatio = 5000, 900, -1
	got := bad.Valid()
	if got.ScrollStrip != d.ScrollStrip || got.PalmRatio != d.PalmRatio || got.FreeStrip != d.ScrollStrip {
		t.Fatalf("Valid: %+v", got)
	}
}

// Each mouse gets its own settings, by address.
func TestSettingsPerMouse(t *testing.T) {
	f, _ := setup(t)
	f.mu.Lock()
	off := config.Defaults()
	off.MiddleClick = false
	f.settings.Set(FormatAddr(mouseAddr), off)
	f.applySettings()
	f.mu.Unlock()
	if got := report(f, 1, encodeTouch(1, 50, -1000, 10, 0x40))[:4]; got != "1201" {
		t.Fatalf("middle click is off for this mouse: %s", got)
	}
}

// The service publishes which mice it serves: on connect and disconnect.
func TestOnLinks(t *testing.T) {
	f, _ := setup(t)
	var got []string
	f.OnLinks = func(a []string) { got = a }
	second := [6]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66}
	f.IsMouse = func(a [6]byte) bool { return a == mouseAddr || a == second }
	ev := append([]byte{0x03, 11, 0, 0x0c, 0}, second[:]...)
	f.OnEvent(append(ev, 1, 0))
	if len(got) != 2 || got[0] != "00:11:22:33:44:55" || got[1] != "66:55:44:33:22:11" {
		t.Fatalf("after connect: %v", got)
	}
	f.OnEvent([]byte{0x05, 4, 0, 0x0b, 0, 0x13})
	if len(got) != 1 || got[0] != "66:55:44:33:22:11" {
		t.Fatalf("after disconnect: %v", got)
	}
	f.Detach()
	if len(got) != 0 {
		t.Fatalf("after detach: %v", got)
	}
}

// A packet the session refused is not counted as ours: the adapter's completions
// stay Windows'.
func TestInjectOutRefused(t *testing.T) {
	f, s := setup(t)
	f.mu.Lock()
	s.full = true
	l := f.links[0x0b]
	f.mu.Unlock()
	f.enableTouch(l, 0)
	f.mu.Lock()
	if l.injected != 0 || len(l.ctrlQueue) != 0 {
		t.Fatalf("refused packet counted: injected %d, queue %v", l.injected, l.ctrlQueue)
	}
	s.full = false
	f.mu.Unlock()
	f.enableTouch(l, 0)
	f.mu.Lock()
	if l.injected != 1 || len(s.out) != 1 {
		t.Fatalf("sent packet not counted: injected %d, out %d", l.injected, len(s.out))
	}
	f.mu.Unlock()
	// Two completions on the mouse's handle: one is ours (hidden), one Windows'.
	ev := f.OnEvent([]byte{0x13, 5, 1, 0x0b, 0, 2, 0})
	if hex.EncodeToString(ev) != "1305010b000100" {
		t.Fatalf("completions: %x", ev)
	}
}

// The mouse ignored our enable command: after a second Windows' own requests (the
// battery report) get their replies again, not swallowed in place of ours.
func TestUnansweredEnable(t *testing.T) {
	f, _ := setup(t)
	f.mu.Lock()
	l := f.links[0x0b]
	f.mu.Unlock()
	f.enableTouch(l, 0)
	f.mu.Lock()
	f.epoch = f.epoch.Add(-2 * time.Second)
	host, mouse := l.hostCID[psmControl], l.mouseCID[psmControl]
	f.mu.Unlock()
	get := acl(0x0b, mouse, []byte{hidpGetReport<<4 | 1, 0x90})
	reply := acl(0x0b, host, []byte{hidpData<<4 | 1, 0x90, 0x47})
	for i := range 3 {
		f.OnACLOut(get)
		if got := f.OnACLIn(reply); got == nil {
			t.Fatalf("reply %d to Windows swallowed", i)
		}
	}
}

// A finger resting in the middle strip: pressing shifts the reported contact by about a
// millimetre (recorded: x -75 → -127 with the same touch), the click is still middle.
func TestMiddleClickPressShift(t *testing.T) {
	f, _ := setup(t)
	f.mu.Lock()
	s := config.Defaults()
	s.MiddleStrip = 80
	f.settings.Set(FormatAddr(mouseAddr), s)
	f.applySettings()
	f.mu.Unlock()
	for k := 0; k < 5; k++ {
		report(f, 0, encodeTouch(4, -75, 150, 9, 0x40))
		time.Sleep(10 * time.Millisecond)
	}
	if got := report(f, 1, encodeTouch(4, -127, 6, 9, 0x40))[:4]; got != "1204" {
		t.Fatalf("press shifted out of the strip: %s, want middle", got)
	}
	report(f, 0)
	// A finger that slides far out and clicks there: its own move, not the press.
	for k := 0; k < 5; k++ {
		report(f, 0, encodeTouch(5, -75+k*80, 150, 9, 0x40))
	}
	if got := report(f, 1, encodeTouch(5, 300, 150, 9, 0x40))[:4]; got != "1201" {
		t.Fatalf("finger slid out of the strip: %s, want left", got)
	}
}

// A finger resting in a wide centre strip while another one presses on the left: the
// pressing finger's contact grows, so it is a left click, not a middle one.
func TestMiddleClickRestingFinger(t *testing.T) {
	f, _ := setup(t)
	f.mu.Lock()
	s := config.Defaults()
	s.MiddleStrip = 250
	f.settings.Set(FormatAddr(mouseAddr), s)
	f.applySettings()
	f.mu.Unlock()
	for k := 0; k < 5; k++ {
		report(f, 0, encodeTouch(1, -450, -900, 9, 0x40), encodeTouch(2, 150, -700, 9, 0x40))
		time.Sleep(10 * time.Millisecond)
	}
	if got := report(f, 1, encodeTouch(1, -450, -900, 13, 0x40), encodeTouch(2, 150, -700, 9, 0x40))[:4]; got != "1201" {
		t.Fatalf("left press with a finger resting in the strip: %s, want left", got)
	}
	report(f, 0)
	// The finger in the strip presses: middle.
	for k := 0; k < 5; k++ {
		report(f, 0, encodeTouch(3, -450, -900, 9, 0x40), encodeTouch(4, 100, -700, 9, 0x40))
		time.Sleep(10 * time.Millisecond)
	}
	if got := report(f, 1, encodeTouch(3, -450, -900, 9, 0x40), encodeTouch(4, 100, -700, 13, 0x40))[:4]; got != "1204" {
		t.Fatalf("press in the strip with a finger resting on the left: %s, want middle", got)
	}
}
