// Package config holds paths, ports and user settings shared by the service and the tray.
package config

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	ServiceName = "openmagic"
	// USB/IP port the service listens on (127.0.0.1 only).
	USBIPPort = 3240
	// Port of the sensor stream for the tray's sensor window (127.0.0.1 only).
	MonitorPort = 3241
)

// Dir is %ProgramData%\openmagic: logs, settings, descriptor backups.
func Dir() string {
	base := os.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	return filepath.Join(base, "openmagic")
}

func SettingsPath() string { return filepath.Join(Dir(), "settings.json") }

// Service is the service's own configuration, written by `openmagic use`.
type Service struct {
	Adapter string `json:"adapter"` // device instance ID of the USB Bluetooth adapter
	// Bound: adapters `openmagic use` put on WinUSB and not given back since. Only these
	// and Adapter are ever given back to Windows: an adapter the user put on WinUSB
	// for something else (Zadig) is left alone.
	Bound []string `json:"bound,omitempty"`
}

// IsBound reports whether openmagic put the adapter on WinUSB.
func (s *Service) IsBound(instance string) bool {
	for _, b := range s.Bound {
		if strings.EqualFold(b, instance) {
			return true
		}
	}
	return false
}

// AddBound records an adapter openmagic puts on WinUSB.
func (s *Service) AddBound(instance string) {
	if !s.IsBound(instance) {
		s.Bound = append(s.Bound, instance)
	}
}

// RemoveBound forgets an adapter given back to Windows.
func (s *Service) RemoveBound(instance string) {
	kept := s.Bound[:0]
	for _, b := range s.Bound {
		if !strings.EqualFold(b, instance) {
			kept = append(kept, b)
		}
	}
	s.Bound = kept
}

func servicePath() string { return filepath.Join(Dir(), "service.json") }

func LoadService() (Service, error) {
	var s Service
	data, err := os.ReadFile(servicePath())
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return Service{}, &BadServiceError{err}
	}
	return s, nil
}

// BadServiceError: service.json exists but does not parse.
type BadServiceError struct{ Err error }

func (e *BadServiceError) Error() string { return "service.json is corrupt: " + e.Err.Error() }
func (e *BadServiceError) Unwrap() error { return e.Err }

// KeepBadService copies a corrupt service.json to service.json.bad, for a look later.
func KeepBadService() error {
	data, err := os.ReadFile(servicePath())
	if err != nil {
		return err
	}
	return writeAtomic(servicePath()+".bad", data)
}

// UpdateService changes service.json in one read-modify-write. A missing file starts
// empty; a corrupt one is kept as service.json.bad and starts empty too.
func UpdateService(change func(*Service)) error {
	s, err := LoadService()
	if _, bad := err.(*BadServiceError); bad {
		KeepBadService()
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	change(&s)
	return SaveService(s)
}

func SaveService(s Service) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(Dir(), 0o755); err != nil {
		return err
	}
	return writeAtomic(servicePath(), data)
}

