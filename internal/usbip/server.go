//go:build windows

package usbip

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/PetukhovAlexey/openmagic/internal/config"
	"github.com/PetukhovAlexey/openmagic/internal/winusb"
	"golang.org/x/sys/windows"
)

const (
	version      = 0x0111
	opReqDevlist = 0x8005
	opRepDevlist = 0x0005
	opReqImport  = 0x8003
	opRepImport  = 0x0003

	// BusID under which the adapter is exported.
	BusID = "1-1"

	// usbip.exe attach is retried after attachRetry, doubling up to attachRetryMax.
	attachRetry    = 2 * time.Second
	attachRetryMax = time.Minute
	staleSession   = 10 * time.Second
	// The usbip controller is restarted at most this often: each restart runs
	// PowerShell and pnputil, and one that didn't help won't help 15 s later.
	controllerRestartEvery = 5 * time.Minute
	// If no session has done any work (URBs) this long after the adapter was opened,
	// Windows can't use it through the proxy (attach keeps failing, a broken driver,
	// code 43): Run gives up (ErrNotUp) so that the adapter can go back to Windows.
	notUpTimeout = 3 * time.Minute
	// Reopening after an IN pipe kept failing waits pipeRetry, doubling up to
	// pipeRetryMax; after maxPipeFailures such reopenings in a row Run gives up
	// (ErrPipeFailing). An opening that served this long resets the count.
	pipeRetry       = 2 * time.Second
	pipeRetryMax    = time.Minute
	maxPipeFailures = 5
	pipeHealthy     = 10 * time.Minute
	// usbip.exe attach answers in a moment; a hung one is killed after this.
	attachTimeout = 30 * time.Second
	// How often Run asks GivenBack while the adapter can't be served.
	givenBackCheck = 30 * time.Second

	// A client gets this long for OP_REQ_*: the accept loop waits for it, and
	// usbip-win2 answers at once.
	handshakeTimeout = 2 * time.Second
	// How long the end of a session is waited for (it closes the mouse links).
	sessionEndWait = 10 * time.Second
	// After a restart the port may stay unavailable for an exclusive bind while the
	// previous run's connections are in TIME_WAIT. Other bind errors are retried
	// after listenBackoff, doubling up to listenBackoffMax, within the same time.
	listenRetry      = 4 * time.Minute
	listenBackoff    = 2 * time.Second
	listenBackoffMax = time.Minute
)

// backoff is the wait before attempt n+1 after n failures in a row (n >= 1): first,
// doubling up to most.
func backoff(n int, first, most time.Duration) time.Duration {
	d := first
	for i := 1; i < n && d < most; i++ {
		d *= 2
	}
	return min(d, most)
}

// USBIPExe is usbip-win2's command line tool.
func USBIPExe() string {
	pf := os.Getenv("ProgramFiles")
	if pf == "" {
		pf = `C:\Program Files`
	}
	return filepath.Join(pf, "USBip", "usbip.exe")
}

// Server exports the adapter to Windows and keeps it attached.
type Server struct {
	Instance string // adapter device instance ID
	Port     int
	Hooks    Hooks
	// OnSession is called (in its own goroutine) when Windows has attached the adapter.
	OnSession func()
	// OnAdapter is called with true when the adapter has been opened and with false
	// when it is lost or can't be opened.
	OnAdapter func(open bool)
	// OnListening is called once the port is bound, before the adapter is opened.
	OnListening func()
	// GivenBack is asked, at most every givenBackCheck and only while the adapter can't
	// be served, whether the adapter is on another driver now (the user or Windows
	// rebound it). true ends Run with ErrGivenBack.
	GivenBack func() bool

	busy     atomic.Bool
	stopping atomic.Bool
	open     atomic.Bool // the adapter is open and the port listens: attaching makes sense
	live     atomic.Pointer[liveSession]

	initOnce  sync.Once
	closeOnce sync.Once
	quit      chan struct{} // closed by Close
	ended     chan struct{} // closed when Run returns
	started   atomic.Bool
	ln        atomic.Pointer[net.TCPListener]
}

