package main

// Minimal Win32 bindings for the tray app: no cgo, only lazy-loaded system DLLs.

import (
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	hid      = windows.NewLazySystemDLL("hid.dll")
	setupapi = windows.NewLazySystemDLL("setupapi.dll")

	pRegisterClassExW              = user32.NewProc("RegisterClassExW")
	pCreateWindowExW               = user32.NewProc("CreateWindowExW")
	pDefWindowProcW                = user32.NewProc("DefWindowProcW")
	pDestroyWindow                 = user32.NewProc("DestroyWindow")
	pGetMessageW                   = user32.NewProc("GetMessageW")
	pPeekMessageW                  = user32.NewProc("PeekMessageW")
	pTranslateMessage              = user32.NewProc("TranslateMessage")
	pDispatchMessageW              = user32.NewProc("DispatchMessageW")
	pPostQuitMessage               = user32.NewProc("PostQuitMessage")
	pPostMessageW                  = user32.NewProc("PostMessageW")
	pSetTimer                      = user32.NewProc("SetTimer")
	pKillTimer                     = user32.NewProc("KillTimer")
	pCreatePopupMenu               = user32.NewProc("CreatePopupMenu")
	pAppendMenuW                   = user32.NewProc("AppendMenuW")
	pCheckMenuRadioItem            = user32.NewProc("CheckMenuRadioItem")
	pTrackPopupMenu                = user32.NewProc("TrackPopupMenu")
	pDestroyMenu                   = user32.NewProc("DestroyMenu")
	pSetMenuDefaultItem            = user32.NewProc("SetMenuDefaultItem")
	pSetForegroundWindow           = user32.NewProc("SetForegroundWindow")
	pGetCursorPos                  = user32.NewProc("GetCursorPos")
	pRegisterWindowMessageW        = user32.NewProc("RegisterWindowMessageW")
	pChangeWindowMessageFilterEx   = user32.NewProc("ChangeWindowMessageFilterEx")
	pMessageBoxW                   = user32.NewProc("MessageBoxW")
	pLoadCursorW                   = user32.NewProc("LoadCursorW")
	pLoadIconW                     = user32.NewProc("LoadIconW")
	pShowWindow                    = user32.NewProc("ShowWindow")
	pIsWindow                      = user32.NewProc("IsWindow")
	pIsIconic                      = user32.NewProc("IsIconic")
	pInvalidateRect                = user32.NewProc("InvalidateRect")
	pBeginPaint                    = user32.NewProc("BeginPaint")
	pEndPaint                      = user32.NewProc("EndPaint")
	pGetClientRect                 = user32.NewProc("GetClientRect")
	pGetDC                         = user32.NewProc("GetDC")
	pReleaseDC                     = user32.NewProc("ReleaseDC")
	pFillRect                      = user32.NewProc("FillRect")
	pDrawTextW                     = user32.NewProc("DrawTextW")
	pGetSystemMetrics              = user32.NewProc("GetSystemMetrics")
	pGetSystemMetricsForDpi        = user32.NewProc("GetSystemMetricsForDpi")
	pGetDpiForWindow               = user32.NewProc("GetDpiForWindow")
	pGetDpiForSystem               = user32.NewProc("GetDpiForSystem")
	pSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	pSetProcessDPIAware            = user32.NewProc("SetProcessDPIAware")
	pAdjustWindowRectExForDpi      = user32.NewProc("AdjustWindowRectExForDpi")
	pAdjustWindowRectEx            = user32.NewProc("AdjustWindowRectEx")
	pSetWindowPos                  = user32.NewProc("SetWindowPos")
	pMonitorFromWindow             = user32.NewProc("MonitorFromWindow")
	pGetMonitorInfoW               = user32.NewProc("GetMonitorInfoW")
	pCreateIconIndirect            = user32.NewProc("CreateIconIndirect")
	pDestroyIcon                   = user32.NewProc("DestroyIcon")
	pGetDoubleClickTime            = user32.NewProc("GetDoubleClickTime")
	pSendMessageW                  = user32.NewProc("SendMessageW")
	pEnableWindow                  = user32.NewProc("EnableWindow")
	pSetWindowTextW                = user32.NewProc("SetWindowTextW")
	pIsDialogMessageW              = user32.NewProc("IsDialogMessageW")
	pPrintWindow                   = user32.NewProc("PrintWindow")
	pGetWindowRect                 = user32.NewProc("GetWindowRect")
	pGetSysColor                   = user32.NewProc("GetSysColor")
	pGetSysColorBrush              = user32.NewProc("GetSysColorBrush")
	pSetFocus                      = user32.NewProc("SetFocus")
	pSystemParametersInfoW         = user32.NewProc("SystemParametersInfoW")
	pSystemParametersInfoForDpi    = user32.NewProc("SystemParametersInfoForDpi")
	pAllowSetForegroundWindow      = user32.NewProc("AllowSetForegroundWindow")
	pFindWindowW                   = user32.NewProc("FindWindowW")
	pDrawIconEx                    = user32.NewProc("DrawIconEx")
	pDrawFocusRect                 = user32.NewProc("DrawFocusRect")
	pGetFocus                      = user32.NewProc("GetFocus")
	pGetWindowTextW                = user32.NewProc("GetWindowTextW")
	pGetWindowTextLengthW          = user32.NewProc("GetWindowTextLengthW")
	pGetParent                     = user32.NewProc("GetParent")
	pSetScrollInfo                 = user32.NewProc("SetScrollInfo")
	pGetScrollInfo                 = user32.NewProc("GetScrollInfo")
	pRedrawWindow                  = user32.NewProc("RedrawWindow")
	pIsChild                       = user32.NewProc("IsChild")
	pIsWindowVisible               = user32.NewProc("IsWindowVisible")
	pIsWindowEnabled               = user32.NewProc("IsWindowEnabled")

	pCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	pCreateCompatibleBitmap = gdi32.NewProc("CreateCompatibleBitmap")
	pCreateDIBSection       = gdi32.NewProc("CreateDIBSection")
	pCreateBitmap           = gdi32.NewProc("CreateBitmap")
	pGetDIBits              = gdi32.NewProc("GetDIBits")
	pSelectObject           = gdi32.NewProc("SelectObject")
	pDeleteObject           = gdi32.NewProc("DeleteObject")
	pDeleteDC               = gdi32.NewProc("DeleteDC")
	pBitBlt                 = gdi32.NewProc("BitBlt")
	pCreateFontW            = gdi32.NewProc("CreateFontW")
	pSetTextColor           = gdi32.NewProc("SetTextColor")
	pSetBkMode              = gdi32.NewProc("SetBkMode")
	pCreateSolidBrush       = gdi32.NewProc("CreateSolidBrush")
	pCreatePen              = gdi32.NewProc("CreatePen")
	pGetStockObject         = gdi32.NewProc("GetStockObject")
	pRoundRect              = gdi32.NewProc("RoundRect")
	pEllipse                = gdi32.NewProc("Ellipse")
	pMoveToEx               = gdi32.NewProc("MoveToEx")
	pLineTo                 = gdi32.NewProc("LineTo")
	pCreateRoundRectRgn     = gdi32.NewProc("CreateRoundRectRgn")
	pSelectClipRgn          = gdi32.NewProc("SelectClipRgn")
	pCreateFontIndirectW    = gdi32.NewProc("CreateFontIndirectW")
	pSetBkColor             = gdi32.NewProc("SetBkColor")
	pIntersectClipRect      = gdi32.NewProc("IntersectClipRect")
	pRectangle              = gdi32.NewProc("Rectangle")
	pSetLayout              = gdi32.NewProc("SetLayout")
	pGetTextMetricsW        = gdi32.NewProc("GetTextMetricsW")
	pGetTextFaceW           = gdi32.NewProc("GetTextFaceW")
	pGdiFlush               = gdi32.NewProc("GdiFlush")
	pSetDIBitsToDevice      = gdi32.NewProc("SetDIBitsToDevice")

	comctl32              = windows.NewLazySystemDLL("comctl32.dll")
	pInitCommonControlsEx = comctl32.NewProc("InitCommonControlsEx")
	pSetWindowSubclass    = comctl32.NewProc("SetWindowSubclass")
	pDefSubclassProc      = comctl32.NewProc("DefSubclassProc")
	pRemoveWindowSubclass = comctl32.NewProc("RemoveWindowSubclass")

	pShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")
	pShellExecuteExW  = shell32.NewProc("ShellExecuteExW")

	pGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")
	pAttachConsole    = kernel32.NewProc("AttachConsole")

	pGetUserDefaultUILanguage = kernel32.NewProc("GetUserDefaultUILanguage")
	pCreateActCtxW            = kernel32.NewProc("CreateActCtxW")
	pActivateActCtx           = kernel32.NewProc("ActivateActCtx")

	pHidDGetHidGuid         = hid.NewProc("HidD_GetHidGuid")
	pHidDGetAttributes      = hid.NewProc("HidD_GetAttributes")
	pHidDGetPreparsedData   = hid.NewProc("HidD_GetPreparsedData")
	pHidDFreePreparsedData  = hid.NewProc("HidD_FreePreparsedData")
	pHidDGetInputReport     = hid.NewProc("HidD_GetInputReport")
	pHidDGetSerialNumber    = hid.NewProc("HidD_GetSerialNumberString")
	pHidPGetCaps            = hid.NewProc("HidP_GetCaps")
	pHidPGetUsageValue      = hid.NewProc("HidP_GetUsageValue")
	pHidPGetUsages          = hid.NewProc("HidP_GetUsages")
	pSetupDiGetClassDevsW   = setupapi.NewProc("SetupDiGetClassDevsW")
	pSetupDiEnumDevIfaces   = setupapi.NewProc("SetupDiEnumDeviceInterfaces")
	pSetupDiGetIfaceDetailW = setupapi.NewProc("SetupDiGetDeviceInterfaceDetailW")
	pSetupDiDestroyInfoList = setupapi.NewProc("SetupDiDestroyDeviceInfoList")
)

