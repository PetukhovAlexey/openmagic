//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/PetukhovAlexey/openmagic/internal/config"
	"github.com/PetukhovAlexey/openmagic/internal/sdp"
	"github.com/PetukhovAlexey/openmagic/internal/setup"
	"github.com/PetukhovAlexey/openmagic/internal/usbip"
)

const (
	displayName = "openmagic (Magic Mouse)"
	description = "Smooth scrolling and gestures for Apple Magic Mouse through the Windows Bluetooth stack."
	trayExe     = "openmagic-tray.exe"
	runKey      = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValue    = "openmagic-tray"
)

type handler struct{}

// errRestart: the process can't serve a newly chosen adapter, a fresh one will.
var errRestart = errors.New("an adapter was chosen again: restarting")

func (handler) Execute(_ []string, req <-chan svc.ChangeRequest, st chan<- svc.Status) (bool, uint32) {
	st <- svc.Status{State: svc.StartPending}
	errs := make(chan error, 1)
	go func() {
		crashBackoff()
		// Until an adapter is chosen (tray settings window / `openmagic use`) the service idles.
		waiting, ran := false, false
		loadErr := ""
		for {
			cfg, err := config.LoadService()
			if err != nil && !os.IsNotExist(err) && err.Error() != loadErr {
				// Logged once: this is read every second. Until it is fixed (or an adapter
				// chosen again) the service idles.
				loadErr = err.Error()
				log.Printf("service.json: %v", err)
				if _, bad := err.(*config.BadServiceError); bad {
					if err := config.KeepBadService(); err != nil {
						log.Printf("keeping a copy of service.json: %v", err)
					} else {
						log.Printf("a copy of it is kept as service.json.bad")
					}
				}
			}
			// An adapter the previous run gave back for now (see giveBackForNow) is on
			// Windows' driver on purpose: runProxy takes it again.
			if cfg.Adapter != "" && !releasedForNow() && givenBack(cfg.Adapter) {
				// Released, uninstalled or rebound by Windows: the choice no longer holds,
				// and the mouse must stay a plain mouse on Windows' own driver.
				log.Printf("adapter %s is on a Windows driver again: forgetting it", cfg.Adapter)
				forgetChoice(cfg.Adapter)
				restoreDescriptors()
				time.Sleep(time.Second) // never spin, even if the file can't be written
				continue
			}
			if cfg.Adapter != "" && ran {
				// The proxy can't be started twice in one process (ports, watchers):
				// the Service Control Manager starts a fresh one.
				errs <- errRestart
				return
			}
			if cfg.Adapter != "" {
				ran = true
				err := runProxy(cfg.Adapter, traceFlag())
				if errors.Is(err, usbip.ErrGivenBack) {
					continue // forgotten above, then idle
				}
				if errors.Is(err, usbip.ErrNotUp) || errors.Is(err, usbip.ErrPipeFailing) {
					giveUp(cfg.Adapter, err)
					return // idles until stopped
				}
				errs <- err
				return
			}
			if !waiting {
				log.Printf("no adapter chosen yet: waiting (tray settings window or `openmagic use`)")
				waiting = true
			}
			time.Sleep(time.Second)
		}
	}()
	st <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case err := <-errs:
			log.Printf("proxy stopped: %v", err)
			stopProxy()
			// Until the restart (and if it never comes) Windows keeps its Bluetooth.
			if cfg, _ := config.LoadService(); cfg.Adapter != "" && err != errRestart {
				giveBackForNow(cfg.Adapter)
			}
			if errors.Is(err, usbip.ErrPortBusy) {
				setProblem(config.ProblemPortBusy) // after stopProxy, which clears status.json
			}
			// The Service Control Manager restarts us (recovery actions, also on a
			// non-crash failure such as this one).
			return true, 1
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				st <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				st <- svc.Status{State: svc.StopPending, WaitHint: 10000}
				stopProxy()
				os.Remove(filepath.Join(config.Dir(), "laststart")) // a clean stop is not a crash
				log.Printf("service stop")
				return false, 0
			}
		}
	}
}

