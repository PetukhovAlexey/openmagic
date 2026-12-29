//go:build windows

package main

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

func TestMaskIDs(t *testing.T) {
	for in, want := range map[string]string{
		"Mouse 001122334455: Apple descriptor":                                                               "Mouse XXXXXXXX4455: Apple descriptor",
		"Settings of 00:11:22:33:44:55: {}":                                                                  "Settings of XX:XX:XX:XX:44:55: {}",
		`  * TP-Link  USB\VID_2357&PID_0604\0011223344AA  [WinUSB]`:                                          `  * TP-Link  USB\VID_2357&PID_0604\XXXXXXXX44AA  [WinUSB]`,
		`USB\VID_0A12&PID_0001\5&2B8A16E1&0&3`:                                                               `USB\VID_0A12&PID_0001\X&XXXXXXXX&0&3`,
		`BTHENUM\{00001124-0000-1000-8000-00805f9b34fb}_VID&0001004c_PID&0269\7&1f&0&001122334455_C00000000`: `BTHENUM\{00001124-0000-1000-8000-00805f9b34fb}_VID&0001004c_PID&0269\7&1f&0&XXXXXXXX4455_C00000000`,
		"aa-bb-cc-dd-ee-ff and 112233445566,a1b2c3d4e5f6":                                                    "XX-XX-XX-XX-ee-ff and XXXXXXXX5566,XXXXXXXXe5f6",
		"build 26100, HCI 12":                                                                                "build 26100, HCI 12",
		`C:\ProgramData\openmagic\sdp-001122334455-0001.bin`:                                                 `C:\ProgramData\openmagic\sdp-XXXXXXXX4455-0001.bin`,
		"{6c7a1d2e-0b1c-4d2e-9f3a-00805f9b34fb} 0123456789abcdef0 abcd-112233445566":                         "{6c7a1d2e-0b1c-4d2e-9f3a-00805f9b34fb} 0123456789abcdef0 abcd-112233445566",
	} {
		if got := maskIDs(in); got != want {
			t.Errorf("%q:\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestServiceState(t *testing.T) {
	for _, tt := range []struct {
		name                string
		connectErr, openErr error
		queryErr            error
		state               uint32
		want                string
		wantErr             error
		closed              []windows.Handle
	}{
		{name: "running with read-only access", state: windows.SERVICE_RUNNING, want: "running", closed: []windows.Handle{2, 1}},
		{name: "stopped", state: windows.SERVICE_STOPPED, want: "stopped", closed: []windows.Handle{2, 1}},
		{name: "paused", state: windows.SERVICE_PAUSED, want: "paused", closed: []windows.Handle{2, 1}},
		{name: "unrecognized state", state: 99, want: "unknown (99)", closed: []windows.Handle{2, 1}},
		{name: "absent", openErr: fmt.Errorf("open: %w", windows.ERROR_SERVICE_DOES_NOT_EXIST), want: "not installed", closed: []windows.Handle{1}},
		{name: "SCM denied", connectErr: windows.ERROR_ACCESS_DENIED, wantErr: windows.ERROR_ACCESS_DENIED},
		{name: "service denied", openErr: windows.ERROR_ACCESS_DENIED, wantErr: windows.ERROR_ACCESS_DENIED, closed: []windows.Handle{1}},
		{name: "query failed", queryErr: windows.ERROR_INVALID_HANDLE, wantErr: windows.ERROR_INVALID_HANDLE, closed: []windows.Handle{2, 1}},
		{name: "absent error during query is not proof of absence", queryErr: windows.ERROR_SERVICE_DOES_NOT_EXIST, wantErr: windows.ERROR_SERVICE_DOES_NOT_EXIST, closed: []windows.Handle{2, 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			oldOpenSCM, oldOpenService := openStatusSCM, openStatusService
			oldQuery, oldClose := queryStatusService, closeStatusHandle
			t.Cleanup(func() {
				openStatusSCM, openStatusService = oldOpenSCM, oldOpenService
				queryStatusService, closeStatusHandle = oldQuery, oldClose
			})
			openStatusSCM = func(machine, database *uint16, access uint32) (windows.Handle, error) {
				if machine != nil || database != nil || access != windows.SC_MANAGER_CONNECT {
					t.Fatalf("unexpected SCM access: %v %v %#x", machine, database, access)
				}
				return 1, tt.connectErr
			}
			openStatusService = func(m windows.Handle, name *uint16, access uint32) (windows.Handle, error) {
				if m != 1 || windows.UTF16PtrToString(name) != config.ServiceName || access != windows.SERVICE_QUERY_STATUS {
					t.Fatalf("unexpected service access: %v %q %#x", m, windows.UTF16PtrToString(name), access)
				}
				return 2, tt.openErr
			}
			queryStatusService = func(s windows.Handle, q *windows.SERVICE_STATUS) error {
				if s != 2 {
					t.Fatalf("unexpected service handle: %v", s)
				}
				q.CurrentState = tt.state
				return tt.queryErr
			}
			var closed []windows.Handle
			closeStatusHandle = func(h windows.Handle) error {
				closed = append(closed, h)
				return nil
			}
			got, err := serviceState()
			if got != tt.want || !errors.Is(err, tt.wantErr) {
				t.Fatalf("serviceState() = %q, %v; want %q, %v", got, err, tt.want, tt.wantErr)
			}
			if !reflect.DeepEqual(closed, tt.closed) {
				t.Fatalf("closed handles = %v, want %v", closed, tt.closed)
			}
		})
	}
}