const (
	wmNull            = 0x0000
	wmCreate          = 0x0001
	wmDestroy         = 0x0002
	wmSize            = 0x0005
	wmPaint           = 0x000F
	wmClose           = 0x0010
	wmQueryEndSession = 0x0011
	wmEraseBkgnd      = 0x0014
	wmEndSession      = 0x0016
	wmGetMinMaxInfo   = 0x0024
	wmDisplayChange   = 0x007E
	wmNcDestroy       = 0x0082
	wmCommand         = 0x0111
	wmTimer           = 0x0113
	wmLButtonUp       = 0x0202
	wmLButtonDblClk   = 0x0203
	wmRButtonUp       = 0x0205
	wmExitSizeMove    = 0x0232
	wmDpiChanged      = 0x02E0
	wmApp             = 0x8000

	csVRedraw = 0x0001
	csHRedraw = 0x0002
	csDblClks = 0x0008

	wsOverlappedWindow = 0x00CF0000
	cwUseDefault       = ^uintptr(0x7FFFFFFF) // (int)0x80000000

	swHide    = 0
	swShow    = 5
	swRestore = 9

	swpNoZOrder   = 0x0004
	swpNoActivate = 0x0010

	mfString    = 0x0000
	mfGrayed    = 0x0001
	mfChecked   = 0x0008
	mfPopup     = 0x0010
	mfSeparator = 0x0800
	mfByCommand = 0x0000

	tpmRightButton = 0x0002
	tpmReturnCmd   = 0x0100
	tpmNoNotify    = 0x0080
	tpmLayoutRTL   = 0x8000

	nimAdd     = 0
	nimModify  = 1
	nimDelete  = 2
	nifMessage = 0x01
	nifIcon    = 0x02
	nifTip     = 0x04
	nifInfo    = 0x10
	niifWarn   = 0x02

	mbOK          = 0x0000
	mbIconWarning = 0x0030
	mbRight       = 0x00080000
	mbRTLReading  = 0x00100000

	smCxSmIcon = 49

	dtCenter     = 0x0001
	dtVCenter    = 0x0004
	dtSingleLine = 0x0020
	dtNoClip     = 0x0100
	dtNoPrefix   = 0x0800
	dtRight      = 0x0002
	dtRTLReading = 0x00020000

	wsExLayoutRTL  = 0x00400000
	wsExToolWindow = 0x00000080
	wsPopup        = 0x80000000
	wsBorder       = 0x00800000
	wmActivate     = 0x0006
	vkReturn       = 0x0D
	vkEscape       = 0x1B
	vkSpace        = 0x20

	transparent        = 1
	psSolid            = 0
	psDash             = 1
	nullBrush          = 5
	nullPen            = 8
	srcCopy            = 0x00CC0020
	fwNormal           = 400
	fwBold             = 700
	defaultCharset     = 1
	antialiasedQuality = 4
	cleartypeQuality   = 5

	idcArrow       = 32512
	idiApplication = 32512

	monitorDefaultToNearest = 2
	msgfltAllow             = 1
	attachParentProcess     = ^uintptr(0) // (DWORD)-1

	dpiAwarenessPerMonitorV2 = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4
)

