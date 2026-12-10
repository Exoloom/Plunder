// Package config loads Plunder's settings from environment variables: the `environment:` of the
// plunder service in docker-compose.yml.
package config

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Keys lists every environment variable Plunder reads.
var Keys = []string{
	"BASE_URL", "USERS", "ADMIN_TOKEN", "TOKEN", "UPSTREAM_ADDONS", "LISTEN_ADDR", "DATA_DIR",
	"CACHE_SIZE", "READAHEAD", "IDLE_TIMEOUT", "METADATA_TIMEOUT", "UPSTREAM_TIMEOUT", "TORRENT_PORT",
	"UPLOAD", "PASSTHROUGH_HTTP", "SEED_RATIO", "SEED_TIME", "GLUETUN_CONTROL_URL", "GLUETUN_API_KEY",
	"LOG_LEVEL",
}

// LiveKeys are the Keys that apply while running, when the compose file is saved. The others
// only take effect when the container is recreated.
var LiveKeys = []string{"USERS", "ADMIN_TOKEN", "TOKEN"}

// User is someone allowed to stream. Their token is the secret part of their addon URL.
type User struct {
	Name  string
	Token string
}

type Config struct {
	// Public base URL that clients use to reach this server, without a trailing slash.
	BaseURL string
	// Everyone who may stream, from USERS. Names (ignoring case) and tokens are unique.
	Users []User
	// Signs in to the dashboard at BASE_URL/admin. Empty turns the dashboard off.
	AdminToken string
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

// Environ reads every key in Keys from the process environment ("" when unset).
func Environ() map[string]string {
	env := make(map[string]string, len(Keys))
	for _, k := range Keys {
		env[k] = os.Getenv(k)
	}
	return env
}

// Load reads the settings from the process environment.
func Load() (*Config, error) { return Parse(Environ()) }

// Parse reads the settings from env, which maps keys from Keys to their values.
func Parse(env map[string]string) (*Config, error) {
	l := &loader{env: env}
	c := &Config{
		BaseURL:           strings.TrimRight(l.raw("BASE_URL"), "/"),
		Upstreams:         splitURLs(l.raw("UPSTREAM_ADDONS")),
		ListenAddr:        l.str("LISTEN_ADDR", ":8080"),
		DataDir:           l.str("DATA_DIR", "/data"),
		GluetunControlURL: strings.TrimRight(l.raw("GLUETUN_CONTROL_URL"), "/"),
		GluetunAPIKey:     l.raw("GLUETUN_API_KEY"),
		LogLevel:          l.str("LOG_LEVEL", "info"),
	}

	if c.BaseURL == "" {
		l.fail("BASE_URL is required (the URL your players use to reach Plunder, e.g. http://192.168.1.10:8080)")
	} else if u, err := url.Parse(c.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		l.fail(fmt.Sprintf("BASE_URL %q must be an absolute http(s) URL", c.BaseURL))
	}
	c.AdminToken = l.raw("ADMIN_TOKEN")
	c.Users = l.users()
	if c.AdminToken != "" {
		switch {
		case len(c.AdminToken) < 16 || strings.ContainsAny(c.AdminToken, " \t\n"):
			l.fail("ADMIN_TOKEN must be at least 16 characters, without spaces (e.g. `openssl rand -hex 16`)")
		case slices.ContainsFunc(c.Users, func(u User) bool { return u.Token == c.AdminToken }):
			l.fail("ADMIN_TOKEN must not be anyone's streaming token: it would end up in stream links")
		case l.raw("TOKEN") != "":
			// Upgraded from 0.1: TOKEN is already the owner's addon URL, so ADMIN_TOKEN only signs in.
		case slices.ContainsFunc(c.Users, func(u User) bool { return strings.EqualFold(u.Name, AdminName) }):
			l.fail("USERS: the name " + AdminName + " is taken by the admin's own addon URL, which comes with ADMIN_TOKEN")
		default:
			c.Users = append([]User{{Name: AdminName, Token: AdminStreamToken(c.AdminToken)}}, c.Users...)
		}
	}
	if len(c.Users) == 0 && l.raw("TOKEN") == "" {
		l.fail("set ADMIN_TOKEN, USERS or both: nobody can stream yet (make tokens with `openssl rand -hex 16`)")
	}
	if len(c.Upstreams) == 0 {
		l.fail("UPSTREAM_ADDONS is required: one or more Stremio addon manifest URLs, comma separated")
	}
	for i, u := range c.Upstreams {
		parsed, err := url.Parse(u)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || !strings.HasSuffix(parsed.Path, "/manifest.json") {
			l.fail(fmt.Sprintf("UPSTREAM_ADDONS entry %d must be an http(s) URL ending in /manifest.json", i+1))
		}
	}

	c.CacheSize = parseField(l, "CACHE_SIZE", "20GB", ParseSize)
	c.Readahead = parseField(l, "READAHEAD", "auto", parseReadahead)
	c.IdleTimeout = parseField(l, "IDLE_TIMEOUT", "30m", time.ParseDuration)
	c.MetadataTimeout = parseField(l, "METADATA_TIMEOUT", "60s", time.ParseDuration)
	c.UpstreamTimeout = parseField(l, "UPSTREAM_TIMEOUT", "10s", time.ParseDuration)
	c.TorrentPort = parseField(l, "TORRENT_PORT", "42069", strconv.Atoi)
	c.Upload = parseField(l, "UPLOAD", "true", strconv.ParseBool)
	c.PassthroughHTTP = parseField(l, "PASSTHROUGH_HTTP", "true", strconv.ParseBool)
	c.SeedRatio = parseField(l, "SEED_RATIO", "1.5", func(s string) (float64, error) { return strconv.ParseFloat(s, 64) })
	c.SeedTime = parseField(l, "SEED_TIME", "24h", time.ParseDuration)

	if c.TorrentPort < 0 || c.TorrentPort > 65535 {
		l.fail("TORRENT_PORT must be between 0 and 65535")
	}
	if !(c.SeedRatio >= 0) { // also rejects NaN
		l.fail("SEED_RATIO must not be negative (0 turns seeding after playback off)")
	}
	if c.SeedTime < 0 {
		l.fail("SEED_TIME must not be negative")
	}

	if err := errors.Join(l.errs...); err != nil {
		return nil, err
	}
	return c, nil
}

type loader struct {
	env  map[string]string
	errs []error
}

func (l *loader) raw(key string) string {
	if !slices.Contains(Keys, key) {
		panic("config: " + key + " is missing from Keys, so Environ would never read it")
	}
	return strings.TrimSpace(l.env[key])
}

func (l *loader) str(key, def string) string {
	if v := l.raw(key); v != "" {
		return v
	}
	return def
}

func (l *loader) fail(msg string) { l.errs = append(l.errs, errors.New(msg)) }

// users reads USERS: one `name: token` line per person, with blank lines and # comments allowed.
// Errors give line numbers and never a token, since they end up in logs.
func (l *loader) users() []User {
	block, legacy := l.raw("USERS"), l.raw("TOKEN")
	var users []User
	names := map[string]bool{} // lowercased, so logs can't show two different "alex"es
	tokens := map[string]bool{}
	if legacy != "" {
		// Plunder 0.1 had one TOKEN. It keeps working, as a person called owner.
		if err := checkToken(legacy); err != nil {
			l.fail("TOKEN " + err.Error())
		} else {
			users = append(users, User{Name: "owner", Token: legacy})
			names["owner"], tokens[legacy] = true, true
		}
	}
	for i, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		at := fmt.Sprintf("USERS line %d", i+1)
		cut := strings.LastIndex(line, ":")
		if cut < 0 {
			l.fail(at + " must look like `name: token`")
			continue
		}
		name, token := strings.TrimSpace(line[:cut]), strings.TrimSpace(line[cut+1:])
		switch key := strings.ToLower(name); {
		case !validName(name):
			l.fail(at + ": a name is 1 to 32 letters, digits, spaces, or . _ - '")
		case key == "owner" && legacy != "":
			l.fail(at + ": the name owner is taken by TOKEN")
		case names[key]:
			l.fail(fmt.Sprintf("%s: the name %q is used twice", at, name))
		default:
			names[key] = true
		}
		if err := checkToken(token); err != nil {
			l.fail(at + ": the token " + err.Error())
		} else if tokens[token] {
			l.fail(at + ": the token is already someone else's")
		}
		tokens[token] = true
		users = append(users, User{Name: name, Token: token})
	}
	return users
}

