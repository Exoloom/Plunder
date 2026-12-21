package web

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"plunder/internal/app"
	"plunder/internal/engine"
	"plunder/internal/logbuf"
	"plunder/internal/settings"
	"plunder/internal/store"
)

var ctx = context.Background()

type harness struct {
	t   *testing.T
	app *app.App
	w   *Web
	h   http.Handler
	jar map[string]string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "plunder.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	logs := logbuf.New(100)
	a, err := app.New(app.Config{
		Store: st, Version: "test", Logs: logs, Level: new(slog.LevelVar), DataDir: t.TempDir(), Listen: "127.0.0.1:0",
		Log: slog.New(logs.Handler(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn}))),
	})
	if err != nil {
		t.Fatal(err)
	}
	w := New(a)
	return &harness{t: t, app: a, w: w, h: w.Handler(), jar: map[string]string{}}
}

const (
	adminUser = "captain"
	adminPass = "correct horse"
)

// setUp creates the admin directly, as if setup had finished.
func (h *harness) setUp() {
	h.t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(adminPass), bcrypt.MinCost)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.app.Store.SetAdmin(ctx, store.Admin{Username: adminUser, PasswordHash: hash}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) signIn() {
	h.t.Helper()
	res := h.post("/login", url.Values{"username": {adminUser}, "password": {adminPass}})
	if res.Code != http.StatusSeeOther || h.jar[sessionCookie] == "" {
		h.t.Fatalf("sign in: %d %s", res.Code, res.Body)
	}
}

// do sends a request from this site, carrying and collecting cookies like a browser.
func (h *harness) do(req *http.Request) *httptest.ResponseRecorder {
	for k, v := range h.jar {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	res := httptest.NewRecorder()
	h.h.ServeHTTP(res, req)
	for _, c := range res.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(h.jar, c.Name)
		} else {
			h.jar[c.Name] = c.Value
		}
	}
	return res
}

func (h *harness) get(path string) *httptest.ResponseRecorder {
	return h.do(httptest.NewRequest(http.MethodGet, path, nil))
}

func (h *harness) post(path string, form url.Values) *httptest.ResponseRecorder {
	return h.postFrom("http://example.com", path, form)
}

func (h *harness) postFrom(origin, path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	return h.do(req)
}

func expectRedirect(t *testing.T, res *httptest.ResponseRecorder, prefix string) {
	t.Helper()
	if res.Code != http.StatusSeeOther && res.Code != http.StatusMovedPermanently {
		t.Fatalf("got %d, want a redirect to %s; body: %.300s", res.Code, prefix, res.Body)
	}
	if loc := res.Header().Get("Location"); !strings.HasPrefix(loc, prefix) {
		t.Fatalf("redirected to %q, want %s", loc, prefix)
	}
}

func TestEverythingGoesToSetupFirst(t *testing.T) {
	h := newHarness(t)
	for _, p := range []string{"/", "/admin/", "/admin/users", "/login", "/invite/abc", "/u/0123"} {
		expectRedirect(t, h.get(p), "/setup")
	}
	if res := h.get("/setup"); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "Admin account") {
		t.Fatalf("setup page: %d", res.Code)
	}
	if res := h.get("/static/tokens.css"); res.Code != http.StatusOK {
		t.Fatalf("static before setup: %d", res.Code)
	}
}

