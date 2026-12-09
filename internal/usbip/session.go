//go:build windows

// Package usbip exports one WinUSB device to Windows over USB/IP (127.0.0.1),
// where usbip-win2 attaches it as a virtual USB device. Every URB is passed to the
// real device; Hooks may rewrite or drop HCI traffic on the way.
package usbip

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PetukhovAlexey/openmagic/internal/winusb"
)

const (
	cmdSubmit = 1
	cmdUnlink = 2
	retSubmit = 3
	retUnlink = 4
	dirOut    = 0
	dirIn     = 1

	errnoConnReset = -104
	errnoPipe      = -32
	errnoProto     = -71
	errnoNoDev     = -19
	errnoInval     = -22

	sendTimeout = 3 * time.Second
	readSize    = 4096

	// Limits on what the USB/IP client may ask for: nothing a Bluetooth adapter
	// needs comes close, and a bigger number is a broken or hostile client.
	maxControlLength = 64 << 10
	maxBulkLength    = 1 << 20
	maxISOPackets    = 1024

	// An OUT transfer that the adapter doesn't take in this time fails instead of
	// blocking the session's ACL queue forever.
	writeTimeoutMS = 5000
	// How long the end of a session waits for its goroutines to leave the device
	// (a control transfer may take WinUSB's 5 s default timeout).
	sessionDrain = 7 * time.Second

	// IN data the adapter produced that Windows has not asked for yet. Beyond this,
	// the oldest packets are dropped.
	maxQueuedPackets = 512
	maxQueuedBytes   = 1 << 20
	// IN requests Windows may have pending on one pipe.
	maxWaiting = 1024
)

// Bluetooth USB endpoints (Bluetooth Core spec, USB transport).
const (
	EPEvents = 0x81 // HCI events, interrupt IN
	EPACLIn  = 0x82 // ACL from the controller, bulk IN
	EPACLOut = 0x02 // ACL to the controller, bulk OUT
)

// Hooks see and may rewrite HCI traffic. Returning nil drops a packet.
type Hooks interface {
	// Attach gets the session to inject packets into (an unnamed interface type, so
	// that hook packages need not import this one). InjectOut reports whether the
	// packet was queued for the adapter.
	Attach(s interface {
		InjectIn(ep uint8, data []byte)
		InjectOut(data []byte) bool
	})
	Detach()
	OnCommand(p []byte) []byte
	OnEvent(p []byte) []byte
	OnACLIn(p []byte) []byte
	OnACLOut(p []byte) []byte
}

// device is what a session uses of winusb.Device (a fake in tests).
type device interface {
	Control(setup [8]byte, data []byte) (int, error)
	Read(ep uint8, buf []byte) (int, error)
	Write(ep uint8, data []byte) (int, error)
	SetTimeout(ep uint8, ms uint32) error
	Abort(ep uint8) error
	ClearHalt(ep uint8) error
	SetAltSetting(iface, alt uint8) error
}

// Session is one usbip-win2 connection.
type Session struct {
	conn   net.Conn
	dev    device
	eps    map[uint8]uint8 // endpoint address -> transfer type
	hooks  Hooks
	sendMu sync.Mutex
	mu     sync.Mutex // pipes and links
	pipes  map[uint8]*inPipe
	links  map[uint16]bool // live ACL connections (to disconnect cleanly)
	ctrl   chan func()
	out    chan func()
	done   chan struct{}
	once   sync.Once
	URBs   atomic.Int64
	gone   atomic.Bool // the adapter disappeared
	broken atomic.Bool // an IN pipe kept failing: the adapter is worth reopening
	badURB rateLog
	// wg counts the goroutines that use dev (workers, pipe readers): the device may be
	// closed only once they are all gone. drained: they were, when Run returned.
	wg      sync.WaitGroup
	drained atomic.Bool
}

func newSession(conn net.Conn, dev *winusb.Device, hooks Hooks) *Session {
	return newSessionDev(conn, dev, dev.EPType, hooks)
}

func newSessionDev(conn net.Conn, dev device, eps map[uint8]uint8, hooks Hooks) *Session {
	s := &Session{conn: conn, dev: dev, eps: eps, hooks: hooks, pipes: map[uint8]*inPipe{}, links: map[uint16]bool{},
		ctrl: make(chan func(), 64), out: make(chan func(), 256), done: make(chan struct{}),
		badURB: rateLog{every: time.Minute}}
	// Control transfers and ACL writes keep their order: one worker each.
	s.wg.Add(2)
	go s.worker(s.ctrl)
	go s.worker(s.out)
	return s
}