var (
	// ErrClosed: Run ended because Close was called.
	ErrClosed = errors.New("usbip: server closed")
	// ErrGivenBack: Run ended because the adapter is on another driver now.
	ErrGivenBack = errors.New("usbip: the adapter is on another driver")
	// ErrNotUp: Run gave up because Windows never used the adapter (notUpTimeout).
	ErrNotUp = errors.New("usbip: Windows did not use the adapter")
	// ErrPipeFailing: Run gave up because the adapter's IN pipes kept failing.
	ErrPipeFailing = errors.New("usbip: the adapter's pipes keep failing")
	// ErrPortBusy: Run ended because another program holds the port.
	ErrPortBusy = errors.New("usbip: the port is held by another program")

	// errPipeFailed: serve ended because an IN pipe kept failing.
	errPipeFailed = errors.New("an IN pipe kept failing: reopening the adapter")
	// errUndrained: a session's goroutines did not leave the device in time.
	errUndrained = errors.New("a session did not end cleanly: reopening the adapter")
)

func (srv *Server) init() {
	srv.initOnce.Do(func() {
		srv.quit, srv.ended = make(chan struct{}), make(chan struct{})
	})
}

func (srv *Server) closed() bool { return isClosed(srv.quit) }

// Close stops serving for good: the session ends as on Shutdown, the port is closed
// and the adapter's WinUSB handle is released (Run returns ErrClosed). It waits for
// that, within limits, so the adapter can be handed to another driver afterwards.
func (srv *Server) Close() {
	srv.init()
	srv.Shutdown()
	srv.closeOnce.Do(func() { close(srv.quit) })
	if ln := srv.ln.Load(); ln != nil {
		ln.Close()
	}
	if srv.started.Load() {
		select {
		case <-srv.ended:
		case <-time.After(sessionEndWait + 5*time.Second):
			log.Printf("usbip server did not stop in time")
		}
	}
}

type liveSession struct {
	s        *Session
	finished chan struct{}
}

// Shutdown ends the current session the way a disconnect would: the mouse's
// Bluetooth links are closed over the air before the process goes. Killing the
// process instead leaves the links to a timeout, and the mouse then refuses to
// reconnect on Windows' own driver.
func (srv *Server) Shutdown() {
	srv.stopping.Store(true)
	if l := srv.live.Load(); l != nil {
		l.s.Stop()
		waitFinished(l.finished, sessionEndWait)
	}
}

// waitFinished waits for a session to end, but not forever.
func waitFinished(finished chan struct{}, d time.Duration) bool {
	select {
	case <-finished:
		return true
	case <-time.After(d):
		log.Printf("session did not end in %v", d)
		return false
	}
}

// Run serves until Close: reopens the adapter when it disappears. It also ends when
// the adapter is on another driver now (ErrGivenBack, see GivenBack), when Windows
// can't use it through the proxy (ErrNotUp, ErrPipeFailing) and when the port stays
// held by another program (ErrPortBusy).
func (srv *Server) Run() error {
	srv.init()
	srv.started.Store(true)
	defer close(srv.ended)
	ln, err := srv.listen()
	if err != nil {
		return err
	}
	defer ln.Close()
	srv.ln.Store(ln)
	if srv.closed() { // Close came before the listener was stored
		return ErrClosed
	}
	log.Printf("listening on %s, adapter %s", ln.Addr(), srv.Instance)
	if srv.OnListening != nil {
		srv.OnListening()
	}
	go srv.attacher()
	// An unplugged adapter is looked for every second (cheap: a device lookup). The same
	// error is logged once, then once a minute, so the log doesn't fill up.
	var lastErr string
	var lastLog time.Time
	lastCheck := time.Now() // the service checked the driver just before starting
	pipeFailures := 0       // openings in a row that ended with a failing IN pipe
	for {
		start := time.Now()
		opened, err := srv.serve(ln, pipeFailures > 0)
		if srv.OnAdapter != nil {
			srv.OnAdapter(false)
		}
		srv.busy.Store(false)
		if srv.closed() {
			return ErrClosed
		}
		if errors.Is(err, ErrNotUp) {
			log.Printf("no session did any work within %v of opening the adapter: Windows can't use it through openmagic", notUpTimeout)
			return err
		}
		wait := time.Second
		switch {
		case errors.Is(err, errPipeFailed):
			if time.Since(start) >= pipeHealthy {
				pipeFailures = 0
			}
			if pipeFailures++; pipeFailures >= maxPipeFailures {
				log.Printf("an IN pipe kept failing in %d openings of the adapter in a row: giving up", pipeFailures)
				return ErrPipeFailing
			}
			// Each reopening restores and patches the descriptors and restarts the
			// mice's HID devices: not every second.
			wait = backoff(pipeFailures, pipeRetry, pipeRetryMax)
			log.Printf("%v (%d in a row): next try in %v", err, pipeFailures, wait)
		case opened:
			pipeFailures = 0
		}
		if err != nil {
			if !errors.Is(err, errPipeFailed) && (err.Error() != lastErr || time.Since(lastLog) > time.Minute) {
				log.Printf("adapter unavailable: %v; looking for it every second", err)
				lastErr, lastLog = err.Error(), time.Now()
			}
			// A device lookup every second is cheap; listing the adapters is not, so the
			// driver is checked only every givenBackCheck.
			if srv.GivenBack != nil && time.Since(lastCheck) >= givenBackCheck {
				lastCheck = time.Now()
				if srv.GivenBack() {
					log.Printf("adapter %s is on another driver now: no longer serving it", srv.Instance)
					return ErrGivenBack
				}
			}
		} else {
			lastErr = ""
		}
		select {
		case <-srv.quit:
			return ErrClosed
		case <-time.After(wait):
		}
	}
}

