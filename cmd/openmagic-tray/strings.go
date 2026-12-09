package main

import (
	"reflect"
	"sort"

	"golang.org/x/sys/windows/registry"
)

// All user-visible strings: one table per language, each in its own strings_<code>.go file
// that registers itself. See initLang for how the language is chosen.

type texts struct {
	// Menu.
	Settings, Sensor, Exit      string
	AutostartFailed, SaveFailed string
	ReadFailed                  string // settings.json could not be read

	// Settings window.
	SettingsTitle, Decimal, MM, Sec, None              string
	HeadScroll, HeadGestures, HeadZones                string
	HeadFilter, HeadSurface                            string
	Speed, SpeedHint                                   string
	Invert, InvertHint                                 string
	Inertia, InertiaHint, InertiaLen, InertiaLenHint   string
	ScrollZone, ZoneCenter, ZoneAnywhere               string
	MiddleClick, MiddleClickHint                       string
	Swipe, SwipeBackForward, SwipeDesktops, SwipeOff   string
	SwipeUp                                            string
	ScrollStrip, ScrollStripHint                       string
	FreeStrip, FreeStripHint                           string
	MiddleStrip, MiddleStripHint                       string
	PalmRatio, PalmRatioHint                           string
	Deadzone, DeadzoneHint                             string
	SwipeDistance, SwipeDistanceHint                   string
	Autostart                                          string
	AutostartMissing                                   string // the installer's HKLM Run entry is gone
	LangAuto                                           string // language list: follow Windows
	LegendAnywhere, LegendTouches, LiveOff             string
	Defaults, SettingsClose, ConfirmDefaults, NotSetUp string

	// Settings window: the list on the left and the mouse page.
	NavAdapter, NavGeneral        string // list entries and page headings
	AdapterSetUp, AdapterNotSetUp string // second line of the adapter entry
	GeneralSub                    string // second line of the general entry
	NoMice, NoMiceHint            string // no mouse paired: list entry, page text
	MouseOff, MouseUnpaired       string // second line of a mouse: not connected / not paired
	MouseName, MouseIcon          string // name box and icon picker labels
	CopyFrom, CopyDefault         string // button, menu item: the defaults for new mice
	SaveDefault                   string // menu item: these settings become the defaults
	Language                      string // general page

	// Who drives a mouse: the mouse page's banner and the tooltip.
	BannerOpenmagic, BannerOff        string
	BannerWindows                     string // followed by one of the three causes
	BannerNoAdapter, BannerNoService  string
	BannerOtherAdapter, ChooseAdapter string
	EditAnyway, SettingsLocked        string // settings of a mouse openmagic does not drive
	TipWindows                        string // tooltip: connected to Windows, not openmagic
	ServiceProblem                    string // label before what keeps the service from working
	ProblemPortBusy, ProblemNotUp     string // config.Problem* codes in status.json
	ProblemPipeFailing                string

	// About the mouse (model, colour, firmware…) and its battery forecast.
	AboutCharges, AboutFirmware    string // %s = port; %s = version
	ColourWhite, ColourBlack       string
	AboutBattery, AboutLast        string // %d = percent; %s = when
	JustNow, MinutesAgo, HoursAgo  string // %d
	LeftDays, LeftHours            string // %d: battery forecast
	ChargeHint                     string // %s = port
	NotSupported, NotSupportedLong string // the first Magic Mouse (2009)
	LowSoon                        string // balloon: %s = time left

	// Tooltip and balloon.
	NotConnected, Charged, Charging string
	LowBattery                      string // %d = percent

	// Battery errors.
	InternalError, NoAnswer string

	// Sensor window.
	SensorTitle, Front                     string
	BtnLeft, BtnRight, BtnMiddle           string
	BtnBack, BtnForward                    string
	NoService                              string // %d = port
	WaitingMouse                           string
	ButtonsLine                            string // %s = mouse buttons, %s = Windows buttons
	MouseMove, Wheel, Leads                string // Wheel: %d %d; Leads: %s finger, %s axis
	AxisV, AxisH, Gesture, Legend          string
	EvMiddle, EvSwipeLeft, EvSwipeRight    string // gesture events (E lines of the monitor)
	EvSwipeUp, EvSwipeDown                 string
	NoWindow, EmptyWindow, GetDIBitsFailed string

	// Adapter page.
	WizardIntro, WizardChoose             string
	WizardLoading, WizardNone, WizardBusy string
	SupportTested, SupportLikely          string
	SupportExperimental                   string
	WizardUse, WizardRelease              string
	StartFailed                           string
	ResOK, ResReleased, ResNoUSBIP        string
	ResNotFound, ResBindFailed, ResHCI    string
	ResNoWindowsAdapter, ResGeneric       string
	ResExitCode                           string // %d = exit code
	Details                               string
	SetupTimeout                          string // the elevated openmagic.exe did not finish in time
}

