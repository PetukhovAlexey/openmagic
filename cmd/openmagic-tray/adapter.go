package main

// The "Bluetooth adapter" page of the settings window: openmagic needs one USB Bluetooth
// adapter for itself. The list comes from `openmagic.exe adapters --json`; "use"/"release"
// run openmagic.exe elevated and report back through %ProgramData%\openmagic\setup-result.json.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

type adapterInfo struct {
	Instance string `json:"instance"`
	Name     string `json:"name"`
	VID      int    `json:"vid"`
	PID      int    `json:"pid"`
	Vendor   string `json:"vendor"`
	WinUSB   bool   `json:"winusb"`
	Selected bool   `json:"selected"`
	Support  string `json:"support"` // "tested" | "likely" | "experimental"
	Note     string `json:"note"`
}

type setupResult struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Time    string `json:"time"`
}

const (
	wmAdapters  = wmApp + 10 // adapter list loaded (wParam = generation)
	wmSetupDone = wmApp + 11 // elevated openmagic.exe exited (wParam = exit code; lParam 1 = no answer in time)

	// setupWait is how long the window waits for the elevated openmagic.exe; it normally
	// finishes in under a minute (a driver switch, then up to ~40 s for Windows).
	setupWait = 3 * time.Minute

	idOK      = 1 // Enter (IsDialogMessage)
	idCancel  = 2 // Esc
	idList    = 101
	idUse     = 110
	idRelease = 111

	wsChild        = 0x40000000
	wsVisible      = 0x10000000
	wsClipChildren = 0x02000000
	wsTabStop      = 0x00010000
	wsGroup        = 0x00020000
	wsVScroll      = 0x00200000
	wsCaption      = 0x00C00000
	wsSysMenu      = 0x00080000
	wsMinimizeBox  = 0x00020000
	wsExClientEdge = 0x00000200
	wsExCtrlParent = 0x00010000

	ssLeft     = 0x0000
	ssNoPrefix = 0x0080
	bsPush     = 0x0000

	lbsNotify           = 0x0001
	lbsNoIntegralHeight = 0x0100
	lbAddString         = 0x0180
	lbResetContent      = 0x0184
	lbSetCurSel         = 0x0186
	lbGetCurSel         = 0x0188
	lbnSelChange        = 1

	wmSetFont        = 0x0030
	wmCtlColorStatic = 0x0138

	colorWindow     = 5
	colorWindowText = 8
	colorHighlight  = 13
	colorBtnFace    = 15
	colorBtnShadow  = 16
	colorGrayText   = 17

	swpNoMove = 0x0002

	mbIconInformation = 0x0040

	spiGetNonClientMetrics = 0x0029

	swpNoSize           = 0x0001
	swShowNoActivate    = 4
	pwRenderFullContent = 2
)

type logFont struct {
	Height, Width, Escapement, Orientation, Weight int32
	Italic, Underline, StrikeOut, CharSet          byte
	OutPrecision, ClipPrecision, Quality, Pitch    byte
	FaceName                                       [32]uint16
}

type nonClientMetrics struct {
	Size                                   uint32
	BorderWidth, ScrollWidth, ScrollHeight int32
	CaptionWidth, CaptionHeight            int32
	CaptionFont                            logFont
	SmCaptionWidth, SmCaptionHeight        int32
	SmCaptionFont                          logFont
	MenuWidth, MenuHeight                  int32
	MenuFont, StatusFont, MessageFont      logFont
	PaddedBorderWidth                      int32
}

type shellExecuteInfo struct {
	Size          uint32
	Mask          uint32
	Hwnd          uintptr
	Verb          *uint16
	File          *uint16
	Parameters    *uint16
	Directory     *uint16
	Show          int32
	InstApp       uintptr
	IDList        uintptr
	Class         *uint16
	KeyClass      uintptr
	HotKey        uint32
	IconOrMonitor uintptr
	Process       windows.Handle
}

type adapterPage struct {
	head, intro, choose, list, note, status uintptr

	adapters []adapterInfo
	loadErr  string
	loading  bool
	loaded   bool
	busy     bool
	started  time.Time
	inner    int32 // text width

	gen     uintptr
	mu      sync.Mutex
	pending struct {
		list []adapterInfo
		err  error
	}
}

