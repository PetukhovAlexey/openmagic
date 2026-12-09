//go:build windows

package usbip

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PetukhovAlexey/openmagic/internal/winusb"
)

// fakeDev is an adapter with nothing to say: reads block until the pipe is aborted.
type fakeDev struct {
	mu       sync.Mutex
	writes   [][]byte
	timeouts map[uint8]uint32
	aborted  chan struct{}
	once     sync.Once
	readErr  error // every read fails with it
	resets   int
}

func newFakeDev() *fakeDev {
	return &fakeDev{timeouts: map[uint8]uint32{}, aborted: make(chan struct{})}
}

func (d *fakeDev) Control([8]byte, []byte) (int, error) { return 0, nil }
func (d *fakeDev) Read(uint8, []byte) (int, error) {
	if d.readErr != nil {
		return 0, d.readErr
	}
	<-d.aborted
	return 0, errors.New("aborted")
}
func (d *fakeDev) Write(_ uint8, data []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.writes = append(d.writes, data)
	return len(data), nil
}
func (d *fakeDev) SetTimeout(ep uint8, ms uint32) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.timeouts[ep] = ms
	return nil
}
func (d *fakeDev) Abort(uint8) error { d.once.Do(func() { close(d.aborted) }); return nil }
func (d *fakeDev) ClearHalt(uint8) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resets++
	return nil
}
func (d *fakeDev) SetAltSetting(uint8, uint8) error { return nil }

type fakeHooks struct{ panicOut bool }

func (h *fakeHooks) Attach(interface {
	InjectIn(ep uint8, data []byte)
	InjectOut(data []byte) bool
}) {
}
func (h *fakeHooks) Detach()                   {}
func (h *fakeHooks) OnCommand(p []byte) []byte { return p }
func (h *fakeHooks) OnEvent(p []byte) []byte   { return p }
func (h *fakeHooks) OnACLIn(p []byte) []byte   { return p }
func (h *fakeHooks) OnACLOut(p []byte) []byte {
	if h.panicOut {
		panic("hook failed")
	}
	return p
}

var btEPs = map[uint8]uint8{EPEvents: winusb.Interrupt, EPACLIn: winusb.Bulk, EPACLOut: winusb.Bulk}

func newTestSession(t *testing.T, hooks Hooks) (*Session, *fakeDev, net.Conn) {
	t.Helper()
	ours, theirs := net.Pipe()
	dev := newFakeDev()
	s := newSessionDev(ours, dev, btEPs, hooks)
	t.Cleanup(func() {
		s.Stop()
		dev.Abort(0)
		theirs.Close()
	})
	return s, dev, theirs
}

type ret struct {
	cmd, seq uint32
	status   int32
	data     []byte
}

// readRet reads one RET_SUBMIT / RET_UNLINK from the client side.
func readRet(t *testing.T, c net.Conn) ret {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	head := make([]byte, 48)
	if _, err := io.ReadFull(c, head); err != nil {
		t.Fatalf("no reply: %v", err)
	}
	r := ret{cmd: binary.BigEndian.Uint32(head), seq: binary.BigEndian.Uint32(head[4:]),
		status: int32(binary.BigEndian.Uint32(head[20:]))}
	n := int(binary.BigEndian.Uint32(head[24:]))
	if r.cmd == retSubmit && r.status == 0 && n > 0 && n <= maxBulkLength {
		// Data follows only for IN; the tests here know which.
		r.data = make([]byte, n)
	}
	return r
}

func readRetIn(t *testing.T, c net.Conn) ret {
	t.Helper()
	r := readRet(t, c)
	if r.data != nil {
		if _, err := io.ReadFull(c, r.data); err != nil {
			t.Fatalf("reply data: %v", err)
		}
	}
	return r
}

func submit(seq, dir uint32, ep uint8, length int32, data []byte) []byte {
	b := make([]byte, 48)
	binary.BigEndian.PutUint32(b[0:], cmdSubmit)
	binary.BigEndian.PutUint32(b[4:], seq)
	binary.BigEndian.PutUint32(b[12:], dir)
	binary.BigEndian.PutUint32(b[16:], uint32(ep))
	binary.BigEndian.PutUint32(b[24:], uint32(length))
	return append(b, data...)
}

