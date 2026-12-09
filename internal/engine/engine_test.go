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

func TestPrefetchPieceRanges(t *testing.T) {
	cases := []struct {
		name           string
		file           string
		offset, length int64
		pieceLen       int64
		wantHead       pieceRange
		wantTail       pieceRange
	}{
		{
			name:     "non-video skipped",
			file:     "subs.srt",
			offset:   0,
			length:   100 * mb,
			pieceLen: 256 << 10,
		},
		{
			name:     "mp4 small pieces prefetches head and ~1MB tail",
			file:     "Big Buck Bunny.mp4",
			offset:   0,
			length:   263 * mb,
			pieceLen: 256 << 10,
			wantHead: pieceRange{0, 1},
			wantTail: pieceRange{1048, 1052},
		},
		{
			name:     "mkv in multi-file torrent uses file offset",
			file:     "Season 1/S01E02.mkv",
			offset:   500 * mb,
			length:   500 * mb,
			pieceLen: 4 * mb,
			wantHead: pieceRange{125, 126},
			wantTail: pieceRange{249, 250},
		},
		{
			name:     "transport stream prefetches head only (no trailing index)",
			file:     "movie.m2ts",
			offset:   0,
			length:   10 * gb,
			pieceLen: 4 * mb,
			wantHead: pieceRange{0, 1},
		},
		{
			name:     "file inside single piece deduplicates tail",
			file:     "clip.mp4",
			offset:   0,
			length:   200 << 10,
			pieceLen: 256 << 10,
			wantHead: pieceRange{0, 1},
		},
		{
			name:     "16MB pieces aligned tail fits within 16MB tail / 32MB total budget",
			file:     "4k.mkv",
			offset:   0,
			length:   16 * gb,
			pieceLen: 16 * mb,
			wantHead: pieceRange{0, 1},
			wantTail: pieceRange{1023, 1024},
		},
		{
			name:     "16MB pieces straddling tail exceeds 16MB tail budget so tail skipped",
			file:     "4k.mkv",
			offset:   0,
			length:   16*gb + 100<<10, // tail 1MB straddles pieces 1023 and 1024 (32MB)
			pieceLen: 16 * mb,
			wantHead: pieceRange{0, 1},
		},
		{
			name:     "32MB pieces skips tail (>16MB) but keeps head",
			file:     "remux.mkv",
			offset:   0,
			length:   32 * gb,
			pieceLen: 32 * mb,
			wantHead: pieceRange{0, 1},
		},
		{
			name:     "64MB pieces skips both (>32MB budget)",
			file:     "huge.mkv",
			offset:   0,
			length:   64 * gb,
			pieceLen: 64 * mb,
		},
	}
	for _, c := range cases {
		head, tail := prefetchPieceRanges(c.file, c.offset, c.length, c.pieceLen)
		if head != c.wantHead || tail != c.wantTail {
			t.Errorf("%s: got head=%v tail=%v, want head=%v tail=%v",
				c.name, head, tail, c.wantHead, c.wantTail)
		}
	}
}