// writeAtomic replaces a file with data in one step: a reader (or a power cut) sees
// the old content or the new, never half of it. The temporary file is made in the
// same folder, so it takes the folder's inherited permissions as a new file would,
// and the rename (MoveFileEx, replacing) stays on one volume.
func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		// A reader that has the file open without sharing delete (os.ReadFile in the
		// tray) makes the rename fail for a moment.
		for i := 0; ; i++ {
			if err = os.Rename(tmp.Name(), path); err == nil || i == 20 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// Settings of one mouse: edited in the tray's settings window and re-read by the
// service on the fly.
type Settings struct {
	Name string `json:"name,omitempty"` // the user's name for the mouse ("" = Magic Mouse)
	Icon int    `json:"icon"`           // tray icon, 0..IconCount-1

	ScrollSpeed float64 `json:"scroll_speed"`
	Invert      bool    `json:"invert"`
	Inertia     bool    `json:"inertia"`
	MiddleClick bool    `json:"middle_click"`
	ScrollZone  string  `json:"scroll_zone"` // "center" | "anywhere"
	Swipe       string  `json:"swipe"`       // "back_forward" | "desktops" | "off"
	SwipeUp     string  `json:"swipe_up"`    // "task_view" | "off"

	// Zones of the touch surface, as |x| from the centre line in sensor units (the
	// surface spans about -1100..+1100 across).
	ScrollStrip int `json:"scroll_strip"` // the "wheel" strip: a finger scrolls only inside it
	FreeStrip   int `json:"free_strip"`   // its middle: moving the mouse never holds scrolling back
	MiddleStrip int `json:"middle_strip"` // a one-finger click here is the middle button

	// Filter thresholds.
	PalmRatio     float64 `json:"palm_ratio"`     // outside the free strip a finger must outrun the mouse this many times
	Deadzone      int     `json:"deadzone"`       // finger path (sensor units, ~45 = 1 mm) before scrolling starts
	SwipeDistance int     `json:"swipe_distance"` // two-finger path that fires a swipe
	InertiaLength float64 `json:"inertia_length"` // coasting time constant, seconds
}

// Limits of the tunable values: the settings window's ranges, and what Load accepts.
var (
	ScrollStripRange   = [2]int{150, 1100}
	FreeStripRange     = [2]int{0, 1100}
	MiddleStripRange   = [2]int{50, 700}
	PalmRatioRange     = [2]float64{0.5, 4}
	DeadzoneRange      = [2]int{10, 200}
	SwipeDistanceRange = [2]int{150, 900}
	InertiaLengthRange = [2]float64{0.1, 1}
	ScrollSpeedRange   = [2]float64{0.2, 5}
)

func Defaults() Settings {
	return Settings{
		ScrollSpeed:   1.0,
		Inertia:       true,
		MiddleClick:   true,
		ScrollZone:    "center",
		Swipe:         "back_forward",
		SwipeUp:       "task_view",
		ScrollStrip:   400,
		FreeStrip:     300,
		MiddleStrip:   250,
		PalmRatio:     1.5,
		Deadzone:      45,
		SwipeDistance: 350,
		InertiaLength: 0.33,
	}
}

// maxSettingsSize: far more than any real settings.json (a few KB per mouse).
const maxSettingsSize = 1 << 20

// IconCount: tray icons a mouse can be given to tell several mice apart.
const IconCount = 20

// File is settings.json: settings per mouse, keyed by its Bluetooth address
// ("00:11:22:33:44:55"). The address stays the same when a mouse is paired again, so
// its settings survive re-pairing; nothing is removed when a mouse is unpaired.
// Default is what a mouse seen for the first time starts with.
type File struct {
	Default Settings            `json:"default"`
	Mice    map[string]Settings `json:"mice,omitempty"`
}

// LoadFile reads settings.json; missing or out-of-range values fall back to defaults.
// A file from before per-mouse settings (one flat Settings) becomes Default.
func LoadFile() (File, error) {
	f := File{Default: Defaults(), Mice: map[string]Settings{}}
	// Users may write this file and the service reads it every second: a huge one is
	// refused rather than parsed.
	// One open and a bounded read: the file can grow between a size check and a read.
	file, err := os.Open(SettingsPath())
	if err != nil {
		return f, err
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSettingsSize+1))
	file.Close()
	if err != nil {
		return f, err
	}
	if len(data) > maxSettingsSize {
		return f, fmt.Errorf("%s is larger than %d bytes", SettingsPath(), maxSettingsSize)
	}
	return parseFile(data)
}

