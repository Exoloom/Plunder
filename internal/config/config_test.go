package config

import (
	"slices"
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
	for _, bad := range []string{"", "GB", "-1GB", "lots"} {
		if _, err := ParseSize(bad); err == nil {
			t.Errorf("ParseSize(%q) should fail", bad)
		}
	}
}

func TestSplitURLs(t *testing.T) {
	torrentio := "https://torrentio.strem.fun/qualityfilter=threed,480p,720p,cam|limit=2|minseeders=1|sizefilter=18GB/manifest.json"
	other := "https://b.example/manifest.json"
	cases := map[string][]string{
		torrentio:                     {torrentio},
		torrentio + "," + other:       {torrentio, other},
		torrentio + ", " + other:      {torrentio, other},
		other + ",\n" + torrentio:     {other, torrentio},
		" " + other + " " + torrentio: {other, torrentio},
		other + ",":                   {other},
		"stremio://b.example/manifest.json," + torrentio: {other, torrentio},
		"": nil,
	}
	for in, want := range cases {
		if got := splitURLs(in); !slices.Equal(got, want) {
			t.Errorf("splitURLs(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoadValidates(t *testing.T) {
	t.Setenv("BASE_URL", "")
	t.Setenv("TOKEN", "short")
	t.Setenv("UPSTREAM_ADDONS", "https://example.com/not-a-manifest")
	if _, err := Load(); err == nil {
		t.Fatal("expected errors")
	}

	t.Setenv("BASE_URL", "http://192.168.1.10:8080/")
	t.Setenv("TOKEN", "0123456789abcdef")
	t.Setenv("UPSTREAM_ADDONS", "https://a.example/manifest.json, https://b.example/cfg/manifest.json")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseURL != "http://192.168.1.10:8080" || len(c.Upstreams) != 2 || c.CacheSize != 20<<30 || c.Readahead != 0 ||
		c.SeedRatio != 1.5 || c.SeedTime != 24*time.Hour {
		t.Errorf("unexpected config: %+v", c)
	}

	t.Setenv("READAHEAD", "128MB")
	if c, err := Load(); err != nil || c.Readahead != 128<<20 {
		t.Errorf("READAHEAD=128MB: got %v, %v", c, err)
	}
	t.Setenv("READAHEAD", "1KB")
	if _, err := Load(); err == nil {
		t.Error("READAHEAD below 1MB should be rejected")
	}
	t.Setenv("READAHEAD", "")

	t.Setenv("SEED_RATIO", "-1")
	if _, err := Load(); err == nil {
		t.Error("negative SEED_RATIO should be rejected")
	}
	t.Setenv("SEED_RATIO", "0")
	if c, err := Load(); err != nil || c.SeedRatio != 0 {
		t.Errorf("SEED_RATIO=0: got %v, %v", c, err)
	}
}
