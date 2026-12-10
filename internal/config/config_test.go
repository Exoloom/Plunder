package config

import (
	"slices"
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

// env returns a valid environment with the given overrides.
func env(overrides map[string]string) map[string]string {
	e := map[string]string{
		"BASE_URL":        "http://192.168.1.10:8080",
		"UPSTREAM_ADDONS": "https://a.example/manifest.json",
	}
	for k, v := range overrides {
		e[k] = v
	}
	return e
}

func TestUsers(t *testing.T) {
	const a, b = "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb"
	c, err := Parse(env(map[string]string{"USERS": `
		# family
		Alex: ` + a + `

		Mum's TV:` + b + `
	`}))
	if err != nil {
		t.Fatal(err)
	}
	if want := []User{{"Alex", a}, {"Mum's TV", b}}; !slices.Equal(c.Users, want) {
		t.Errorf("Users = %v, want %v", c.Users, want)
	}

	// Plunder 0.1's single TOKEN keeps working.
	c, err = Parse(env(map[string]string{"TOKEN": a}))
	if err != nil || !slices.Equal(c.Users, []User{{"owner", a}}) {
		t.Errorf("legacy TOKEN: %v, %v", c, err)
	}

	// ADMIN_TOKEN alone is enough: the admin streams with a token derived from it, never with it.
	const admin = "cccccccccccccccc"
	c, err = Parse(env(map[string]string{"ADMIN_TOKEN": admin}))
	if err != nil || len(c.Users) != 1 || c.Users[0].Name != AdminName {
		t.Fatalf("ADMIN_TOKEN only: %v, %v", c, err)
	}
	if tok := c.Users[0].Token; tok == admin || strings.Contains(tok, admin) || checkToken(tok) != nil ||
		tok != AdminStreamToken(admin) || tok == AdminStreamToken(admin+"x") {
		t.Errorf("admin stream token %q must be valid, stable and unrelated to ADMIN_TOKEN", tok)
	}
	c, err = Parse(env(map[string]string{"ADMIN_TOKEN": admin, "USERS": "Alex: " + a}))
	if err != nil || !slices.Equal(c.Users, []User{{AdminName, AdminStreamToken(admin)}, {"Alex", a}}) {
		t.Errorf("ADMIN_TOKEN and USERS: %v, %v", c, err)
	}

	// With 0.1's TOKEN, that stays the owner's addon URL, USERS adds others and ADMIN_TOKEN only
	// signs in.
	c, err = Parse(env(map[string]string{"TOKEN": a, "USERS": "Alex: " + b, "ADMIN_TOKEN": admin}))
	if err != nil || !slices.Equal(c.Users, []User{{"owner", a}, {"Alex", b}}) {
		t.Errorf("TOKEN, USERS and ADMIN_TOKEN: %v, %v", c, err)
	}

	bad := map[string]map[string]string{
		"no users":          {},
		"only comments":     {"USERS": "# Alex: <random token>"},
		"admin name taken":  {"USERS": "Admin: " + a, "ADMIN_TOKEN": b},
		"owner taken":       {"TOKEN": a, "USERS": "Owner: " + b},
		"TOKEN in USERS":    {"TOKEN": a, "USERS": "alex: " + a},
		"no colon":          {"USERS": a},
		"empty name":        {"USERS": ": " + a},
		"bad name":          {"USERS": "al/ex: " + a},
		"long name":         {"USERS": strings.Repeat("x", 33) + ": " + a},
		"same name":         {"USERS": "alex: " + a + "\nALEX: " + b},
		"short token":       {"USERS": "alex: short"},
		"slash in token":    {"USERS": "alex: aaaaaaaa/aaaaaaaa"},
		"same token":        {"USERS": "alex: " + a + "\nsam: " + a},
		"swapped":           {"USERS": a + ": alex"},
		"short admin":       {"USERS": "alex: " + a, "ADMIN_TOKEN": "short"},
		"user placeholder":  {"USERS": "me: <random token>"},
		"admin placeholder": {"USERS": "alex: " + a, "ADMIN_TOKEN": "<another random token>"},
		"admin is a stream": {"USERS": "alex: " + a, "ADMIN_TOKEN": a},
	}
	for what, e := range bad {
		_, err := Parse(env(e))
		if err == nil {
			t.Errorf("%s: should be rejected", what)
		} else if strings.Contains(err.Error(), a) || strings.Contains(err.Error(), b) {
			t.Errorf("%s: error reveals a token: %v", what, err)
		}
	}
}

func TestKeysCoverEverythingRead(t *testing.T) {
	// Parse panics on a key missing from Keys; make sure every path runs.
	for _, e := range []map[string]string{
		env(map[string]string{"USERS": "alex: aaaaaaaaaaaaaaaa", "ADMIN_TOKEN": "cccccccccccccccc"}),
		env(map[string]string{"TOKEN": "aaaaaaaaaaaaaaaa"}),
	} {
		if _, err := Parse(e); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range LiveKeys {
		if !slices.Contains(Keys, k) {
			t.Errorf("live key %s is not in Keys", k)
		}
	}
}
