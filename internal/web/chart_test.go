package web

import (
	"strconv"
	"testing"
	"time"

	"plunder/internal/store"
)

func TestFirstByteChartDrawsABarPerBucketWithPlaybacks(t *testing.T) {
	from := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	step := 15 * time.Minute
	ms := []store.MetricSample{
		{At: from, FirstByteSum: 8 * time.Second, FirstByteCount: 2},
		{At: from.Add(step)}, // no playback started
		{At: from.Add(2 * step), FirstByteSum: 10 * time.Millisecond, FirstByteCount: 1},
	}
	var ttfb chartView
	for _, c := range statsCharts(from, from.Add(4*step), step, ms) {
		if c.ID == "ttfb" {
			ttfb = c
		}
	}
	if len(ttfb.Paths) != 0 || len(ttfb.Bars) != 2 {
		t.Fatalf("want 2 bars and no line, got %d bars and %d paths", len(ttfb.Bars), len(ttfb.Paths))
	}
	// 4 s on a 5 s axis, and 10 ms still visible.
	for i, want := range []float64{160, 2} {
		if h, _ := strconv.ParseFloat(ttfb.Bars[i].H, 64); h != want {
			t.Errorf("bar %d height %v, want %v", i, h, want)
		}
	}
}
