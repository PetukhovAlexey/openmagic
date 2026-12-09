//go:build windows

package main

import (
	"errors"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PetukhovAlexey/openmagic/internal/config"
	"github.com/PetukhovAlexey/openmagic/internal/monitor"
	"github.com/PetukhovAlexey/openmagic/internal/mouse"
	"github.com/PetukhovAlexey/openmagic/internal/sdp"
	"github.com/PetukhovAlexey/openmagic/internal/setup"
	"github.com/PetukhovAlexey/openmagic/internal/usbip"
)

// How often an unknown device may have the paired mice re-read (a registry walk).
const miceRefreshEvery = 5 * time.Second

// mice keeps the set of paired Magic Mice, re-read when an unknown device connects.
type mice struct {
	mu       sync.Mutex
	list     []sdp.Mouse
	lastRead time.Time   // when the list was last read (or a read started)
	reading  atomic.Bool // a background read is under way

	// patch serializes descriptor patching and restoring: a patch for a mouse that
	// just connected must never land after restoreAll. owned: the adapter is ours
	// now, so our descriptor belongs in the SDP cache.
	patch sync.Mutex
	owned bool
}

// proxyMice is the proxy's set: the server's callbacks and stopProxy share its lock.
var proxyMice mice

func (m *mice) refresh() {
	m.mu.Lock()
	m.lastRead = time.Now()
	m.mu.Unlock()
	list, err := sdp.Mice()
	if err != nil {
		log.Printf("listing paired mice: %v", err)
		return
	}
	m.mu.Lock()
	m.list = list
	m.mu.Unlock()
}

func (m *mice) find(addr [6]byte) []sdp.Mouse {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []sdp.Mouse
	for _, x := range m.list {
		if x.Addr == addr {
			out = append(out, x)
		}
	}
	return out
}

// snapshot copies the list under the lock: refresh may replace it from the HCI
// event path at any time.
func (m *mice) snapshot() []sdp.Mouse {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]sdp.Mouse(nil), m.list...)
}

// isMouse answers from the list: the filter calls it with its lock held, on every
// connection and link key event of any device, and walking the registry there would
// hold up the mouse's reports while a keyboard or headset reconnects. An unknown
// address has the list re-read in the background, at most every miceRefreshEvery:
// a mouse paired just now is recognised at its next event or connection.
func (m *mice) isMouse(addr [6]byte) bool {
	if len(m.find(addr)) > 0 {
		return true
	}
	m.refreshSoon()
	return false
}

// refreshSoon re-reads the list in the background unless it was read moments ago.
func (m *mice) refreshSoon() {
	m.mu.Lock()
	stale := time.Since(m.lastRead) >= miceRefreshEvery
	m.mu.Unlock()
	if stale && m.reading.CompareAndSwap(false, true) {
		go func() {
			defer m.reading.Store(false)
			m.refresh()
		}()
	}
}

// ensureDescriptor: Windows rewrites the SDP cache when a mouse is paired again;
// put our descriptor back and restart the mouse's HID device so Windows re-reads it.
// Nothing is patched while the adapter is not ours.
func (m *mice) ensureDescriptor(addr [6]byte) {
	m.patch.Lock()
	defer m.patch.Unlock()
	if m.owned {
		m.ensureLocked(addr)
	}
}

func (m *mice) ensureLocked(addr [6]byte) {
	for i, x := range m.find(addr) {
		if i == 0 {
			changed, err := sdp.Ensure(x)
			if err != nil {
				log.Printf("descriptor %s: %v", x.Key(), err)
				return
			}
			if !changed {
				return
			}
			log.Printf("descriptor %s patched", x.Key())
		}
		if err := sdp.RestartDevice(x.Instance); err == nil {
			log.Printf("HID device of %s restarted", x.Key())
		}
	}
}

// ensureAll: the adapter is ours now; every mouse gets our descriptor.
func (m *mice) ensureAll() {
	m.patch.Lock()
	defer m.patch.Unlock()
	m.owned = true
	m.refresh()
	seen := map[[6]byte]bool{}
	for _, x := range m.snapshot() {
		if !seen[x.Addr] {
			seen[x.Addr] = true
			m.ensureLocked(x.Addr)
		}
	}
}

// restoreAll puts Apple's descriptor back: the SDP cache is shared by all adapters,
// so through any other adapter our descriptor would break the mouse. Until the next
// ensureAll nothing is patched again.
func (m *mice) restoreAll() {
	m.patch.Lock()
	defer m.patch.Unlock()
	m.owned = false
	m.refresh()
	for _, x := range m.snapshot() {
		restored, err := sdp.Restore(x)
		if err != nil {
			log.Printf("descriptor %s: %v", x.Key(), err)
			continue
		}
		if restored {
			log.Printf("Apple's descriptor restored for %s", x.Key())
			sdp.RestartDevice(x.Instance)
		}
	}
}

// running is the proxy's server, for a clean stop.
var running atomic.Pointer[usbip.Server]

// stopProxy closes the mouse's links and the adapter before the process exits.
func stopProxy() {
	stopRecording()
	if srv := running.Load(); srv != nil {
		srv.Close() // returns once the WinUSB handle is closed (or after a timeout)
	}
	// A stopped service doesn't drive the adapter: the mice must not keep our
	// descriptor (through any other adapter it would break them). It is put back on start.
	proxyMice.restoreAll()
	clearStatus()
}

