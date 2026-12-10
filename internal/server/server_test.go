package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"plunder/internal/addon"
	"plunder/internal/config"
	"plunder/internal/engine"
)

const (
	alexToken  = "alex-token-0123456789"
	samToken   = "sam-token-0123456789"
	adminToken = "admin-token-0123456789"
	infoHash   = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"
)

func testConfig(users ...config.User) *config.Config {
	return &config.Config{BaseURL: "http://plunder.test", Users: users, AdminToken: adminToken, CacheSize: 20 << 30}
}

// newTestServer serves Alex and Sam in front of an upstream that returns a single torrent stream
// for anything.
func newTestServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"streams": [{"name": "x", "infoHash": "`+infoHash+`", "fileIdx": 0}]}`)
	}))
	t.Cleanup(up.Close)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ups, err := addon.NewUpstreams([]string{up.URL + "/manifest.json"}, 5*time.Second, "test", log)
	if err != nil {
		t.Fatal(err)
	}
	s := New(Options{
		Config: testConfig(config.User{Name: "Alex", Token: alexToken}, config.User{Name: "Sam", Token: samToken}),
		// A zero engine has no torrents, which is all the dashboard needs.
		Engine: &engine.Engine{}, Upstreams: ups, Log: log, Version: "1.2.3", TorrentPort: 42069,
	})
	return s, s.Handler()
}

func do(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	return do(h, httptest.NewRequest(http.MethodGet, path, nil))
}

func TestAccess(t *testing.T) {
	_, h := newTestServer(t)
	cases := []struct {
		path string
		want int
	}{
		{"/" + alexToken + "/manifest.json", http.StatusOK},
		{"/" + samToken + "/manifest.json", http.StatusOK},
		{"/not-a-token-0123456789/manifest.json", http.StatusNotFound},
		{"/" + alexToken[:len(alexToken)-1] + "/manifest.json", http.StatusNotFound},
		// The admin token is for signing in only, never a streaming token.
		{"/" + adminToken + "/manifest.json", http.StatusNotFound},
		// A known token gets past auth to the infohash check, which needs no torrent engine.
		{"/" + alexToken + "/play/not-a-hash/0", http.StatusBadRequest},
		{"/not-a-token-0123456789/play/not-a-hash/0", http.StatusNotFound},
		{"/" + alexToken + "/status", http.StatusNotFound},
	}
	for _, c := range cases {
		if got := get(h, c.path).Code; got != c.want {
			t.Errorf("GET %s = %d, want %d", c.path, got, c.want)
		}
	}
}

// Stream links must carry the requesting person's token, so removing them stops links they have.
func TestStreamURLsCarryThePersonsToken(t *testing.T) {
	_, h := newTestServer(t)
	for _, token := range []string{alexToken, samToken} {
		rec := get(h, "/"+token+"/stream/movie/tt1.json")
		var resp struct {
			Streams []struct {
				URL string `json:"url"`
			} `json:"streams"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil || len(resp.Streams) != 1 {
			t.Fatalf("status %d, %d streams, err %v", rec.Code, len(resp.Streams), err)
		}
		if want := "http://plunder.test/" + token + "/play/" + infoHash + "/0/"; !strings.HasPrefix(resp.Streams[0].URL, want) {
			t.Errorf("stream URL = %q, want prefix %q", resp.Streams[0].URL, want)
		}
	}
}

func TestApply(t *testing.T) {
	s, h := newTestServer(t)
	const newSam = "sam-new-token-0123456789"
	res := s.Apply(testConfig(config.User{Name: "sam", Token: newSam}, config.User{Name: "Mo", Token: "mo-token-0123456789"}))
	if !slices.Equal(res.Removed, []string{"Alex"}) || !slices.Equal(res.NewToken, []string{"sam"}) ||
		!slices.Equal(res.Added, []string{"Mo"}) || res.AdminTokenChanged {
		t.Errorf("Apply = %+v", res)
	}
	for path, want := range map[string]int{
		"/" + alexToken + "/manifest.json": http.StatusNotFound,
		"/" + samToken + "/manifest.json":  http.StatusNotFound,
		"/" + newSam + "/manifest.json":    http.StatusOK,
	} {
		if got := get(h, path).Code; got != want {
			t.Errorf("after applying, GET %s = %d, want %d", path, got, want)
		}
	}
}