// Pages link assets by content hash so browsers never refetch them between navigations; any
// other URL for the same file still revalidates, so a new build is picked up.
func TestStaticAssetsCacheByContentHash(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	body := h.get("/login").Body.String()
	i := strings.Index(body, `src="/static/brand/logo.svg?v=`)
	if i < 0 {
		t.Fatalf("login page doesn't link a versioned logo: %.400s", body)
	}
	logo := body[i+len(`src="`):]
	logo = logo[:strings.IndexByte(logo, '"')]

	res := h.get(logo)
	etag := res.Header().Get("ETag")
	if res.Code != http.StatusOK || res.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" || etag == "" {
		t.Fatalf("versioned logo: %d cache=%q etag=%q", res.Code, res.Header().Get("Cache-Control"), etag)
	}
	for _, p := range []string{"/static/brand/logo.svg", "/static/brand/logo.svg?v=stale"} {
		if res := h.get(p); res.Code != http.StatusOK || res.Header().Get("Cache-Control") != "no-cache" || res.Header().Get("ETag") != etag {
			t.Errorf("%s: %d cache=%q etag=%q", p, res.Code, res.Header().Get("Cache-Control"), res.Header().Get("ETag"))
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/static/brand/logo.svg", nil)
	req.Header.Set("If-None-Match", etag)
	if res := h.do(req); res.Code != http.StatusNotModified || res.Body.Len() != 0 {
		t.Errorf("revalidation: %d with %d bytes", res.Code, res.Body.Len())
	}
	if res := h.get("/static/nope.css"); res.Code != http.StatusNotFound {
		t.Errorf("missing asset: %d", res.Code)
	}
}

func TestSetupWizardCreatesAdminAndSignsIn(t *testing.T) {
	h := newHarness(t)
	h.get("/setup")
	res := h.post("/setup", url.Values{"step": {"1"}, "username": {"captain"}, "password": {"short"}, "confirm": {"short"}})
	if res.Code != http.StatusUnprocessableEntity || !strings.Contains(res.Body.String(), "At least 8 characters") {
		t.Fatalf("short password: %d", res.Code)
	}
	expectRedirect(t, h.post("/setup", url.Values{"step": {"1"}, "username": {"captain"}, "password": {adminPass}, "confirm": {adminPass}}), "/setup?step=2")
	expectRedirect(t, h.post("/setup", url.Values{"step": {"2"}, "url_mode": {"auto"}, "vpn": {"none"}, "torrent_port": {"42069"}}), "/setup?step=3")
	expectRedirect(t, h.post("/setup", url.Values{"step": {"3"}, "action": {"continue"}}), "/setup?step=4")
	expectRedirect(t, h.post("/setup", url.Values{"step": {"4"}, "action": {"finish"}}), "/admin/")

	adm, err := h.app.Store.Admin(ctx)
	if err != nil || adm.Username != "captain" || bcrypt.CompareHashAndPassword(adm.PasswordHash, []byte(adminPass)) != nil {
		t.Fatalf("admin after setup: %+v %v", adm, err)
	}
	if res := h.get("/admin/"); res.Code != http.StatusOK {
		t.Fatalf("dashboard after setup: %d", res.Code)
	}
	if res := h.get("/setup"); res.Code != http.StatusNotFound {
		t.Fatalf("setup after finishing: %d", res.Code)
	}
}

func TestSignedOutAdminGoesToLogin(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	expectRedirect(t, h.get("/admin/users"), "/login?next=%2Fadmin%2Fusers")
	expectRedirect(t, h.get("/"), "/login")
	if res := h.get("/setup"); res.Code != http.StatusNotFound {
		t.Fatalf("setup after setup: %d", res.Code)
	}
	if res := h.post("/setup", url.Values{"step": {"1"}}); res.Code != http.StatusNotFound {
		t.Fatalf("setup POST after setup: %d", res.Code)
	}
	h.signIn()
	if res := h.get("/admin/users"); res.Code != http.StatusOK {
		t.Fatalf("users when signed in: %d", res.Code)
	}
	expectRedirect(t, h.post("/logout", nil), "/login")
	expectRedirect(t, h.get("/admin/users"), "/login")
}

func TestSessionExpirySlides(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	h.signIn()
	id := hashToken(h.jar[sessionCookie])
	// A session last used two minutes ago that would expire in an hour.
	old := time.Now().Add(-2 * time.Minute)
	if err := h.app.Store.TouchSession(ctx, id, old, time.Now().Add(time.Hour), "1.2.3.4"); err != nil {
		t.Fatal(err)
	}
	if res := h.get("/admin/users"); res.Code != http.StatusOK {
		t.Fatalf("users: %d", res.Code)
	}
	se, err := h.app.Store.Session(ctx, id)
	if err != nil || time.Until(se.ExpiresAt) < sessionTTL-time.Minute || !se.LastSeen.After(old) {
		t.Fatalf("session after use: %+v %v", se, err)
	}
	// Expired sessions don't sign anyone in.
	if err := h.app.Store.TouchSession(ctx, id, old, time.Now().Add(-time.Second), "1.2.3.4"); err != nil {
		t.Fatal(err)
	}
	expectRedirect(t, h.get("/admin/users"), "/login")
}

func TestCrossOriginPostsAreRejected(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	h.signIn()
	form := url.Values{"name": {"evil"}, "days": {"7"}}
	if res := h.postFrom("https://evil.example", "/admin/users", form); res.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST: %d", res.Code)
	}
	if res := h.postFrom("", "/admin/users", form); res.Code != http.StatusForbidden {
		t.Fatalf("POST without Origin or Referer: %d", res.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/users", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", "https://evil.example/page")
	if res := h.do(req); res.Code != http.StatusForbidden {
		t.Fatalf("cross-site Referer: %d", res.Code)
	}
	if list, _ := h.app.Store.ListUsers(ctx); len(list) != 0 {
		t.Fatalf("rejected requests created %d users", len(list))
	}
	expectRedirect(t, h.post("/admin/users", form), "/admin/users/")
}

func TestLoginThrottle(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	for i := range maxFailures {
		res := h.post("/login", url.Values{"username": {adminUser}, "password": {"wrong " + strconv.Itoa(i)}})
		if res.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d", i+1, res.Code)
		}
	}
	res := h.post("/login", url.Values{"username": {adminUser}, "password": {adminPass}})
	if res.Code != http.StatusTooManyRequests || h.jar[sessionCookie] != "" {
		t.Fatalf("locked out sign-in with the right password: %d", res.Code)
	}
}

