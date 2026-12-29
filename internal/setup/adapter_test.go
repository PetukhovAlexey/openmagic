//go:build windows

package setup

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

type pnputilExit int

func (e pnputilExit) Error() string { return fmt.Sprintf("exit status %d", e) }
func (e pnputilExit) ExitCode() int { return int(e) }

func TestReleaseToWindows(t *testing.T) {
	for _, tt := range []struct {
		name    string
		results []error
		wantErr error
		want    [][]string
	}{
		{"restored", []error{nil, nil}, nil, [][]string{{"/remove-device", "adapter"}, {"/scan-devices"}}},
		{"remove needs restart", []error{pnputilExit(3010)}, ErrRestartRequired, [][]string{{"/remove-device", "adapter"}}},
		{"scan needs restart", []error{nil, pnputilExit(3010)}, ErrRestartRequired, [][]string{{"/remove-device", "adapter"}, {"/scan-devices"}}},
		{"remove failed", []error{pnputilExit(5)}, pnputilExit(5), [][]string{{"/remove-device", "adapter"}}},
		{"scan failed", []error{nil, pnputilExit(5)}, pnputilExit(5), [][]string{{"/remove-device", "adapter"}, {"/scan-devices"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			old := runPnPUtil
			t.Cleanup(func() { runPnPUtil = old })
			var calls [][]string
			runPnPUtil = func(args ...string) ([]byte, error) {
				calls = append(calls, args)
				if len(calls) > len(tt.results) {
					t.Fatal("unexpected pnputil call")
				}
				return []byte("device result"), tt.results[len(calls)-1]
			}
			err := ReleaseToWindows("adapter")
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "device result") {
				t.Fatalf("pnputil output lost: %v", err)
			}
			if !reflect.DeepEqual(calls, tt.want) {
				t.Fatalf("calls = %v, want %v", calls, tt.want)
			}
		})
	}
}

func TestReleasePhantomRestartRequired(t *testing.T) {
	old := runPnPUtil
	t.Cleanup(func() { runPnPUtil = old })
	runPnPUtil = func(args ...string) ([]byte, error) {
		if !reflect.DeepEqual(args, []string{"/remove-device", "phantom"}) {
			t.Fatalf("unexpected pnputil arguments: %v", args)
		}
		return nil, pnputilExit(3010)
	}
	if err := ReleasePhantom("phantom"); !errors.Is(err, ErrRestartRequired) {
		t.Fatalf("error = %v, want restart required", err)
	}
}