func signIn(t *testing.T, h http.Handler, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(url.Values{"token": {token}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return do(h, req)
}

func TestDashboard(t *testing.T) {
	s, h := newTestServer(t)
	if body := get(h, "/admin/").Body.String(); !strings.Contains(body, `name="token"`) {
		t.Fatal("signed-out dashboard should show the sign-in form")
	}
	if rec := signIn(t, h, "wrong-token-0123456789"); rec.Code != http.StatusUnauthorized || len(rec.Result().Cookies()) != 0 {
		t.Errorf("wrong token: %d, cookies %v", rec.Code, rec.Result().Cookies())
	}

	rec := signIn(t, h, adminToken)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "./" {
		t.Fatalf("sign in: %d, Location %q", rec.Code, rec.Header().Get("Location"))
	}
	cookie := rec.Result().Cookies()[0]
	if !cookie.HttpOnly || strings.Contains(cookie.Value, adminToken) {
		t.Errorf("session cookie %+v must be HttpOnly and not contain the token", cookie)
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/", nil)
	req.AddCookie(cookie)
	body := do(h, req).Body.String()
	for _, want := range []string{"Alex", "Sam", "Now playing", "http://plunder.test/" + alexToken + "/manifest.json"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard lacks %q", want)
		}
	}

	// The JSON takes the admin token as a bearer token, and never includes anyone's token.
	req = httptest.NewRequest(http.MethodGet, "/admin/status.json", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	if rec := do(h, req); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), alexToken) {
		t.Errorf("status.json: %d, %s", rec.Code, rec.Body)
	}
	if got := get(h, "/admin/status.json").Code; got != http.StatusUnauthorized {
		t.Errorf("status.json without credentials: %d", got)
	}

	// A new admin token signs everyone out.
	if res := s.Apply(&config.Config{BaseURL: "http://plunder.test", Users: s.access.Load().users,
		AdminToken: "another-admin-0123456789"}); !res.AdminTokenChanged {
		t.Error("admin token change not reported")
	}
	req = httptest.NewRequest(http.MethodGet, "/admin/", nil)
	req.AddCookie(cookie)
	if body := do(h, req).Body.String(); !strings.Contains(body, `name="token"`) {
		t.Error("old session still works after the admin token changed")
	}

	// Without ADMIN_TOKEN there is no dashboard at all.
	s.Apply(&config.Config{BaseURL: "http://plunder.test", Users: s.access.Load().users})
	if got := get(h, "/admin/").Code; got != http.StatusNotFound {
		t.Errorf("dashboard without ADMIN_TOKEN: %d, want 404", got)
	}
}

func TestRevokeEndsOpenStreams(t *testing.T) {
	var tr tracker
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	alexReq, _, alexDone := tr.start(httptest.NewRecorder(), req, caller{name: "Alex", token: alexToken})
	samReq, _, samDone := tr.start(httptest.NewRecorder(), req, caller{name: "Sam", token: samToken})
	defer samDone()

	if n := tr.revoke(alexToken); n != 1 {
		t.Errorf("revoke ended %d streams, want 1", n)
	}
	if !errors.Is(context.Cause(alexReq.Context()), errRevoked) {
		t.Errorf("Alex's stream: cause %v, want errRevoked", context.Cause(alexReq.Context()))
	}
	if samReq.Context().Err() != nil {
		t.Error("revoking Alex ended Sam's stream")
	}
	alexDone()
	if n := tr.revoke(alexToken); n != 0 {
		t.Errorf("finished streams are still tracked: %d", n)
	}
}

func TestNetworkOf(t *testing.T) {
	same := [][2]string{
		{"203.0.113.7", "203.0.113.200"},                 // a carrier moving a phone around
		{"2001:db8:1:2:aaaa::1", "2001:db8:1:2:bbbb::9"}, // IPv6 privacy addresses at home
		{"::ffff:203.0.113.7", "203.0.113.8"},            // IPv4-mapped
		{"127.0.0.1", "192.168.0.20"},                    // the server itself and the LAN
		{"10.0.0.5", "fd00::5"},
	}
	for _, p := range same {
		if networkOf(p[0]) != networkOf(p[1]) {
			t.Errorf("%s and %s should be one network", p[0], p[1])
		}
	}
	if networkOf("203.0.113.7") == networkOf("198.51.100.7") || networkOf("2001:db8:1:2::1") == networkOf("2001:db8:1:3::1") {
		t.Error("different networks were merged")
	}
}

func TestRateMeter(t *testing.T) {
	var m rateMeter
	start := time.Now()
	if d, _ := m.rate("x", start, 0, 0); d != -1 {
		t.Errorf("first sample: %v, want unknown", d)
	}
	if d, u := m.rate("x", start.Add(4*time.Second), 8<<20, 4<<20); d != 2<<20 || u != 1<<20 {
		t.Errorf("rate = %v, %v; want 2 MiB/s, 1 MiB/s", d, u)
	}
	// A quick refresh reuses the last speed rather than measuring over a tiny gap.
	if d, _ := m.rate("x", start.Add(5*time.Second), 9<<20, 4<<20); d != 2<<20 {
		t.Errorf("quick refresh: %v", d)
	}
	// Counters going backwards (torrent added again) restart the measurement.
	if d, _ := m.rate("x", start.Add(10*time.Second), 0, 0); d != -1 {
		t.Errorf("after counters restarted: %v", d)
	}
}
