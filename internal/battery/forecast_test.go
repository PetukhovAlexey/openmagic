package battery

import (
	"path/filepath"
	"testing"
	"time"
)

func TestForecast(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	var h History
	// Charging, then 1% per 4 hours of discharge for two days.
	h = h.Add(Sample{T: t0, Percent: 90, Charging: true})
	h = h.Add(Sample{T: t0.Add(time.Hour), Percent: 100, Charging: true})
	for k := 0; k <= 12; k++ {
		h = h.Add(Sample{T: t0.Add(2*time.Hour + time.Duration(k)*4*time.Hour), Percent: 100 - k})
	}
	last := h[len(h)-1]
	left, ok := h.Forecast(last.T)
	if !ok {
		t.Fatal("no forecast")
	}
	want := time.Duration(last.Percent) * 4 * time.Hour // 88% × 4 h
	if d := left - want; d > time.Hour || d < -time.Hour {
		t.Fatalf("left %v, want ~%v", left, want)
	}
	// Right after a charge there is no data yet.
	h = h.Add(Sample{T: last.T.Add(time.Hour), Percent: 95, Charging: true})
	h = h.Add(Sample{T: last.T.Add(2 * time.Hour), Percent: 100})
	if _, ok := h.Forecast(last.T.Add(2 * time.Hour)); ok {
		t.Fatal("forecast right after charging")
	}
	path := filepath.Join(t.TempDir(), "h.json")
	if err := h.Save(path); err != nil || len(Load(path)) != len(h) {
		t.Fatalf("save/load: %v", err)
	}
}