// recoverStop, deferred at the top of a session goroutine, turns a panic into the
// end of the session instead of the end of the process.
func (s *Session) recoverStop(where string) {
	if r := recover(); r != nil {
		log.Printf("usbip: panic in %s: %v\n%s", where, r, debug.Stack())
		s.Stop()
	}
}

func (s *Session) worker(q chan func()) {
	defer s.wg.Done()
	defer s.recoverStop("session worker")
	for {
		select {
		case f := <-q:
			if isClosed(s.done) { // both were ready: the session has ended, the device is not touched
				return
			}
			f()
		case <-s.done:
			return
		}
	}
}

// enqueue hands f to a worker; false if the session has ended.
func (s *Session) enqueue(q chan func(), f func()) bool {
	select {
	case <-s.done:
		return false
	default:
	}
	select {
	case q <- f:
		return true
	case <-s.done:
		return false
	}
}

// Stop ends the session; Run returns.
func (s *Session) Stop() {
	s.once.Do(func() {
		close(s.done)
		s.conn.Close()
	})
}

// Drained reports whether every goroutine of the session had left the device when
// Run returned. If not, one may still be inside a WinUSB call: the device must not
// be closed (or used by a new session) until Wait returns.
func (s *Session) Drained() bool { return s.drained.Load() }

// Wait waits for every goroutine of the session to end.
func (s *Session) Wait() { s.wg.Wait() }

// abortAll cancels every transfer pending on the bulk and interrupt pipes, IN and OUT.
func (s *Session) abortAll() {
	for ep, kind := range s.eps {
		if kind == winusb.Bulk || kind == winusb.Interrupt {
			s.dev.Abort(ep)
		}
	}
}

// drain aborts the pipes until the session's goroutines are gone, at most d. Aborting
// again and again covers a reader that started a new read just after an abort.
func (s *Session) drain(d time.Duration) bool {
	idle := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(idle)
	}()
	deadline := time.NewTimer(d)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		s.abortAll()
		select {
		case <-idle:
			return true
		case <-deadline.C:
			return false
		case <-tick.C:
		}
	}
}

// AdapterGone reports whether the session ended because the adapter vanished.
func (s *Session) AdapterGone() bool { return s.gone.Load() }

// PipeFailed reports whether the session ended because an IN pipe kept failing.
func (s *Session) PipeFailed() bool { return s.broken.Load() }

func (s *Session) lost(err error) {
	if winusb.IsGone(err) && !s.gone.Swap(true) {
		log.Printf("adapter is gone: %v", err)
		s.Stop()
	}
}

func (s *Session) send(b []byte) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	// If Windows stopped reading this connection (it dropped it for a new one), a
	// blocked write would hang the whole proxy: give up after a few seconds.
	s.conn.SetWriteDeadline(time.Now().Add(sendTimeout))
	if _, err := s.conn.Write(b); err != nil {
		s.Stop()
		return err
	}
	return nil
}

func (s *Session) retSubmit(seq uint32, status int32, data []byte, length int) {
	b := make([]byte, 48+len(data))
	binary.BigEndian.PutUint32(b[0:], retSubmit)
	binary.BigEndian.PutUint32(b[4:], seq)
	binary.BigEndian.PutUint32(b[20:], uint32(status))
	binary.BigEndian.PutUint32(b[24:], uint32(length))
	copy(b[48:], data)
	s.send(b)
}

func (s *Session) retUnlink(seq uint32, status int32) {
	b := make([]byte, 48)
	binary.BigEndian.PutUint32(b[0:], retUnlink)
	binary.BigEndian.PutUint32(b[4:], seq)
	binary.BigEndian.PutUint32(b[20:], uint32(status))
	s.send(b)
}

// InjectIn hands Windows a packet as if the adapter sent it (EPEvents or EPACLIn).
func (s *Session) InjectIn(ep uint8, data []byte) {
	s.mu.Lock()
	p := s.pipes[ep]
	s.mu.Unlock()
	if p != nil {
		p.deliver(data)
	}
}

// InjectOut queues an ACL packet to the adapter on the proxy's own behalf. It never
// blocks: false means the packet was not queued (the queue is full or the session
// has ended).
func (s *Session) InjectOut(data []byte) bool {
	select {
	case <-s.done:
		return false
	default:
	}
	select {
	case s.out <- func() {
		if _, err := s.dev.Write(EPACLOut, data); err != nil {
			log.Printf("proxy packet not sent: %v", err)
			s.lost(err)
		}
	}:
		return true
	default:
		return false
	}
}

