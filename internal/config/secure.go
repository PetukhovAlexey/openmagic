//go:build windows

package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The folder is SYSTEM's and the administrators': users may only read it, except
// settings.json, which the tray edits as the user. Without this the folder would
// inherit ProgramData's "users may create files", and a user could plant files (or
// links) that the LocalSystem service then trusts.
const (
	dirSDDL = "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)"
	// Owner and DACL in one step: users may modify it; the rest is inherited.
	settingsSDDL = "O:BAD:(A;;0x1301bf;;;BU)"
	// Prefix of entries someone else planted in the folder, renamed out of the way.
	quarantinePrefix = "untrusted-"
)

// PrepareDir creates %ProgramData%\openmagic with those permissions and repairs a folder
// made by an older version or by someone else. A folder SYSTEM or the administrators
// don't own is moved aside whole (openmagic.untrusted-<time>; only a sane
// settings.json is copied over) and a fresh one made. In the folder links are
// removed, entries of unknown names that SYSTEM or the administrators don't own are
// renamed aside (untrusted-...; never deleted: a user's folder could be swapped for a
// junction under a recursive delete), every other file is given to the administrators
// with inherited permissions only, settings.json exists and users may modify it.
// Needs administrator rights; the service calls it on every start.
func PrepareDir() error {
	dir := Dir()
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	rescued, err := secureDir(dir)
	if err != nil {
		return fmt.Errorf("securing %s: %w", dir, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		prepareEntry(filepath.Join(dir, e.Name()))
	}
	if _, err := os.Stat(SettingsPath()); err != nil {
		if rescued != nil {
			// A new file of the new folder with the old one's content: never the old file.
			err = os.WriteFile(SettingsPath(), rescued, 0o644)
		} else {
			err = SaveFile(File{Default: Defaults()})
		}
		if err != nil {
			return err
		}
	}
	if fi, err := inspect(SettingsPath()); err != nil {
		return err
	} else if fi.reparse || fi.links > 1 {
		return fmt.Errorf("%s is a link: its permissions are left alone", SettingsPath())
	}
	return applySDDL(SettingsPath(), settingsSDDL, true)
}

// secureDir gives the folder its permissions without following links: a missing
// folder is created with them in one step; an existing one is opened as itself (a
// junction or symlink in its place is removed, not followed) and secured through
// that handle. Between a check by name and a change by name a user could otherwise
// put a junction there and have SYSTEM re-permission whatever it points to.
//
// A folder owned by someone else is not secured but moved aside: its creator may
// still hold a handle with WRITE_DAC and undo the permissions at any time. rescued
// is the settings.json found in it, if it was worth keeping.
func secureDir(dir string) (rescued []byte, err error) {
	sd, err := windows.SecurityDescriptorFromString(dirSDDL)
	if err != nil {
		return nil, err
	}
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return nil, err
	}
	for range 3 {
		sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
		err := windows.CreateDirectory(p, &sa)
		if err == nil {
			return rescued, nil // new, with its permissions from the start
		}
		if !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return nil, err
		}
		state, err := secureExisting(p, sd)
		if err != nil {
			return nil, err
		}
		switch state {
		case dirSecured:
			return rescued, nil
		case dirLink:
			if err := os.Remove(dir); err != nil { // removes the link, not what it points to
				return nil, fmt.Errorf("%s is a link and could not be removed: %w", dir, err)
			}
		case dirUntrusted:
			if data := rescueSettings(dir); data != nil {
				rescued = data
			}
			// By name, after the check above: if a junction took the folder's place
			// meanwhile, the junction itself is renamed, not what it points to.
			to, err := windows.UTF16PtrFromString(dir + ".untrusted-" + time.Now().Format("20060102-150405.000"))
			if err != nil {
				return nil, err
			}
			if err := windows.MoveFileEx(p, to, 0); err != nil {
				return nil, fmt.Errorf("%s is not owned by SYSTEM or the administrators and could not be moved aside: %w", dir, err)
			}
		}
	}
	return nil, errors.New("the folder keeps being replaced")
}

type dirState int

const (
	dirSecured   dirState = iota
	dirLink               // a reparse point: nothing was changed
	dirUntrusted          // owned by someone other than SYSTEM or the administrators: nothing was changed
)

// secureExisting applies sd's owner and protected DACL to an existing folder through
// a handle to the folder itself, if SYSTEM or the administrators own it.
func secureExisting(p *uint16, sd *windows.SECURITY_DESCRIPTOR) (dirState, error) {
	h, err := windows.CreateFile(p, windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return dirSecured, err
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return dirSecured, err
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return dirLink, nil
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return dirSecured, errors.New("not a folder")
	}
	if !trustedOwner(h) {
		return dirUntrusted, nil
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return dirSecured, err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return dirSecured, err
	}
	info := windows.SECURITY_INFORMATION(windows.OWNER_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION |
		windows.PROTECTED_DACL_SECURITY_INFORMATION)
	return dirSecured, windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, info, owner, nil, dacl, nil)
}

