package settings

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestParseSize(t *testing.T) {
	cases := map[string]int64{
		"20GB":   20 << 30,
		"512mb":  512 << 20,
		"1.5G":   3 << 29,
		"100":    100,
		"64 KiB": 64 << 10,
	}
	for in, want := range cases {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "GB", "-1GB", "lots", "99999999TB"} {
		if _, err := ParseSize(bad); err == nil {
			t.Errorf("ParseSize(%q) should fail", bad)
		}
	}
}

func TestFormatSize(t *testing.T) {
	cases := map[int64]string{
		0:                "0 B",
		1000:             "1000 B",
		64 << 10:         "64 KB",
		512 << 20:        "512 MB",
		20 << 30:         "20 GB",
		3 << 29:          "1.5 GB",
		1<<30 - 1<<10:    "1 GB", // would be 1024 MB after rounding
		1536 << 30:       "1.5 TB",
		(1 << 30) / 3:    "341.3 MB",
		5000 * (1 << 40): "5000 TB",
	}
	for in, want := range cases {
		if got := FormatSize(in); got != want {
			t.Errorf("FormatSize(%d) = %q, want %q", in, got, want)
		}
		if got, err := ParseSize(FormatSize(in)); err != nil || math.Abs(float64(got-in)) > float64(in)/100 {
			t.Errorf("ParseSize(FormatSize(%d)) = %d, %v", in, got, err)
		}
	}
}

func TestDefaultsAreValid(t *testing.T) {
	if err := Defaults().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateRejectsBadValues(t *testing.T) {
	cases := []struct {
		field  string
		mutate func(*Settings)
	}{
		{"Public URL", func(s *Settings) { s.BaseURL = "192.168.1.10:8080" }},
		{"Public URL", func(s *Settings) { s.BaseURL = "http://192.168.1.10:8080/" }},
		{"Log level", func(s *Settings) { s.LogLevel = "verbose" }},
		{"Cache size", func(s *Settings) { s.CacheSize = 1 << 20 }},
		{"Idle timeout", func(s *Settings) { s.IdleTimeout = 0 }},
		{"Readahead", func(s *Settings) { s.Readahead = 1 << 10 }},
		{"Metadata timeout", func(s *Settings) { s.MetadataTimeout = -time.Second }},
		{"Upstream timeout", func(s *Settings) { s.UpstreamTimeout = 0 }},
		{"Upload limit", func(s *Settings) { s.UploadLimitMbps = -1 }},
		{"Seed ratio", func(s *Settings) { s.SeedRatio = math.NaN() }},
		{"Seed time", func(s *Settings) { s.SeedTime = -time.Hour }},
		{"Torrent port", func(s *Settings) { s.TorrentPort = 70000 }},
		{"Gluetun control URL", func(s *Settings) { s.GluetunURL = "gluetun:8000" }},
		{"History retention", func(s *Settings) { s.HistoryRetention = time.Hour }},
	}
	for _, c := range cases {
		s := Defaults()
		c.mutate(&s)
		err := s.Validate()
		if err == nil || !strings.Contains(err.Error(), c.field) {
			t.Errorf("%s: Validate() = %v, want an error naming the field", c.field, err)
		}
	}

	s := Defaults()
	s.LogLevel = ""
	s.SeedRatio = -1
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "Log level") || !strings.Contains(err.Error(), "Seed ratio") {
		t.Errorf("Validate() should report every bad field, got %v", err)
	}

	s = Defaults()
	s.BaseURL = "https://plunder.example.com"
	s.GluetunURL = "http://gluetun:8000"
	s.Readahead = 128 << 20
	s.SeedRatio = 0
	s.TorrentPort = 0
	if err := s.Validate(); err != nil {
		t.Errorf("valid settings rejected: %v", err)
	}
}

func TestRestartRequired(t *testing.T) {
	old := Defaults()
	live := old
	live.CacheSize *= 2
	live.LogLevel = "debug"
	live.UploadLimitMbps = 10
	live.BaseURL = "http://x.example"
	if RestartRequired(old, live) {
		t.Error("live settings should not need a restart")
	}
	for _, mutate := range []func(*Settings){
		func(s *Settings) { s.Upload = false },
		func(s *Settings) { s.TorrentPort = 1 },
		func(s *Settings) { s.GluetunURL = "http://gluetun:8000" },
		func(s *Settings) { s.GluetunAPIKey = "k" },
	} {
		s := old
		mutate(&s)
		if !RestartRequired(old, s) {
			t.Errorf("change %+v should need a restart", s)
		}
	}
}
