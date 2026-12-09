// Package config loads Plunder's settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	// Public base URL that clients use to reach this server, without a trailing slash.
	BaseURL string
	// Secret path segment that guards every addon and stream endpoint.
	Token string
	// Manifest URLs of the Stremio addons whose streams are wrapped.
	Upstreams []string

	ListenAddr string
	DataDir    string

	// Soft limit for torrent data on disk; idle torrents are evicted above it.
	CacheSize int64
	// Idle torrents (no open streams) are dropped after this long.
	IdleTimeout time.Duration
	// How long a stream request waits for torrent metadata before giving up.
	MetadataTimeout time.Duration
	// Per-upstream timeout for stream requests.
	UpstreamTimeout time.Duration
	// Fixed readahead in bytes, or 0 for the automatic policy (see engine.ReadaheadFor).
	Readahead int64

	TorrentPort int
	// Upload to peers while a torrent is active.
	Upload bool
	// After its last stream closes, keep seeding a torrent until it has uploaded SeedRatio times
	// what it downloaded, or for at most SeedTime. 0 turns the ratio goal off.
	SeedRatio float64
	SeedTime  time.Duration
	// Pass plain HTTP(S) streams from upstreams through unchanged.
	PassthroughHTTP bool

	GluetunControlURL string
	GluetunAPIKey     string

	LogLevel string
}

func Load() (*Config, error) {
	var errs []error
	c := &Config{
		BaseURL:           strings.TrimRight(strings.TrimSpace(os.Getenv("BASE_URL")), "/"),
		Token:             strings.TrimSpace(os.Getenv("TOKEN")),
		Upstreams:         splitURLs(os.Getenv("UPSTREAM_ADDONS")),
		ListenAddr:        env("LISTEN_ADDR", ":8080"),
		DataDir:           env("DATA_DIR", "/data"),
		GluetunControlURL: strings.TrimRight(strings.TrimSpace(os.Getenv("GLUETUN_CONTROL_URL")), "/"),
		GluetunAPIKey:     strings.TrimSpace(os.Getenv("GLUETUN_API_KEY")),
		LogLevel:          env("LOG_LEVEL", "info"),
	}

	if c.BaseURL == "" {
		errs = append(errs, errors.New("BASE_URL is required (the URL your players use to reach Plunder, e.g. http://192.168.1.10:8080)"))
	} else if u, err := url.Parse(c.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, fmt.Errorf("BASE_URL %q must be an absolute http(s) URL", c.BaseURL))
	}
	if len(c.Token) < 16 {
		errs = append(errs, errors.New("TOKEN is required and must be at least 16 characters (e.g. `openssl rand -hex 16`)"))
	} else if strings.ContainsAny(c.Token, "/?#% ") {
		errs = append(errs, errors.New("TOKEN must not contain '/', '?', '#', '%' or spaces"))
	}
	if len(c.Upstreams) == 0 {
		errs = append(errs, errors.New("UPSTREAM_ADDONS is required: one or more Stremio addon manifest URLs, comma separated"))
	}
	for i, u := range c.Upstreams {
		parsed, err := url.Parse(u)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || !strings.HasSuffix(parsed.Path, "/manifest.json") {
			errs = append(errs, fmt.Errorf("UPSTREAM_ADDONS entry %d must be an http(s) URL ending in /manifest.json", i+1))
		}
	}

	c.CacheSize = parseField(&errs, "CACHE_SIZE", "20GB", ParseSize)
	c.Readahead = parseField(&errs, "READAHEAD", "auto", parseReadahead)
	c.IdleTimeout = parseField(&errs, "IDLE_TIMEOUT", "30m", time.ParseDuration)
	c.MetadataTimeout = parseField(&errs, "METADATA_TIMEOUT", "60s", time.ParseDuration)
	c.UpstreamTimeout = parseField(&errs, "UPSTREAM_TIMEOUT", "10s", time.ParseDuration)
	c.TorrentPort = parseField(&errs, "TORRENT_PORT", "42069", strconv.Atoi)
	c.Upload = parseField(&errs, "UPLOAD", "true", strconv.ParseBool)
	c.PassthroughHTTP = parseField(&errs, "PASSTHROUGH_HTTP", "true", strconv.ParseBool)
	c.SeedRatio = parseField(&errs, "SEED_RATIO", "1.5", func(s string) (float64, error) { return strconv.ParseFloat(s, 64) })
	c.SeedTime = parseField(&errs, "SEED_TIME", "24h", time.ParseDuration)

	if c.TorrentPort < 0 || c.TorrentPort > 65535 {
		errs = append(errs, errors.New("TORRENT_PORT must be between 0 and 65535"))
	}

	if !(c.SeedRatio >= 0) { // also rejects NaN
		errs = append(errs, errors.New("SEED_RATIO must not be negative (0 turns seeding after playback off)"))
	}
	if c.SeedTime < 0 {
		errs = append(errs, errors.New("SEED_TIME must not be negative"))
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return c, nil
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// splitURLs splits a list of URLs separated by commas, spaces or newlines. A comma only separates
// two URLs when another URL follows it, because addon URLs often carry commas in their settings
// (Torrentio's qualityfilter=480p,720p, for example). stremio:// install links become https://.
func splitURLs(s string) []string {
	var out []string
	add := func(part string) {
		if part = strings.Trim(part, ","); part != "" {
			if strings.HasPrefix(strings.ToLower(part), "stremio://") {
				part = "https://" + part[len("stremio://"):]
			}
			out = append(out, part)
		}
	}
	for _, field := range strings.Fields(s) {
		start := 0
		for i := 0; i < len(field); i++ {
			if field[i] == ',' && startsWithURL(field[i+1:]) {
				add(field[start:i])
				start = i + 1
			}
		}
		add(field[start:])
	}
	return out
}

func startsWithURL(s string) bool {
	s = strings.ToLower(s)
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "stremio://")
}

func parseField[T any](errs *[]error, key, def string, parse func(string) (T, error)) T {
	raw := env(key, def)
	v, err := parse(raw)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s: invalid value %q: %w", key, raw, err))
	}
	return v
}

// parseReadahead accepts "auto" (returned as 0) or a size of at least 1MB.
func parseReadahead(s string) (int64, error) {
	if strings.EqualFold(strings.TrimSpace(s), "auto") {
		return 0, nil
	}
	n, err := ParseSize(s)
	if err != nil {
		return 0, errors.New(`expected "auto" or a size like 128MB`)
	}
	if n < 1<<20 {
		return 0, errors.New("must be at least 1MB")
	}
	return n, nil
}

// ParseSize parses sizes such as "20GB", "512MiB", "1.5G" or a plain byte count. Units are
// binary (1 GB = 1024 MiB), matching what people expect from disk sizes in tools like df.
func ParseSize(s string) (int64, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	units := []struct {
		suffix string
		mult   float64
	}{
		{"TIB", 1 << 40}, {"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10},
		{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10},
		{"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10},
		{"B", 1},
	}
	mult := 1.0
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			mult = u.mult
			s = strings.TrimSpace(strings.TrimSuffix(s, u.suffix))
			break
		}
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n < 0 {
		return 0, errors.New("expected a size like 20GB or 512MB")
	}
	return int64(n * mult), nil
}