type point struct{ X, Y int32 }

type rect struct{ Left, Top, Right, Bottom int32 }

type msg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
	Private uint32
}

type wndClassEx struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

type paintStruct struct {
	Hdc         uintptr
	Erase       int32
	RcPaint     rect
	Restore     int32
	IncUpdate   int32
	RgbReserved [32]byte
}

type notifyIconData struct {
	Size            uint32
	Wnd             uintptr
	ID              uint32
	Flags           uint32
	CallbackMessage uint32
	Icon            uintptr
	Tip             [128]uint16
	State           uint32
	StateMask       uint32
	Info            [256]uint16
	TimeoutVersion  uint32
	InfoTitle       [64]uint16
	InfoFlags       uint32
	GUIDItem        windows.GUID
	BalloonIcon     uintptr
}

type iconInfo struct {
	FIcon    int32
	XHotspot uint32
	YHotspot uint32
	HbmMask  uintptr
	HbmColor uintptr
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type bitmapInfo struct {
	Header bitmapInfoHeader
	Colors [1]uint32
}

type minMaxInfo struct {
	Reserved     point
	MaxSize      point
	MaxPosition  point
	MinTrackSize point
	MaxTrackSize point
}

type monitorInfo struct {
	Size    uint32
	Monitor rect
	Work    rect
	Flags   uint32
}

// call calls a Win32 function. Pointer arguments must be converted in the call expression
// itself, uintptr(unsafe.Pointer(&x)): uintptrescapes then keeps x alive and in place until
// the call returns. A uintptr kept in a variable first is just a number to the GC.
//
//go:uintptrescapes
func call(p *windows.LazyProc, args ...uintptr) uintptr {
	r, _, _ := p.Call(args...)
	return r
}

func utf16(s string) *uint16 { return &utf16z(s)[0] }

// utf16z is s as a NUL-terminated UTF-16 string, never empty: a NUL inside s (a mouse
// name, a line from openmagic.exe) would end it there, so it is dropped.
func utf16z(s string) []uint16 {
	u, err := windows.UTF16FromString(s)
	if err != nil {
		u, _ = windows.UTF16FromString(strings.ReplaceAll(s, "\x00", ""))
	}
	if len(u) == 0 {
		u = []uint16{0}
	}
	return u
}

// fromLParam reinterprets an lParam that carries a pointer (WM_GETMINMAXINFO, WM_DPICHANGED).
// Going through a pointer-to-uintptr keeps `go vet` quiet about uintptr→unsafe.Pointer.
func fromLParam[T any](lp uintptr) *T { return *(**T)(unsafe.Pointer(&lp)) }

func rgb(r, g, b uint8) uintptr { return uintptr(r) | uintptr(g)<<8 | uintptr(b)<<16 }

func setUTF16(dst []uint16, s string) {
	u := utf16z(s)
	if len(u) > len(dst) {
		u = u[:len(dst)]
		u[len(u)-1] = 0
	}
	copy(dst, u)
}

func moduleHandle() uintptr { return call(pGetModuleHandleW, 0) }

// createFont makes a Segoe UI font; size is in pixels (character height, like GDI+ em size).
func createFont(px int32, bold bool, quality uintptr) uintptr {
	return createFontFace("Segoe UI", px, bold, quality)
}

// textFont is createFont for user-visible text: the script's font where Segoe UI lacks it.
func textFont(px int32, bold bool) uintptr {
	face := scriptFace()
	if face == "" {
		face = "Segoe UI"
	}
	return createFontFace(face, px, bold, cleartypeQuality)
}

func createFontFace(face string, px int32, bold bool, quality uintptr) uintptr {
	weight := uintptr(fwNormal)
	if bold {
		weight = fwBold
	}
	return call(pCreateFontW, uintptr(-px), 0, 0, 0, weight, 0, 0, 0,
		defaultCharset, 0, 0, quality, 0, uintptr(unsafe.Pointer(utf16(face))))
}

// rtlExStyle adds WS_EX_LAYOUTRTL (mirrored window) for right-to-left languages.
func rtlExStyle(ex uintptr) uintptr {
	if trRTL {
		return ex | wsExLayoutRTL
	}
	return ex
}

// rtlText adds right-to-left reading order to DrawText flags for right-to-left languages.
func rtlText(flags uintptr) uintptr {
	if trRTL {
		return flags | dtRTLReading
	}
	return flags
}

// unmirror switches a DC of a mirrored window back to left-to-right, for pictures that
// must not come out mirrored (the mouse seen from above: left stays left).
func unmirror(dc uintptr) {
	if trRTL && pSetLayout.Find() == nil {
		call(pSetLayout, dc, 0)
	}
}

func drawText(dc uintptr, s string, r rect, flags uintptr) {
	u := utf16z(s)
	if len(u) <= 1 {
		return
	}
	call(pDrawTextW, dc, uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)-1), uintptr(unsafe.Pointer(&r)), flags)
}