var comOnce sync.Once

// adapterSnapshot: the snapshot shows a made-up adapter list instead of asking openmagic.exe.
var adapterSnapshot bool

// adapterMissing: the service has no adapter configured yet (fresh install).
func adapterMissing() bool {
	s, err := config.LoadService()
	return err != nil || strings.TrimSpace(s.Adapter) == ""
}

func openmagicExe() string {
	exe, err := os.Executable()
	if err != nil {
		return "openmagic.exe"
	}
	return filepath.Join(filepath.Dir(exe), "openmagic.exe")
}

// runAdapters runs `openmagic.exe adapters --json` without a console window.
func runAdapters() ([]adapterInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, openmagicExe(), "adapters", "--json")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%v: %s", err, msg)
		}
		return nil, err
	}
	return parseAdapters(out)
}

func parseAdapters(data []byte) ([]adapterInfo, error) {
	var list []adapterInfo
	data = bytes.TrimPrefix(bytes.TrimSpace(data), []byte("\xef\xbb\xbf"))
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	return list, nil
}

// sampleAdapters is what the snapshot shows.
var sampleAdapters = []adapterInfo{
	{Instance: `USB\VID_0A12&PID_0001\5&1A2B3C4D&0&3`, Name: "CSR8510 A10", Vendor: "Cambridge Silicon Radio",
		VID: 0x0A12, PID: 0x0001, WinUSB: true, Selected: true, Support: "tested",
		Note: "Cheap and common. Works well with openmagic."},
	{Instance: `USB\VID_8087&PID_0026\5&1A2B3C4D&0&10`, Name: "Intel(R) Wireless Bluetooth(R)", Vendor: "Intel",
		VID: 0x8087, PID: 0x0026, Support: "experimental",
		Note: "Built-in adapters usually need their vendor driver."},
}

func supportLabel(s string) string {
	switch s {
	case "tested":
		return tr.SupportTested
	case "likely":
		return tr.SupportLikely
	case "experimental":
		return tr.SupportExperimental
	}
	return s
}

func adapterLabel(a adapterInfo) string {
	s := a.Name
	if s == "" {
		s = a.Instance
	}
	if a.Vendor != "" {
		s += " — " + a.Vendor
	}
	if l := supportLabel(a.Support); l != "" {
		s += " (" + l + ")"
	}
	return s
}

// uiFont is the system message font (what dialogs use), already scaled for dpi.
func uiFont(dpi uint32) uintptr { return uiFontStyled(dpi, 0, 1) }

// uiFontStyled is uiFont with another weight (0 = as is) and size factor.
func uiFontStyled(dpi uint32, weight int32, size float64) uintptr {
	var m nonClientMetrics
	m.Size = uint32(unsafe.Sizeof(m))
	ok := false
	if pSystemParametersInfoForDpi.Find() == nil {
		ok = call(pSystemParametersInfoForDpi, spiGetNonClientMetrics, uintptr(m.Size), uintptr(unsafe.Pointer(&m)), 0, uintptr(dpi)) != 0
	}
	if !ok && call(pSystemParametersInfoW, spiGetNonClientMetrics, uintptr(m.Size), uintptr(unsafe.Pointer(&m)), 0) != 0 {
		sys := dpiForSystem()
		m.MessageFont.Height = int32(int64(m.MessageFont.Height) * int64(dpi) / int64(sys))
		ok = true
	}
	if ok {
		lf := m.MessageFont
		if face := scriptFace(); face != "" {
			lf.FaceName = [32]uint16{}
			setUTF16(lf.FaceName[:], face)
		}
		lf.Height = int32(float64(lf.Height)*size + 0.5*float64(sign(lf.Height)))
		if weight != 0 {
			lf.Weight = weight
		}
		if f := call(pCreateFontIndirectW, uintptr(unsafe.Pointer(&lf))); f != 0 {
			return f
		}
	}
	return textFont(int32(9*size*float64(dpi)/72+0.5), weight >= fwBold)
}

func sign(v int32) int32 {
	if v < 0 {
		return -1
	}
	return 1
}