// Run serves URBs until the connection ends. It returns once the session's
// goroutines have left the device, or after sessionDrain (see Drained).
func (s *Session) Run() (err error) {
	s.hooks.Attach(s)
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("usbip: panic in session: %v", r)
			log.Printf("%v\n%s", err, debug.Stack())
		}
		s.hooks.Detach()
		if !s.gone.Load() {
			s.disconnectLinks()
		}
		s.Stop()
		if s.drain(sessionDrain) {
			s.drained.Store(true)
		} else {
			log.Printf("usbip: session goroutines still inside the device after %v", sessionDrain)
		}
	}()
	// A write the adapter never takes must not wedge the ACL queue (and with it
	// the end of the session).
	for ep, kind := range s.eps {
		if ep&0x80 == 0 && (kind == winusb.Bulk || kind == winusb.Interrupt) {
			if err := s.dev.SetTimeout(ep, writeTimeoutMS); err != nil {
				log.Printf("timeout on %#x: %v", ep, err)
			}
		}
	}
	head := make([]byte, 48)
	for {
		if _, err := io.ReadFull(s.conn, head); err != nil {
			return err
		}
		s.URBs.Add(1)
		cmd := binary.BigEndian.Uint32(head[0:])
		seq := binary.BigEndian.Uint32(head[4:])
		dir := binary.BigEndian.Uint32(head[12:])
		ep := uint8(binary.BigEndian.Uint32(head[16:]))
		switch cmd {
		case cmdSubmit:
			length := int(int32(binary.BigEndian.Uint32(head[24:])))
			npackets := binary.BigEndian.Uint32(head[32:])
			var setup [8]byte
			copy(setup[:], head[40:48])
			if npackets != 0xFFFFFFFF && npackets > maxISOPackets {
				s.retSubmit(seq, errnoInval, nil, 0)
				return fmt.Errorf("usbip: URB %d: %d isochronous packets", seq, npackets)
			}
			limit := maxBulkLength
			if ep == 0 {
				limit = maxControlLength
			}
			if length < 0 || length > limit {
				s.badURB.Printf("usbip: URB %d to %#x: transfer length %d refused", seq, ep, length)
				s.retSubmit(seq, errnoInval, nil, 0)
				if dir == dirOut && length > 0 {
					// Its data follows in the stream and is not worth reading.
					return fmt.Errorf("usbip: URB %d: transfer length %d", seq, length)
				}
				if err := s.skipISO(npackets); err != nil {
					return err
				}
				continue
			}
			var out []byte
			if dir == dirOut && length > 0 {
				out = make([]byte, length)
				if _, err := io.ReadFull(s.conn, out); err != nil {
					return err
				}
			}
			if err := s.skipISO(npackets); err != nil {
				return err
			}
			if ep == 0 {
				s.control(seq, dir, setup, out, length)
			} else {
				s.endpoint(seq, dir, ep, out, length)
			}
		case cmdUnlink:
			s.unlink(seq, binary.BigEndian.Uint32(head[20:]))
		default:
			return errors.New("usbip: unknown command")
		}
	}
}

// skipISO reads past the isochronous packet descriptors of a URB (unsupported).
func (s *Session) skipISO(npackets uint32) error {
	if npackets == 0 || npackets == 0xFFFFFFFF {
		return nil
	}
	_, err := io.CopyN(io.Discard, s.conn, 16*int64(npackets))
	return err
}

func (s *Session) control(seq, dir uint32, setup [8]byte, out []byte, length int) {
	rtype, req := setup[0], setup[1]
	value := binary.LittleEndian.Uint16(setup[2:])
	index := binary.LittleEndian.Uint16(setup[4:])
	// Requests that change device state go through the WinUSB API.
	switch {
	case rtype == 0x00 && req == 9: // SET_CONFIGURATION: WinUSB has configured the device already
		s.retSubmit(seq, 0, nil, 0)
		return
	case rtype == 0x01 && req == 11: // SET_INTERFACE
		s.enqueue(s.ctrl, func() {
			if err := s.dev.SetAltSetting(uint8(index), uint8(value)); err != nil {
				log.Printf("SET_INTERFACE %d/%d: %v", index, value, err)
			}
			s.retSubmit(seq, 0, nil, 0)
		})
		return
	case rtype == 0x02 && req == 1 && value == 0: // CLEAR_FEATURE(ENDPOINT_HALT)
		s.enqueue(s.ctrl, func() {
			if err := s.dev.ClearHalt(uint8(index)); err != nil {
				log.Printf("CLEAR_HALT %#x: %v", index, err)
			}
			s.retSubmit(seq, 0, nil, 0)
		})
		return
	}
	if dir == dirOut && rtype&0x60 == 0x20 && len(out) > 0 { // class request: an HCI command
		out = s.hooks.OnCommand(out)
	}
	s.enqueue(s.ctrl, func() {
		buf := out
		if dir == dirIn {
			buf = make([]byte, length) // length is checked against maxControlLength
		}
		n, err := s.dev.Control(setup, buf)
		if err != nil {
			s.lost(err)
			log.Printf("control %x: %v", setup, err)
			s.retSubmit(seq, errnoPipe, nil, 0)
			return
		}
		if dir == dirIn {
			n = max(0, min(n, len(buf)))
			s.retSubmit(seq, 0, buf[:n], n)
		} else {
			s.retSubmit(seq, 0, nil, n)
		}
	})
}

