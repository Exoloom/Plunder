package addon

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeAddon serves a manifest and one P2P stream, recording the last stream request path.
func fakeAddon(t *testing.T, manifest string) (srv *httptest.Server, lastStreamPath *string) {
	t.Helper()
	var got string
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cfg%3D1/manifest.json", "/cfg=1/manifest.json", "/manifest.json":
			io.WriteString(w, manifest)
		default:
			got = r.URL.EscapedPath()
			io.WriteString(w, `{"streams":[{"infoHash":"`+ih+`","fileIdx":0},{"url":"https://cdn.example/a.mp4"}]}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func loadAll(t *testing.T, ups *Upstreams) {
	t.Helper()
	ups.loadDue(context.Background(), time.Now())
	for _, s := range ups.Status() {
		if !s.Loaded {
			t.Fatalf("upstream %d not loaded: %s", s.ID, s.LastErr)
		}
	}
}

func TestUpstreamsManifestAndStreams(t *testing.T) {
	srv, gotPath := fakeAddon(t, `{"name":"Up","types":["movie","series"],"idPrefixes":["tt"],
		"resources":["catalog",{"name":"stream","types":["movie","series"],"idPrefixes":["tt","kitsu"]}]}`)

	ups := NewUpstreams("test", discardLog())
	ups.Set([]UpstreamConfig{{ID: 3, URL: srv.URL + "/cfg%3D1/manifest.json"}}, 5*time.Second)
	loadAll(t, ups)

	types, prefixes := ups.Supported(nil)
	if len(types) != 2 || len(prefixes) != 2 || prefixes[0] != "kitsu" {
		t.Errorf("Supported() = %v, %v", types, prefixes)
	}

	if s := ups.Streams(context.Background(), "channel", "tt1", nil); len(s) != 0 {
		t.Error("unsupported type should not be queried")
	}
	if s := ups.Streams(context.Background(), "series", "imdb1", nil); len(s) != 0 {
		t.Error("unsupported id prefix should not be queried")
	}
	s := ups.Streams(context.Background(), "series", "tt0903747:1:2", nil)
	if len(s) != 2 || s[0].UpstreamID != 3 {
		t.Fatalf("got %+v", s)
	}
	if want := "/cfg%3D1/stream/series/tt0903747:1:2.json"; *gotPath != want {
		t.Errorf("upstream path = %q, want %q (escaping in the manifest path must be kept)", *gotPath, want)
	}

	st := ups.Status()
	if len(st) != 1 || st[0].Name != "Up" || st[0].Requests != 1 || st[0].Failures != 0 || st[0].Host != srv.Listener.Addr().String() {
		t.Errorf("Status() = %+v", st)
	}
}

func TestUpstreamsAllowedFilter(t *testing.T) {
	movies, _ := fakeAddon(t, `{"name":"Movies","types":["movie"],"idPrefixes":["tt"],"resources":["stream"]}`)
	anime, _ := fakeAddon(t, `{"name":"Anime","types":["series"],"idPrefixes":["kitsu"],"resources":["stream"]}`)

	ups := NewUpstreams("test", discardLog())
	ups.Set([]UpstreamConfig{{ID: 1, URL: movies.URL + "/manifest.json"}, {ID: 2, URL: anime.URL + "/manifest.json"}}, 5*time.Second)
	loadAll(t, ups)

	onlyAnime := func(id int64) bool { return id == 2 }
	types, prefixes := ups.Supported(onlyAnime)
	if !slices.Equal(types, []string{"series"}) || !slices.Equal(prefixes, []string{"kitsu"}) {
		t.Errorf("Supported(only 2) = %v, %v", types, prefixes)
	}
	if s := ups.Streams(context.Background(), "movie", "tt1", onlyAnime); len(s) != 0 {
		t.Errorf("a disallowed upstream was queried: %+v", s)
	}
	if s := ups.Streams(context.Background(), "movie", "tt1", nil); len(s) != 2 || s[0].UpstreamID != 1 {
		t.Errorf("all allowed: %+v", s)
	}
}

func TestUpstreamsSetKeepsStateForUnchangedURLs(t *testing.T) {
	srv, _ := fakeAddon(t, `{"name":"Up","types":["movie"],"resources":["stream"]}`)
	other, _ := fakeAddon(t, `{"name":"Other","types":["movie"],"resources":["stream"]}`)
	ups := NewUpstreams("test", discardLog())
	ups.Set([]UpstreamConfig{{ID: 1, URL: srv.URL + "/manifest.json"}}, 5*time.Second)
	loadAll(t, ups)
	ups.Streams(context.Background(), "movie", "tt1", nil)

	ups.Set([]UpstreamConfig{{ID: 1, URL: srv.URL + "/manifest.json", Label: "renamed"}, {ID: 2, URL: other.URL + "/manifest.json"}}, 5*time.Second)
	st := ups.Status()
	if len(st) != 2 || !st[0].Loaded || st[0].Requests != 1 || st[0].Label != "renamed" {
		t.Fatalf("unchanged upstream lost its state: %+v", st[0])
	}
	if st[1].Loaded {
		t.Fatal("new upstream reported loaded before loading")
	}
	select {
	case <-ups.wake:
	default:
		t.Fatal("Set should wake Run to load the new upstream")
	}
}

func TestProbe(t *testing.T) {
	srv, gotPath := fakeAddon(t, `{"name":"Up","types":["movie"],"resources":["stream"]}`)
	res, err := Probe(context.Background(), srv.URL+"/manifest.json", "test", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Name != "Up" || res.Streams != 2 || res.P2P != 1 || *gotPath != "/stream/movie/tt0111161.json" {
		t.Errorf("Probe() = %+v (path %q)", res, *gotPath)
	}
	if _, err := Probe(context.Background(), srv.URL+"/nope/manifest.json", "test", 5*time.Second); err == nil {
		t.Error("Probe of a missing manifest should fail")
	}
}

func TestNormalizeURL(t *testing.T) {
	ok := map[string]string{
		" stremio://torrentio.strem.fun/limit=2/manifest.json ": "https://torrentio.strem.fun/limit=2/manifest.json",
		"https://a.example/x/manifest.json":                     "https://a.example/x/manifest.json",
		"http://10.0.0.2:7000/manifest.json":                    "http://10.0.0.2:7000/manifest.json",
	}
	for in, want := range ok {
		if got, err := NormalizeURL(in); err != nil || got != want {
			t.Errorf("NormalizeURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "torrentio.strem.fun/manifest.json", "ftp://a.example/manifest.json", "https://a.example/configure"} {
		if _, err := NormalizeURL(bad); err == nil {
			t.Errorf("NormalizeURL(%q) should fail", bad)
		}
	}
}
