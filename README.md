<p align="center"><img src="installer/logo.png" width="64" alt=""></p>

# openmagic

Apple **Magic Mouse 2** (Lightning) — and, not yet tested on real hardware, **Magic Mouse with USB‑C** — on Windows: smooth high‑resolution
scrolling with inertia, a palm filter, middle click and two‑finger gestures, battery level in the tray —
free and open source, through Windows' own Bluetooth stack, **without a kernel driver of its own**.

The mouse remains a real HID mouse: it works in elevated windows, on the UAC prompt and on the lock
screen, before anyone logs in. Your other Bluetooth devices keep working (except a headset's microphone, see
[limitations](#limitations)).

**Status: beta (0.9).** Used daily on one setup: Magic Mouse 2 (Lightning) with a
Broadcom BCM20702 USB dongle (0a5c:218c) on Windows 11. An
[Intel AX211 native-service setup](#tested-intel-ax211-native-service-setup) was also tested on one
physical PC. Other adapters and the USB-C mouse remain untested. Please
[report](https://github.com/PetukhovAlexey/openmagic/issues) how it
went, ideally with a [recorded session](#command-line).

**Needs a USB Bluetooth adapter**, including built-in modules connected over USB. A Broadcom or
CSR dongle is the safe choice for the generic-driver path; Intel, Realtek and MediaTek modules remain
experimental. The tested AX211 setup uses the existing Intel driver on the virtual adapter, with no
dongle or separate firmware download. Your other Bluetooth devices keep using the same adapter.

**Download:** `openmagic-setup-<version>.exe` from [Releases](https://github.com/PetukhovAlexey/openmagic/releases)
(installs usbip-win2 and openmagic), or `openmagic-<version>.msi` if usbip-win2 is already installed.

| Gesture | Action |
|---|---|
| One finger in the middle strip, where a wheel would be | Scroll, vertical and horizontal, with inertia after a flick. Outside the strip a finger does nothing — a resting hand never scrolls (switchable) |
| Click with a finger in the centre strip | Middle button (other fingers may rest on the mouse) |
| Two fingers left / right | Back / Forward, or switch virtual desktops |
| Two fingers up | Task View |

**In the tray**, each connected mouse has its own icon: its battery percentage, red at 20% and below,
with an optional small symbol (star, heart, …) to tell several mice apart. The tooltip adds an estimate
of how long the charge will last and who drives the mouse right now: openmagic (scrolling and gestures)
or Windows directly (a plain mouse). The battery is read straight from Windows, so it shows even when
openmagic doesn't drive the mouse.

**The settings window** (double‑click the icon, or *openmagic* in the Start menu) has a page per paired
mouse — its name, tray symbol, model and colour, speed, direction, coasting, gestures, the zones of the
touch surface (scroll strip, its free middle, middle‑click zone) drawn over a live picture of your
touches, and the palm‑filter thresholds — plus pages for the Bluetooth adapter and general options.
Changes apply at once. Settings belong to the mouse (by its Bluetooth address), so they survive pairing
it again; while Windows drives a mouse, its settings are read‑only because they don't apply.

Several Magic Mice can be connected at the same time, each with its own settings.

The tray speaks the six official languages of the United Nations: English, Русский, Français,
Español, العربية (mirrored right‑to‑left) and 简体中文 — as in Windows, or chosen in the settings
window. A translation is one file, `cmd/openmagic-tray/strings_<code>.go`; missing strings fall back
to English.

## At a glance

| | openmagic |
|---|---|
| Price, licence | free, MIT, source code open |
| Kernel driver | none of its own: Microsoft's WinUSB + usbip-win2's Microsoft‑signed driver |
| Scrolling | high‑resolution wheel (1/8 notch), inertia, palm rejection tuned on recorded real use |
| Works on UAC / lock screen | yes (real HID input, not injected events) |
| Other Bluetooth devices on the same adapter | keep working; headset microphone (HFP) not yet ([limitations](#limitations)) |
| Adapters | USB adapters; see [adapter support](#adapter-support) |
| Windows | 10 version 2004 or later, 11; x64 |

## How it works

Windows only delivers an input report whose length matches the HID descriptor exactly. The Magic
Mouse's touch reports have a variable length, so Windows drops them: no scrolling. A kernel driver of
one's own could fix that inside Windows; openmagic sits between the adapter and Windows instead:

```
mouse ── Bluetooth ── USB adapter ── WinUSB ── openmagic service ── USB/IP ── usbip-win2 ── Windows
                                                   (127.0.0.1)          (Microsoft-signed driver)
```

1. The USB Bluetooth adapter is bound to Microsoft's in‑box **WinUSB** driver; the openmagic service
   (LocalSystem) owns it.
2. The service hands the adapter back to Windows as a virtual USB device through
   [usbip-win2](https://github.com/vadimgrn/usbip-win2). For Windows it is an ordinary Bluetooth
   adapter: pairing, audio, keyboards work as before.
3. Every packet passes through unchanged except the Magic Mouse's: the service switches the touch
   sensor on (the command Linux's `hid-magicmouse` sends), turns touches into a standard mouse report
   with a high‑resolution wheel, and adds gestures.
4. So that Windows understands that report, the mouse's HID descriptor in Windows' SDP cache gets a
   wheel, a horizontal wheel, five buttons and a small keyboard collection. Apple's original descriptor is
   put back whenever openmagic lets go of the adapter, and on uninstall.

Bluetooth encryption is done by the adapter, so the service sees HID traffic in clear. Nothing leaves the
machine: both of its ports listen on 127.0.0.1 only, and it has no network or telemetry code. The USB/IP
port is bound exclusively and accepts only connections from the Windows kernel (usbip-win2's driver,
process 4): another program on the machine cannot take the adapter. `%ProgramData%\openmagic` is
writable only by administrators and the service, except `settings.json`, which the tray edits; the
service runs Windows tools by their full System32 path.

## Why it is reliable — the strategy

openmagic's design goal is that **trying it is never risky**: either it works, or the machine ends up
exactly as before. Every part that could fail is either checked up front, rolled back automatically, or
repaired by the service while running.

**1. Nothing of ours runs in the kernel.** The drivers involved are Microsoft's WinUSB,
usbip-win2's Microsoft‑signed drivers and Windows' existing Bluetooth adapter driver (including Intel's
in the tested AX211 setup). A bug in openmagic can stop the service; it
cannot crash Windows. No test‑signing mode, Secure Boot and HVCI stay on.

**2. Adapter hand‑over is checked and reversible.** The settings window's Bluetooth adapter page lists the USB Bluetooth adapters
with a support level. When you pick one, `openmagic use`:
- switches it to WinUSB;
- **probes it**: resets it and reads its version with plain HCI commands, i.e. without any vendor driver.
  An adapter that needs vendor firmware fails here and is given back to Windows immediately;
- starts the service and **waits up to 40 s for Windows to bring the adapter up** through openmagic; if
  that does not happen, the original driver is restored automatically.

`openmagic release` (or the button on the adapter page) gives the adapter back at any time; uninstalling
does it too and restores Apple's descriptor. An adapter that is unplugged at that moment goes back to
Windows' driver the next time it is plugged in. If the service cannot keep the adapter (for example
another program holds the USB/IP port), it gives the adapter back to Windows before stopping.
If Windows returns restart-required (`3010`) during release or rollback, restoration is still pending:
openmagic reports `restart_needed`, not a restored or ready adapter. Restart Windows before checking
Bluetooth again; the adapter remains tracked for cleanup rather than being forgotten as restored.

**3. Known failure modes are repaired while running.** All but the last three rows were hit on real
hardware during development (the last three are handled by design and still need field reports); each has a fix in the service:

| Failure | What the service does |
|---|---|
| Windows suspends the USB adapter after ~10 s idle; through USB/IP it can't wake up, the mouse freezes | Forbids selective suspend on the virtual adapter on every attach |
| WinUSB can't cancel one read without cancelling all of them; Windows stops reading | Reads each endpoint continuously itself and serves Windows from a queue |
| Windows drops the USB/IP connection and opens a new one while a send blocks | Sends time out after 3 s; a dead connection is replaced, a live one is never stolen |
| Several pending attach attempts in usbip-win2 take the adapter from each other | Refuses a second import while a session is alive, as Linux usbip does |
| After an aborted shutdown usbip-win2's virtual controller stops polling the device (code 43) | Detects a session with no requests for 10 s and restarts the virtual controller |
| Windows lets go of the adapter, or the service stops, while the mouse is connected; the mouse then won't reconnect by itself, and on Windows' own driver Windows may even drop the pairing | Closes Bluetooth links cleanly before letting go and before the service exits |
| A reinstall finds the adapter already back on Windows' driver; the mouse's patched descriptor then breaks it | Keeps the patched descriptor only while it owns the adapter: restores Apple's as soon as the adapter is lost, and forgets an adapter that is back on a Windows driver |
| Pairing the mouse again rewrites Windows' SDP cache | Re-applies the descriptor when the mouse connects and restarts its HID device |
| The service crashes or stops with an error | Windows restarts it after 1 s; a crash loop backs off to 10 s; the tray keeps working |
| The adapter is unplugged, or the machine sleeps | Reopens the adapter and re‑attaches it when it returns |

**4. Gestures are tuned on recorded real use**, not guessed. The palm filter compares the finger's path
with the mouse's own movement over the same 100 ms (fingers resting on a moving mouse barely slide over
its surface, a scrolling finger travels several times more), and the scroll strip covers where
scrolling actually happened in touch recordings made during development. Every threshold can be
changed in the settings window. `openmagic run --trace` (or an empty `trace` file in
`%ProgramData%\openmagic`) records touches for tuning on your hand; the sensor view shows what the
filter sees live.

**5. Tested.** Unit tests cover the touch decoder, clicks, swipes, the scroll strip (a finger sliding
in, scrolling on the move, a resting index finger drifting), two mice at once, per‑mouse settings, the
SDP record codec against a real Magic Mouse record (byte for byte) and the battery forecast. The
GitHub workflow builds and tests every push. `openmagic doctor` prints everything needed to diagnose a
report from someone else's machine.

**6. Small and auditable.** Pure Go, no cgo, one dependency (`golang.org/x/sys`). The service is about
six thousand lines; the protocol paths are commented with where each rule comes from.

## Adapter support

The default `openmagic use` probe checks whether the adapter works without its vendor driver. Windows'
**generic** Bluetooth driver does not load vendor firmware patches, so ROM-firmware adapters are the
safest choice. The native-service AX211 observation below uses an existing vendor driver on the virtual
adapter instead; the automatic `use` probe is unchanged and may still reject a cold AX211.

| Adapter | Support |
|---|---|
| Broadcom BCM20702 (`0A5C:218C`) | tested |
| Other Broadcom, CSR8510 (`0A12:0001`) and similar ROM‑firmware dongles | should work |
| Intel AX211 (`8087:0033`) | one tested native-service setup with the existing Intel driver on the virtual adapter; see below |
| Intel, Realtek, MediaTek, Qualcomm — most built‑in laptop modules and new BT 5.x dongles | experimental: they usually need their vendor driver to load firmware. openmagic probes and rolls back automatically if they don't work |

On a laptop whose built‑in adapter is not supported, a cheap Broadcom or CSR USB dongle works; the
built‑in adapter can then be left to Windows. Reports for other adapters are very welcome — please attach
`openmagic doctor`.

### Tested Intel AX211 native-service setup

This is one tested physical PC, **not universal Intel or adapter compatibility**:

| Component | Tested configuration |
|---|---|
| PC and OS | Surface Laptop 6 for Business; Windows 11 Enterprise x64, build 26300.10251 |
| Bluetooth controller | Built-in USB Intel AX211 (`8087:0033`); installed Intel driver 24.90.0.3 |
| Mouse | Lightning Magic Mouse 2, Bluetooth `004C:0269` |
| USB/IP driver | Official upstream usbip-win2 0.9.8.1; Microsoft-signed `usbip2_ude.sys/.cat` and `usbip2_filter.sys/.cat` |
| Windows protections | Secure Boot and Memory Integrity enabled |

The physical Intel adapter stays on Microsoft's in-box **WinUSB**. Windows attaches its USB/IP virtual
counterpart using the **existing Intel driver (`BTHUSB` + `ibtusb`)**, not generic `BTHUSB` alone.
No dongle or separately downloaded firmware image was used. The service uses Windows **Automatic**
startup, and the per-user tray starts through the normal Run entry; no custom repair or driver-swapping
scheduled task remains.

A cold WinUSB `openmagic use` attempt initially failed at `HCI_Reset` (`0x0C03`, status `0x01`).
Bumble documents Intel bootloader behavior, but its cold firmware loader did not support this exact
variant (27), so it loaded no additional firmware image. After a controlled controller reset and a
BOOTLOADER check with the existing Bumble utility, **starting the service alone** initialized the
controller through the virtual Intel driver, authenticated the mouse and enabled its touch sensor.
That successful test did not run `use` or perform a warm driver swap.

Plain service stop/start then worked while the physical adapter remained on WinUSB. A subsequent
**full PC restart** also brought up the service and virtual Intel driver automatically, with mouse
authentication and touch enable observed; scrolling and two-finger desktop switching were confirmed
in actual use. The controlled reset, service restarts and that one full reboot are distinct tests:
**sleep/wake remains unverified**, and no local-versus-RDP gesture-routing guarantee is made.
The [headset microphone limitation](#limitations) still applies.

In the initial installation, the full installer returned `0` even though its log contained a
`pnputil` driver-install result of `3010` and a restart requirement. An installer exit of `0` alone
does not prove that no reboot is pending; check its log and finish any required Windows restart.

## Install

1. Run `openmagic-setup-<version>.exe`. It installs usbip-win2 (if missing) and openmagic and starts
   the service; *Launch* on its last page starts the tray. Later the tray starts with Windows, and
   *openmagic* in the Start menu opens its settings.
2. Pair the Magic Mouse in Windows Settings → Bluetooth, if you haven't.
3. The settings window opens on its Bluetooth adapter page: pick the adapter. Bluetooth drops out for a few seconds; touch the
   mouse — it reconnects with scrolling.

For administrators: `msiexec /i openmagic-<version>.msi /qn` (usbip-win2 must be installed), then
`"%ProgramFiles%\openmagic\openmagic.exe" use "<adapter instance id>"` — `openmagic.exe adapters` lists
them. The tray starts at the users' next sign‑in.

## Uninstall

*Settings → Apps → openmagic → Uninstall.* The adapter goes back to Windows' own driver and Apple's
descriptor is restored. Kept, so that a reinstall finds everything as it was — delete them if you like:

- `%ProgramData%\openmagic` — settings of every mouse, the chosen adapter, logs;
- `%LocalAppData%\openmagic` of each user — battery history for the forecast;
- `HKCU\Software\openmagic` of each user — chosen language and whether the tray starts with Windows;
- usbip-win2 (other software may use it): remove it separately in Settings → Apps.

If uninstall reports a pending restart, restart Windows before checking Bluetooth restoration.
For other release errors with Bluetooth still missing: Device Manager →
*Universal Serial Bus devices* → the adapter → *Uninstall device*, then unplug it and plug it back in.

## Command line

```
openmagic adapters [--json]   USB Bluetooth adapters and their support level
openmagic use <adapter>       hand an adapter to openmagic (checked, rolled back on failure)
openmagic release             give the adapter back to Windows
openmagic status              adapters, paired mice, service state
openmagic doctor              diagnostic report for bug reports (Bluetooth addresses masked)
openmagic run [--trace]       run in a console (stop the service first)
```

`status` and `doctor` query the service with read-only SCM/service access. "Service: not installed"
means Windows reported that the service does not exist; access-denied and other query failures are
reported as errors, not as absence. `doctor` still prints the remaining diagnostics and returns an
error if the service-status check failed.

Logs: `%ProgramData%\openmagic\openmagic.log`. Settings: `%ProgramData%\openmagic\settings.json`
(written by the settings window, re‑read by the service every second; out‑of‑range values fall back to
the defaults).

**Recording a session for a bug report.** When the mouse does something wrong, a recording lets the
problem be replayed and fixed without your hardware. In an administrator PowerShell:

```powershell
New-Item "$env:ProgramData\openmagic\record"     # starts within 2 seconds
# ...reproduce the problem...
Remove-Item "$env:ProgramData\openmagic\record"  # finishes the file
```

The service writes `%ProgramData%\openmagic\record-<date>-<time>.rec.gz`: only the mice's own
traffic, with link keys zeroed and the mouse's address replaced. Attach it to the issue.

## Limitations

- **Headset voice** (Bluetooth HFP/SCO) does not pass through yet: isochronous USB transfers are not
  forwarded. Music (A2DP) works. A second adapter left to Windows works around it.
- **Magic Mouse 1** (AA batteries) uses a different protocol and is not supported.
- **Magic Mouse with USB‑C** is handled like Magic Mouse 2 (same touch protocol, product ID 0x0323)
  but has not been tested on real hardware yet. Reports welcome.
- **The mouse's colour** (white or black, shown in the settings window) is read from a byte Apple puts
  in the mouse's Bluetooth inquiry data; that this byte is the colour is an educated guess confirmed
  only on a white mouse. A wrong guess only changes the picture.
- Only **USB** Bluetooth adapters can be handed to openmagic, one at a time.
- **Bluetooth LE** devices need an LE‑capable adapter, as always; BT 3.0 dongles have no LE.
- The programs are not code‑signed yet, so SmartScreen may warn on first run. Signing through a free
  open‑source signing programme is planned.
- x64 only for now (usbip-win2 also has ARM64 builds; an ARM64 build of openmagic is straightforward).

## Build

```
.\build.ps1 -Version 1.2.3
```

Needs Go 1.26+, the .NET SDK and WiX Toolset 6 (`dotnet tool install --global wix`, plus the
`WixToolset.Util.wixext` and `WixToolset.BootstrapperApplications.wixext` extensions). The script runs
`go vet` and the tests, builds both programs, `openmagic-<version>.msi` and `openmagic-setup-<version>.exe`
into `dist\`. The usbip-win2 installer is downloaded from its GitHub release and checked against a pinned
SHA‑256.

## Credits and licenses

- openmagic: MIT, see [LICENSE](LICENSE).
- [usbip-win2](https://github.com/vadimgrn/usbip-win2) by Vadym Hrynchyshyn, BSD‑2‑Clause — installed
  unmodified by `openmagic-setup-<version>.exe`; openmagic talks to it over the USB/IP protocol and does not include
  its code.
- The touch protocol was learned from Linux's `drivers/hid/hid-magicmouse.c`; no code was copied.
- Apple and Magic Mouse are trademarks of Apple Inc.; openmagic is not affiliated with or endorsed
  by Apple.
