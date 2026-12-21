// Package settings holds Plunder's runtime settings, edited from the admin UI and stored in the database.
package settings

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Settings are stored as one JSON blob; keys missing from it take their value from Defaults, so new
// settings need no migration. Durations encode as nanoseconds (time.Duration's JSON form).
type Settings struct {
	// Public URL players use to reach Plunder; "" derives it from each request.
	BaseURL  string `json:"baseUrl"`
	LogLevel string `json:"logLevel"`
	// Soft limit for torrent data on disk; idle torrents are evicted above it.
	CacheSize int64 `json:"cacheSize"`
	// Idle torrents (no open streams) are dropped after this long.
	IdleTimeout time.Duration `json:"idleTimeout"`
	// Fixed readahead in bytes, or 0 for the automatic policy.
	Readahead int64 `json:"readahead"`
	// How long a stream request waits for torrent metadata before giving up.
	MetadataTimeout time.Duration `json:"metadataTimeout"`
	// Per-upstream timeout for stream requests.
	UpstreamTimeout time.Duration `json:"upstreamTimeout"`
	// Pass plain HTTP(S) streams from upstreams through unchanged.
	PassthroughHTTP bool `json:"passthroughHttp"`
	// Upload to peers while a torrent is active. Needs a restart.
	Upload bool `json:"upload"`
	// Most that is uploaded to peers, in Mbps across all torrents; 0 is unlimited. What viewers
	// stream doesn't count.
	UploadLimitMbps float64 `json:"uploadLimitMbps"`
	// After its last stream closes, keep seeding a torrent until it has uploaded SeedRatio times
	// what it downloaded, or for at most SeedTime. 0 turns the ratio goal off.
	SeedRatio float64       `json:"seedRatio"`
	SeedTime  time.Duration `json:"seedTime"`
	// Incoming peer port; 0 picks a random one. Needs a restart.
	TorrentPort int `json:"torrentPort"`
	// Gluetun control server; "" means no VPN port forwarding. Both need a restart.
	GluetunURL    string `json:"gluetunUrl"`
	GluetunAPIKey string `json:"gluetunApiKey"`
	// How long playback history and metrics are kept.
	HistoryRetention time.Duration `json:"historyRetention"`
}

func Defaults() Settings {
	return Settings{
		LogLevel:         "info",
		CacheSize:        20 << 30,
		IdleTimeout:      30 * time.Minute,
		MetadataTimeout:  60 * time.Second,
		UpstreamTimeout:  10 * time.Second,
		PassthroughHTTP:  true,
		Upload:           true,
		SeedRatio:        1.5,
		SeedTime:         24 * time.Hour,
		TorrentPort:      42069,
		HistoryRetention: 90 * 24 * time.Hour,
	}
}

// Smallest cache that still holds the pieces a couple of concurrent streams keep in flight.
const minCacheSize = 256 << 20

// Validate reports every invalid field at once, worded for the settings page.
func (s Settings) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	// Players' URLs are built by appending paths to BaseURL, so it must end at the host or a path.
	if s.BaseURL != "" && (!isHTTPURL(s.BaseURL) || strings.HasSuffix(s.BaseURL, "/") || strings.ContainsAny(s.BaseURL, "?#")) {
		add("Public URL must be an absolute http(s) URL without a trailing slash, such as http://192.168.1.10:8080, or empty to use the address players connect to")
	}
	switch s.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		add("Log level must be one of debug, info, warn or error")
	}
	if s.CacheSize < minCacheSize {
		add("Cache size must be at least %s", FormatSize(minCacheSize))
	}
	if s.IdleTimeout <= 0 {
		add("Idle timeout must be greater than zero")
	}
	if s.Readahead != 0 && s.Readahead < 1<<20 {
		add("Readahead must be at least 1 MB, or 0 for automatic")
	}
	if s.MetadataTimeout <= 0 {
		add("Metadata timeout must be greater than zero")
	}
	if s.UpstreamTimeout <= 0 {
		add("Upstream timeout must be greater than zero")
	}
	if !(s.UploadLimitMbps >= 0) || math.IsInf(s.UploadLimitMbps, 0) {
		add("Upload limit must be a number of at least 0 (0 is unlimited)")
	}
	if !(s.SeedRatio >= 0) || math.IsInf(s.SeedRatio, 0) { // the negated form also rejects NaN
		add("Seed ratio must be a number of at least 0 (0 turns seeding after playback off)")
	}
	if s.SeedTime < 0 {
		add("Seed time must not be negative")
	}
	if s.TorrentPort < 0 || s.TorrentPort > 65535 {
		add("Torrent port must be between 0 and 65535 (0 picks a random port)")
	}
	if s.GluetunURL != "" && !isHTTPURL(s.GluetunURL) {
		add("Gluetun control URL must be an absolute http(s) URL such as http://gluetun:8000, or empty to turn VPN port forwarding off")
	}
	if s.HistoryRetention < 24*time.Hour {
		add("History retention must be at least 1 day")
	}
	return errors.Join(errs...)
}

func isHTTPURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// RestartRequired reports whether going from old to new changes a setting that only takes effect when
// the torrent client is recreated.
func RestartRequired(old, new Settings) bool {
	return old.Upload != new.Upload || old.TorrentPort != new.TorrentPort ||
		old.GluetunURL != new.GluetunURL || old.GluetunAPIKey != new.GluetunAPIKey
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
	if err != nil || n < 0 || n*mult >= math.MaxInt64 {
		return 0, errors.New("expected a size like 20GB or 512MB")
	}
	return int64(n * mult), nil
}

// FormatSize renders n in the largest binary unit that keeps the number at least 1, with at most one
// decimal ("20 GB", "512 MB", "1.5 GB"). ParseSize reads the result back.
func FormatSize(n int64) string {
	units := [...]string{"B", "KB", "MB", "GB", "TB"}
	v := float64(n)
	i := 0
	for i < len(units)-1 && math.Abs(v) >= 1024 {
		v /= 1024
		i++
	}
	v = math.Round(v*10) / 10
	if math.Abs(v) >= 1024 && i < len(units)-1 { // 1023.96 MB rounds up into the next unit
		v /= 1024
		i++
	}
	return strconv.FormatFloat(v, 'f', -1, 64) + " " + units[i]
}
