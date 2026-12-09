// Package battery keeps a short history of a mouse's charge and estimates how long it
// will last. The tray records a sample on every battery read; Forecast fits the
// discharge since the last charge.
package battery

import (
	"encoding/json"
	"math"
	"os"
	"time"
)

type Sample struct {
	T        time.Time `json:"t"`
	Percent  int       `json:"p"`
	Charging bool      `json:"c,omitempty"`
}

// History of one mouse, oldest first.
type History []Sample

const (
	keepFor     = 30 * 24 * time.Hour
	minSpan     = 6 * time.Hour // less than this says nothing about days of use
	minDrop     = 3             // percent
	minInterval = 10 * time.Minute
)

// Add appends a sample, dropping old ones and keeping at most one per 10 minutes
// unless the state changed.
func (h History) Add(s Sample) History {
	if n := len(h); n > 0 {
		last := h[n-1]
		if s.T.Sub(last.T) < minInterval && last.Charging == s.Charging && last.Percent == s.Percent {
			return h
		}
	}
	h = append(h, s)
	i := 0
	for i < len(h) && s.T.Sub(h[i].T) > keepFor {
		i++
	}
	return h[i:]
}

// Forecast: time left until the battery is empty, from the discharge since the last
// time the mouse was charging (or since the charge last went up). ok is false while
// there is not enough data: under 6 hours or under 3% of discharge.
func (h History) Forecast(now time.Time) (left time.Duration, ok bool) {
	start := 0
	for i := len(h) - 1; i > 0; i-- {
		if h[i].Charging || h[i].Percent > h[i-1].Percent {
			start = i
			break
		}
	}
	run := h[start:]
	for len(run) > 0 && run[0].Charging {
		run = run[1:]
	}
	if len(run) < 2 {
		return 0, false
	}
	first, last := run[0], run[len(run)-1]
	span := last.T.Sub(first.T)
	drop := first.Percent - last.Percent
	if span < minSpan || drop < minDrop {
		return 0, false
	}
	// Least squares over the run: percent per hour.
	var sx, sy, sxx, sxy float64
	for _, s := range run {
		x := s.T.Sub(first.T).Hours()
		y := float64(s.Percent)
		sx, sy, sxx, sxy = sx+x, sy+y, sxx+x*x, sxy+x*y
	}
	n := float64(len(run))
	slope := (n*sxy - sx*sy) / (n*sxx - sx*sx)
	if !(slope < 0) || math.IsInf(slope, 0) {
		return 0, false
	}
	hours := float64(last.Percent) / -slope
	hours -= now.Sub(last.T).Hours()
	if hours < 0 {
		hours = 0
	}
	return time.Duration(hours * float64(time.Hour)), true
}

// Load and Save keep a history in a JSON file (the tray uses one per mouse in
// %LocalAppData%\openmagic).
func Load(path string) History {
	var h History
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &h)
	}
	return h
}

func (h History) Save(path string) error {
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