func messageBox(hwnd uintptr, text, title string, flags uintptr) uintptr {
	if trRTL {
		flags |= mbRight | mbRTLReading
	}
	return call(pMessageBoxW, hwnd, uintptr(unsafe.Pointer(utf16(text))), uintptr(unsafe.Pointer(utf16(title))), flags)
}

func setDpiAwareness() {
	if pSetProcessDpiAwarenessContext.Find() == nil {
		if call(pSetProcessDpiAwarenessContext, dpiAwarenessPerMonitorV2) != 0 {
			return
		}
	}
	if pSetProcessDPIAware.Find() == nil {
		call(pSetProcessDPIAware)
	}
}

func dpiForWindow(hwnd uintptr) uint32 {
	if hwnd != 0 && pGetDpiForWindow.Find() == nil {
		if d := uint32(call(pGetDpiForWindow, hwnd)); d != 0 {
			return d
		}
	}
	return dpiForSystem()
}

func dpiForSystem() uint32 {
	if pGetDpiForSystem.Find() == nil {
		if d := uint32(call(pGetDpiForSystem)); d != 0 {
			return d
		}
	}
	return 96
}

// windowSizeForStyle converts a client size to a window size for the given styles.
func windowSizeForStyle(cw, ch int32, dpi uint32, style, exStyle uintptr) (int32, int32) {
	r := rect{0, 0, cw, ch}
	if pAdjustWindowRectExForDpi.Find() == nil {
		call(pAdjustWindowRectExForDpi, uintptr(unsafe.Pointer(&r)), style, 0, exStyle, uintptr(dpi))
	} else {
		call(pAdjustWindowRectEx, uintptr(unsafe.Pointer(&r)), style, 0, exStyle)
	}
	return r.Right - r.Left, r.Bottom - r.Top
}

