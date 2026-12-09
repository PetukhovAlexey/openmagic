package config

import (
	"os"
	"testing"
)

// UpdateService keeps the list of bound adapters when the choice is forgotten, and a
// corrupt service.json is kept as service.json.bad.
func TestUpdateService(t *testing.T) {
	t.Setenv("ProgramData", t.TempDir())
	os.MkdirAll(Dir(), 0o755)
	os.WriteFile(servicePath(), []byte("{not json"), 0o644)
	if _, err := LoadService(); err == nil {
		t.Fatal("corrupt service.json loaded")
	} else if _, bad := err.(*BadServiceError); !bad {
		t.Fatalf("error: %v", err)
	}
	if err := UpdateService(func(s *Service) { s.Adapter = "A"; s.AddBound("A"); s.AddBound("b"); s.AddBound("B") }); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(servicePath() + ".bad"); err != nil || string(data) != "{not json" {
		t.Fatalf("service.json.bad: %q %v", data, err)
	}
	UpdateService(func(s *Service) { s.Adapter = ""; s.RemoveBound("a") })
	s, err := LoadService()
	if err != nil || s.Adapter != "" || len(s.Bound) != 1 || !s.IsBound("B") || s.IsBound("A") {
		t.Fatalf("service.json: %+v %v", s, err)
	}
}
