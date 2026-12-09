//go:build windows

// openmagic: Apple Magic Mouse 2 / USB-C on Windows with smooth scrolling and
// gestures, through Windows' own Bluetooth stack — no kernel driver of its own.
//
//	openmagic install [adapter]   bind the adapter to WinUSB, install and start the service
//	openmagic uninstall           undo everything
//	openmagic status              adapters, mice, service state
//	openmagic run [--trace]       run the proxy in this console (service stopped)
//	openmagic service             (used by the Service Control Manager)
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"

	"golang.org/x/sys/windows/svc"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

func usage() {
	fmt.Fprint(os.Stderr, `openmagic — Apple Magic Mouse on Windows: smooth scrolling and gestures.

  openmagic adapters [--json]   list USB Bluetooth adapters and how well they are supported
  openmagic use <adapter>       hand an adapter to openmagic (checked, rolled back on failure)
  openmagic release             give the adapter back to Windows
  openmagic status              adapters, paired mice and the service state
  openmagic doctor              full diagnostic report (attach it to bug reports)
  openmagic install [adapter]   manual install without the MSI: copy, register the service, start the tray
  openmagic uninstall           undo a manual install
  openmagic run [--trace]       run in this console (for troubleshooting; stop the service first)

Needs usbip-win2: https://github.com/vadimgrn/usbip-win2/releases
`)
}

func main() {
	if isService, _ := svc.IsWindowsService(); isService {
		runService()
		return
	}
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "install":
		adapter := ""
		if len(os.Args) > 2 {
			adapter = os.Args[2]
		}
		err = install(adapter)
	case "uninstall":
		err = uninstall()
	case "status":
		err = status()
	case "doctor":
		err = doctor()
	case "adapters":
		err = adapters(len(os.Args) > 2 && os.Args[2] == "--json")
	case "use":
		if len(os.Args) < 3 {
			usage()
			os.Exit(2)
		}
		err = use(os.Args[2])
	case "release":
		err = release()
	case "cleanup":
		err = cleanup()
	case "run":
		fs := flag.NewFlagSet("run", flag.ExitOnError)
		trace := fs.Bool("trace", false, "log every touch")
		adapter := fs.String("adapter", "", "adapter instance ID (default: from the installed configuration)")
		fs.Parse(os.Args[2:])
		err = runConsole(*adapter, *trace)
	case "service":
		err = fmt.Errorf("the service mode is started by Windows")
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func runConsole(adapter string, trace bool) error {
	if adapter == "" {
		cfg, err := config.LoadService()
		if err != nil || cfg.Adapter == "" {
			return fmt.Errorf("no adapter configured: run `openmagic install` or pass --adapter")
		}
		adapter = cfg.Adapter
	}
	log.SetOutput(io.MultiWriter(os.Stderr, openLog()))
	// Ctrl+C: close the mouse's links first, as the service does on stop.
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	go func() {
		<-interrupt
		stopProxy()
		os.Exit(0)
	}()
	return runProxy(adapter, trace || traceFlag())
}

// traceFlag: an empty file %ProgramData%\openmagic\trace turns on touch logging
// without touching the service configuration.
func traceFlag() bool {
	_, err := os.Stat(filepath.Join(config.Dir(), "trace"))
	return err == nil
}

// openLog opens the log file, keeping one previous file of up to 2 MB. A missing
// folder is made only as administrator, with its permissions (config.PrepareDir): a
// folder made by anyone else would be theirs.
func openLog() io.Writer {
	if _, err := os.Stat(config.Dir()); err != nil {
		if !isAdmin() {
			return io.Discard
		}
		config.PrepareDir() // if it fails, opening the file below does too
	}
	path := filepath.Join(config.Dir(), "openmagic.log")
	if fi, err := os.Stat(path); err == nil && fi.Size() > 2<<20 {
		os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return io.Discard
	}
	return &rotating{f: f, path: path}
}

type rotating struct {
	f    *os.File
	path string
	n    int64
}

func (r *rotating) Write(p []byte) (int, error) {
	if r.n += int64(len(p)); r.n > 2<<20 {
		r.f.Close()
		os.Rename(r.path, r.path+".1")
		r.f, _ = os.OpenFile(r.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		r.n = int64(len(p))
	}
	return r.f.Write(p)
}

func exeDir() string {
	exe, _ := os.Executable()
	return filepath.Dir(exe)
}
