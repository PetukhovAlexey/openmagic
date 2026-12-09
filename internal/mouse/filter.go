// Package mouse rewrites Magic Mouse traffic between the adapter and Windows.
//
// The proxy sees all Bluetooth traffic in clear (the adapter does the encryption).
// For every Magic Mouse connection it tracks the HID L2CAP channels and:
//   - enables the touch sensor (Feature F1 02 01, as hid-magicmouse.c in Linux);
//   - turns the touch report 0x12 (14 + 8*N bytes) into a plain fixed-length mouse
//     report: buttons, X, Y, wheel, horizontal wheel, which Windows understands
//     thanks to the patched HID descriptor (package sdp);
//   - sends coasting (inertia) as extra reports;
//   - a click by the finger in the centre strip is the middle button; a two-finger swipe
//     is Back/Forward (buttons 4/5) or switches virtual desktops; a swipe up opens
//     Task View (keyboard report 0x49).
package mouse

import (
	"encoding/binary"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

const (
	reportMouse      = 0x12
	reportMultiplier = 0x47 // wheel resolution multiplier (feature), see package sdp
	reportKeyboard   = 0x49

	// WheelMultiplier: one wheel step = 120 / WheelMultiplier.
	WheelMultiplier = 8
	wheelUnit       = 120.0 / WheelMultiplier

	btnLeft, btnRight, btnMiddle, btnBack, btnForward = 0x01, 0x02, 0x04, 0x08, 0x10

	modCtrl, modWin           = 0x01, 0x08
	keyTab, keyRight, keyLeft = 0x2B, 0x4F, 0x50
	pressTime                 = 40 * time.Millisecond

	psmControl, psmInterrupt = 0x11, 0x13
	cidSignaling             = 0x0001

	hidpHandshake, hidpGetReport, hidpSetReport, hidpData = 0x0, 0x4, 0x5, 0xA
	reportTypeFeature                                     = 3
)

// HIDP requests the device answers (HANDSHAKE or DATA); 8/9 are GET/SET_IDLE.
var hidpRequests = map[byte]bool{hidpGetReport: true, hidpSetReport: true, 6: true, 7: true, 8: true, 9: true}

var featureMTMouse2 = []byte{0xF1, 0x02, 0x01}
var enableDelays = []time.Duration{time.Second, 1500 * time.Millisecond} // Linux repeats: the mouse sometimes misses the first

// Session is what the filter needs from the USB/IP session.
type Session interface {
	InjectIn(ep uint8, data []byte)
	// InjectOut reports whether the packet was queued for the adapter.
	InjectOut(data []byte) bool
}

// Monitor receives sensor frames for the tray's sensor window.
type Monitor interface {
	Active() bool
	Publish(line string)
}

const epEvents, epACLIn = 0x81, 0x82

// link is one connected mouse. Several Magic Mice can be connected at once: each has
// its own channels, buttons, scrolling and coasting.
type link struct {
	handle    uint16
	addr      [6]byte
	hostCID   map[uint16]uint16 // PSM -> CID on the Windows side (in packets from the mouse)
	mouseCID  map[uint16]uint16 // PSM -> CID on the mouse side (in packets to the mouse)
	pending   map[pendingKey]pendingReq
	injected  int       // our packets to the adapter Windows expects no completion for
	ctrlQueue []ctrlReq // who awaits a reply on the control channel, oldest first

	buttons  byte // buttons as Windows sees them
	raw      byte // buttons as the mouse pressed them
	middle   bool
	wheel    map[byte]float64
	scroller *Scroller
	settings config.Settings      // this mouse's own
	rest     map[int][]restSample // touch ID -> its recent positions while no button is down
	inertia  *inertiaState
}

// ctrlReq: a request on the control channel awaiting the mouse's reply.
type ctrlReq struct {
	ours bool    // our own command (Windows doesn't expect the reply)
	t    float64 // when it was sent
}

// ctrlReplyS: the mouse answers at once; a reply to our command later than this never comes.
const ctrlReplyS = 1.0

type pendingKey struct {
	fromMouse bool
	id        byte
}

type pendingReq struct {
	psm, cid uint16
}

func (l *link) ready() bool {
	_, a := l.mouseCID[psmControl]
	_, b := l.hostCID[psmInterrupt]
	return a && b
}

// Filter implements usbip.Hooks.
type Filter struct {
	// IsMouse reports whether a BD_ADDR (as in HCI events, little endian) is a Magic Mouse.
	IsMouse func(addr [6]byte) bool
	// OnConnected runs in its own goroutine when a mouse connects (descriptor check).
	OnConnected func(addr [6]byte)
	// OnLinks gets the addresses of the mice connected through openmagic whenever the
	// set changes. Called with the filter locked: it must not block.
	OnLinks func(addrs []string)
	Monitor Monitor
	Trace   bool

	mu       sync.Mutex
	session  Session
	links    map[uint16]*link
	settings config.File
	checked  time.Time
	loading  bool // settings.json is being read (without f.mu)
	wake     *sync.Cond
	epoch    time.Time
	rec      *recorder // see Record
	closed   bool      // Close: the coasting goroutine ends
}

type inertiaState struct {
	velocity float64
	axis     byte
}

func NewFilter() *Filter {
	f := &Filter{links: map[uint16]*link{}, epoch: time.Now()}
	f.wake = sync.NewCond(&f.mu)
	f.settings, _ = config.LoadFile()
	go f.inertiaLoop()
	return f
}

// Close ends the filter's coasting goroutine (the service keeps its filter for life;
// tests make many).
func (f *Filter) Close() {
	f.mu.Lock()
	f.closed = true
	f.wake.Broadcast()
	f.mu.Unlock()
}

func (f *Filter) newLink(handle uint16, addr [6]byte) *link {
	l := &link{handle: handle, addr: addr, hostCID: map[uint16]uint16{}, mouseCID: map[uint16]uint16{},
		pending: map[pendingKey]pendingReq{}, wheel: map[byte]float64{}, scroller: NewScroller()}
	l.scroller.Emit = func(axis byte, v float64) { l.wheel[axis] += v }
	l.scroller.StartInertia = func(v float64, axis byte) { f.startInertia(l, v, axis) }
	l.scroller.StopInertia = func() { l.inertia = nil }
	l.scroller.Swipe = func(dir string) { f.onSwipe(l, dir) }
	f.applyTo(l)
	return l
}

func (f *Filter) now() float64 { return time.Since(f.epoch).Seconds() }

func (f *Filter) Attach(s interface {
	InjectIn(ep uint8, data []byte)
	InjectOut(data []byte) bool
}) {
	f.mu.Lock()
	f.session = s
	f.links = map[uint16]*link{}
	f.linksChanged()
	f.mu.Unlock()
}

func (f *Filter) Detach() {
	f.mu.Lock()
	f.session = nil
	f.links = map[uint16]*link{}
	f.linksChanged()
	f.mu.Unlock()
}

func (f *Filter) linksChanged() {
	if f.OnLinks == nil {
		return
	}
	addrs := []string{}
	for _, l := range f.links {
		addrs = append(addrs, FormatAddr(l.addr))
	}
	sort.Strings(addrs)
	f.OnLinks(addrs)
}

func (f *Filter) OnCommand(p []byte) []byte {
	f.mu.Lock()
	f.recordCommand(p)
	f.mu.Unlock()
	// HCI_Reset drops every connection without Disconnection Complete events.
	if len(p) >= 2 && p[0] == 0x03 && p[1] == 0x0C {
		f.mu.Lock()
		if len(f.links) > 0 {
			clear(f.links)
			f.linksChanged()
		}
		f.mu.Unlock()
		return p
	}
	// Windows' answer to the controller's link key request for a mouse: whether it
	// still has the key. Logged without the key itself.
	if len(p) >= 9 && p[1] == 0x04 && (p[0] == 0x0B || p[0] == 0x0C) {
		var addr [6]byte
		copy(addr[:], p[3:9])
		if f.IsMouse != nil && f.IsMouse(addr) {
			answer := "has the key"
			if p[0] == 0x0C {
				answer = "has no key"
			}
			log.Printf("pairing %s: Windows %s", FormatAddr(addr), answer)
		}
	}
	return p
}

// logSecurity records the pairing events of a mouse: losing the pairing (the mouse
// and Windows no longer share a link key) shows up here first.
func (f *Filter) logSecurity(p []byte) {
	mouseAt := func(i int) (string, bool) {
		if len(p) < i+6 {
			return "", false
		}
		var addr [6]byte
		copy(addr[:], p[i:i+6])
		return FormatAddr(addr), f.IsMouse != nil && f.IsMouse(addr)
	}
	switch p[0] {
	case 0x06: // Authentication Complete
		if len(p) >= 5 {
			if _, ok := f.links[binary.LittleEndian.Uint16(p[3:])&0xFFF]; ok {
				log.Printf("pairing: authentication status %#02x", p[2])
			}
		}
	case 0x17: // Link Key Request
		if a, ok := mouseAt(2); ok {
			log.Printf("pairing %s: the controller asks Windows for the link key", a)
		}
	case 0x18: // Link Key Notification: a new key was made
		if a, ok := mouseAt(2); ok && len(p) >= 25 {
			log.Printf("pairing %s: NEW link key (type %d)", a, p[24])
		}
	case 0x36: // Simple Pairing Complete
		if a, ok := mouseAt(3); ok {
			log.Printf("pairing %s: simple pairing complete, status %#02x", a, p[2])
		}
	}
}

// ---- settings ----

// refreshSettings re-reads settings.json at most once a second while the mouse is
// used. Called with f.mu held; the file is read in another goroutine without the
// lock, so a slow disk never holds up HCI traffic.
func (f *Filter) refreshSettings() {
	if f.loading || time.Since(f.checked) < time.Second {
		return
	}
	f.checked = time.Now()
	f.loading = true
	go func() {
		file, err := config.LoadFile()
		f.mu.Lock()
		defer f.mu.Unlock()
		f.loading = false
		f.checked = time.Now()
		if err != nil {
			return
		}
		f.settings = file
		f.applySettings()
	}()
}

func (f *Filter) applySettings() {
	for _, l := range f.links {
		f.applyTo(l)
	}
}

// applyTo gives a mouse its own settings (by its address).
func (f *Filter) applyTo(l *link) {
	s := f.settings.For(FormatAddr(l.addr))
	if s == l.settings {
		return
	}
	if l.settings != (config.Settings{}) {
		log.Printf("settings of %s: %+v", FormatAddr(l.addr), s)
	}
	l.settings = s
	f.recordSettings(l)
	l.scroller.Speed = s.ScrollSpeed
	l.scroller.Sign = 1
	if s.Invert {
		l.scroller.Sign = -1
	}
	l.scroller.Zone = 0
	if s.ScrollZone != "anywhere" {
		l.scroller.Zone = s.ScrollStrip
	}
	l.scroller.Free = s.FreeStrip
	l.scroller.Ratio = s.PalmRatio
	l.scroller.Dead = s.Deadzone
	l.scroller.SwipeDist = s.SwipeDistance
}

// ---- HCI events ----

func (f *Filter) OnEvent(p []byte) []byte {
	if len(p) < 2 {
		return p
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordEvent(p)
	f.logSecurity(p)
	switch p[0] {
	case 0x03: // Connection Complete
		if len(p) >= 11 && p[2] == 0 {
			var addr [6]byte
			copy(addr[:], p[5:11])
			h := binary.LittleEndian.Uint16(p[3:]) & 0xFFF
			if _, stale := f.links[h]; stale { // its disconnection was never reported
				delete(f.links, h)
				f.linksChanged()
			}
			if f.IsMouse != nil && f.IsMouse(addr) {
				f.links[h] = f.newLink(h, addr)
				log.Printf("Magic Mouse %s connected, handle %#x", FormatAddr(addr), h)
				if f.OnConnected != nil {
					go f.OnConnected(addr)
				}
				f.linksChanged()
			}
		}
	case 0x05: // Disconnection Complete
		if len(p) >= 5 && p[2] == 0 {
			h := binary.LittleEndian.Uint16(p[3:]) & 0xFFF
			if l, ok := f.links[h]; ok {
				log.Printf("Magic Mouse %s disconnected (handle %#x)", FormatAddr(l.addr), h)
				delete(f.links, h)
				f.linksChanged()
			}
		}
	case 0x13: // Number Of Completed Packets: hide completions of our own packets
		return f.fixCompleted(p)
	}
	return p
}

func (f *Filter) fixCompleted(p []byte) []byte {
	if len(p) < 3 {
		return p
	}
	out := append([]byte(nil), p...)
	totalLeft := 0
	for i := 0; i < int(p[2]) && 3+4*i+4 <= len(p); i++ {
		off := 3 + 4*i
		h := binary.LittleEndian.Uint16(p[off:]) & 0xFFF
		n := int(binary.LittleEndian.Uint16(p[off+2:]))
		if l, ok := f.links[h]; ok && l.injected > 0 {
			ours := min(n, l.injected)
			l.injected -= ours
			n -= ours
			binary.LittleEndian.PutUint16(out[off+2:], uint16(n))
		}
		totalLeft += n
	}
	if totalLeft == 0 {
		return nil
	}
	return out
}

// ---- ACL ----

// parseACL returns handle, CID and payload of a whole L2CAP frame in one ACL packet.
func parseACL(p []byte) (uint16, uint16, []byte, bool) {
	if len(p) < 8 {
		return 0, 0, nil, false
	}
	hdr := binary.LittleEndian.Uint16(p)
	if (hdr>>12)&3 == 1 { // continuation fragment
		return 0, 0, nil, false
	}
	l2len := int(binary.LittleEndian.Uint16(p[4:]))
	cid := binary.LittleEndian.Uint16(p[6:])
	if len(p)-8 != l2len {
		return 0, 0, nil, false
	}
	return hdr & 0xFFF, cid, p[8:], true
}

func acl(handle, cid uint16, payload []byte) []byte {
	b := make([]byte, 8+len(payload))
	binary.LittleEndian.PutUint16(b[0:], handle|0x2000)
	binary.LittleEndian.PutUint16(b[2:], uint16(len(payload)+4))
	binary.LittleEndian.PutUint16(b[4:], uint16(len(payload)))
	binary.LittleEndian.PutUint16(b[6:], cid)
	copy(b[8:], payload)
	return b
}

// OnACLIn: from the mouse to Windows.
func (f *Filter) OnACLIn(p []byte) []byte {
	h, cid, payload, ok := parseACL(p)
	if !ok {
		return p
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.links[h]
	if l == nil {
		return p
	}
	f.record('I', p)
	switch {
	case cid == cidSignaling:
		f.signaling(l, payload, true)
	case cid == l.hostCID[psmInterrupt] && len(payload) > 1 && payload[0] == 0xA1:
		if report := f.onReport(l, payload[1:]); report != nil {
			return acl(h, cid, append([]byte{0xA1}, report...))
		}
		if payload[1] == reportMouse {
			return nil // a malformed touch report: raw, Windows would read its header as wheel
		}
	case cid == l.hostCID[psmControl] && len(payload) > 0:
		kind := payload[0] >> 4
		if kind == hidpHandshake || kind == hidpData {
			// Our command the mouse never answered must not take a reply meant for Windows.
			now := f.now()
			for len(l.ctrlQueue) > 0 && l.ctrlQueue[0].ours && now-l.ctrlQueue[0].t > ctrlReplyS {
				l.ctrlQueue = l.ctrlQueue[1:]
			}
			if len(l.ctrlQueue) > 0 {
				req := l.ctrlQueue[0]
				l.ctrlQueue = l.ctrlQueue[1:]
				if req.ours {
					return nil // the mouse answers our own command
				}
			}
		}
	}
	return p
}

// OnACLOut: from Windows to the mouse.
func (f *Filter) OnACLOut(p []byte) []byte {
	h, cid, payload, ok := parseACL(p)
	if !ok {
		return p
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.links[h]
	if l == nil {
		return p
	}
	f.record('O', p)
	if cid == cidSignaling {
		f.signaling(l, payload, false)
		return p
	}
	if c, ok := l.mouseCID[psmControl]; ok && cid == c && len(payload) > 0 {
		kind, param := payload[0]>>4, payload[0]&0x0F
		if len(payload) >= 2 && payload[1] == reportMultiplier && param&3 == reportTypeFeature &&
			(kind == hidpSetReport || kind == hidpGetReport) {
			// The multiplier exists only in our descriptor: answer it ourselves.
			f.answerMultiplier(l, kind, payload)
			return nil
		}
		if hidpRequests[kind] {
			l.ctrlQueue = append(l.ctrlQueue, ctrlReq{t: f.now()})
		}
	}
	return p
}

func (f *Filter) answerMultiplier(l *link, kind byte, payload []byte) {
	var reply []byte
	if kind == hidpSetReport {
		log.Printf("Windows set the wheel multiplier: %x", payload[2:])
		reply = []byte{hidpHandshake << 4} // SUCCESSFUL
	} else {
		reply = []byte{hidpData<<4 | reportTypeFeature, reportMultiplier, 0x05}
	}
	if f.session == nil {
		return
	}
	// The packet never reached the adapter: give Windows its buffer credit back as
	// the adapter would.
	ev := []byte{0x13, 5, 1, 0, 0, 1, 0}
	binary.LittleEndian.PutUint16(ev[3:], l.handle)
	f.session.InjectIn(epEvents, ev)
	if c, ok := l.hostCID[psmControl]; ok {
		f.session.InjectIn(epACLIn, acl(l.handle, c, reply))
	}
}

func (f *Filter) signaling(l *link, p []byte, fromMouse bool) {
	for off := 0; off+4 <= len(p); {
		code, id := p[off], p[off+1]
		n := int(binary.LittleEndian.Uint16(p[off+2:]))
		body := p[off+4 : min(len(p), off+4+n)]
		off += 4 + n
		switch {
		case code == 0x02 && len(body) >= 4: // Connection Request
			psm := binary.LittleEndian.Uint16(body)
			if psm == psmControl || psm == psmInterrupt {
				l.pending[pendingKey{fromMouse, id}] = pendingReq{psm, binary.LittleEndian.Uint16(body[2:])}
			}
		case code == 0x03 && len(body) >= 6: // Connection Response
			dcid := binary.LittleEndian.Uint16(body)
			result := binary.LittleEndian.Uint16(body[4:])
			key := pendingKey{!fromMouse, id}
			req, ok := l.pending[key]
			if !ok || result == 1 { // pending: a final response will follow
				continue
			}
			delete(l.pending, key)
			if result != 0 {
				continue
			}
			if fromMouse { // Windows asked: its CID in the request, the mouse's in the response
				l.hostCID[req.psm], l.mouseCID[req.psm] = req.cid, dcid
			} else {
				l.mouseCID[req.psm], l.hostCID[req.psm] = req.cid, dcid
			}
			log.Printf("HID channel %#x: Windows %#x, mouse %#x", req.psm, l.hostCID[req.psm], l.mouseCID[req.psm])
			if l.ready() {
				for _, d := range enableDelays {
					time.AfterFunc(d, func() { f.enableTouch(l, 0) })
				}
			}
		case code == 0x06 && len(body) >= 4: // Disconnection Request
			dcid := binary.LittleEndian.Uint16(body)
			side := l.mouseCID
			if fromMouse {
				side = l.hostCID
			}
			for psm, c := range side {
				if c == dcid {
					delete(l.hostCID, psm)
					delete(l.mouseCID, psm)
				}
			}
		}
	}
}

// enableTouch sends Feature F1 02 01 to the mouse's control channel.
func (f *Filter) enableTouch(l *link, attempt int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.links[l.handle] != l || f.session == nil || !l.ready() {
		return
	}
	now := f.now()
	for len(l.ctrlQueue) > 0 && l.ctrlQueue[0].ours && now-l.ctrlQueue[0].t > ctrlReplyS {
		l.ctrlQueue = l.ctrlQueue[1:] // our earlier command, never answered
	}
	if len(l.ctrlQueue) > 0 {
		// Windows has a request in flight and HIDP dislikes two at once. A reply that
		// hasn't come in 2 s won't come: the queue is dropped.
		if attempt < 10 {
			time.AfterFunc(200*time.Millisecond, func() { f.enableTouch(l, attempt+1) })
			return
		}
		l.ctrlQueue = nil
	}
	// Counted only once queued: a packet that never reaches the adapter has no
	// completion to hide from Windows, nor a reply to take from it.
	if !f.session.InjectOut(acl(l.handle, l.mouseCID[psmControl], append([]byte{hidpSetReport<<4 | reportTypeFeature}, featureMTMouse2...))) {
		log.Printf("touch sensor: enable not sent (queue full)")
		return
	}
	l.ctrlQueue = append(l.ctrlQueue, ctrlReq{ours: true, t: f.now()})
	l.injected++
	f.record('T', []byte(fmt.Sprintf("%#x", l.handle)))
	log.Printf("touch sensor: enable sent")
}

// ---- reports ----

func s16(b []byte) int { return int(int16(binary.LittleEndian.Uint16(b))) }

func (f *Filter) onReport(l *link, r []byte) []byte {
	if r[0] != reportMouse {
		return nil
	}
	size := len(r)
	if size != 8 && (size < 14 || (size-14)%8 != 0) {
		return nil
	}
	f.refreshSettings()
	now := f.now()
	raw := r[1] & (btnLeft | btnRight)
	x, y := s16(r[2:]), s16(r[4:])
	var touches []Touch // 8 bytes: no fingers on the surface
	for i := 14; i+8 <= size; i += 8 {
		touches = append(touches, parseTouch(r[i:i+8]))
	}
	if f.Trace && len(touches) > 0 {
		log.Printf("trace %s move=%d,%d btn=%d %v active=%d", FormatAddr(l.addr), x, y, raw, touches, l.scroller.Active)
	}
	clicks := f.mapClicks(l, raw, touches, now)
	if raw != 0 {
		l.scroller.Reset() // during a click the finger slides: that's not a scroll
		clear(l.wheel)
	} else {
		l.scroller.Feed(touches, now, x, y)
	}
	wheel, pan := l.takeWheel()
	if f.Monitor != nil && f.Monitor.Active() {
		f.publishFrame(l, raw, clicks, x, y, wheel, pan, touches)
	}
	return mouseReport(clicks, x, y, wheel, pan)
}

func mouseReport(buttons byte, x, y int, wheel, pan int8) []byte {
	b := make([]byte, 8)
	b[0], b[1] = reportMouse, buttons
	binary.LittleEndian.PutUint16(b[2:], uint16(int16(x)))
	binary.LittleEndian.PutUint16(b[4:], uint16(int16(y)))
	b[6], b[7] = byte(wheel), byte(pan)
	return b
}

// mapClicks: buttons for Windows. A click by a finger in the centre strip is the middle
// button. Decided when pressed and kept until released: a finger sliding during a click
// doesn't turn it into another button.
func (f *Filter) mapClicks(l *link, raw byte, touches []Touch, now float64) byte {
	if raw == 0 {
		l.trackRest(touches, now)
	}
	if raw != 0 && l.raw == 0 {
		l.middle = false
		if p, ok := l.presser(touches, now); ok && l.settings.MiddleClick {
			l.middle = abs(l.restX(p, now)) < l.settings.MiddleStrip
		}
		if l.middle {
			f.event("middle")
		}
	}
	l.raw = raw
	switch {
	case raw == 0:
		l.middle = false
		l.buttons = 0
	case l.middle:
		l.buttons = btnMiddle
	default:
		l.buttons = raw
	}
	return l.buttons
}

func (l *link) takeWheel() (int8, int8) {
	var out [2]int8
	for i, axis := range []byte{'v', 'h'} {
		steps := int(l.wheel[axis] / wheelUnit)
		steps = max(-127, min(127, steps))
		// What doesn't fit in one report is dropped, not kept for later: a backlog would
		// scroll the page on the next click.
		l.wheel[axis] = max(-wheelUnit, min(wheelUnit, l.wheel[axis]-float64(steps)*wheelUnit))
		out[i] = int8(steps)
	}
	return out[0], out[1]
}

// ---- gestures ----

func (f *Filter) onSwipe(l *link, dir string) {
	log.Printf("swipe %s", dir)
	f.event("swipe " + dir) // a code: the sensor window translates it
	s := l.settings
	switch {
	case (dir == "left" || dir == "right") && s.Swipe == "back_forward":
		// As in Safari on a Mac: fingers to the right = Back, the page follows them.
		if dir == "right" {
			f.pressButton(l, btnBack)
		} else {
			f.pressButton(l, btnForward)
		}
	case (dir == "left" || dir == "right") && s.Swipe == "desktops":
		key := byte(keyLeft)
		if dir == "left" {
			key = keyRight
		}
		f.pressKeys(l, modCtrl|modWin, key)
	case dir == "up" && s.SwipeUp == "task_view":
		f.pressKeys(l, modWin, keyTab)
	}
}

// sendReport injects an input report on the mouse's interrupt channel.
func (f *Filter) sendReport(l *link, report []byte) bool {
	if f.session == nil || f.links[l.handle] != l {
		return false
	}
	c, ok := l.hostCID[psmInterrupt]
	if !ok {
		return false
	}
	f.session.InjectIn(epACLIn, acl(l.handle, c, append([]byte{0xA1}, report...)))
	return true
}

func (f *Filter) pressButton(l *link, b byte) {
	if f.sendReport(l, mouseReport(l.buttons|b, 0, 0, 0, 0)) {
		time.AfterFunc(pressTime, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.sendReport(l, mouseReport(l.buttons, 0, 0, 0, 0))
		})
	}
}

func (f *Filter) pressKeys(l *link, mods, key byte) {
	if f.sendReport(l, []byte{reportKeyboard, mods, key}) {
		time.AfterFunc(pressTime, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.sendReport(l, []byte{reportKeyboard, 0, 0})
		})
	}
}

// ---- inertia ----

func (f *Filter) startInertia(l *link, v float64, axis byte) {
	if !l.settings.Inertia {
		return
	}
	l.inertia = &inertiaState{v, axis}
	f.wake.Broadcast()
}

func (f *Filter) coasting() bool {
	for _, l := range f.links {
		if l.inertia != nil {
			return true
		}
	}
	return false
}

// inertiaLoop coasts every mouse whose page is still moving.
func (f *Filter) inertiaLoop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for {
		for !f.coasting() {
			if f.closed {
				return
			}
			f.wake.Wait()
		}
		last := f.now()
		for f.coasting() {
			f.mu.Unlock()
			time.Sleep(time.Duration(inertiaTickS * float64(time.Second)))
			f.mu.Lock()
			now := f.now()
			dt := now - last
			last = now
			for _, l := range f.links {
				in := l.inertia
				if in == nil {
					continue
				}
				l.wheel[in.axis] += in.velocity * dt
				in.velocity *= math.Exp(-dt / l.settings.InertiaLength)
				if math.Abs(in.velocity) < inertiaStop {
					l.inertia = nil
				}
				wheel, pan := l.takeWheel()
				if wheel != 0 || pan != 0 {
					if !f.sendReport(l, mouseReport(l.buttons, 0, 0, wheel, pan)) {
						l.inertia = nil
					}
				}
			}
		}
	}
}

// ---- sensor window ----
//
// Every mouse's frames go out, tagged with its address (d=): the sensor view follows
// the mouse being touched, the settings window the mouse being edited.

func (f *Filter) publishFrame(l *link, raw, clicks byte, x, y int, wheel, pan int8, touches []Touch) {
	s := l.scroller
	zone := "-"
	if s.Zone > 0 {
		zone = fmt.Sprintf("%d,%d", s.Zone, s.Free)
	}
	active := "-"
	if s.Active >= 0 {
		active = fmt.Sprint(s.Active)
	}
	pts := make([]string, len(touches))
	for i, t := range touches {
		pts[i] = fmt.Sprintf("%d:%d:%d:%d:%d", t.ID, t.X, t.Y, t.Size, t.State>>4)
	}
	f.Monitor.Publish(fmt.Sprintf("F b=%d/%d m=%d,%d a=%s x=%c w=%d,%d z=%s t=%s d=%s",
		raw, clicks, x, y, active, s.Axis, wheel, pan, zone, strings.Join(pts, ","), FormatAddr(l.addr)))
}

func (f *Filter) event(text string) {
	if f.Monitor != nil && f.Monitor.Active() {
		f.Monitor.Publish("E " + text)
	}
}

// FormatAddr prints a little-endian BD_ADDR as AA:BB:CC:DD:EE:FF.
func FormatAddr(a [6]byte) string {
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X", a[5], a[4], a[3], a[2], a[1], a[0])
}

// Pressing the Magic Mouse flexes its shell, and the touch it reports under a finger
// that doesn't move shifts by a millimetre or more while the click goes down (recorded:
// the same contact read 50 units further out once pressed). Where a click is depends
// on where the finger rested just before it: each touch keeps its last positions while
// no button is down.
const (
	restLookback = 0.15 // seconds before the press whose position counts
	pressShift   = 120  // larger moves than this are the finger's own, not the shell flexing
	pressGrowth  = 2    // contact size gained by the pressing finger over the others
)

type restSample struct {
	t       float64
	x, size int
}

// presser: the finger that pressed. Pressing flattens the fingertip, so its contact grows
// while a finger resting on the shell stays the same; a resting middle finger is a common
// grip, so "a finger in the strip" alone would turn left clicks into middle ones. With one
// finger it is that one. If no finger grew clearly more than the others, the one in the
// centre strip, if any, is taken (the press may come before the contact grows).
func (l *link) presser(touches []Touch, now float64) (Touch, bool) {
	var fingers []Touch
	for _, t := range touches {
		if t.State == touchStateDrag && t.Size >= fingerMinSize {
			fingers = append(fingers, t)
		}
	}
	switch len(fingers) {
	case 0:
		return Touch{}, false
	case 1:
		return fingers[0], true
	}
	growth := func(t Touch) int {
		if h := l.rest[t.ID]; len(h) > 0 {
			return t.Size - h[0].size
		}
		return 0 // just landed: no size before the press to compare with
	}
	best, second := -1, math.MinInt
	for i, t := range fingers {
		g := growth(t)
		if best < 0 || g > growth(fingers[best]) {
			if best >= 0 {
				second = growth(fingers[best])
			}
			best = i
		} else if g > second {
			second = g
		}
	}
	if g := growth(fingers[best]); g >= pressGrowth && g-second >= pressGrowth {
		return fingers[best], true
	}
	for _, t := range fingers {
		if abs(l.restX(t, now)) < l.settings.MiddleStrip {
			return t, true
		}
	}
	return fingers[0], true
}

func (l *link) trackRest(touches []Touch, now float64) {
	if l.rest == nil {
		l.rest = map[int][]restSample{}
	}
	seen := map[int]bool{}
	for _, t := range touches {
		seen[t.ID] = true
		h := append(l.rest[t.ID], restSample{now, t.X, t.Size})
		for len(h) > 1 && now-h[1].t >= restLookback {
			h = h[1:] // keep one sample at least restLookback old
		}
		l.rest[t.ID] = h
	}
	for id := range l.rest {
		if !seen[id] {
			delete(l.rest, id)
		}
	}
}

// restX: the finger's x about restLookback before the press (or since it landed, if
// that was later). Its current x if it wasn't seen before the press, or if it moved
// further than a press shifts it: then the finger itself went there.
func (l *link) restX(t Touch, now float64) int {
	h := l.rest[t.ID]
	if len(h) == 0 || abs(t.X-h[0].x) > pressShift {
		return t.X
	}
	return h[0].x
}