func seqData(n int, from byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = from + byte(i)
	}
	return b
}

// A packet longer than the request comes out in pieces of the requested length.
func TestInPipeHonoursLength(t *testing.T) {
	s, _, c := newTestSession(t, &fakeHooks{})
	p := &inPipe{s: s, ep: EPACLIn, dropped: rateLog{every: time.Minute}}
	long := seqData(1000, 0)
	go func() {
		p.deliver(long)
		p.request(1, 512)
		p.request(2, 512)
		p.request(3, 100) // waits
		p.deliver(seqData(250, 7))
		p.request(4, 512)
	}()
	want := []struct {
		seq  uint32
		data []byte
	}{{1, long[:512]}, {2, long[512:]}, {3, seqData(250, 7)[:100]}, {4, seqData(250, 7)[100:]}}
	for _, w := range want {
		r := readRetIn(t, c)
		if r.seq != w.seq || r.status != 0 || !bytes.Equal(r.data, w.data) {
			t.Fatalf("seq %d: got seq %d status %d %d bytes, want %d bytes", w.seq, r.seq, r.status, len(r.data), len(w.data))
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.data) != 0 || p.bytes != 0 || len(p.waiting) != 0 {
		t.Fatalf("left over: %d packets, %d bytes, %d waiting", len(p.data), p.bytes, len(p.waiting))
	}
}

// Data Windows doesn't ask for is kept only up to a limit; the oldest goes first.
func TestInPipeQueueCap(t *testing.T) {
	s, _, _ := newTestSession(t, &fakeHooks{})
	p := &inPipe{s: s, ep: EPEvents, dropped: rateLog{every: time.Minute}}
	for i := range maxQueuedPackets + 88 {
		p.deliver([]byte{byte(i), byte(i >> 8)})
	}
	if len(p.data) != maxQueuedPackets || p.data[0][0] != 88 || p.bytes != 2*maxQueuedPackets {
		t.Fatalf("queue: %d packets, first %v, %d bytes", len(p.data), p.data[0], p.bytes)
	}
	p = &inPipe{s: s, ep: EPACLIn, dropped: rateLog{every: time.Minute}}
	for i := range 3 {
		p.deliver(bytes.Repeat([]byte{byte(i)}, 600<<10))
	}
	if len(p.data) != 1 || p.data[0][0] != 2 || p.bytes != 600<<10 {
		t.Fatalf("byte cap: %d packets, %d bytes", len(p.data), p.bytes)
	}
}

// Malformed lengths are refused per URB; an OUT one whose data can't be skipped
// ends the session. Nothing big is allocated.
func TestBadLengths(t *testing.T) {
	s, dev, c := newTestSession(t, &fakeHooks{})
	done := make(chan error, 1)
	go func() { done <- s.Run() }()

	c.Write(submit(1, dirIn, 2, -1, nil))
	if r := readRet(t, c); r.seq != 1 || r.status != errnoInval {
		t.Fatalf("negative length: %+v", r)
	}
	c.Write(submit(2, dirIn, 0, maxControlLength+1, nil))
	if r := readRet(t, c); r.seq != 2 || r.status != errnoInval {
		t.Fatalf("control too long: %+v", r)
	}
	c.Write(submit(3, dirIn, 2, maxBulkLength+1, nil))
	if r := readRet(t, c); r.seq != 3 || r.status != errnoInval {
		t.Fatalf("bulk too long: %+v", r)
	}
	// Still serving: a good OUT goes to the adapter.
	c.Write(submit(4, dirOut, 2, 4, []byte{1, 2, 3, 4}))
	if r := readRet(t, c); r.seq != 4 || r.status != 0 {
		t.Fatalf("good OUT: %+v", r)
	}
	c.Write(submit(5, dirOut, 2, 1<<30, nil))
	if r := readRet(t, c); r.seq != 5 || r.status != errnoInval {
		t.Fatalf("huge OUT: %+v", r)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "transfer length") {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session did not end after a huge OUT")
	}
	dev.mu.Lock()
	defer dev.mu.Unlock()
	if dev.timeouts[EPACLOut] != writeTimeoutMS {
		t.Fatalf("no write timeout on ACL out: %v", dev.timeouts)
	}
	if len(dev.writes) != 1 {
		t.Fatalf("writes: %d", len(dev.writes))
	}
}

// A panic while serving a URB ends the session, not the process.
func TestPanicEndsSession(t *testing.T) {
	s, _, c := newTestSession(t, &fakeHooks{panicOut: true})
	done := make(chan error, 1)
	go func() { done <- s.Run() }()
	c.Write(submit(1, dirOut, 2, 4, []byte{1, 2, 3, 4}))
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "panic") {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session did not end")
	}
}