// rescueSettings reads settings.json of a folder about to be moved aside: only a
// plain file (no link, one name) under maxSettingsSize that parses as JSON.
func rescueSettings(dir string) []byte {
	p, err := windows.UTF16PtrFromString(filepath.Join(dir, "settings.json"))
	if err != nil {
		return nil
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil
	}
	f := os.NewFile(uintptr(h), "settings.json")
	defer f.Close()
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil ||
		fi.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 ||
		fi.NumberOfLinks > 1 || fi.FileSizeHigh != 0 || fi.FileSizeLow >= maxSettingsSize {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSettingsSize))
	if err != nil || len(data) >= maxSettingsSize || !json.Valid(data) {
		return nil
	}
	return data
}

// prepareEntry repairs one entry of the (already secured) folder: links go, entries
// of unknown names planted by someone other than SYSTEM or the administrators are
// renamed aside (never settings.json or the descriptor backups), the rest get the
// folder's permissions. A file with several hard links is left alone: its
// permissions are another file's too.
func prepareEntry(path string) {
	fi, err := inspect(path)
	if err != nil {
		return
	}
	name := filepath.Base(path)
	switch {
	case fi.reparse:
		os.Remove(path) // removes the link itself, never what it points to
	case !fi.trusted && strings.HasPrefix(strings.ToLower(name), quarantinePrefix):
		// Renamed aside by an earlier start: left as it is.
	case !fi.trusted && !knownFile(name) && !keptFile(name):
		// Not deleted: a recursive delete by name as SYSTEM could be redirected by a
		// junction swapped into a user's folder mid-way. Users can't create entries
		// here, so the renamed one is inert.
		os.Rename(path, filepath.Join(filepath.Dir(path),
			quarantinePrefix+time.Now().Format("20060102-150405.000")+"-"+name))
	case strings.EqualFold(name, "settings.json"):
		// Owner and DACL are set in one step at the end of PrepareDir: resetting the
		// DACL here would take the users' write access away until then, and a save
		// from the tray in between would fail.
	case fi.links <= 1:
		applySDDL(path, "O:BAD:", true)
	}
}

// knownFile: names the service and the tools write in the folder.
func knownFile(name string) bool {
	switch strings.ToLower(name) {
	case "service.json", "service.json.bad", "status.json", "openmagic.log", "openmagic.log.1", "laststart",
		"setup-result.json", "trace", "released":
		return true
	}
	return false
}

// keptFile: user data that is never deleted (settings.json, Apple's descriptor backups).
func keptFile(name string) bool {
	n := strings.ToLower(name)
	return n == "settings.json" || strings.HasPrefix(n, "sdp-") && strings.HasSuffix(n, ".bin")
}

type entryInfo struct {
	reparse bool
	links   uint32
	trusted bool // owned by SYSTEM or the administrators
}

// inspect looks at a file or folder itself (links are not followed).
func inspect(path string) (entryInfo, error) {
	var e entryInfo
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return e, err
	}
	h, err := windows.CreateFile(p, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return e, err
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return e, err
	}
	e.reparse = fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
	e.links = fi.NumberOfLinks
	e.trusted = trustedOwner(h)
	return e, nil
}

// trustedOwner: the file or folder behind h is owned by SYSTEM or the administrators.
func trustedOwner(h windows.Handle) bool {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	return err == nil && owner != nil &&
		(owner.IsWellKnown(windows.WinLocalSystemSid) || owner.IsWellKnown(windows.WinBuiltinAdministratorsSid))
}

// applySDDL sets the owner (if the SDDL has one) and the DACL of path. inherit: the
// DACL also takes the folder's inheritable entries; otherwise it is protected.
func applySDDL(path, sddl string, inherit bool) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	info := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION)
	if inherit {
		info |= windows.UNPROTECTED_DACL_SECURITY_INFORMATION
	} else {
		info |= windows.PROTECTED_DACL_SECURITY_INFORMATION
	}
	owner, _, err := sd.Owner()
	if err == nil && owner != nil {
		info |= windows.OWNER_SECURITY_INFORMATION
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, info, owner, nil, dacl, nil)
}

// System32 is the full path of a Windows tool. The service runs as SYSTEM: a bare
// name would be looked up in PATH, where a writable folder could hold a planted exe.
func System32(name string) string {
	dir, err := windows.GetSystemDirectory()
	if err != nil || dir == "" {
		dir = `C:\Windows\System32`
	}
	return filepath.Join(dir, name)
}