// loginVia signs in through a reverse proxy that reports the given X-Forwarded-For header.
func (h *harness) loginVia(forwardedFor, password string) int {
	form := url.Values{"username": {adminUser}, "password": {password}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("X-Forwarded-For", forwardedFor)
	return h.do(req).Code
}

func TestLoginThrottleBehindProxy(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	// The client changes the part it controls with every guess; the proxy appends the real address.
	for i := range maxFailures {
		if code := h.loginVia("10.9.9."+strconv.Itoa(i)+", 203.0.113.5", "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d", i+1, code)
		}
	}
	if code := h.loginVia("203.0.113.5", adminPass); code != http.StatusTooManyRequests {
		t.Fatalf("guessing client: %d, want it locked out", code)
	}
	if code := h.loginVia("198.51.100.7", adminPass); code != http.StatusSeeOther {
		t.Fatalf("another client behind the same proxy: %d, want it signed in", code)
	}
}

func TestLoginThrottleLimitsForgedAddresses(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	for i := range maxProxyFailures {
		if code := h.loginVia("203.0.113."+strconv.Itoa(i), "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d", i+1, code)
		}
	}
	if code := h.loginVia("198.51.100.7", "wrong"); code != http.StatusTooManyRequests {
		t.Fatalf("a new address with every guess: %d, want a lockout", code)
	}
}

func TestThrottleWindow(t *testing.T) {
	th := newThrottle(2, time.Minute)
	n := time.Now()
	th.fail("a", n)
	th.fail("a", n.Add(2*time.Minute))
	if th.blocked("a", n.Add(2*time.Minute)) > 0 {
		t.Fatal("failures from different windows added up")
	}
	th.fail("a", n.Add(2*time.Minute+time.Second))
	if th.blocked("a", n.Add(2*time.Minute+time.Second)) == 0 {
		t.Fatal("not locked out after two failures in one window")
	}
}

