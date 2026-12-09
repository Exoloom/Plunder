package addon

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestUpstreamsManifestAndStreams(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cfg%3D1/manifest.json", "/cfg=1/manifest.json":
			io.WriteString(w, `{"name":"Up","types":["movie","series"],"idPrefixes":["tt"],
				"resources":["catalog",{"name":"stream","types":["movie","series"],"idPrefixes":["tt","kitsu"]}]}`)
		default:
			gotPath = r.URL.EscapedPath()
			io.WriteString(w, `{"streams":[{"infoHash":"`+ih+`","fileIdx":0}]}`)
		}
	}))
	defer srv.Close()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ups, err := NewUpstreams([]string{srv.URL + "/cfg%3D1/manifest.json"}, 5*time.Second, "test", log)
	if err != nil {
		t.Fatal(err)
	}
	if err := ups.loadManifest(context.Background(), ups.list[0]); err != nil {
		t.Fatal(err)
	}
	types, prefixes := ups.Supported()
	if len(types) != 2 || len(prefixes) != 2 || prefixes[0] != "kitsu" {
		t.Errorf("Supported() = %v, %v", types, prefixes)
	}

	if s := ups.Streams(context.Background(), "channel", "tt1"); len(s) != 0 {
		t.Error("unsupported type should not be queried")
	}
	if s := ups.Streams(context.Background(), "series", "imdb1"); len(s) != 0 {
		t.Error("unsupported id prefix should not be queried")
	}
	s := ups.Streams(context.Background(), "series", "tt0903747:1:2")
	if len(s) != 1 {
		t.Fatalf("got %d streams", len(s))
	}
	if want := "/cfg%3D1/stream/series/tt0903747:1:2.json"; gotPath != want {
		t.Errorf("upstream path = %q, want %q (escaping in the manifest path must be kept)", gotPath, want)
	}
}
