//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/PetukhovAlexey/openmagic/internal/config"
	"github.com/PetukhovAlexey/openmagic/internal/setup"
)

func prepareReleaseTest(t *testing.T) {
	t.Helper()
	t.Setenv("ProgramData", t.TempDir())
	if err := os.MkdirAll(config.Dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := config.UpdateService(func(s *config.Service) {
		s.Adapter = "adapter"
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseOursKeepsPendingAdapters(t *testing.T) {
	for _, phantom := range []bool{false, true} {
		t.Run(fmt.Sprintf("phantom=%t", phantom), func(t *testing.T) {
			prepareReleaseTest(t)
			oldList, oldPhantoms := listReleaseAdapters, listReleasePhantoms
			oldRelease, oldPhantom := releaseAdapter, releasePhantom
			t.Cleanup(func() {
				listReleaseAdapters, listReleasePhantoms = oldList, oldPhantoms
				releaseAdapter, releasePhantom = oldRelease, oldPhantom
			})
			listReleaseAdapters = func() ([]setup.Adapter, error) {
				if phantom {
					return nil, nil
				}
				return []setup.Adapter{{Instance: "adapter", WinUSB: true}, {Instance: "other", WinUSB: true}}, nil
			}
			listReleasePhantoms = func() ([]setup.Adapter, error) {
				if phantom {
					return []setup.Adapter{{Instance: "adapter", WinUSB: true}}, nil
				}
				return []setup.Adapter{{Instance: "ADAPTER", WinUSB: true}}, nil
			}
			calls := 0
			pending := func(instance string) error {
				if instance != "adapter" {
					t.Fatalf("touched unrelated adapter %q", instance)
				}
				calls++
				return fmt.Errorf("remove: %w", setup.ErrRestartRequired)
			}
			releaseAdapter, releasePhantom = pending, pending
			forgetChoice()
			if err := releaseOurs("adapter", ""); !errors.Is(err, setup.ErrRestartRequired) {
				t.Fatalf("releaseOurs() = %v, want restart required", err)
			}
			cfg, err := config.LoadService()
			if err != nil || cfg.Adapter != "" || !cfg.IsBound("adapter") || calls != 1 {
				t.Fatalf("pending adapter lost: %+v, %v, calls=%d", cfg, err, calls)
			}
		})
	}
}

func TestRollbackUseReportsRestoration(t *testing.T) {
	for _, tt := range []struct {
		name       string
		releaseErr error
		code       string
		bound      bool
	}{
		{"restored", nil, "hci_failed", false},
		{"restart pending", setup.ErrRestartRequired, "restart_needed", true},
		{"release failed", windows.ERROR_ACCESS_DENIED, "release_failed", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prepareReleaseTest(t)
			oldRelease, oldStart := releaseAdapter, startService
			t.Cleanup(func() { releaseAdapter, startService = oldRelease, oldStart })
			releaseAdapter = func(instance string) error {
				if instance != "adapter" {
					t.Fatalf("released %q", instance)
				}
				return tt.releaseErr
			}
			starts := 0
			startService = func() error { starts++; return nil }
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			oldStdout := os.Stdout
			t.Cleanup(func() { os.Stdout = oldStdout })
			os.Stdout = w
			resultErr := rollbackUse("adapter", "hci_failed", "The HCI probe failed.")
			os.Stdout = oldStdout
			w.Close()
			out, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			if resultErr == nil || resultErr.Error() != tt.code {
				t.Fatalf("result = %v, want %s", resultErr, tt.code)
			}
			text := string(out)
			claimsRestored := strings.Contains(text, "was given back to Windows")
			if claimsRestored != (tt.releaseErr == nil) || !strings.Contains(text, "HCI probe failed") {
				t.Fatalf("misleading rollback message: %s", text)
			}
			if tt.code == "restart_needed" && !strings.Contains(text, "Restart Windows") {
				t.Fatalf("missing restart instruction: %s", text)
			}
			cfg, err := config.LoadService()
			if err != nil || cfg.Adapter != "" || cfg.IsBound("adapter") != tt.bound || starts != 1 {
				t.Fatalf("rollback state: %+v, %v, starts=%d", cfg, err, starts)
			}
		})
	}
}
