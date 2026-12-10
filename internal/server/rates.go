package server

import (
	"sync"
	"time"
)

// rateMeter turns byte counters into live speeds by comparing them with the previous sample. It
// samples whenever the dashboard is drawn, which is every few seconds while it's open.
type rateMeter struct {
	mu      sync.Mutex
	samples map[string]*rateSample
}

type rateSample struct {
	at       time.Time
	down, up int64
	// The speeds measured at the last sample, in bytes per second; -1 until there are two samples.
	downRate, upRate float64
}

const (
	minRateInterval = 2 * time.Second // shorter gaps give jumpy numbers, so reuse the last speed
	maxRateInterval = time.Minute     // longer gaps give an old average, not a speed
	forgetRate      = 10 * time.Minute
)

// rate records the counters of key and returns its speeds, or -1 when not yet known.
func (m *rateMeter) rate(key string, now time.Time, down, up int64) (downRate, upRate float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.samples == nil {
		m.samples = map[string]*rateSample{}
	}
	s := m.samples[key]
	switch {
	case s == nil || now.Sub(s.at) > maxRateInterval || down < s.down || up < s.up:
		// New, stale, or the counters restarted (the torrent was evicted and added again).
		m.samples[key] = &rateSample{at: now, down: down, up: up, downRate: -1, upRate: -1}
		return -1, -1
	case now.Sub(s.at) >= minRateInterval:
		secs := now.Sub(s.at).Seconds()
		*s = rateSample{at: now, down: down, up: up,
			downRate: float64(down-s.down) / secs, upRate: float64(up-s.up) / secs}
	}
	for k, other := range m.samples {
		if now.Sub(other.at) > forgetRate {
			delete(m.samples, k)
		}
	}
	return s.downRate, s.upRate
}

// humanRate reads like "4.2 MB/s", or "–" while the speed isn't known yet.
func humanRate(bytesPerSecond float64) string {
	if bytesPerSecond < 0 {
		return "–"
	}
	return humanBytes(int64(bytesPerSecond)) + "/s"
}