// crashBackoff: Windows restarts the service a second after a crash, so the mouse is
// back at once. If the previous run ended without a clean stop less than 10 s after it
// started, this is a crash loop: waiting 10 s keeps it from eating the CPU.
func crashBackoff() {
	path := filepath.Join(config.Dir(), "laststart")
	if fi, err := os.Stat(path); err == nil && time.Since(fi.ModTime()) < 10*time.Second {
		log.Printf("restarted within 10 s of the last start: waiting 10 s")
		time.Sleep(10 * time.Second)
	}
	os.WriteFile(path, nil, 0o644)
}

// releasedPath marks an adapter given back to Windows only until the service runs
// again: the next run binds it to WinUSB again instead of forgetting it.
func releasedPath() string { return filepath.Join(config.Dir(), "released") }

func releasedForNow() bool { return exists(releasedPath()) }

func clearReleased() { os.Remove(releasedPath()) }

func markReleased() error { return os.WriteFile(releasedPath(), nil, 0o644) }

// giveUp: Windows can't use the adapter through openmagic (it never came up, or its
// pipes keep failing). It goes back to Windows for now, so the user has Bluetooth
// (and the mouse) again, and the service idles instead of exiting: a restart by the
// Service Control Manager would take the adapter again at once (retake) and fail
// the same way, flapping it between Windows and openmagic. It is taken again at the
// next start of the service (boot, or the user's restart or new choice).
func giveUp(adapter string, why error) {
	log.Printf("%v: giving the adapter back to Windows until the service starts again", why)
	giveBackForNow(adapter)
	code := config.ProblemNotUp
	if errors.Is(why, usbip.ErrPipeFailing) {
		code = config.ProblemPipeFailing
	}
	setProblem(code)
}

// giveBackForNow hands the adapter to Windows when the service gives up (the port
// stays busy, Windows can't use it): nobody is left without Bluetooth, and
// service.json keeps the choice. Only this adapter is given back (with its device
// node if unplugged): other adapters on WinUSB are not this run's business.
func giveBackForNow(adapter string) {
	if releasedForNow() {
		return // given back by an earlier run and not taken yet: still Windows'
	}
	if err := markReleased(); err != nil {
		// Without the mark the next run would forget the adapter: keep it on WinUSB.
		log.Printf("adapter kept on WinUSB: %v", err)
		return
	}
	log.Printf("giving adapter %s back to Windows until the service runs again", adapter)
	if _, err := releaseAdapters(func(id string) bool { return strings.EqualFold(id, adapter) }, adapter); err != nil {
		log.Printf("giving the adapter back: %v", err)
	}
}

// retake binds an adapter given back for now to WinUSB again. Unplugged, it keeps the
// mark (and is taken when it shows up). If binding fails the mark goes, so the
// adapter is forgotten as one rebound by the user.
func retake(adapter string) {
	if !releasedForNow() {
		return
	}
	list, err := setup.Adapters()
	if err != nil {
		return
	}
	for _, a := range list {
		if !strings.EqualFold(a.Instance, adapter) {
			continue
		}
		if !a.WinUSB {
			log.Printf("taking adapter %s back from Windows", adapter)
			if reboot, err := setup.BindWinUSB(a.Instance); err != nil {
				log.Printf("binding WinUSB again: %v", err)
			} else if reboot {
				log.Printf("binding WinUSB again: Windows asks for a restart before the adapter can be used")
			}
		}
		clearReleased()
		return
	}
}

// givenBack: the adapter is present but not bound to WinUSB. An unplugged adapter
// (not present) keeps its place.
func givenBack(instance string) bool {
	list, err := setup.Adapters()
	if err != nil {
		return false
	}
	for _, a := range list {
		if strings.EqualFold(a.Instance, instance) {
			return !a.WinUSB
		}
	}
	return false
}

func runService() {
	prepErr := config.PrepareDir() // before anything is read from or written to the folder
	log.SetOutput(openLog())
	log.Printf("service start, pid %d", os.Getpid())
	if prepErr != nil {
		log.Printf("securing %s: %v", config.Dir(), prepErr)
	}
	// The MSI sets the restart actions, but its way of setting "also after a stop with an
	// error" is unreliable (MsiServiceConfig): the service sets it on itself.
	if m, err := mgr.Connect(); err == nil {
		if s, err := m.OpenService(config.ServiceName); err == nil {
			if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
				log.Printf("recovery on non-crash failures: %v", err)
			}
			s.Close()
		}
		m.Disconnect()
	}
	if err := svc.Run(config.ServiceName, handler{}); err != nil {
		log.Printf("service: %v", err)
	}
}