type actCtx struct {
	Size                  uint32
	Flags                 uint32
	Source                *uint16
	ProcessorArchitecture uint16
	LangID                uint16
	AssemblyDirectory     *uint16
	ResourceName          uintptr
	ApplicationName       *uint16
	Module                uintptr
}

// enableVisualStyles activates comctl32 v6 (themed buttons, list boxes and message boxes)
// for this thread without an embedded manifest: shell32.dll carries a ready-made manifest
// resource (ID 124) that depends on Common Controls 6. Failure just leaves classic controls.
func enableVisualStyles() {
	if pCreateActCtxW.Find() != nil {
		return
	}
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return
	}
	const (
		actctxFlagAssemblyDirectoryValid = 0x004
		actctxFlagResourceNameValid      = 0x008
	)
	ac := actCtx{
		Flags:             actctxFlagResourceNameValid | actctxFlagAssemblyDirectoryValid,
		Source:            utf16(dir + `\shell32.dll`),
		AssemblyDirectory: utf16(dir),
		ResourceName:      124,
	}
	ac.Size = uint32(unsafe.Sizeof(ac))
	h := call(pCreateActCtxW, uintptr(unsafe.Pointer(&ac)))
	if h == 0 || h == uintptr(windows.InvalidHandle) {
		return
	}
	var cookie uintptr
	call(pActivateActCtx, h, uintptr(unsafe.Pointer(&cookie))) // kept active for the life of the main thread
}