func TestForwardedIP(t *testing.T) {
	for _, tc := range []struct{ forwardedFor, realIP, want string }{
		{"", "", ""},
		{"203.0.113.5", "", "203.0.113.5"},
		{"10.0.0.1, 203.0.113.5", "10.0.0.2", "203.0.113.5"},
		{"", "203.0.113.5", "203.0.113.5"},
		{"::ffff:203.0.113.5", "", "203.0.113.5"},
		{"2001:db8:1:2:3:4:5:6", "", "2001:db8:1:2::/64"},
		{"203.0.113.5, unknown", "", ""},
	} {
		r := httptest.NewRequest(http.MethodPost, "/login", nil)
		if tc.forwardedFor != "" {
			r.Header.Set("X-Forwarded-For", tc.forwardedFor)
		}
		if tc.realIP != "" {
			r.Header.Set("X-Real-Ip", tc.realIP)
		}
		if got := forwardedIP(r); got != tc.want {
			t.Errorf("forwardedIP(%q, %q) = %q, want %q", tc.forwardedFor, tc.realIP, got, tc.want)
		}
	}
}

func TestAddUserAndAcceptInvite(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	h.signIn()
	if res := h.post("/admin/users", url.Values{"name": {"  "}, "days": {"7"}}); res.Code != http.StatusUnprocessableEntity {
		t.Fatalf("blank name: %d", res.Code)
	}
	if res := h.post("/admin/users", url.Values{"name": {"Mia"}, "days": {"9"}}); res.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown invite validity: %d", res.Code)
	}
	expectRedirect(t, h.post("/admin/users", url.Values{"name": {"Mia"}, "days": {"7"}}), "/admin/users/")
	users, _ := h.app.Store.ListUsers(ctx)
	if len(users) != 1 || users[0].InviteCode == "" || users[0].InviteExpiresAt == nil ||
		time.Until(*users[0].InviteExpiresAt).Round(time.Hour) != 7*24*time.Hour {
		t.Fatalf("added users: %+v", users)
	}
	u := users[0]
	inviteURL := "http://example.com/invite/" + u.InviteCode
	page := h.get("/admin/users/" + strconv.FormatInt(u.ID, 10)).Body.String()
	if !strings.Contains(page, inviteURL) || strings.Contains(page, u.Token) || !strings.Contains(page, "Invited") {
		t.Fatalf("user page before joining should show the invite link, not the install link")
	}

	// Opening the link (or a chat app's link preview) uses nothing up; accepting needs the POST,
	// which works without an Origin header because the code is the capability.
	for range 2 {
		if res := h.get("/invite/" + u.InviteCode); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "You’re invited, Mia.") {
			t.Fatalf("invite page: %d", res.Code)
		}
	}
	res := h.postFrom("", "/invite/"+u.InviteCode, nil)
	expectRedirect(t, res, "/u/"+u.Token)
	page = h.get("/u/" + u.Token).Body.String()
	if !strings.Contains(page, "http://example.com/"+u.Token+"/manifest.json") || !strings.Contains(page, "stremio://example.com/"+u.Token+"/manifest.json") {
		t.Fatalf("install page: %.500s", page)
	}

	// The single use is gone now.
	for _, res := range []*httptest.ResponseRecorder{h.get("/invite/" + u.InviteCode), h.post("/invite/"+u.InviteCode, nil)} {
		if res.Code == http.StatusOK || !strings.Contains(res.Body.String(), "no longer valid") || strings.Contains(res.Body.String(), "Accept invite") {
			t.Fatalf("used invite: %d", res.Code)
		}
	}
	page = h.get("/admin/users/" + strconv.FormatInt(u.ID, 10)).Body.String()
	if !strings.Contains(page, "/u/"+u.Token) || strings.Contains(page, "/invite/") || !strings.Contains(page, "Active") {
		t.Fatalf("user page after joining should show the install link and no invite")
	}

	// A new invite for a member who lost their link replaces any earlier one and leads back to the same install page.
	if res := h.get("/admin/users/" + strconv.FormatInt(u.ID, 10) + "/invite?days=never"); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "Never expires") {
		t.Fatalf("new invite confirmation: %d", res.Code)
	}
	expectRedirect(t, h.post("/admin/users/"+strconv.FormatInt(u.ID, 10)+"/invite", url.Values{"days": {"never"}}), "/admin/users/")
	first, _ := h.app.Store.User(ctx, u.ID)
	h.post("/admin/users/"+strconv.FormatInt(u.ID, 10)+"/invite", url.Values{"days": {"1"}})
	second, _ := h.app.Store.User(ctx, u.ID)
	if first.InviteCode == "" || first.InviteExpiresAt != nil || second.InviteCode == first.InviteCode || second.InviteExpiresAt == nil {
		t.Fatalf("new invites: %+v then %+v", first, second)
	}
	if res := h.get("/invite/" + first.InviteCode); res.Code != http.StatusNotFound {
		t.Fatalf("replaced invite: %d", res.Code)
	}
	expectRedirect(t, h.post("/invite/"+second.InviteCode, nil), "/u/"+u.Token)
}