func isAdmin() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// install is the manual (non-MSI) installation: copy the programs, register the
// service, start the tray. The adapter is chosen in the tray's settings window, or here.
func install(adapter string) error {
	if !isAdmin() {
		return errors.New("run as administrator")
	}
	if _, err := os.Stat(usbip.USBIPExe()); err != nil {
		return fmt.Errorf("usbip-win2 is not installed (%s missing).\nInstall it from https://github.com/vadimgrn/usbip-win2/releases and run this again", usbip.USBIPExe())
	}

	// Program files: the service runs from %ProgramFiles%\openmagic.
	dir := filepath.Join(os.Getenv("ProgramFiles"), "openmagic")
	stopService()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	exe := filepath.Join(dir, "openmagic.exe")
	self, err := os.Executable() // os.Args[0] may be a bare name found through PATH
	if err != nil {
		return err
	}
	if err := copyIfDifferent(self, exe); err != nil {
		return err
	}
	tray := filepath.Join(dir, trayExe)
	if _, err := os.Stat(filepath.Join(exeDir(), trayExe)); err == nil {
		killTray()
		if err := copyIfDifferent(filepath.Join(exeDir(), trayExe), tray); err != nil {
			return err
		}
	}

	if err := createService(exe); err != nil {
		return err
	}
	if err := startService(); err != nil {
		return err
	}
	fmt.Println("Service started.")
	if adapter != "" {
		if err := use(adapter); err != nil {
			return err
		}
	}
	if _, err := os.Stat(tray); err == nil {
		setTrayAutostart(tray)
		startTray(tray)
	}
	if adapter == "" {
		fmt.Println("Done. Choose the Bluetooth adapter in the tray's settings window (or `openmagic use <adapter>`).")
	}
	return nil
}

func uninstall() error {
	if !isAdmin() {
		return errors.New("run as administrator")
	}
	cleanupErr := cleanup()
	if m, err := mgr.Connect(); err == nil {
		if s, err := m.OpenService(config.ServiceName); err == nil {
			s.Delete()
			s.Close()
			fmt.Println("Service removed.")
		}
		m.Disconnect()
	}
	killTray()
	for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} { // HKCU: versions before 0.1.3
		if k, err := registry.OpenKey(root, runKey, registry.SET_VALUE); err == nil {
			k.DeleteValue(runValue)
			k.Close()
		}
	}
	fmt.Println("Program files are left in", filepath.Join(os.Getenv("ProgramFiles"), "openmagic"),
		"and logs in", config.Dir(), "— delete them if you like.")
	return cleanupErr
}

func status() error {
	adapters, err := setup.Adapters()
	if err != nil {
		return err
	}
	cfg, _ := config.LoadService()
	fmt.Println("Bluetooth adapters:")
	for _, a := range adapters {
		mark := " "
		if strings.EqualFold(a.Instance, cfg.Adapter) {
			mark = "*"
		}
		drv := "Windows driver"
		if a.WinUSB {
			drv = "WinUSB (openmagic)"
		}
		if !a.Started {
			drv += fmt.Sprintf(", not started (problem %d)", a.Problem)
		}
		fmt.Printf(" %s %s  %s  [%s]\n", mark, a.Name, a.Instance, drv)
	}
	mice, _ := sdp.Mice()
	fmt.Println("Paired Magic Mice:")
	seen := map[[6]byte]bool{}
	for _, m := range mice {
		if !seen[m.Addr] {
			seen[m.Addr] = true
			fmt.Printf("   %s\n", m.Key())
		}
	}
	state, serviceErr := serviceState()
	if serviceErr != nil {
		fmt.Printf("Service: query failed (%v)\n", serviceErr)
	} else {
		fmt.Println("Service:", state)
	}
	fmt.Println("usbip-win2:", map[bool]string{true: "installed", false: "NOT installed"}[exists(usbip.USBIPExe())])
	fmt.Println("Logs:", config.Dir())
	return serviceErr
}