type language struct {
	Code, Name string // Name in the language itself, for the settings window
	RTL        bool   // right-to-left: windows are mirrored
	T          *texts
}

// languages in registration order is undefined (init order of files); sorted on use.
var languages = map[string]*language{}

func registerLanguage(code, name string, rtl bool, t *texts) {
	fillMissing(t)
	languages[code] = &language{code, name, rtl, t}
}

// fillMissing copies English into every string a translation leaves empty, so a missing
// translation never shows up blank. textsEN is a package variable: it is initialised before
// any init function runs, whatever the file order.
func fillMissing(t *texts) {
	if t == &textsEN {
		return
	}
	v, en := reflect.ValueOf(t).Elem(), reflect.ValueOf(&textsEN).Elem()
	for i := 0; i < v.NumField(); i++ {
		if f := v.Field(i); f.Kind() == reflect.String && f.String() == "" {
			f.SetString(en.Field(i).String())
		}
	}
}

// languageCodes lists the registered languages: English first, then sorted by code.
func languageCodes() []string {
	codes := make([]string, 0, len(languages))
	for c := range languages {
		if c != "en" {
			codes = append(codes, c)
		}
	}
	sort.Strings(codes)
	if _, ok := languages["en"]; ok {
		codes = append([]string{"en"}, codes...)
	}
	return codes
}

// tr is the active language; set once in main before any window or goroutine starts.
var (
	tr      = &textsEN
	trCode  = "en"
	trRTL   = false
	langKey = `Software\openmagic`
)

// The six official languages of the United Nations; Windows primary language IDs
// (LANGID & 0x3FF). Chinese is Simplified, as at the UN.
var primaryLang = map[uint16]string{
	0x01: "ar", 0x04: "zh-Hans", 0x09: "en", 0x0A: "es", 0x0C: "fr", 0x19: "ru",
}

// windowsLanguage maps the Windows UI language to a translation code ("" if none).
func windowsLanguage() string {
	if pGetUserDefaultUILanguage.Find() != nil {
		return ""
	}
	id := uint16(call(pGetUserDefaultUILanguage))
	return primaryLang[id&0x3FF]
}

// chosenLanguage: the user's choice in the settings window ("" = as in Windows).
func chosenLanguage() string {
	k, err := registry.OpenKey(registry.CURRENT_USER, langKey, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	v, _, _ := k.GetStringValue("Language")
	return v
}

func setChosenLanguage(code string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, langKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if code == "" {
		if err := k.DeleteValue("Language"); err != nil && err != registry.ErrNotExist {
			return err
		}
		return nil
	}
	return k.SetStringValue("Language", code)
}

// initLang picks the language: the --lang override, else the choice in the settings
// window, else the Windows UI language, else English.
func initLang(override string) {
	choice := chosenLanguage()
	if override != "" {
		choice = override
	}
	if l := languages[resolveLanguage(choice)]; l != nil {
		tr, trCode, trRTL = l.T, l.Code, l.RTL
	}
}

// resolveLanguage is the language a choice ("" = as in Windows) ends up as.
func resolveLanguage(choice string) string {
	for _, code := range []string{choice, windowsLanguage(), "en"} {
		if _, ok := languages[code]; ok {
			return code
		}
	}
	return "en"
}

// scriptFace is the font for Chinese: font linking could pick Japanese glyph forms of
// Han characters. "" keeps the system font.
func scriptFace() string {
	switch trCode {
	case "zh-Hans":
		return "Microsoft YaHei UI"
	}
	return ""
}