// measureText sets r to the size of text wrapped to r.Right (0 = single line) in the DC's font.
func measureText(dc uintptr, text string, r *rect) {
	flags := uintptr(0x0400 /* DT_CALCRECT */ | dtNoPrefix | 0x0040 /* DT_EXPANDTABS */)
	if r.Right > 0 {
		flags |= 0x0010 // DT_WORDBREAK
	} else {
		flags |= dtSingleLine
	}
	u := utf16z(text) // never empty: u[0] is there
	call(pDrawTextW, dc, uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)-1), uintptr(unsafe.Pointer(r)), rtlText(flags))
}

// fitText puts text into control h, wrapped to width in font, and returns its height.
func fitText(owner, h, font uintptr, text string, width int32) int32 {
	dc := call(pGetDC, owner)
	old := call(pSelectObject, dc, font)
	m := text
	if m == "" {
		m = " "
	}
	r := rect{0, 0, width, 0}
	measureText(dc, m, &r)
	call(pSelectObject, dc, old)
	call(pReleaseDC, owner, dc)
	call(pSetWindowTextW, h, uintptr(unsafe.Pointer(utf16(text))))
	return r.Bottom - r.Top
}

func boolArg(b bool) uintptr {
	if b {
		return 1
	}
	return 0
}

func sysColor(i uintptr) color {
	c := call(pGetSysColor, i)
	return color{uint8(c), uint8(c >> 8), uint8(c >> 16)}
}

// ---- the page ----

func (w *settingsWindow) createAdapterPage(child func(class, text string, style, id uintptr) uintptr) {
	a := &w.ad
	a.head = child("STATIC", tr.NavAdapter, ssLeft|ssNoPrefix, 0)
	a.intro = child("STATIC", tr.WizardIntro, ssLeft|ssNoPrefix, 0)
	a.choose = child("STATIC", tr.WizardChoose, ssLeft|ssNoPrefix, 0)
	a.list = call(pCreateWindowExW, wsExClientEdge, uintptr(unsafe.Pointer(utf16("LISTBOX"))), 0,
		wsChild|wsTabStop|wsGroup|wsVScroll|lbsNotify|lbsNoIntegralHeight, 0, 0, 10, 10, w.host, idList, moduleHandle(), 0)
	a.note = child("STATIC", "", ssLeft|ssNoPrefix, 0)
	a.status = child("STATIC", "", ssLeft|ssNoPrefix, 0)
}

func (w *settingsWindow) adapterControls() []uintptr {
	a := &w.ad
	return []uintptr{a.head, a.intro, a.choose, a.list, a.note, a.status}
}

// selectedName is the adapter openmagic uses, once the list is loaded.
func (a *adapterPage) selectedName() string {
	for _, x := range a.adapters {
		if x.Selected {
			return x.Name
		}
	}
	return ""
}

func (a *adapterPage) empty() bool { return !a.loading && len(a.adapters) == 0 }

func (a *adapterPage) statusText() string {
	switch {
	case a.busy:
		return tr.WizardBusy
	case a.loading:
		return tr.WizardLoading
	case len(a.adapters) == 0:
		if a.loadErr != "" {
			return tr.WizardNone + "\n" + a.loadErr
		}
		return tr.WizardNone
	}
	return ""
}

// layoutAdapter places the page at (x, y) and returns its bottom edge.
func (w *settingsWindow) layoutAdapter(x, y, pageW int32) int32 {
	a := &w.ad
	s := w.s96
	_, lineH := w.measure("Ag", 0, w.font)
	inner := min(pageW, s(640))
	a.inner = inner
	h := fitText(w.hwnd, a.head, w.bold, tr.NavAdapter, inner)
	place(a.head, x, y, inner, h)
	y += h + s(10)
	h = fitText(w.hwnd, a.intro, w.font, tr.WizardIntro, inner)
	place(a.intro, x, y, inner, h)
	y += h + s(14)

	sh := fitText(w.hwnd, a.status, w.font, a.statusText(), inner)
	_, bh := w.measure(tr.WizardBusy, inner, w.font)
	sh = max(sh, bh, lineH)
	if a.empty() { // nothing to choose from: the status takes the list's place
		place(a.status, x, y, inner, sh)
	}
	ch := fitText(w.hwnd, a.choose, w.font, tr.WizardChoose, inner)
	place(a.choose, x, y, inner, ch)
	y += ch + s(4)
	lh := 5*lineH + s(8)
	place(a.list, x, y, inner, lh)
	y += lh + s(6)
	nh := lineH
	for _, ad := range a.adapters {
		_, h := w.measure(ad.Note, inner, w.font)
		nh = max(nh, h)
	}
	nh = min(nh, 6*lineH)
	place(a.note, x, y, inner, nh)
	y += nh + s(8)
	if !a.empty() {
		place(a.status, x, y, inner, sh)
	}
	return y + sh
}