// AdminName is the person ADMIN_TOKEN streams as.
const AdminName = "admin"

// AdminStreamToken is the token in the admin's own addon URL. Addon URLs end up in players, logs
// and stream links, so it's a one-way hash: a leaked URL doesn't reveal ADMIN_TOKEN, and a new
// ADMIN_TOKEN gives a new URL.
func AdminStreamToken(adminToken string) string {
	mac := hmac.New(sha256.New, []byte(adminToken))
	mac.Write([]byte("plunder admin stream token"))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// checkToken validates a secret that goes into URL paths.
func checkToken(t string) error {
	if len(t) < 16 {
		return errors.New("must be at least 16 characters (e.g. `openssl rand -hex 16`)")
	}
	if strings.ContainsAny(t, "/?#% \t") {
		return errors.New("must not contain '/', '?', '#', '%' or spaces")
	}
	return nil
}

// validName allows letters (any script), digits, spaces and . _ - ' so names like "Mum's TV" work.
// Names only ever appear escaped: in HTML and as quoted log values.
func validName(s string) bool {
	if s == "" || utf8.RuneCountInString(s) > 32 {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(" ._-'", r) {
			return false
		}
	}
	return true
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

func parseField[T any](l *loader, key, def string, parse func(string) (T, error)) T {
	raw := l.str(key, def)
	v, err := parse(raw)
	if err != nil {
		l.errs = append(l.errs, fmt.Errorf("%s: invalid value %q: %w", key, raw, err))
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