// listen binds the port, retrying while it is busy (TIME_WAIT after a restart) or
// failing for another reason, for up to listenRetry.
func (srv *Server) listen() (*net.TCPListener, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", srv.Port)
	ln, err := listen(addr)
	start := time.Now()
	for failures := 1; err != nil && time.Since(start) < listenRetry; failures++ {
		wait := 2 * time.Second
		if !errors.Is(err, windows.WSAEADDRINUSE) {
			wait = backoff(failures, listenBackoff, listenBackoffMax)
		}
		if failures == 1 {
			log.Printf("port %d: %v; retrying for up to %v", srv.Port, err, listenRetry)
		}
		select {
		case <-srv.quit:
			return nil, ErrClosed
		case <-time.After(wait):
		}
		ln, err = listen(addr)
	}
	if err == nil {
		return ln, nil
	}
	if errors.Is(err, windows.WSAEADDRINUSE) {
		owner := ""
		if pid, ok := listenerPID(srv.Port); ok {
			owner = fmt.Sprintf(" by PID %d", pid)
		}
		log.Printf("port %d has been held%s for %v: most likely another USB/IP server (such as usbipd-win) "+
			"runs on this computer; openmagic can't hand the adapter to Windows until it is stopped", srv.Port, owner, listenRetry)
		return nil, fmt.Errorf("%w: port %d%s: %v", ErrPortBusy, srv.Port, owner, err)
	}
	return nil, fmt.Errorf("port %d: %w", srv.Port, err)
}

// bringUp tracks whether Windows used the adapter since it was opened (see notUpTimeout).
type bringUp struct {
	opened time.Time
	worked bool
}

// expired: no session has done any work and the time is up. urbs: the current
// session's URB count (0 without one).
func (b *bringUp) expired(now time.Time, urbs int64) bool {
	if urbs > 0 {
		b.worked = true
	}
	return !b.worked && now.Sub(b.opened) >= notUpTimeout
}