// After Stop nothing blocks on the worker queues.
func TestNoWedgeAfterStop(t *testing.T) {
	s, _, _ := newTestSession(t, &fakeHooks{})
	s.Stop()
	finished := make(chan struct{})
	go func() {
		for i := range 600 {
			s.control(uint32(i), dirOut, [8]byte{0x01, 11}, nil, 0) // SET_INTERFACE
			s.endpoint(uint32(i), dirOut, 2, []byte{1}, 1)
		}
		if s.InjectOut([]byte{1}) {
			t.Error("InjectOut after Stop reported sent")
		}
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("queueing blocked after Stop")
	}
}

// InjectOut never blocks and says when it dropped a packet.
func TestInjectOutFull(t *testing.T) {
	ours, theirs := net.Pipe()
	defer theirs.Close()
	// No workers: the queue fills.
	s := &Session{conn: ours, dev: newFakeDev(), eps: btEPs, hooks: &fakeHooks{},
		out: make(chan func(), 2), done: make(chan struct{})}
	defer s.Stop()
	if !s.InjectOut([]byte{1}) || !s.InjectOut([]byte{2}) {
		t.Fatal("queue refused while not full")
	}
	if s.InjectOut([]byte{3}) {
		t.Fatal("full queue reported sent")
	}
}

func TestFindOwner(t *testing.T) {
	row := func(lip, rip net.IP, lport, rport int, pid uint32) []byte {
		b := make([]byte, tcpRowOwnerPIDSize)
		binary.LittleEndian.PutUint32(b, 5) // ESTABLISHED
		copy(b[4:], lip.To4())
		binary.BigEndian.PutUint16(b[8:], uint16(lport))
		copy(b[12:], rip.To4())
		binary.BigEndian.PutUint16(b[16:], uint16(rport))
		binary.LittleEndian.PutUint32(b[20:], pid)
		return b
	}
	lo := net.IPv4(127, 0, 0, 1)
	table := binary.LittleEndian.AppendUint32(nil, 2)
	table = append(table, row(lo, lo, 3240, 50000, 1234)...) // our end
	table = append(table, row(lo, lo, 50000, 3240, 4)...)    // the client's end
	pid, err := findOwner(table, &net.TCPAddr{IP: lo, Port: 50000}, &net.TCPAddr{IP: lo, Port: 3240})
	if err != nil || pid != 4 {
		t.Fatalf("owner: %d %v", pid, err)
	}
	if _, err := findOwner(table, &net.TCPAddr{IP: lo, Port: 50001}, &net.TCPAddr{IP: lo, Port: 3240}); err == nil {
		t.Fatal("found a connection that isn't there")
	}
	// A count larger than the buffer must not read past it.
	binary.LittleEndian.PutUint32(table, 1000)
	if pid, err := findOwner(table, &net.TCPAddr{IP: lo, Port: 50000}, &net.TCPAddr{IP: lo, Port: 3240}); err != nil || pid != 4 {
		t.Fatalf("truncated table: %d %v", pid, err)
	}
}

// The real table lookup finds this process as the owner of a loopback connection.
func TestClientPIDLoopback(t *testing.T) {
	ln, err := listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := net.Dial("tcp4", ln.Addr().String()); err == nil {
			time.Sleep(500 * time.Millisecond)
			c.Close()
		}
	}()
	ln.SetDeadline(time.Now().Add(2 * time.Second))
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	pid, err := clientPID(conn)
	if err != nil {
		t.Fatal(err)
	}
	if want := uint32(os.Getpid()); pid != want {
		t.Fatalf("owner %d, want %d", pid, want)
	}
	if _, ok := admit(conn); ok {
		t.Fatal("a user process was admitted")
	}
	// A second exclusive listener on the same port fails.
	if ln2, err := listen(ln.Addr().String()); err == nil {
		ln2.Close()
		t.Fatal("port bound twice")
	}
}

