package engine

import (
	"testing"
	"time"
)

func TestEvictReason(t *testing.T) {
	seed := Options{Upload: true, IdleTimeout: 30 * time.Minute, SeedRatio: 1, SeedTime: 24 * time.Hour}
	noRatio := seed
	noRatio.SeedRatio = 0
	noUpload := seed
	noUpload.Upload = false

	const gb = 1 << 30
	cases := []struct {
		name       string
		opts       Options
		idle       time.Duration
		hasInfo    bool
		up, down   int64
		wantReason string
	}{
		{"no metadata, recent", seed, time.Minute, false, 0, 0, ""},
		{"no metadata, stale", seed, 3 * time.Minute, false, 0, 0, "no metadata"},
		{"within idle timeout, ratio met", seed, 10 * time.Minute, true, 2 * gb, gb, ""},
		{"seeding below ratio", seed, time.Hour, true, gb / 2, gb, ""},
		{"ratio reached", seed, time.Hour, true, gb, gb, "seed ratio reached"},
		{"seed time reached", seed, 25 * time.Hour, true, gb / 2, gb, "seed time reached"},
		{"nothing downloaded", seed, time.Hour, true, 0, 0, "seed ratio reached"},
		{"seeding off", noRatio, time.Hour, true, 0, gb, "idle"},
		{"upload off", noUpload, time.Hour, true, 0, gb, "idle"},
	}
	for _, c := range cases {
		if got := c.opts.evictReason(c.idle, c.hasInfo, c.up, c.down); got != c.wantReason {
			t.Errorf("%s: got %q, want %q", c.name, got, c.wantReason)
		}
	}
}