// served is what status.json says: the mice served now and the problem, if any.
var served struct {
	sync.Mutex
	mice    []string
	problem string
}

// saveStatus applies change and writes status.json.
func saveStatus(change func()) {
	served.Lock()
	defer served.Unlock()
	change()
	mice := served.mice
	if mice == nil {
		mice = []string{}
	}
	if err := config.SaveStatus(config.Status{Mice: mice, PID: os.Getpid(), Problem: served.problem}); err != nil {
		log.Printf("status: %v", err)
	}
}

// setProblem tells the tray why the adapter can't be served (a config.Problem*
// code), or that nothing is wrong any more ("").
func setProblem(code string) {
	served.Lock()
	same := served.problem == code
	served.Unlock()
	if !same {
		saveStatus(func() { served.problem = code })
	}
}

// publishStatus keeps status.json (the mice served now) up to date for the tray. The
// returned function never blocks: a writer goroutine writes the latest set. A problem
// written by the previous run stays until it is resolved (setProblem).
func publishStatus() func([]string) {
	if st, err := config.LoadStatus(); err == nil {
		served.Lock()
		served.problem = st.Problem
		served.Unlock()
	}
	latest := make(chan []string, 1)
	go func() {
		for addrs := range latest {
			saveStatus(func() { served.mice = addrs })
		}
	}()
	push := func(addrs []string) {
		for {
			select {
			case latest <- addrs:
				return
			default: // replace a set not written yet
				select {
				case <-latest:
				default:
				}
			}
		}
	}
	push([]string{})
	return push
}

// clearStatus: the service stops, no mouse is served any more.
func clearStatus() {
	served.Lock()
	served.mice, served.problem = nil, ""
	served.Unlock()
	config.SaveStatus(config.Status{Mice: []string{}})
}

// watchUSBIP: without usbip-win2 (uninstalled later) Windows can never get the adapter
// back through openmagic. After two minutes without it, the adapter is given back to
// Windows and the service exits; it then idles until an adapter is chosen again.
func watchUSBIP(srv *usbip.Server, adapter string) {
	var missingSince time.Time
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for range t.C {
		if running.Load() != srv { // the proxy ended (adapter given back)
			return
		}
		if _, err := os.Stat(usbip.USBIPExe()); err == nil {
			missingSince = time.Time{}
			continue
		}
		if missingSince.IsZero() {
			missingSince = time.Now()
			log.Printf("usbip-win2 is missing (%s)", usbip.USBIPExe())
			continue
		}
		if time.Since(missingSince) < 2*time.Minute {
			continue
		}
		log.Printf("usbip-win2 is gone: giving the adapter back to Windows")
		stopProxy() // closes the adapter first: it can't change drivers while open
		forgetChoice()
		clearReleased()
		if err := releaseOurs(adapter, ""); err != nil {
			log.Printf("giving the adapter back: %v", err)
		}
		os.Exit(1)
	}
}

// runProxy serves until the process ends.
func runProxy(adapter string, trace bool) error {
	// The folder and settings.json (which the tray edits as the user) get their
	// permissions in config.PrepareDir: at service start, or here for `openmagic run`.
	if err := config.PrepareDir(); err != nil {
		log.Printf("securing %s: %v", config.Dir(), err)
	}

	ms := &proxyMice
	f := mouse.NewFilter()
	f.Trace = trace
	f.IsMouse = ms.isMouse
	f.OnConnected = ms.ensureDescriptor
	f.OnLinks = publishStatus()
	if mon, err := monitor.Listen(config.MonitorPort); err != nil {
		log.Printf("sensor window unavailable: %v", err)
	} else {
		f.Monitor = mon
	}
	go watchRecordFlag(f)
	// Our descriptor is in the SDP cache only while the adapter is ours: the mouse
	// never sees Windows' own driver with it.
	var adapterState *bool
	srv := &usbip.Server{Instance: adapter, Port: config.USBIPPort, Hooks: f,
		OnAdapter: func(open bool) {
			if adapterState != nil && *adapterState == open {
				return
			}
			adapterState = &open
			if open {
				ms.ensureAll()
			} else {
				ms.restoreAll()
			}
		},
		// An adapter the last run gave back for now is bound to WinUSB again once the
		// port is ours (giving up on a busy port would only give it back again).
		OnListening: func() {
			setProblem("") // the port is ours; a problem of the last run is over
			retake(adapter)
		},
		GivenBack: func() bool {
			if releasedForNow() {
				retake(adapter)
				return false
			}
			return givenBack(adapter)
		},
		OnSession: func() {
			changed, err := setup.ForbidSuspend()
			if err != nil {
				log.Printf("forbidding adapter suspend: %v", err)
			}
			// A new usbip port is a new device instance: its settings apply after a restart.
			for _, id := range changed {
				log.Printf("adapter suspend forbidden for %s, restarting it", id)
				if err := sdp.RestartDevice(id); err != nil {
					log.Printf("%v", err)
				}
			}
		}}
	running.Store(srv)
	go watchUSBIP(srv, adapter)
	err := srv.Run()
	switch {
	case errors.Is(err, usbip.ErrClosed):
		// Closed by stopProxy, whose caller ends the process when done (restoring the
		// descriptors may still be under way): don't race it.
		select {}
	case errors.Is(err, usbip.ErrGivenBack), errors.Is(err, usbip.ErrNotUp), errors.Is(err, usbip.ErrPipeFailing):
		running.Store(nil) // stops watchUSBIP
	}
	return err
}
