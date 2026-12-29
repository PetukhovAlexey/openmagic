//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/PetukhovAlexey/openmagic/internal/config"
	"github.com/PetukhovAlexey/openmagic/internal/sdp"
	"github.com/PetukhovAlexey/openmagic/internal/setup"
	"github.com/PetukhovAlexey/openmagic/internal/usbip"
)

// How long Windows gets to bring the virtual adapter up before openmagic gives the
// adapter back to its original driver.
const bringUpTimeout = 40 * time.Second

var (
	listReleaseAdapters = setup.Adapters
	listReleasePhantoms = setup.Phantoms
	releaseAdapter      = setup.ReleaseToWindows
	releasePhantom      = setup.ReleasePhantom
)

type adapterJSON struct {
	Instance string `json:"instance"`
	Name     string `json:"name"`
	VID      uint16 `json:"vid"`
	PID      uint16 `json:"pid"`
	Vendor   string `json:"vendor"`
	WinUSB   bool   `json:"winusb"`
	Selected bool   `json:"selected"`
	Support  string `json:"support"`
	Note     string `json:"note"`
}

// adapters prints the USB Bluetooth adapters (as JSON for the tray's adapter page).
func adapters(asJSON bool) error {
	list, err := setup.Adapters()
	if err != nil {
		return err
	}
	cfg, _ := config.LoadService()
	out := []adapterJSON{}
	for _, a := range list {
		vendor, support, note := setup.Support(a.Instance)
		vid, pid, _ := vidpid(a.Instance)
		out = append(out, adapterJSON{a.Instance, a.Name, vid, pid, vendor, a.WinUSB,
			strings.EqualFold(a.Instance, cfg.Adapter), support, note})
	}
	if asJSON {
		return json.NewEncoder(os.Stdout).Encode(out)
	}
	for _, a := range out {
		mark := " "
		if a.Selected {
			mark = "*"
		}
		fmt.Printf(" %s %s  [%s, %s]\n     %s\n     %s\n", mark, a.Name, a.Vendor, a.Support, a.Instance, a.Note)
	}
	return nil
}

// result is what `use` and `release` leave for the tray (they run elevated, so the
// tray can't read their output).
type result struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Time    string `json:"time"`
}

func writeResult(ok bool, code, format string, args ...any) error {
	r := result{ok, code, fmt.Sprintf(format, args...), time.Now().Format(time.RFC3339)}
	data, _ := json.MarshalIndent(r, "", "  ")
	// Only as administrator: a folder made by anyone else would be theirs, and the
	// service would have to move it aside (config.PrepareDir).
	if isAdmin() {
		if err := config.PrepareDir(); err != nil {
			log.Printf("securing %s: %v", config.Dir(), err)
		}
		os.WriteFile(filepath.Join(config.Dir(), "setup-result.json"), data, 0o644)
	}
	fmt.Println(r.Message)
	if !ok {
		return fmt.Errorf("%s", code)
	}
	return nil
}

