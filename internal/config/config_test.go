package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormAddr(t *testing.T) {
	for _, in := range []string{"001122334455", "00-11-22-33-44-55", "00:11:22:33:44:55"} {
		if got, ok := NormAddr(in); !ok || got != "00:11:22:33:44:55" {
			t.Errorf("%q: %q %v", in, got, ok)
		}
	}
	if _, ok := NormAddr("00:11:22"); ok {
		t.Error("short address accepted")
	}
}

// A settings.json from before per-mouse settings becomes the default; a mouse saved
// once keeps its settings and icon; new mice get a free icon.
func TestFile(t *testing.T) {
	t.Setenv("ProgramData", t.TempDir())
	os.MkdirAll(Dir(), 0o755)
	os.WriteFile(SettingsPath(), []byte(`{"scroll_speed": 2, "invert": true}`), 0o644)
	f, err := LoadFile()
	if err != nil || f.Default.ScrollSpeed != 2 || !f.Default.Invert || f.Default.ScrollStrip != 400 {
		t.Fatalf("legacy file: %+v %v", f.Default, err)
	}
	a := f.For("001122334455")
	a.Name, a.ScrollSpeed = "Work", 3
	f.Set("001122334455", a)
	if err := SaveFile(f); err != nil {
		t.Fatal(err)
	}
	g, err := LoadFile()
	if err != nil {
		t.Fatal(err)
	}
	got := g.For("00:11:22:33:44:55")
	if got.Name != "Work" || got.ScrollSpeed != 3 || got.Icon != 0 {
		t.Fatalf("saved mouse: %+v", got)
	}
	if b := g.For("112233445566"); b.Icon != 1 || b.Name != "" || b.ScrollSpeed != 2 {
		t.Fatalf("new mouse: %+v", b)
	}
}

// service.json and status.json are replaced whole, and no temporary file is left.
func TestWriteAtomic(t *testing.T) {
	t.Setenv("ProgramData", t.TempDir())
	if err := SaveService(Service{Adapter: "first"}); err != nil {
		t.Fatal(err)
	}
	if err := SaveService(Service{Adapter: "second"}); err != nil {
		t.Fatal(err)
	}
	if s, err := LoadService(); err != nil || s.Adapter != "second" {
		t.Fatalf("service.json: %+v %v", s, err)
	}
	if err := SaveStatus(Status{Mice: []string{"00:11:22:33:44:55"}, PID: 7}); err != nil {
		t.Fatal(err)
	}
	if s, err := LoadStatus(); err != nil || s.PID != 7 || len(s.Mice) != 1 {
		t.Fatalf("status.json: %+v %v", s, err)
	}
	entries, _ := os.ReadDir(Dir())
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temporary file left: %s", filepath.Join(Dir(), e.Name()))
		}
	}
	if len(entries) != 2 {
		t.Fatalf("files: %d", len(entries))
	}
}