var (
	openStatusSCM      = windows.OpenSCManager
	openStatusService  = windows.OpenService
	queryStatusService = windows.QueryServiceStatus
	closeStatusHandle  = windows.CloseServiceHandle
)

func serviceState() (string, error) {
	m, err := openStatusSCM(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return "", fmt.Errorf("connecting to the Service Control Manager: %w", err)
	}
	defer closeStatusHandle(m)
	name, err := windows.UTF16PtrFromString(config.ServiceName)
	if err != nil {
		return "", err
	}
	s, err := openStatusService(m, name, windows.SERVICE_QUERY_STATUS)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return "not installed", nil
	}
	if err != nil {
		return "", fmt.Errorf("opening service %s for status: %w", config.ServiceName, err)
	}
	defer closeStatusHandle(s)
	var q windows.SERVICE_STATUS
	if err := queryStatusService(s, &q); err != nil {
		return "", fmt.Errorf("querying service %s: %w", config.ServiceName, err)
	}
	state, ok := map[svc.State]string{
		svc.Stopped: "stopped", svc.StartPending: "starting", svc.StopPending: "stopping",
		svc.Running: "running", svc.ContinuePending: "continuing", svc.PausePending: "pausing",
		svc.Paused: "paused",
	}[svc.State(q.CurrentState)]
	if !ok {
		state = fmt.Sprintf("unknown (%d)", q.CurrentState)
	}
	return state, nil
}

func createService(exe string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(config.ServiceName)
	if err == nil {
		c, _ := s.Config()
		c.BinaryPathName = `"` + exe + `" service`
		c.StartType = mgr.StartAutomatic
		err = s.UpdateConfig(c)
	} else {
		s, err = m.CreateService(config.ServiceName, exe, mgr.Config{
			DisplayName: displayName, Description: description, StartType: mgr.StartAutomatic,
		}, "service")
	}
	if err != nil {
		return err
	}
	defer s.Close()
	// Restart a second after a crash, as the MSI sets it; crashBackoff keeps a crash
	// loop cheap (10 s). The failure count resets after a day.
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: time.Second},
		{Type: mgr.ServiceRestart, Delay: time.Second},
		{Type: mgr.ServiceRestart, Delay: time.Second},
	}, 86400); err != nil {
		return err
	}
	// Execute exits with an error code when the proxy can't start: that must restart
	// the service too, not only a crash.
	return s.SetRecoveryActionsOnNonCrashFailures(true)
}

var startService = func() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(config.ServiceName)
	if err != nil {
		return err
	}
	defer s.Close()
	return s.Start()
}

func stopService() {
	m, err := mgr.Connect()
	if err != nil {
		return
	}
	defer m.Disconnect()
	s, err := m.OpenService(config.ServiceName)
	if err != nil {
		return
	}
	defer s.Close()
	if q, err := s.Control(svc.Stop); err == nil {
		for i := 0; i < 50 && q.State != svc.Stopped; i++ {
			time.Sleep(200 * time.Millisecond)
			q, _ = s.Query()
		}
	}
}

func setTrayAutostart(tray string) {
	// As the MSI does: for all users, switched per user from the tray menu (--autostart
	// makes the tray exit at once for a user who switched it off).
	if k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, runKey, registry.SET_VALUE); err == nil {
		k.SetStringValue(runValue, `"`+tray+`" --autostart`)
		k.Close()
	}
}

// startTray starts the tray as the signed-in user, not elevated like this process:
// explorer.exe hands the program to the running shell, which starts it unelevated.
func startTray(tray string) {
	win, err := windows.GetWindowsDirectory()
	if err != nil {
		win = `C:\Windows`
	}
	if err := exec.Command(filepath.Join(win, "explorer.exe"), tray).Start(); err != nil {
		fmt.Println("The tray starts at the next sign-in.")
	}
}

func killTray() {
	c := exec.Command(config.System32("taskkill.exe"), "/IM", trayExe)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	c.Run()
	time.Sleep(500 * time.Millisecond)
}

func copyIfDifferent(src, dst string) error {
	a, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	if strings.EqualFold(a, dst) {
		return nil
	}
	in, err := os.Open(a)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return fmt.Errorf("%s: %w", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
