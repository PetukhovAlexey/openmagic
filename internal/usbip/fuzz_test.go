//go:build windows

package usbip

import (
	"encoding/binary"
	"io"
	"log"
	"net"
	"testing"
	"time"

	"github.com/PetukhovAlexey/openmagic/internal/winusb"
)

// urb builds a CMD_SUBMIT header (and its OUT data).
func urb(seq, dir uint32, ep uint8, length int, setup []byte, out []byte) []byte {
	h := make([]byte, 48)
	binary.BigEndian.PutUint32(h[0:], cmdSubmit)
	binary.BigEndian.PutUint32(h[4:], seq)
	binary.BigEndian.PutUint32(h[12:], dir)
	binary.BigEndian.PutUint32(h[16:], uint32(ep))
	binary.BigEndian.PutUint32(h[24:], uint32(length))
	binary.BigEndian.PutUint32(h[32:], 0xFFFFFFFF)
	copy(h[40:], setup)
	return append(h, out...)
}

// FuzzSession: the USB/IP stream on 127.0.0.1:3240 comes from Windows' usbip driver,
// or from any local program that connects first. Whatever it sends, the session must
// not panic or hang: it answers or ends, and ends once the client hangs up.
func FuzzSession(f *testing.F) {
	getDesc := []byte{0x80, 6, 0, 1, 0, 0, 18, 0}
	reset := []byte{0x00, 9, 1, 0, 0, 0, 0, 0}
	var seed []byte
	seed = append(seed, urb(1, dirIn, 0, 18, getDesc, nil)...)
	seed = append(seed, urb(2, dirOut, 0, 0, reset, nil)...)
	seed = append(seed, urb(3, dirIn, EPEvents, 64, nil, nil)...)
	seed = append(seed, urb(4, dirOut, EPACLOut, 12, nil, []byte{0x0b, 0x20, 8, 0, 4, 0, 0x41, 0, 0x52, 0xF1, 2, 1})...)
	seed = append(seed, urb(5, dirOut, 0, 3, []byte{0x20, 0, 0, 0, 0, 0, 3, 0}, []byte{0x03, 0x0C, 0})...)
	unlink := make([]byte, 48)
	binary.BigEndian.PutUint32(unlink[0:], cmdUnlink)
	binary.BigEndian.PutUint32(unlink[4:], 6)
	binary.BigEndian.PutUint32(unlink[20:], 3)
	seed = append(seed, unlink...)
	f.Add(seed)
	f.Add(urb(1, dirOut, EPACLOut, 1<<30, nil, nil))
	iso := urb(1, dirIn, EPACLIn, 16, nil, nil)
	binary.BigEndian.PutUint32(iso[32:], 3)
	f.Add(iso)
	log.SetOutput(io.Discard)
	f.Fuzz(func(t *testing.T, data []byte) {
		ours, theirs := net.Pipe()
		dev := newFakeDev()
		s := newSessionDev(ours, dev, btEPs, &fakeHooks{})
		done := make(chan error, 1)
		go func() { done <- s.Run() }()
		go io.Copy(io.Discard, theirs) // replies
		go func() {
			theirs.SetWriteDeadline(time.Now().Add(2 * time.Second))
			theirs.Write(data)
			theirs.Close()
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("session still running after the client hung up")
		}
		s.Stop()
		dev.Abort(0)
	})
}

// FuzzHandshake: the OP_REQ_DEVLIST / OP_REQ_IMPORT exchange before a session.
func FuzzHandshake(f *testing.F) {
	imp := []byte{1, 0x11, 0x80, 0x03, 0, 0, 0, 0}
	f.Add(append(imp, append([]byte(BusID), make([]byte, 32-len(BusID))...)...))
	f.Add([]byte{1, 0x11, 0x80, 0x05, 0, 0, 0, 0})
	dev := &winusb.Device{}
	f.Fuzz(func(t *testing.T, data []byte) {
		ours, theirs := net.Pipe()
		go io.Copy(io.Discard, theirs)
		go func() {
			theirs.Write(data)
			theirs.Close()
		}()
		done := make(chan struct{})
		go func() {
			handshake(ours, dev, false)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("handshake hangs")
		}
		ours.Close()
	})
}