// use hands an adapter to openmagic, checking every step and rolling back on failure:
// nobody is left without Bluetooth.
func use(instance string) error {
	if !isAdmin() {
		return writeResult(false, "not_admin", "Run as administrator.")
	}
	config.PrepareDir()
	if !exists(usbip.USBIPExe()) {
		return writeResult(false, "no_usbip", "usbip-win2 is not installed (%s is missing).", usbip.USBIPExe())
	}
	list, err := setup.Adapters()
	if err != nil {
		return writeResult(false, "internal", "Listing adapters: %v", err)
	}
	found := false
	for _, a := range list {
		if strings.EqualFold(a.Instance, instance) {
			found, instance = true, a.Instance
		}
	}
	if !found {
		return writeResult(false, "not_found", "Adapter %s not found.", instance)
	}
	fmt.Printf("Adapter: %s\n", setup.Name(instance))

	stopService()
	cfg, _ := config.LoadService()
	if cfg.Adapter != "" && !strings.EqualFold(cfg.Adapter, instance) {
		fmt.Println("Giving the previous adapter back to Windows...")
		detachAll()
		forgetChoice()
		if err := releaseOurs(cfg.Adapter, instance); err != nil {
			startService()
			return releaseFailure(err)
		}
	}

	clearReleased() // a new choice: no earlier "given back for now" applies
	// Saved before binding: if this is interrupted (window closed, power lost), the
	// service and `release` still know the adapter and can give it back. Bound
	// records that openmagic put it on WinUSB: only such adapters are ever given back.
	if err := config.UpdateService(func(s *config.Service) {
		s.Adapter = instance
		s.AddBound(instance)
	}); err != nil {
		startService()
		return writeResult(false, "internal", "Saving the configuration: %v", err)
	}
	fmt.Println("Switching the adapter to WinUSB...")
	reboot, err := setup.BindWinUSB(instance)
	if err != nil {
		forgetChoice(instance) // the class was put back: not on WinUSB
		startService()
		return writeResult(false, "bind_failed", "Could not install WinUSB on the adapter: %v", err)
	}
	if reboot {
		// Kept: after the restart the service takes the adapter (and gives it back if
		// Windows can't use it through openmagic).
		log.Printf("WinUSB on %s: Windows asks for a restart", instance)
		startService()
		return writeResult(false, "restart_needed",
			"The adapter was switched to WinUSB, but a restart of Windows is needed before openmagic can use it.")
	}
	if ok, problem := waitStarted(instance, 10*time.Second); !ok {
		return rollbackUse(instance, "not_started",
			fmt.Sprintf("WinUSB was installed on the adapter, but the adapter did not start (problem code %d).", problem))
	}
	fmt.Println("Checking that the adapter works without its vendor driver...")
	info, err := setup.Probe(instance)
	if err != nil {
		return rollbackUse(instance, "hci_failed",
			fmt.Sprintf("The adapter does not answer basic Bluetooth commands on its own (%v).", err))
	}
	fmt.Printf("Adapter answers: HCI %d, LMP %d, manufacturer %#04x\n", info.HCIVersion, info.LMPVersion, info.Manufacturer)

	if err := startService(); err != nil {
		return rollbackUse(instance, "internal", fmt.Sprintf("Starting the service: %v.", err))
	}
	fmt.Println("Waiting for Windows to bring the adapter up...")
	deadline := time.Now().Add(bringUpTimeout)
	for !setup.VirtualAdapterUp() {
		if time.Now().After(deadline) {
			stopService()
			detachAll()
			return rollbackUse(instance, "no_windows_adapter",
				fmt.Sprintf("Windows did not bring the adapter up through openmagic within %v. Details: %s.",
					bringUpTimeout, filepath.Join(config.Dir(), "openmagic.log")))
		}
		time.Sleep(time.Second)
	}
	return writeResult(true, "ok", "openmagic now drives %s.", setup.Name(instance))
}

func rollbackUse(instance, code, message string) error {
	forgetChoice()
	err := releaseAdapter(instance)
	if err == nil {
		forgetChoice(instance)
	}
	if startErr := startService(); startErr != nil {
		log.Printf("starting the idle service after rollback: %v", startErr)
	}
	if err != nil {
		return releaseFailure(fmt.Errorf("%s %w", message, err))
	}
	return writeResult(false, code, "%s The adapter was given back to Windows.", message)
}

func releaseFailure(err error) error {
	if errors.Is(err, setup.ErrRestartRequired) {
		return writeResult(false, "restart_needed",
			"Restart Windows to finish giving the adapter back; restoration is not yet confirmed. Details: %v", err)
	}
	return writeResult(false, "release_failed", "Giving the adapter back did not finish: %v", err)
}