// parseFile is LoadFile without the reading.
func parseFile(data []byte) (File, error) {
	f := File{Default: Defaults(), Mice: map[string]Settings{}}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		return f, err
	}
	_, hasDefault := probe["default"]
	if _, hasMice := probe["mice"]; !hasDefault && !hasMice {
		err := json.Unmarshal(data, &f.Default)
		f.Default = f.Default.Valid()
		return f, err
	}
	var raw struct {
		Default json.RawMessage            `json:"default"`
		Mice    map[string]json.RawMessage `json:"mice"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return f, err
	}
	json.Unmarshal(raw.Default, &f.Default)
	f.Default = f.Default.Valid()
	for addr, m := range raw.Mice {
		key, ok := NormAddr(addr)
		if !ok {
			continue
		}
		s := Defaults() // fields a newer or older version didn't write keep their defaults
		if json.Unmarshal(m, &s) == nil {
			f.Mice[key] = s.Valid()
		}
	}
	return f, nil
}

// For returns the settings of a mouse: its own, or Default with the first icon no
// other mouse uses.
func (f File) For(addr string) Settings {
	key, _ := NormAddr(addr)
	if s, ok := f.Mice[key]; ok {
		return s
	}
	s := f.Default
	s.Name = ""
	used := map[int]bool{}
	for _, m := range f.Mice {
		used[m.Icon] = true
	}
	for i := 0; i < IconCount; i++ {
		if !used[i] {
			s.Icon = i
			break
		}
	}
	return s
}

// Set stores a mouse's settings.
func (f *File) Set(addr string, s Settings) {
	key, ok := NormAddr(addr)
	if !ok {
		return
	}
	if f.Mice == nil {
		f.Mice = map[string]Settings{}
	}
	f.Mice[key] = s.Valid()
}

// SaveFile writes settings.json in place: the file keeps the permissions the service
// gave it (users may modify it). A half-written file read by the service fails to
// parse and is simply read again a second later.
func SaveFile(f File) error {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(Dir(), 0o755); err != nil {
		return err
	}
	return os.WriteFile(SettingsPath(), data, 0o644)
}

// NormAddr turns a Bluetooth address in any common spelling ("001122334455",
// "00-11-22-33-44-55", "00:11:22:33:44:55") into "00:11:22:33:44:55".
func NormAddr(s string) (string, bool) {
	var hex []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', c >= 'A' && c <= 'F':
			hex = append(hex, c)
		case c >= 'a' && c <= 'f':
			hex = append(hex, c-'a'+'A')
		case c == ':' || c == '-' || c == ' ':
		default:
			return "", false
		}
	}
	if len(hex) != 12 {
		return "", false
	}
	out := make([]byte, 0, 17)
	for i := 0; i < 12; i += 2 {
		if i > 0 {
			out = append(out, ':')
		}
		out = append(out, hex[i], hex[i+1])
	}
	return string(out), true
}

// Valid replaces every value outside its range with the default.
func (s Settings) Valid() Settings {
	d := Defaults()
	fixI := func(v *int, r [2]int, def int) {
		if *v < r[0] || *v > r[1] {
			*v = def
		}
	}
	fixF := func(v *float64, r [2]float64, def float64) {
		if *v < r[0] || *v > r[1] {
			*v = def
		}
	}
	fixF(&s.ScrollSpeed, ScrollSpeedRange, d.ScrollSpeed)
	fixI(&s.ScrollStrip, ScrollStripRange, d.ScrollStrip)
	fixI(&s.FreeStrip, FreeStripRange, d.FreeStrip)
	fixI(&s.MiddleStrip, MiddleStripRange, d.MiddleStrip)
	fixF(&s.PalmRatio, PalmRatioRange, d.PalmRatio)
	fixI(&s.Deadzone, DeadzoneRange, d.Deadzone)
	fixI(&s.SwipeDistance, SwipeDistanceRange, d.SwipeDistance)
	fixF(&s.InertiaLength, InertiaLengthRange, d.InertiaLength)
	s.FreeStrip = min(s.FreeStrip, s.ScrollStrip) // the free middle lies inside the strip
	fixS := func(v *string, def string, allowed ...string) {
		if !slices.Contains(allowed, *v) {
			*v = def
		}
	}
	fixS(&s.ScrollZone, d.ScrollZone, "center", "anywhere")
	fixS(&s.Swipe, d.Swipe, "back_forward", "desktops", "off")
	fixS(&s.SwipeUp, d.SwipeUp, "task_view", "off")
	if s.Icon < 0 || s.Icon >= IconCount {
		s.Icon = 0
	}
	s.Name = strings.Map(func(r rune) rune { // a hand-edited file: no NUL or line breaks
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s.Name)
	if len([]rune(s.Name)) > 40 {
		s.Name = string([]rune(s.Name)[:40])
	}
	return s
}

// Status is written by the service for the tray: which mice it is serving right now.
// A mouse connected to Windows but not listed here runs on Windows' own driver (no
// scrolling). The tray also checks that the service runs: the file may be stale.
type Status struct {
	Mice []string `json:"mice"` // addresses, "00:11:22:33:44:55"
	PID  int      `json:"pid"`
	// Problem: why the service can't serve the adapter right now ("" if nothing is
	// wrong). One of the Problem* codes; the tray words it in the user's language.
	Problem string `json:"problem,omitempty"`
}

// Status.Problem codes.
const (
	// The USB/IP port is held by another program (another USB/IP server, e.g. usbipd-win).
	ProblemPortBusy = "port_busy"
	// Windows never used the adapter through openmagic: it was given back to Windows
	// until the service starts again.
	ProblemNotUp = "not_up"
	// The adapter's pipes kept failing: it was given back to Windows until the service
	// starts again.
	ProblemPipeFailing = "pipe_failing"
)

func StatusPath() string { return filepath.Join(Dir(), "status.json") }

func LoadStatus() (Status, error) {
	var s Status
	data, err := os.ReadFile(StatusPath())
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(data, &s)
}

func SaveStatus(s Status) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(StatusPath(), data)
}