// serve opens the adapter and serves sessions until it is lost. opened: the adapter
// was opened. resetPipes: the last opening ended with a failing pipe, reset them all.
func (srv *Server) serve(ln *net.TCPListener, resetPipes bool) (opened bool, _ error) {
	dev, err := winusb.Open(srv.Instance)
	if err != nil {
		return false, err
	}
	srv.open.Store(true)
	log.Printf("adapter open: %04x:%04x, endpoints %v", dev.Desc.IDVendor, dev.Desc.IDProduct, dev.EPType)
	if resetPipes {
		// WinUSB can't reset the device itself; resetting every pipe is the closest.
		if err := dev.ResetPipes(); err != nil {
			log.Printf("resetting the adapter's pipes: %v", err)
		}
	}
	if srv.OnAdapter != nil {
		srv.OnAdapter(true)
	}
	var current *Session
	finished := make(chan struct{})
	defer func() {
		if current != nil {
			current.Stop()
			waitFinished(finished, sessionEndWait)
		}
		srv.open.Store(false) // before dev.Close: nothing is attached to a closed device
		if current != nil && (!isClosed(finished) || !current.Drained()) {
			// A goroutine may still be inside a WinUSB call: freeing the handle under
			// it is a use after free. It is closed once they are all gone.
			log.Printf("session goroutines still use the adapter: its handle is closed when they end")
			go func(s *Session, done chan struct{}) {
				defer recoverLog("adapter close")
				<-done
				s.Wait()
				dev.Close()
				log.Printf("adapter handle closed")
			}(current, finished)
			return
		}
		dev.Close()
	}()
	up := bringUp{opened: time.Now()}
	for {
		ln.SetDeadline(time.Now().Add(time.Second))
		conn, err := ln.Accept()
		closeConn := func() {
			if conn != nil {
				conn.Close()
			}
		}
		if current != nil && current.AdapterGone() {
			closeConn()
			return true, winusb.ErrGone
		}
		if current != nil && current.PipeFailed() {
			closeConn()
			return true, errPipeFailed
		}
		if current != nil && isClosed(finished) && !current.Drained() {
			closeConn() // a new session would find the old one's reads still pending
			return true, errUndrained
		}
		var urbs int64
		if current != nil {
			urbs = current.URBs.Load()
		}
		if up.expired(time.Now(), urbs) {
			closeConn()
			return true, ErrNotUp
		}
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return true, err
		}
		pid, ok := admit(conn)
		if !ok {
			conn.Close()
			continue
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			tc.SetNoDelay(true)
		}
		// While a session is alive a second import is refused, as Linux usbip does:
		// otherwise several attach attempts in the usbip-win2 driver would keep
		// taking the adapter from each other. A dead session ends by itself.
		active := current != nil && !isClosed(finished)
		conn.SetDeadline(time.Now().Add(handshakeTimeout))
		imported, err := handshake(conn, dev, active)
		conn.SetDeadline(time.Time{})
		if err != nil || !imported {
			conn.Close()
			continue
		}
		if current != nil && (!waitFinished(finished, sessionEndWait) || !current.Drained()) {
			conn.Close()
			continue // the checks above reopen the adapter
		}
		log.Printf("Windows attached the adapter (%s, PID %d)", conn.RemoteAddr(), pid)
		if srv.stopping.Load() {
			conn.Close()
			continue
		}
		s := newSession(conn, dev, srv.Hooks)
		current, finished = s, make(chan struct{})
		srv.live.Store(&liveSession{s, finished})
		srv.busy.Store(true)
		go func(s *Session, done chan struct{}) {
			defer close(done)
			defer srv.busy.Store(false)
			defer func() {
				if r := recover(); r != nil {
					log.Printf("usbip: panic ending the session: %v\n%s", r, debug.Stack())
					s.Stop()
				}
			}()
			err := s.Run()
			log.Printf("session ended: %v", err)
		}(s, finished)
		go srv.watch(s, finished)
		if srv.OnSession != nil {
			go srv.OnSession()
		}
	}
}