// waitStarted waits until the adapter, just bound to WinUSB, runs. problem: its
// problem code if it does not.
func waitStarted(instance string, d time.Duration) (bool, uint32) {
	deadline := time.Now().Add(d)
	for {
		ok, problem := setup.Started(instance)
		if ok || time.Now().After(deadline) {
			return ok, problem
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// forgetChoice clears the adapter choice in service.json; the list of adapters
// openmagic bound is kept. Adapters named are back on Windows' driver: they leave
// that list too.
func forgetChoice(released ...string) {
	err := config.UpdateService(func(s *config.Service) {
		if s.Adapter != "" {
			s.AddBound(s.Adapter)
		}
		s.Adapter = ""
		for _, id := range released {
			s.RemoveBound(id)
		}
	})
	if err != nil {
		log.Printf("service.json: %v", err)
	}
}

// release gives the adapter back to Windows and restores Apple's descriptor.
func release() error {
	if !isAdmin() {
		return writeResult(false, "not_admin", "Run as administrator.")
	}
	config.PrepareDir()
	stopService()
	cfg, _ := config.LoadService()
	forgetChoice()
	clearReleased()
	detachAll()
	restoreDescriptors()
	if err := releaseOurs(cfg.Adapter, ""); err != nil {
		startService()
		return releaseFailure(err)
	}
	startService() // idles until an adapter is chosen
	return writeResult(true, "released", "The adapter is back with Windows.")
}

// cleanup is run by the MSI on uninstall (and by `openmagic uninstall`): everything
// except removing the service and files, which Windows Installer does itself. A
// failure to give the adapter back is logged and makes the exit code non-zero; the
// MSI ignores it, so the uninstall itself never fails over it.
//
// The adapter is given back "for now", as giveBackForNow does: service.json is kept
// and the released mark written. If the uninstall fails or is cancelled, the service
// the rollback starts again takes the adapter back (retake) instead of forgetting it.
// After a completed uninstall both stay in %ProgramData%\openmagic, so a later
// reinstall's service takes the adapter again; `release` is the way to forget it.
func cleanup() error {
	config.PrepareDir()
	stopService()
	cfg, _ := config.LoadService()
	if cfg.Adapter != "" {
		if err := markReleased(); err != nil {
			log.New(openLog(), "", log.LstdFlags).Printf("uninstall: released mark: %v", err)
		}
	}
	detachAll()
	restoreDescriptors()
	if err := releaseOurs(cfg.Adapter, ""); err != nil {
		if errors.Is(err, setup.ErrRestartRequired) {
			err = fmt.Errorf("uninstall: adapter restoration is pending a Windows restart: %w", err)
		} else {
			err = fmt.Errorf("uninstall: the Bluetooth adapter may still be on WinUSB (give it back in Device Manager): %w", err)
		}
		log.New(openLog(), "", log.LstdFlags).Print(err)
		return err // main prints it to stderr and exits with 1
	}
	return nil
}

// releaseOurs gives Windows back the configured adapter and every other adapter
// openmagic put on WinUSB (service.json's Bound: an earlier choice, an interrupted
// `use`), except keep. An adapter the user put on WinUSB for something else is left
// alone. Unplugged adapters of ours still on WinUSB lose their device node, so that
// plugged in again they get Windows' driver. Those given back leave Bound.
func releaseOurs(configured, keep string) error {
	cfg, _ := config.LoadService()
	released, err := releaseAdapters(func(id string) bool {
		return !strings.EqualFold(id, keep) && (strings.EqualFold(id, configured) || cfg.IsBound(id))
	}, configured)
	if len(released) > 0 && len(cfg.Bound) > 0 {
		if uerr := config.UpdateService(func(s *config.Service) {
			for _, id := range released {
				s.RemoveBound(id)
			}
		}); uerr != nil {
			err = errors.Join(err, uerr)
		}
	}
	return err
}

// releaseAdapters gives back the USB Bluetooth adapters ours accepts: present ones on
// WinUSB (configured even on another driver: it gets Windows' best driver again), and
// unplugged ones still on WinUSB (their device node is removed). Only USB Bluetooth
// adapters are touched, whatever service.json says.
func releaseAdapters(ours func(instance string) bool, configured string) (released []string, _ error) {
	list, err := listReleaseAdapters()
	if err != nil {
		return nil, err
	}
	var errs []error
	attempted := make(map[string]bool)
	for _, a := range list {
		if ours(a.Instance) && (a.WinUSB || strings.EqualFold(a.Instance, configured)) {
			attempted[strings.ToUpper(a.Instance)] = true
			if err := releaseAdapter(a.Instance); err != nil {
				errs = append(errs, err)
			} else {
				released = append(released, a.Instance)
			}
		}
	}
	phantoms, err := listReleasePhantoms() // all on WinUSB, Bluetooth class
	if err != nil {
		errs = append(errs, err)
	}
	for _, a := range phantoms {
		// A just-removed node can appear here too; do not retry a pending release.
		if !ours(a.Instance) || attempted[strings.ToUpper(a.Instance)] {
			continue
		}
		if err := releasePhantom(a.Instance); err != nil {
			errs = append(errs, err)
		} else {
			released = append(released, a.Instance)
		}
	}
	return released, errors.Join(errs...)
}

func detachAll() {
	hiddenRun(usbip.USBIPExe(), "attach", "--stop-all")
	hiddenRun(usbip.USBIPExe(), "detach", "--all")
}

// restoreDescriptors puts Apple's descriptor back for every paired mouse. It logs:
// in the service to the log file, on the command line to the console.
func restoreDescriptors() {
	mice, err := sdp.Mice()
	if err != nil {
		log.Printf("listing paired mice: %v", err)
	}
	for _, m := range mice {
		if restored, err := sdp.Restore(m); err != nil {
			log.Printf("descriptor %s: %v", m.Key(), err)
		} else if restored {
			sdp.RestartDevice(m.Instance)
			log.Printf("Apple's descriptor restored for %s", m.Key())
		}
	}
}

func hiddenRun(name string, args ...string) {
	exec.Command(name, args...).Run()
}

func vidpid(instance string) (uint16, uint16, bool) {
	var v, p uint16
	up := strings.ToUpper(instance)
	i, j := strings.Index(up, "VID_"), strings.Index(up, "PID_")
	if i < 0 || j < 0 || len(up) < i+8 || len(up) < j+8 {
		return 0, 0, false
	}
	_, err := fmt.Sscanf(up[i+4:i+8]+" "+up[j+4:j+8], "%04X %04X", &v, &p)
	return v, p, err == nil
}