func (s *Session) endpoint(seq, dir uint32, ep uint8, out []byte, length int) {
	addr := ep
	if dir == dirIn {
		addr |= 0x80
	}
	kind, ok := s.eps[addr]
	if !ok || (kind != winusb.Bulk && kind != winusb.Interrupt) {
		// Isochronous pipes (SCO: headset voice) are not supported.
		s.retSubmit(seq, errnoPipe, nil, 0)
		return
	}
	if dir == dirIn {
		if length == 0 {
			s.retSubmit(seq, 0, nil, 0)
			return
		}
		s.mu.Lock()
		p := s.pipes[addr]
		if p == nil {
			p = newInPipe(s, addr)
			s.pipes[addr] = p
		}
		s.mu.Unlock()
		p.request(seq, length)
		return
	}
	sent := len(out)
	if addr == EPACLOut {
		if out = s.hooks.OnACLOut(out); out == nil { // taken by the proxy: for Windows it went out
			s.retSubmit(seq, 0, nil, sent)
			return
		}
	}
	s.enqueue(s.out, func() {
		n, err := s.dev.Write(addr, out)
		if err != nil {
			s.lost(err)
			s.retSubmit(seq, errnoProto, nil, 0)
			return
		}
		if addr == EPACLOut && n == len(out) {
			n = sent
		}
		s.retSubmit(seq, 0, nil, n)
	})
}

func (s *Session) unlink(seq, target uint32) {
	s.mu.Lock()
	var found bool
	for _, p := range s.pipes {
		if p.unlink(target) {
			found = true
			break
		}
	}
	s.mu.Unlock()
	if found {
		s.retUnlink(seq, errnoConnReset)
		return
	}
	// Already completed or in flight on an ordered queue: it completes normally.
	s.retUnlink(seq, 0)
}

// trackEvent keeps the set of live ACL connections.
func (s *Session) trackEvent(p []byte) {
	if len(p) >= 13 && p[0] == 0x03 && p[2] == 0 && p[11] == 1 { // Connection Complete, ACL
		s.mu.Lock()
		s.links[binary.LittleEndian.Uint16(p[3:])&0xFFF] = true
		s.mu.Unlock()
	} else if len(p) >= 5 && p[0] == 0x05 && p[2] == 0 { // Disconnection Complete
		s.mu.Lock()
		delete(s.links, binary.LittleEndian.Uint16(p[3:])&0xFFF)
		s.mu.Unlock()
	}
}

// disconnectLinks: Windows let go of the adapter (shutdown, crash). Close the
// connections ourselves, otherwise the adapter keeps them alive without a host,
// Windows later resets it and the mouse sees a link loss instead of a disconnect —
// after which it does not reconnect on its own until power-cycled.
func (s *Session) disconnectLinks() {
	s.mu.Lock()
	handles := make([]uint16, 0, len(s.links))
	for h := range s.links {
		handles = append(handles, h)
	}
	s.links = map[uint16]bool{}
	s.mu.Unlock()
	for _, h := range handles {
		cmd := []byte{0x06, 0x04, 3, byte(h), byte(h >> 8), 0x13} // HCI_Disconnect, remote user terminated
		if _, err := s.dev.Control([8]byte{0x20, 0, 0, 0, 0, 0, byte(len(cmd)), 0}, cmd); err != nil {
			log.Printf("connection %#x not closed: %v", h, err)
		} else {
			log.Printf("connection %#x closed", h)
		}
	}
	if len(handles) > 0 {
		time.Sleep(500 * time.Millisecond) // let the controller send the detach over the air
	}
}

// inPipe reads an IN endpoint continuously and serves Windows' requests from a queue.
// WinUSB cannot cancel a single read (AbortPipe kills all of them), so requests
// Windows unlinks never touch the device.
type inPipe struct {
	s       *Session
	ep      uint8
	mu      sync.Mutex
	data    [][]byte
	bytes   int // total length of data
	waiting []inRequest
	dropped rateLog
	failed  rateLog
}