// An IN pipe that keeps failing is reset after each failure and ends the session
// after maxReadFailures, instead of retrying forever.
func TestInPipeFailing(t *testing.T) {
	ours, theirs := net.Pipe()
	defer theirs.Close()
	dev := newFakeDev()
	dev.readErr = errors.New("pipe broken")
	s := newSessionDev(ours, dev, btEPs, &fakeHooks{})
	defer s.Stop()
	s.mu.Lock()
	s.pipes[EPEvents] = newInPipe(s, EPEvents)
	s.mu.Unlock()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("session still up")
	}
	if !s.PipeFailed() || s.AdapterGone() {
		t.Fatalf("failed %v, gone %v", s.PipeFailed(), s.AdapterGone())
	}
	dev.mu.Lock()
	defer dev.mu.Unlock()
	if dev.resets != maxReadFailures-1 {
		t.Fatalf("pipe resets: %d", dev.resets)
	}
}

// usbip.exe is started only while the adapter is open, and not after Run ended.
func TestAttacherOnlyWhileOpen(t *testing.T) {
	var calls atomic.Int32
	old := runAttach
	runAttach = func(context.Context) ([]byte, error) {
		calls.Add(1)
		return nil, errors.New("no usbip here")
	}
	defer func() { runAttach = old }()
	srv := &Server{}
	srv.init()
	go srv.attacher()
	time.Sleep(2500 * time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Fatalf("attach ran %d times with the adapter closed", n)
	}
	srv.open.Store(true)
	time.Sleep(2500 * time.Millisecond)
	if calls.Load() == 0 {
		t.Fatal("attach never ran with the adapter open")
	}
	close(srv.ended)
	time.Sleep(100 * time.Millisecond) // a call under way finishes
	n := calls.Load()
	time.Sleep(2500 * time.Millisecond)
	if calls.Load() != n {
		t.Fatal("attach still running after Run ended")
	}
}

// Failed attaches back off from 2 s, doubling up to a minute.
func TestAttachDelay(t *testing.T) {
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
		32 * time.Second, time.Minute, time.Minute}
	for n, w := range want {
		if got := attachDelay(n); got != w {
			t.Errorf("after %d failures: %v, want %v", n, got, w)
		}
	}
	if got := attachDelay(1000); got != attachRetryMax {
		t.Errorf("after many failures: %v", got)
	}
	if got := backoff(maxPipeFailures-1, pipeRetry, pipeRetryMax); got != 16*time.Second {
		t.Errorf("pipe backoff: %v", got)
	}
}

// The adapter is given up only if no session did any work within notUpTimeout.
func TestBringUp(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b := bringUp{opened: t0}
	if b.expired(t0.Add(notUpTimeout-time.Second), 0) {
		t.Fatal("expired early")
	}
	if !b.expired(t0.Add(notUpTimeout), 0) {
		t.Fatal("not expired after the timeout")
	}
	b = bringUp{opened: t0}
	b.expired(t0.Add(time.Minute), 3)    // Windows used the adapter
	if b.expired(t0.Add(time.Hour), 0) { // a later session without URBs yet
		t.Fatal("expired after work was done")
	}
}

// Run returns only when the readers and workers are gone, also a reader that was
// inside a read when the session ended.
func TestSessionDrains(t *testing.T) {
	s, _, c := newTestSession(t, &fakeHooks{})
	done := make(chan error, 1)
	go func() { done <- s.Run() }()
	c.Write(submit(1, dirIn, 1, 64, nil)) // starts the reader of 0x81, blocked in Read
	time.Sleep(100 * time.Millisecond)
	c.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("session did not end")
	}
	if !s.Drained() {
		t.Fatal("goroutines left after Run")
	}
	finished := make(chan struct{})
	go func() { s.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("Wait blocks after a drained session")
	}
}