func isClosed(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// watch restarts the usbip-win2 virtual controller when Windows attached the
// adapter but never talks to it. That happens after the proxy was cut off mid-work
// (an aborted shutdown, a crash): the controller remembers a failed device (code 43)
// and stops polling it; re-attaching does not help, restarting the controller does.
func (srv *Server) watch(s *Session, done chan struct{}) {
	defer recoverLog("session watch")
	select {
	case <-done:
		return
	case <-time.After(staleSession):
	}
	if s.URBs.Load() > 0 {
		return
	}
	now := time.Now().UnixNano()
	last := lastControllerRestart.Load()
	if last != 0 && time.Duration(now-last) < controllerRestartEvery || !lastControllerRestart.CompareAndSwap(last, now) {
		restartSkipped.Printf("Windows has not polled the adapter for %v; the usbip controller was restarted less than %v ago, not again",
			staleSession, controllerRestartEvery)
		return
	}
	log.Printf("Windows has not polled the adapter for %v — restarting the usbip controller", staleSession)
	if err := RestartController(); err != nil {
		log.Printf("usbip controller restart: %v", err)
	}
}

var (
	// When watch last restarted the controller (UnixNano; 0: never).
	lastControllerRestart atomic.Int64
	restartSkipped        = rateLog{every: 10 * time.Minute}
)

// RestartController restarts the usbip-win2 emulated host controller.
func RestartController() error {
	// Full paths: this runs as SYSTEM, a program found through PATH could be anyone's.
	out, err := hidden(exec.Command(config.System32(`WindowsPowerShell\v1.0\powershell.exe`), "-NoProfile", "-Command",
		"Get-PnpDevice -PresentOnly | Where-Object FriendlyName -like 'USBip*Host Controller' | "+
			"ForEach-Object { & '"+config.System32("pnputil.exe")+"' /restart-device $_.InstanceId }")).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// recoverLog, deferred at the top of a goroutine, logs a panic instead of letting
// it end the process.
func recoverLog(where string) {
	if r := recover(); r != nil {
		log.Printf("usbip: panic in %s: %v\n%s", where, r, debug.Stack())
	}
}

func hidden(c *exec.Cmd) *exec.Cmd {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	return c
}

// runAttach runs `usbip attach` once (replaced in tests).
var runAttach = func(ctx context.Context) ([]byte, error) {
	c := hidden(exec.CommandContext(ctx, USBIPExe(), "attach", "-r", "127.0.0.1", "-b", BusID, "--once"))
	c.WaitDelay = 5 * time.Second // a killed usbip.exe must not keep us waiting on its output
	return c.CombinedOutput()
}

// pause waits d; false once Run has ended.
func (srv *Server) pause(d time.Duration) bool {
	select {
	case <-srv.ended:
		return false
	case <-time.After(d):
		return true
	}
}

// attachDelay is the attacher's wait after failures failed attaches in a row: a
// second at first, then attachRetry doubling up to attachRetryMax.
func attachDelay(failures int) time.Duration {
	if failures == 0 {
		return time.Second
	}
	return backoff(failures, attachRetry, attachRetryMax)
}

// attacher keeps the adapter attached in Windows (usbip attach) whenever no session is
// up — but only while the adapter is open: with the adapter unplugged or on another
// driver there is nothing to import, and usbip.exe would be started every two seconds.
// Failed attaches back off (attachDelay): a usbip.exe that keeps failing isn't
// started every two seconds forever either.
func (srv *Server) attacher() {
	defer recoverLog("usbip attacher")
	failures := 0
	for {
		if !srv.pause(attachDelay(failures)) {
			return
		}
		if srv.busy.Load() || srv.stopping.Load() || !srv.open.Load() {
			failures = 0
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), attachTimeout)
		out, err := runAttach(ctx)
		cancel()
		if err == nil {
			failures = 0
			if !srv.pause(10 * time.Second) { // the session starts in a moment
				return
			}
			continue
		}
		failures++
		if failures == 1 || failures == 10 || failures%60 == 0 {
			log.Printf("usbip attach: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}
}

// handshake answers OP_REQ_DEVLIST / OP_REQ_IMPORT. true: URBs follow.
func handshake(conn net.Conn, dev *winusb.Device, busy bool) (bool, error) {
	head := make([]byte, 8)
	if _, err := io.ReadFull(conn, head); err != nil {
		return false, err
	}
	switch binary.BigEndian.Uint16(head[2:]) {
	case opReqDevlist:
		b := make([]byte, 12)
		binary.BigEndian.PutUint16(b[0:], version)
		binary.BigEndian.PutUint16(b[2:], opRepDevlist)
		binary.BigEndian.PutUint32(b[8:], 1)
		b = append(b, deviceRecord(dev)...)
		for _, it := range dev.Ifaces {
			b = append(b, it.Class, it.SubClass, it.Protocol, 0)
		}
		_, err := conn.Write(b)
		return false, err
	case opReqImport:
		busid := make([]byte, 32)
		if _, err := io.ReadFull(conn, busid); err != nil {
			return false, err
		}
		b := make([]byte, 8)
		binary.BigEndian.PutUint16(b[0:], version)
		binary.BigEndian.PutUint16(b[2:], opRepImport)
		if strings.TrimRight(string(busid), "\x00") != BusID || busy {
			binary.BigEndian.PutUint32(b[4:], 1)
			_, err := conn.Write(b)
			return false, err
		}
		_, err := conn.Write(append(b, deviceRecord(dev)...))
		return err == nil, err
	}
	return false, errors.New("usbip: unknown request")
}

// USB/IP speeds: low 1, full 2, high 3, (wireless 4), super 5.
func deviceRecord(dev *winusb.Device) []byte {
	b := make([]byte, 256+32+24)
	copy(b, "/sys/devices/openmagic/"+BusID)
	copy(b[256:], BusID)
	r := b[288:]
	binary.BigEndian.PutUint32(r[0:], 1) // busnum
	binary.BigEndian.PutUint32(r[4:], 1) // devnum
	binary.BigEndian.PutUint32(r[8:], uint32(dev.Speed))
	binary.BigEndian.PutUint16(r[12:], dev.Desc.IDVendor)
	binary.BigEndian.PutUint16(r[14:], dev.Desc.IDProduct)
	binary.BigEndian.PutUint16(r[16:], dev.Desc.BcdDevice)
	r[18], r[19], r[20] = dev.Desc.Class, dev.Desc.SubClass, dev.Desc.Protocol
	r[21], r[22], r[23] = dev.ConfigValue(), dev.Desc.NumConfigs, uint8(len(dev.Ifaces))
	return b
}