type inRequest struct {
	seq    uint32
	length int
}

func newInPipe(s *Session, ep uint8) *inPipe {
	p := &inPipe{s: s, ep: ep, dropped: rateLog{every: time.Minute}, failed: rateLog{every: time.Minute}}
	s.wg.Add(1)
	go p.read()
	return p
}

// maxReadFailures: consecutive failed reads (each followed by a pipe reset) after
// which the session ends and the adapter is opened again.
const maxReadFailures = 20

func (p *inPipe) read() {
	defer p.s.wg.Done()
	defer p.s.recoverStop(fmt.Sprintf("read %#x", p.ep))
	buf := make([]byte, readSize)
	failures := 0
	for {
		// Checked before every read (after the hooks of the last one): after Stop no
		// new read starts. One started just before is cancelled by drain, which
		// aborts the pipes until the readers are gone.
		if isClosed(p.s.done) {
			return
		}
		n, err := p.s.dev.Read(p.ep, buf)
		select {
		case <-p.s.done:
			return
		default:
		}
		if err != nil {
			p.s.lost(err)
			if p.s.gone.Load() {
				return
			}
			failures++
			p.failed.Printf("read %#x: %v (failure %d in a row)", p.ep, err, failures)
			if failures >= maxReadFailures {
				log.Printf("read %#x: %d failures in a row, ending the session", p.ep, failures)
				p.s.broken.Store(true)
				p.s.Stop()
				return
			}
			// A stalled or confused pipe: WinUsb_ResetPipe clears the halt and the data toggle.
			if err := p.s.dev.ClearHalt(p.ep); err != nil {
				p.s.lost(err)
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		failures = 0
		if n <= 0 {
			continue
		}
		data := append([]byte(nil), buf[:min(n, len(buf))]...)
		switch p.ep {
		case EPACLIn:
			data = p.s.hooks.OnACLIn(data)
		case EPEvents:
			p.s.trackEvent(data)
			data = p.s.hooks.OnEvent(data)
		}
		if data != nil {
			p.deliver(data)
		}
	}
}

// deliver and request send under p.mu: packets reach Windows in the order queued.
// A request gets at most the length it asked for; the rest of a longer packet
// stays first in the queue for the next request, as on a real bulk pipe.
func (p *inPipe) deliver(data []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.waiting) > 0 {
		r := p.waiting[0]
		p.waiting = p.waiting[1:]
		n := min(len(data), r.length)
		p.s.retSubmit(r.seq, 0, data[:n], n)
		data = data[n:]
		if len(data) == 0 {
			return
		}
	}
	p.data = append(p.data, data)
	p.bytes += len(data)
	drop := 0
	for len(p.data) > 1 && (len(p.data) > maxQueuedPackets || p.bytes > maxQueuedBytes) {
		p.bytes -= len(p.data[0])
		p.data[0] = nil
		p.data = p.data[1:]
		drop++
	}
	if drop > 0 {
		p.dropped.Printf("IN %#x: Windows is not reading, %d oldest packet(s) dropped (%d queued, %d bytes)",
			p.ep, drop, len(p.data), p.bytes)
	}
}

func (p *inPipe) request(seq uint32, length int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.data) > 0 {
		data := p.data[0]
		if len(data) > length {
			p.data[0] = data[length:]
			data = data[:length]
		} else {
			p.data[0] = nil
			p.data = p.data[1:]
		}
		p.bytes -= len(data)
		p.s.retSubmit(seq, 0, data, len(data))
		return
	}
	if len(p.waiting) >= maxWaiting {
		p.s.retSubmit(seq, errnoProto, nil, 0)
		return
	}
	p.waiting = append(p.waiting, inRequest{seq, length})
}

func (p *inPipe) unlink(seq uint32) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, w := range p.waiting {
		if w.seq == seq {
			p.waiting = append(p.waiting[:i], p.waiting[i+1:]...)
			return true
		}
	}
	return false
}

// rateLog logs at most once per period and counts what it held back.
type rateLog struct {
	every      time.Duration
	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func (r *rateLog) Printf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.last.IsZero() && time.Since(r.last) < r.every {
		r.suppressed++
		return
	}
	msg := fmt.Sprintf(format, args...)
	if r.suppressed > 0 {
		msg += fmt.Sprintf(" (%d similar not logged)", r.suppressed)
	}
	r.last, r.suppressed = time.Now(), 0
	log.Print(msg)
}
