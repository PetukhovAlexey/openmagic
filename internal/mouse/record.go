package mouse

// Recording: the traffic of the mice, as the filter received it, for replaying in tests
// (replay_test.go) and for bug reports. Only what the filter looks at is written, and
// it is safe to share: link keys are zeroed, every mouse gets a made-up address
// (00:11:22:33:44:5N), other Bluetooth devices are left out.
//
// One line per item, gzip-compressed:
//
//	<seconds> E <hex>    an HCI event from the adapter
//	<seconds> C <hex>    an HCI command from Windows
//	<seconds> I <hex>    ACL from the mouse
//	<seconds> O <hex>    ACL from Windows to the mouse
//	<seconds> T <handle> the filter sent the touch enable command itself
//	<seconds> S <handle> <json>  a mouse's settings, when it connects or they change

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
)

// maxRecord: a forgotten recording stops here.
const maxRecord = 64 << 20

type recorder struct {
	w     io.WriteCloser
	gz    *gzip.Writer
	n     int
	fakes map[[6]byte][6]byte // real address -> made-up one
	err   error
}

// Record starts writing the mice's traffic to w (closed by StopRecording).
func (f *Filter) Record(w io.WriteCloser) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopRecording()
	f.rec = &recorder{w: w, gz: gzip.NewWriter(w), fakes: map[[6]byte][6]byte{}}
	for _, l := range f.links {
		// Connected before the recording: replayed as a fresh connection whose HID
		// channels Windows opened.
		ev := append([]byte{0x03, 11, 0, byte(l.handle), byte(l.handle >> 8)}, l.addr[:]...)
		f.record('E', append(ev, 1, 0))
		f.recordSettings(l)
		id := byte(0xE0)
		for _, psm := range []uint16{psmControl, psmInterrupt} {
			host, ok1 := l.hostCID[psm]
			dev, ok2 := l.mouseCID[psm]
			if !ok1 || !ok2 {
				continue
			}
			id++
			f.record('O', acl(l.handle, cidSignaling, sigPacket(0x02, id, psm, host)))
			f.record('I', acl(l.handle, cidSignaling, sigPacket(0x03, id, dev, host, 0, 0)))
		}
	}
}

// sigPacket: an L2CAP signaling command with 16-bit fields.
func sigPacket(code, id byte, fields ...uint16) []byte {
	b := []byte{code, id, byte(2 * len(fields)), 0}
	for _, v := range fields {
		b = binary.LittleEndian.AppendUint16(b, v)
	}
	return b
}

// StopRecording finishes the file.
func (f *Filter) StopRecording() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopRecording()
}

func (f *Filter) stopRecording() error {
	r := f.rec
	if r == nil {
		return nil
	}
	f.rec = nil
	err := r.err
	if e := r.gz.Close(); err == nil {
		err = e
	}
	if e := r.w.Close(); err == nil {
		err = e
	}
	return err
}

// fake returns a mouse's made-up address.
func (r *recorder) fake(a [6]byte) [6]byte {
	if v, ok := r.fakes[a]; ok {
		return v
	}
	v := [6]byte{byte(0x50 + len(r.fakes)), 0x44, 0x33, 0x22, 0x11, 0x00}
	r.fakes[a] = v
	return v
}

// record writes one item; called with f.mu held, p is not changed.
func (f *Filter) record(kind byte, p []byte) {
	r := f.rec
	if r == nil || r.err != nil {
		return
	}
	var text string
	switch kind {
	case 'S', 'T':
		text = string(p)
	default:
		p = bytes.Clone(p)
		f.scrub(kind, p)
		text = fmt.Sprintf("%x", p)
	}
	n, err := fmt.Fprintf(r.gz, "%.4f %c %s\n", f.now(), kind, text)
	r.n += n
	if err == nil && r.n > maxRecord {
		err = fmt.Errorf("recording is larger than %d bytes", maxRecord)
	}
	r.err = err
}

// scrub replaces the mice's addresses and zeroes link keys in a copy of a packet.
func (f *Filter) scrub(kind byte, p []byte) {
	addrAt := func(i int) {
		if len(p) >= i+6 {
			var a [6]byte
			copy(a[:], p[i:i+6])
			if f.IsMouse != nil && f.IsMouse(a) {
				v := f.rec.fake(a)
				copy(p[i:], v[:])
			}
		}
	}
	zero := func(from, to int) {
		if len(p) >= to {
			clear(p[from:to])
		}
	}
	switch {
	case kind == 'E' && p[0] == 0x03: // Connection Complete
		addrAt(5)
	case kind == 'E' && (p[0] == 0x17 || p[0] == 0x18): // Link Key Request / Notification
		addrAt(2)
		zero(8, 24)
	case kind == 'E' && p[0] == 0x36: // Simple Pairing Complete
		addrAt(3)
	case kind == 'C' && len(p) >= 2 && p[1] == 0x04 && (p[0] == 0x0B || p[0] == 0x0C): // Link Key Request (Negative) Reply
		addrAt(3)
		zero(9, 25)
	}
}

// recordEvent: an HCI event the filter cares about, of a mouse. Called with f.mu held.
func (f *Filter) recordEvent(p []byte) {
	if f.rec == nil {
		return
	}
	isMouse := func(i int) bool {
		if len(p) < i+6 || f.IsMouse == nil {
			return false
		}
		var a [6]byte
		copy(a[:], p[i:i+6])
		return f.IsMouse(a)
	}
	ourHandle := func() bool {
		if len(p) < 5 {
			return false
		}
		_, ok := f.links[binary.LittleEndian.Uint16(p[3:])&0xFFF]
		return ok
	}
	switch p[0] {
	case 0x03:
		if isMouse(5) {
			f.record('E', p)
		}
	case 0x05, 0x06:
		if ourHandle() {
			f.record('E', p)
		}
	case 0x13:
		f.record('E', p) // handles and counts only
	case 0x17, 0x18:
		if isMouse(2) {
			f.record('E', p)
		}
	case 0x36:
		if isMouse(3) {
			f.record('E', p)
		}
	}
}

// recordCommand: HCI_Reset, and Windows' link key answers for a mouse.
func (f *Filter) recordCommand(p []byte) {
	if f.rec == nil || len(p) < 2 {
		return
	}
	if p[0] == 0x03 && p[1] == 0x0C {
		f.record('C', p)
		return
	}
	if len(p) >= 9 && p[1] == 0x04 && (p[0] == 0x0B || p[0] == 0x0C) && f.IsMouse != nil {
		var a [6]byte
		copy(a[:], p[3:9])
		if f.IsMouse(a) {
			f.record('C', p)
		}
	}
}

// recordSettings writes a mouse's settings (its address is not in them).
func (f *Filter) recordSettings(l *link) {
	if f.rec == nil {
		return
	}
	s := l.settings
	s.Name = ""
	b, _ := json.Marshal(s)
	f.record('S', fmt.Appendf(nil, "%#x %s", l.handle, b))
}
