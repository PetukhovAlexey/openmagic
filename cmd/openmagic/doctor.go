//go:build windows

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/PetukhovAlexey/openmagic/internal/config"
	"github.com/PetukhovAlexey/openmagic/internal/sdp"
	"github.com/PetukhovAlexey/openmagic/internal/setup"
	"github.com/PetukhovAlexey/openmagic/internal/usbip"
)

var version = "dev" // set by the build: -ldflags "-X main.version=..."

// doctor prints everything needed to understand a problem on someone else's machine.
// The report is pasted into public bug reports: everything it prints (the log lines
// too) goes through maskIDs.
func doctor() error {
	stdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	os.Stdout = w
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			fmt.Fprintln(stdout, maskIDs(sc.Text()))
		}
		io.Copy(io.Discard, r) // a line too long to scan: never block the writer
	}()
	err = report()
	os.Stdout = stdout
	w.Close()
	<-done
	r.Close()
	return err
}

var (
	// A USB instance ID's last part is usually the adapter's serial number (its
	// Bluetooth address).
	reInstance = regexp.MustCompile(`(?i)(USB\\VID_[0-9a-f]{4}&PID_[0-9a-f]{4}[^\\\s]*\\)([^\\\s"',;)\]]+)`)
	reAddr     = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{2}[:-]){5}[0-9a-f]{2}\b`)
)

// maskIDs hides Bluetooth addresses (all but the last two bytes) and the serial part
// of USB instance IDs (all but its last 4 characters).
func maskIDs(line string) string {
	line = reInstance.ReplaceAllStringFunc(line, func(m string) string {
		sub := reInstance.FindStringSubmatch(m)
		return sub[1] + maskKeep(sub[2], 4)
	})
	line = reAddr.ReplaceAllStringFunc(line, func(m string) string {
		return maskKeep(m[:12], 0) + m[12:]
	})
	return maskHex12(line)
}

// maskHex12 masks runs of exactly 12 hex digits: an address as the registry, BTHENUM
// and the descriptor backups (sdp-<address>-...) write it. The last group of a GUID
// (8-4-4-4-12) is left alone: a run right after a 4-digit group and "-".
func maskHex12(line string) string {
	b := []byte(line)
	isHex := func(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }
	for i := 0; i < len(b); {
		if !isHex(b[i]) {
			i++
			continue
		}
		j := i
		for j < len(b) && isHex(b[j]) {
			j++
		}
		// The hex run before a "-" just in front of this one.
		k := i - 1
		for k > 0 && isHex(b[k-1]) {
			k--
		}
		guid := i >= 1 && b[i-1] == '-' && i-1-k == 4
		if j-i == 12 && !guid {
			copy(b[i:j], maskKeep(string(b[i:j]), 4))
		}
		i = j
	}
	return string(b)
}

// maskKeep replaces every letter and digit of s with X, except the last keep characters.
func maskKeep(s string, keep int) string {
	b := []byte(s)
	for i := 0; i < len(b)-keep; i++ {
		if c := b[i]; c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			b[i] = 'X'
		}
	}
	return string(b)
}

func report() error {
	fmt.Println("(Bluetooth addresses and adapter serial numbers are masked: only their last characters are shown.)")
	v := windows.RtlGetVersion()
	fmt.Printf("openmagic %s, %s/%s\n", version, runtime.GOOS, runtime.GOARCH)
	fmt.Printf("Windows %d.%d build %d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE); err == nil {
		name, _, _ := k.GetStringValue("ProductName")
		disp, _, _ := k.GetStringValue("DisplayVersion")
		ubr, _, _ := k.GetIntegerValue("UBR")
		fmt.Printf(".%d (%s %s)", ubr, name, disp)
		k.Close()
	}
	fmt.Println()
	if v.BuildNumber < 19041 {
		fmt.Println("  ! Windows 10 2004 (build 19041) or newer is required")
	}
	fmt.Println("usbip-win2:", map[bool]string{true: usbip.USBIPExe(), false: "NOT installed"}[exists(usbip.USBIPExe())])
	fmt.Println()
	if err := status(); err != nil {
		return err
	}
	fmt.Println("\nAdapter support:")
	adapters(false)
	fmt.Println("Windows Bluetooth through openmagic:", map[bool]string{true: "up", false: "not running"}[setup.VirtualAdapterUp()])
	mice, _ := sdp.Mice()
	seen := map[[6]byte]bool{}
	for _, m := range mice {
		if seen[m.Addr] {
			continue
		}
		seen[m.Addr] = true
		patched, err := sdp.IsPatched(m)
		state := map[bool]string{true: "openmagic descriptor", false: "Apple descriptor"}[patched]
		if err != nil {
			state = err.Error()
		}
		fmt.Printf("Mouse %s: %s\n", m.Key(), state)
	}
	if f, err := config.LoadFile(); err == nil {
		fmt.Printf("Settings for new mice: %+v\n", f.Default)
		for addr, s := range f.Mice {
			fmt.Printf("Settings of %s: %+v\n", addr, s)
		}
	}
	fmt.Println("\nLast log lines:")
	tail(filepath.Join(config.Dir(), "openmagic.log"), 25)
	return nil
}

func tail(path string, n int) {
	f, err := os.Open(path)
	if err != nil {
		fmt.Println("  (no log)")
		return
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	fmt.Println("  " + strings.Join(lines, "\n  "))
}