func TestInviteForDisabledUserIsRefused(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	u, err := h.app.Store.CreateUser(ctx, store.User{Name: "Eli", Disabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, res := range []*httptest.ResponseRecorder{h.get("/invite/" + u.InviteCode), h.post("/invite/"+u.InviteCode, nil)} {
		if res.Code != http.StatusGone || strings.Contains(res.Body.String(), "Eli") {
			t.Fatalf("invite for a disabled user: %d", res.Code)
		}
	}
	if again, _ := h.app.Store.User(ctx, u.ID); again.Joined() || again.InviteCode != u.InviteCode {
		t.Fatalf("refused invite changed the user: %+v", again)
	}
}

func TestUnknownInstallTokenIs404(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	for _, p := range []string{"/u/0123456789abcdef0123456789abcdef", "/u/nope", "/invite/nope"} {
		if res := h.get(p); res.Code != http.StatusNotFound {
			t.Fatalf("%s: %d", p, res.Code)
		}
	}
}

func TestSettingsValidationSavesNothing(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	h.signIn()
	form := url.Values{}
	for k, v := range settingsForm(settings.Defaults()) {
		form.Set(k, v)
	}
	form.Set("cache_size", "1 MB")
	form.Set("idle_timeout", "soon")
	form.Set("log_level", "debug")
	res := h.post("/admin/settings", form)
	body := res.Body.String()
	if res.Code != http.StatusUnprocessableEntity || !strings.Contains(body, `id="cache_size-error">Must be at least 256 MB`) ||
		!strings.Contains(body, `id="idle_timeout-error">Use a duration`) || !strings.Contains(body, `href="#cache_size">Cache size</a>`) || !strings.Contains(body, `value="soon"`) {
		t.Fatalf("invalid settings: %d %.400s", res.Code, body)
	}
	if s, _ := h.app.Store.Settings(ctx); s != settings.Defaults() || h.app.Settings().LogLevel != "info" {
		t.Fatalf("settings changed by an invalid form: %+v", s)
	}

	form.Set("cache_size", "30 GB")
	form.Set("idle_timeout", "45m")
	form.Set("upload_limit", "12.5")
	expectRedirect(t, h.post("/admin/settings", form), "/admin/settings")
	if s := h.app.Settings(); s.CacheSize != 30<<30 || s.IdleTimeout != 45*time.Minute || s.LogLevel != "debug" || s.UploadLimitMbps != 12.5 {
		t.Fatalf("saved settings: %+v", s)
	}
	if body := h.get("/admin/settings").Body.String(); !strings.Contains(body, `value="12.5"`) {
		t.Error("the saved upload limit isn't shown")
	}
	form.Set("upload_limit", "")
	expectRedirect(t, h.post("/admin/settings", form), "/admin/settings")
	if s := h.app.Settings(); s.UploadLimitMbps != 0 {
		t.Errorf("an empty upload limit saved as %v, want unlimited", s.UploadLimitMbps)
	}
}

// editorForm submits an editor unchanged, the way the browser would.
func editorForm(e *limitsEditor) url.Values {
	f := url.Values{}
	for _, fl := range e.Fields {
		f.Set(fl.Key+"_mode", modeInherit)
		if fl.Custom {
			f.Set(fl.Key+"_mode", modeCustom)
		}
		f.Set(fl.Key, fl.Value)
	}
	u := e.Upstreams
	if e.Preset {
		if u.Custom {
			f.Set("upstreams_scope", "selected")
		}
	} else {
		f.Set("upstreams_mode", modeInherit)
		if u.Custom {
			f.Set("upstreams_mode", modeCustom)
		}
		if !u.All {
			f.Set("upstreams_scope", "selected")
		}
	}
	for _, c := range u.Choices {
		if c.Checked {
			f.Add("upstream", strconv.FormatInt(c.ID, 10))
		}
	}
	return f
}

func eqPtr[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func limitsEqual(a, b store.Limits) bool {
	return eqPtr(a.MaxStreams, b.MaxStreams) && eqPtr(a.MaxTorrents, b.MaxTorrents) && eqPtr(a.BandwidthMbps, b.BandwidthMbps) &&
		eqPtr(a.QuotaBytes, b.QuotaBytes) && eqPtr(a.QuotaPeriod, b.QuotaPeriod) &&
		(a.Upstreams == nil) == (b.Upstreams == nil) && (a.Upstreams == nil || slices.Equal(*a.Upstreams, *b.Upstreams))
}

func TestLimitEditorRoundTrips(t *testing.T) {
	ups := []store.Upstream{{ID: 1, URL: "https://a.example/manifest.json", Enabled: true}, {ID: 2, URL: "https://b.example/manifest.json", Label: "B"}}
	week := store.Week
	preset := store.Limits{MaxStreams: new(2), QuotaBytes: new(int64(100 << 30)), Upstreams: &[]int64{1}}
	cases := []struct {
		name string
		own  store.Limits
	}{
		{"all inherited", store.Limits{}},
		{"custom over preset", store.Limits{MaxTorrents: new(3), BandwidthMbps: new(12.5), QuotaPeriod: &week}},
		{"custom all upstreams lifts the preset's", store.Limits{Upstreams: &[]int64{}}},
		{"custom subset", store.Limits{MaxStreams: new(1), QuotaBytes: new(int64(5 << 30)), Upstreams: &[]int64{2}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newLimitsEditor(false, c.own, preset, "Friends", ups)
			got, errs := parseLimits(editorForm(e), false)
			if len(errs) > 0 || !limitsEqual(got, c.own) {
				t.Fatalf("got %+v (errors %v), want %+v", got, errs, c.own)
			}
		})
	}
	// Presets: unset fields stay nil, "All" upstreams is nil.
	for _, own := range []store.Limits{{}, {MaxStreams: new(4), Upstreams: &[]int64{1, 2}}} {
		e := newLimitsEditor(true, own, store.Limits{}, "", ups)
		if got, errs := parseLimits(editorForm(e), true); len(errs) > 0 || !limitsEqual(got, own) {
			t.Fatalf("preset %+v came back as %+v (%v)", own, got, errs)
		}
	}
}

func TestLimitFormSemantics(t *testing.T) {
	// Inherit ignores a stale value still in the hidden field.
	l, errs := parseLimits(url.Values{"streams_mode": {modeInherit}, "streams": {"7"}, "upstreams_mode": {modeInherit}, "upstreams_scope": {"selected"}, "upstream": {"3"}}, false)
	if len(errs) > 0 || l.MaxStreams != nil || l.Upstreams != nil {
		t.Fatalf("inherited fields were set: %+v %v", l, errs)
	}
	// Custom needs a real cap: blank or zero is an error, never "unlimited" or a guessed 0.
	for _, v := range []string{"", "0", "-1", "x"} {
		if _, errs := parseLimits(url.Values{"streams_mode": {modeCustom}, "streams": {v}}, false); errs["streams"] == "" {
			t.Fatalf("custom streams %q accepted", v)
		}
	}
	// Selected with nothing ticked must not grant every upstream.
	if l, errs := parseLimits(url.Values{"upstreams_mode": {modeCustom}, "upstreams_scope": {"selected"}}, false); errs["upstreams"] == "" || l.Upstreams != nil {
		t.Fatalf("empty selection: %+v %v", l, errs)
	}
	l, _ = parseLimits(url.Values{"quota_mode": {modeCustom}, "quota": {"1.5"}}, false)
	if l.QuotaBytes == nil || *l.QuotaBytes != 3<<29 {
		t.Fatalf("1.5 GB quota: %v", l.QuotaBytes)
	}
}

func TestUserLimitsSaveThroughForm(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	h.signIn()
	pid, err := h.app.Store.CreatePreset(ctx, store.Preset{Name: "Friends", Limits: store.Limits{MaxStreams: new(2), MaxTorrents: new(2)}})
	if err != nil {
		t.Fatal(err)
	}
	u, err := h.app.Store.CreateUser(ctx, store.User{Name: "Mia", PresetID: &pid, Limits: store.Limits{MaxStreams: new(5)}})
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{
		"preset": {strconv.FormatInt(pid, 10)}, "action": {"save"},
		"streams_mode": {modeInherit}, "streams": {"5"},
		"torrents_mode": {modeCustom}, "torrents": {"3"},
		"bandwidth_mode": {modeInherit}, "quota_mode": {modeInherit}, "period_mode": {modeInherit},
		"upstreams_mode": {modeCustom}, "upstreams_scope": {"all"},
	}
	expectRedirect(t, h.post("/admin/users/"+strconv.FormatInt(u.ID, 10)+"/limits", form), "/admin/users/")
	got, _ := h.app.Store.User(ctx, u.ID)
	want := store.Limits{MaxTorrents: new(3), Upstreams: &[]int64{}}
	if !limitsEqual(got.Limits, want) || got.PresetID == nil || *got.PresetID != pid {
		t.Fatalf("stored limits %+v preset %v", got.Limits, got.PresetID)
	}
	eff, _ := h.app.Store.EffectiveLimits(ctx, got)
	if *eff.MaxStreams != 2 || *eff.MaxTorrents != 3 {
		t.Fatalf("effective limits %+v", eff)
	}

	form.Set("torrents", "0")
	res := h.post("/admin/users/"+strconv.FormatInt(u.ID, 10)+"/limits", form)
	if res.Code != http.StatusUnprocessableEntity || !strings.Contains(res.Body.String(), "at least 1") {
		t.Fatalf("invalid limit: %d", res.Code)
	}
	if again, _ := h.app.Store.User(ctx, u.ID); !limitsEqual(again.Limits, want) {
		t.Fatalf("invalid form changed limits to %+v", again.Limits)
	}
}

func TestAdminPagesRender(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	h.signIn()
	pid, _ := h.app.Store.CreatePreset(ctx, store.Preset{Name: "Guests", IsDefault: true, Limits: store.Limits{QuotaBytes: new(int64(10 << 30))}})
	u, _ := h.app.Store.CreateUser(ctx, store.User{Name: "Noor", PresetID: &pid})
	joined, _ := h.app.Store.CreateUser(ctx, store.User{Name: "Ada"})
	joined, _ = h.app.Store.AcceptInvite(ctx, joined.InviteCode, time.Now())
	up, _ := h.app.Store.CreateUpstream(ctx, store.Upstream{URL: "https://up.example/secret/manifest.json", Label: "Up", Enabled: true})
	id := func(n int64) string { return strconv.FormatInt(n, 10) }
	pages := []string{
		"/admin/", "/admin/live", "/admin/traffic", "/admin/users", "/admin/users/new", "/admin/users/" + id(u.ID),
		"/admin/users/" + id(u.ID) + "/delete", "/admin/users/" + id(u.ID) + "/token", "/admin/users/" + id(u.ID) + "/disable",
		"/admin/users/" + id(u.ID) + "/invite", "/admin/users/" + id(joined.ID), "/admin/users/" + id(joined.ID) + "/invite",
		"/admin/users?status=Invited",
		"/admin/presets", "/admin/presets/new", "/admin/presets/" + id(pid), "/admin/presets/" + id(pid) + "/delete",
		"/admin/upstreams", "/admin/upstreams/new", "/admin/upstreams/" + id(up.ID), "/admin/upstreams/" + id(up.ID) + "/delete",
		"/admin/settings", "/admin/stats", "/admin/stats?range=7d&tab=titles", "/admin/logs", "/admin/logs/list", "/admin/cache/clear", "/admin/restart",
	}
	for _, p := range pages {
		res := h.get(p)
		if res.Code != http.StatusOK {
			t.Errorf("%s: %d %.300s", p, res.Code, res.Body)
		}
		if strings.Contains(res.Body.String(), "/secret/") && !strings.HasPrefix(p, "/admin/upstreams/"+id(up.ID)) {
			t.Errorf("%s shows the upstream's URL path", p)
		}
	}
	// History and charts with data, and the live tables with rows.
	now := time.Now()
	for i := range 90 {
		at := now.Add(-time.Duration(i) * time.Minute)
		h.app.Store.AddMetric(ctx, store.MetricSample{At: at, DownBytes: int64(i) << 20, UpBytes: 1 << 20, ServedBytes: 2 << 20,
			Streams: i % 3, Torrents: 2, FirstByteSum: time.Second, FirstByteCount: 1, Stalls: i % 2})
	}
	h.app.Store.AddPlayback(ctx, store.Playback{UserID: u.ID, UpstreamID: &up.ID, InfoHash: strings.Repeat("ab", 20), TorrentName: "Arrival.2016",
		FileName: "Arrival.2016.mkv", StartedAt: now.Add(-time.Hour), EndedAt: now.Add(-time.Minute), BytesSent: 3 << 30, FirstByte: time.Second})
	for _, p := range []string{"/admin/stats", "/admin/stats?range=30d&tab=upstreams&user=" + id(u.ID), "/admin/", "/admin/users/" + id(u.ID)} {
		res := h.get(p)
		body := res.Body.String()
		if res.Code != http.StatusOK || !strings.Contains(body, `class="series teal"`) && !strings.Contains(body, "Arrival.2016.mkv") {
			t.Errorf("%s with data: %d", p, res.Code)
		}
	}
	live := dashData{
		Running: true, Users: 1, Overall: userStatus{"All clear", "ok"},
		Streams: []streamRow{{S: app.LiveStream{ID: 7, UserID: u.ID, UserName: "Noor", FileName: "Arrival.2016.mkv", StartedAt: now.Add(-time.Minute),
			BytesSent: 5 << 20, RateBps: 2 << 20}, Source: "Up"}},
		Torrents: []engine.TorrentStatus{{InfoHash: strings.Repeat("ab", 20), State: engine.StateStreaming, Name: "Arrival.2016", Size: 4 << 30, ActiveStreams: 1}},
	}
	res := httptest.NewRecorder()
	h.w.fragment(res, httptest.NewRequest(http.MethodGet, "/admin/live", nil), http.StatusOK, "dashboard", "live", live)
	if body := res.Body.String(); res.Code != http.StatusOK || !strings.Contains(body, "/admin/streams/7/stop") ||
		!strings.Contains(body, "/admin/torrents/"+strings.Repeat("ab", 20)+"/evict") || strings.Count(body, `hx-swap-oob="true"`) != 4 {
		t.Errorf("live fragment: %d %.300s", res.Code, body)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/users/"+id(u.ID)+"/delete", nil)
	req.Header.Set("HX-Request", "true")
	if res := h.do(req); !strings.HasPrefix(res.Body.String(), "<dialog") || !strings.Contains(res.Body.String(), "Delete Noor?") {
		t.Errorf("confirmation fragment: %.200s", res.Body)
	}
}