// adapterUpdate refreshes texts, visibility and enabled states after a state change.
func (w *settingsWindow) adapterUpdate() {
	a := &w.ad
	claimed := false
	for _, x := range a.adapters {
		if x.WinUSB || x.Selected {
			claimed = true
		}
	}
	idle := !a.busy && !a.loading
	call(pEnableWindow, w.use, boolArg(idle && len(a.adapters) > 0))
	call(pEnableWindow, w.release, boolArg(idle && claimed))
	call(pEnableWindow, w.close, boolArg(!a.busy))
	call(pEnableWindow, w.nav, boolArg(!a.busy))
	call(pEnableWindow, a.list, boolArg(idle))
	if w.page != pageAdapter {
		return
	}
	w.layout()
	show := swShowNoActivate
	if a.empty() {
		show = swHide
	}
	for _, h := range []uintptr{a.choose, a.list, a.note} {
		call(pShowWindow, h, uintptr(show))
	}
	w.updateNote()
	call(pInvalidateRect, w.nav, 0, 1) // the adapter entry's second line
}

func (w *settingsWindow) selectedAdapter() int {
	i := int(int32(call(pSendMessageW, w.ad.list, lbGetCurSel, 0, 0)))
	if i < 0 || i >= len(w.ad.adapters) {
		return -1
	}
	return i
}

func (w *settingsWindow) updateNote() {
	note := ""
	if i := w.selectedAdapter(); i >= 0 {
		note = w.ad.adapters[i].Note
	}
	fitText(w.hwnd, w.ad.note, w.font, note, w.ad.inner)
}

// adapterReload fetches the adapter list in the background (posts wmAdapters).
func (w *settingsWindow) adapterReload() {
	a := &w.ad
	a.gen++
	gen, hwnd := a.gen, w.hwnd
	a.loading = true
	w.adapterUpdate()
	if adapterSnapshot {
		a.pending.list, a.pending.err = sampleAdapters, nil
		call(pPostMessageW, hwnd, wmAdapters, gen, 0)
		return
	}
	go func() {
		list, err := runAdapters()
		a.mu.Lock()
		a.pending.list, a.pending.err = list, err
		a.mu.Unlock()
		call(pPostMessageW, hwnd, wmAdapters, gen, 0)
	}()
}

func (w *settingsWindow) setAdapters(list []adapterInfo, err error) {
	a := &w.ad
	a.loading, a.loaded = false, err == nil // a failed load is tried again on the next visit
	a.adapters = list
	a.loadErr = ""
	if err != nil {
		a.adapters = nil
		a.loadErr = err.Error()
	}
	call(pSendMessageW, a.list, lbResetContent, 0, 0)
	sel := 0
	for i, x := range a.adapters {
		call(pSendMessageW, a.list, lbAddString, 0, uintptr(unsafe.Pointer(utf16(adapterLabel(x)))))
		if x.Selected {
			sel = i
		}
	}
	if len(a.adapters) > 0 {
		call(pSendMessageW, a.list, lbSetCurSel, uintptr(sel), 0)
	}
	w.adapterUpdate()
}

// ---- elevated actions ----

