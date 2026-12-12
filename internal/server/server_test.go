package server

import (
	"context"
	"encoding/json"
	"io"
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

	"plunder/internal/app"
	"plunder/internal/logbuf"
	"plunder/internal/store"
)

const testHash = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"

func newTestServer(t *testing.T) (*app.App, http.Handler) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "plunder.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	a, err := app.New(app.Config{
		Store:   st,
		Version: "1.2.3",
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Logs:    logbuf.New(100),
		Level:   new(slog.LevelVar),
		DataDir: t.TempDir(),
		Listen:  "127.0.0.1:0",
	})
	if err != nil {
		t.Fatal(err)
	}
	return a, New(a).Handler()
}

func createUser(t *testing.T, a *app.App, u store.User) store.User {
	t.Helper()
	if u.Name == "" {
		u.Name = "alice"
	}
	u, err := a.Store.CreateUser(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func do(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func streamsOf(t *testing.T, rec *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	var body struct {
		Streams []map[string]any `json:"streams"`
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Streams
}

func TestUnknownTokenIsNotFound(t *testing.T) {
	_, h := newTestServer(t)
	for _, p := range []string{"/0123456789abcdef0123456789abcdef/manifest.json", "/nope/stream/movie/tt1.json", "/nope/play/" + testHash + "/0"} {
		if rec := do(h, "GET", p); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, rec.Code)
		}
	}
}

func TestDeniedUsersGetAnExplanation(t *testing.T) {
	a, h := newTestServer(t)
	past := time.Now().Add(-time.Hour)
	disabled := createUser(t, a, store.User{Name: "off", Disabled: true})
	expired := createUser(t, a, store.User{Name: "late", ExpiresAt: &past})
	overQuota := createUser(t, a, store.User{Name: "heavy", Limits: store.Limits{QuotaBytes: new(int64(1 << 20))}})
	if err := a.Store.AddUsage(context.Background(), overQuota.ID, time.Now(), 2<<20); err != nil {
		t.Fatal(err)
	}

	for _, u := range []store.User{disabled, expired, overQuota} {
		if rec := do(h, "GET", "/"+u.Token+"/manifest.json"); rec.Code != http.StatusOK {
			t.Errorf("%s: manifest status %d, want 200 (the addon stays installed)", u.Name, rec.Code)
		}
		streams := streamsOf(t, do(h, "GET", "/"+u.Token+"/stream/movie/tt0111161.json"))
		if len(streams) != 1 || !strings.HasPrefix(streams[0]["title"].(string), "⚠ ") ||
			streams[0]["externalUrl"] != "http://example.com/u/"+u.Token {
			t.Errorf("%s: streams = %v, want one informational stream", u.Name, streams)
		}
		rec := do(h, "GET", "/"+u.Token+"/play/"+testHash+"/0")
		if rec.Code != http.StatusForbidden || !strings.Contains(streams[0]["title"].(string), strings.TrimSpace(rec.Body.String())) {
			t.Errorf("%s: play status %d (%q), want 403 with the same reason", u.Name, rec.Code, rec.Body)
		}
	}
}

func TestPlayOverStreamLimitIsRefusedBeforeTheEngine(t *testing.T) {
	a, h := newTestServer(t)
	u := createUser(t, a, store.User{Limits: store.Limits{MaxStreams: new(1)}})
	st, err := a.StartPlayback(context.Background(), app.PlayRequest{User: u, Limits: u.Limits, InfoHash: testHash, FileIdx: 0, Start: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for _, method := range []string{"GET", "HEAD"} {
		rec := do(h, method, "/"+u.Token+"/play/"+testHash+"/1/ep2.mkv")
		if rec.Code != http.StatusTooManyRequests {
			t.Errorf("%s of a second file: status %d, want 429", method, rec.Code)
		}
	}
	// The open session itself may continue; with no engine running that is a 503, not a 429.
	if rec := do(h, "GET", "/"+u.Token+"/play/"+testHash+"/0/ep1.mkv"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("same file while the engine is down: status %d, want 503", rec.Code)
	}
}

func TestPlaySessionIdentityIsCanonical(t *testing.T) {
	a, h := newTestServer(t)
	ctx := context.Background()

	// "00" and an uppercase infohash name the same file as "0": a kill blocks them too.
	killed := createUser(t, a, store.User{Name: "killed"})
	if _, err := a.StartPlayback(ctx, app.PlayRequest{User: killed, InfoHash: testHash, FileIdx: 0, Start: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if live := a.LiveStreams(); len(live) != 1 || !a.KillStream(live[0].ID) {
		t.Fatalf("killing %+v failed", live)
	}
	if rec := do(h, "GET", "/"+killed.Token+"/play/"+strings.ToUpper(testHash)+"/00/x.mkv"); rec.Code != http.StatusForbidden {
		t.Errorf("restart of a killed file via /00: status %d, want 403", rec.Code)
	}

	// "auto" requests with the same name hint continue one session instead of counting as new.
	limited := createUser(t, a, store.User{Name: "limited", Limits: store.Limits{MaxStreams: new(1)}})
	st, err := a.StartPlayback(ctx, app.PlayRequest{User: limited, Limits: limited.Limits, InfoHash: testHash, FileIdx: -1, FileHint: "Show/EP1.mkv", Start: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if rec := do(h, "GET", "/"+limited.Token+"/play/"+testHash+"/auto/ep1.mkv?fn=Show%2FEP1.mkv"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("same auto file: status %d, want 503 (no engine), not a limit", rec.Code)
	}
	if rec := do(h, "GET", "/"+limited.Token+"/play/"+testHash+"/auto/ep2.mkv?fn=EP2.mkv"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("another auto file: status %d, want 429", rec.Code)
	}
}

func fakeUpstream(t *testing.T, manifest string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manifest.json" {
			io.WriteString(w, manifest)
			return
		}
		io.WriteString(w, `{"streams":[{"infoHash":"`+testHash+`","fileIdx":0,"name":"x"}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/manifest.json"
}

func TestAllowedUpstreamsFilterManifestAndStreams(t *testing.T) {
	a, h := newTestServer(t)
	ctx := context.Background()
	movies, err := a.Store.CreateUpstream(ctx, store.Upstream{URL: fakeUpstream(t, `{"name":"M","types":["movie"],"resources":["stream"]}`), Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.CreateUpstream(ctx, store.Upstream{URL: fakeUpstream(t, `{"name":"S","types":["series"],"resources":["stream"]}`), Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := a.ReloadUpstreams(ctx); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go a.Upstreams().Run(runCtx)
	deadline := time.Now().Add(2 * time.Second)
	for st := a.Upstreams().Status(); !st[0].Loaded || !st[1].Loaded; st = a.Upstreams().Status() {
		if time.Now().After(deadline) {
			t.Fatalf("upstreams not loaded: %+v", a.Upstreams().Status())
		}
		time.Sleep(5 * time.Millisecond)
	}

	all := createUser(t, a, store.User{Name: "all"})
	moviesOnly := createUser(t, a, store.User{Name: "movies", Limits: store.Limits{Upstreams: &[]int64{movies.ID}}})

	types := func(u store.User) []string {
		var m struct{ Types []string }
		json.Unmarshal(do(h, "GET", "/"+u.Token+"/manifest.json").Body.Bytes(), &m)
		return m.Types
	}
	if got := types(all); !slices.Equal(got, []string{"movie", "series"}) {
		t.Errorf("unrestricted manifest types = %v", got)
	}
	if got := types(moviesOnly); !slices.Equal(got, []string{"movie"}) {
		t.Errorf("restricted manifest types = %v", got)
	}

	if s := streamsOf(t, do(h, "GET", "/"+moviesOnly.Token+"/stream/series/tt1:1:1.json")); len(s) != 0 {
		t.Errorf("restricted user got streams from a disallowed upstream: %v", s)
	}
	s := streamsOf(t, do(h, "GET", "/"+moviesOnly.Token+"/stream/movie/tt1.json"))
	if len(s) != 1 {
		t.Fatalf("movie streams = %v", s)
	}
	u, err := url.Parse(s[0]["url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "example.com" || !strings.HasPrefix(u.Path, "/"+moviesOnly.Token+"/play/"+testHash+"/0/") ||
		u.Query().Get("up") != strconv.FormatInt(movies.ID, 10) {
		t.Errorf("play URL = %s", u)
	}
}