func quoteArg(s string) string {
	// CommandLineToArgvW rules: backslashes before a quote (and the closing one) are doubled.
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for _, r := range s {
		switch r {
		case '\\':
			slashes++
			continue
		case '"':
			b.WriteString(strings.Repeat(`\`, 2*slashes+1))
		default:
			b.WriteString(strings.Repeat(`\`, slashes))
		}
		slashes = 0
		b.WriteRune(r)
	}
	b.WriteString(strings.Repeat(`\`, 2*slashes))
	b.WriteByte('"')
	return b.String()
}

func (w *settingsWindow) runElevated(params string) {
	a := &w.ad
	if a.busy || a.loading {
		return
	}
	comOnce.Do(func() { windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE) })
	exe := openmagicExe()
	sei := shellExecuteInfo{
		Mask:       0x00000040 | 0x00008000, // SEE_MASK_NOCLOSEPROCESS | SEE_MASK_NO_CONSOLE
		Hwnd:       w.hwnd,
		Verb:       utf16("runas"),
		File:       utf16(exe),
		Parameters: utf16(params),
		Directory:  utf16(filepath.Dir(exe)),
		Show:       swHide,
	}
	sei.Size = uint32(unsafe.Sizeof(sei))
	a.busy = true
	a.started = time.Now()
	w.adapterUpdate()
	r, _, err := pShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	if r == 0 {
		a.busy = false
		w.adapterUpdate()
		if !errors.Is(err, windows.ERROR_CANCELLED) {
			messageBox(w.hwnd, tr.StartFailed+err.Error(), tr.NavAdapter, mbOK|mbIconWarning)
		}
		return
	}
	h, hwnd := sei.Process, w.hwnd
	go func() {
		code, late := uint32(0), uintptr(0)
		if h != 0 {
			if ev, _ := windows.WaitForSingleObject(h, uint32(setupWait/time.Millisecond)); ev == uint32(windows.WAIT_TIMEOUT) {
				late = 1 // it may still finish: the list shows the outcome when read again
			} else {
				windows.GetExitCodeProcess(h, &code)
			}
			windows.CloseHandle(h)
		}
		call(pPostMessageW, hwnd, wmSetupDone, uintptr(code), late)
	}()
}

func readSetupResult(since time.Time) (setupResult, bool) {
	path := filepath.Join(config.Dir(), "setup-result.json")
	var r setupResult
	data, err := os.ReadFile(path)
	if err != nil {
		return r, false
	}
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &r) != nil {
		return r, false
	}
	t, err := time.Parse(time.RFC3339, r.Time)
	if err != nil {
		fi, err := os.Stat(path)
		if err != nil {
			return r, false
		}
		t = fi.ModTime()
	}
	// RFC3339 may drop fractions of a second: allow that much slack.
	if t.Before(since.Add(-time.Second)) {
		return r, false
	}
	return r, true
}

func resultText(code string) (string, bool) {
	switch code {
	case "ok":
		return tr.ResOK, true
	case "released":
		return tr.ResReleased, true
	case "no_usbip":
		return tr.ResNoUSBIP, false
	case "not_found":
		return tr.ResNotFound, false
	case "bind_failed":
		return tr.ResBindFailed, false
	case "hci_failed":
		return tr.ResHCI, false
	case "no_windows_adapter":
		return tr.ResNoWindowsAdapter, false
	}
	return tr.ResGeneric, false // not_admin, internal, anything new
}

func (w *settingsWindow) setupDone(exitCode uint32, late bool) {
	a := &w.ad
	a.busy = false
	res, ok := readSetupResult(a.started)
	var text string
	good := false
	switch {
	case late && !ok:
		text = tr.SetupTimeout
		a.loaded = false // read the list again on the next visit
	case !ok:
		text = fmt.Sprintf(tr.ResExitCode, int32(exitCode))
	default:
		text, good = resultText(res.Code)
		if res.OK && (res.Code == "ok" || res.Code == "released") {
			good = true
		} else if !res.OK {
			good = false
		}
		if m := strings.TrimSpace(res.Message); m != "" {
			text += "\n\n" + tr.Details + m
		}
	}
	icon := uintptr(mbIconWarning)
	if good {
		icon = mbIconInformation
	}
	w.adapterUpdate()
	messageBox(w.hwnd, text, tr.NavAdapter, mbOK|icon)
	if setWin != w || call(pIsWindow, w.hwnd) == 0 {
		return
	}
	if good {
		w.adapterReload()
	}
}

func (w *settingsWindow) adapterCommand(id uintptr) {
	switch id {
	case idUse:
		if i := w.selectedAdapter(); i >= 0 && !w.ad.busy && !w.ad.loading {
			w.runElevated("use " + quoteArg(w.ad.adapters[i].Instance))
		}
	case idRelease:
		w.runElevated("release")
	}
}
