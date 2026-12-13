package addon

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

const ih = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"

func decode(t *testing.T, s string) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func sourced(streams []map[string]any, upstreamID int64) []SourcedStream {
	out := make([]SourcedStream, len(streams))
	for i, s := range streams {
		out[i] = SourcedStream{UpstreamID: upstreamID, Stream: s}
	}
	return out
}

func TestRewriteInfoHashStream(t *testing.T) {
	rw := Rewriter{BaseURL: "https://plunder.example", Token: "secret-token-123456", PassthroughHTTP: true}
	in := decode(t, `[{
		"name": "Torrentio\n1080p",
		"title": "Big Buck Bunny",
		"infoHash": "DD8255ECDC7CA55FB0BBF81323D87062DB1F6D1C",
		"fileIdx": 1,
		"sources": ["tracker:udp://tracker.example:1337/announce", "dht:dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c", "tracker:wss://tracker.example"],
		"behaviorHints": {"bingeGroup": "g1", "filename": "Big Buck Bunny.mp4", "proxyHeaders": {"request": {"a": "b"}}}
	}]`)
	out := rw.Rewrite(sourced(in, 7))
	if len(out) != 1 {
		t.Fatalf("got %d streams, want 1", len(out))
	}
	s := out[0]
	for _, k := range []string{"infoHash", "fileIdx", "sources"} {
		if _, ok := s[k]; ok {
			t.Errorf("%s should have been removed", k)
		}
	}
	if s["name"] != "Torrentio\n1080p" || s["title"] != "Big Buck Bunny" {
		t.Errorf("name/title not preserved: %v", s)
	}
	u, err := url.Parse(s["url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if want := "/secret-token-123456/play/" + ih + "/1/Big Buck Bunny.mp4"; u.Path != want {
		t.Errorf("path = %q, want %q", u.Path, want)
	}
	if tr := u.Query()["tr"]; len(tr) != 2 || tr[0] != "udp://tracker.example:1337/announce" || tr[1] != "wss://tracker.example" {
		t.Errorf("trackers = %v", tr)
	}
	if u.Query().Has("fn") {
		t.Error("fn should only be set when fileIdx is unknown")
	}
	if u.Query().Get("up") != "7" {
		t.Errorf("up = %q, want the source upstream id 7", u.Query().Get("up"))
	}
	bh := s["behaviorHints"].(map[string]any)
	if bh["notWebReady"] != true || bh["bingeGroup"] != "g1" {
		t.Errorf("behaviorHints = %v", bh)
	}
	if _, ok := bh["proxyHeaders"]; ok {
		t.Error("proxyHeaders should be removed")
	}
	// The input must not be mutated.
	if in[0]["infoHash"] == nil {
		t.Error("input stream was mutated")
	}
}

func TestRewriteMagnetWithoutFileIdx(t *testing.T) {
	rw := Rewriter{BaseURL: "http://10.0.0.2:8080", Token: "secret-token-123456"}
	in := decode(t, `[{"name": "x", "url": "magnet:?xt=urn:btih:`+ih+`&dn=Sintel&tr=udp%3A%2F%2Ftr.example%3A80"}]`)
	out := rw.Rewrite(sourced(in, 7))
	if len(out) != 1 {
		t.Fatalf("got %d streams, want 1", len(out))
	}
	u, _ := url.Parse(out[0]["url"].(string))
	if !strings.HasSuffix(u.Path, "/play/"+ih+"/auto/Sintel") {
		t.Errorf("path = %q", u.Path)
	}
	if u.Query().Get("fn") != "Sintel" || u.Query().Get("tr") != "udp://tr.example:80" {
		t.Errorf("query = %v", u.Query())
	}
}

func TestRewriteFiltersAndDedupes(t *testing.T) {
	in := decode(t, `[
		{"infoHash": "`+ih+`", "fileIdx": 0},
		{"infoHash": "`+ih+`", "fileIdx": 0, "name": "dup"},
		{"infoHash": "`+ih+`", "fileIdx": 2},
		{"infoHash": "not-a-hash"},
		{"url": "https://cdn.example/video.mp4"},
		{"ytId": "abc"},
		{"externalUrl": "https://example.com"}
	]`)

	out := Rewriter{BaseURL: "http://h", Token: "t", PassthroughHTTP: true}.Rewrite(sourced(in, 0))
	if len(out) != 3 {
		t.Fatalf("with passthrough: got %d streams, want 3: %v", len(out), out)
	}
	if out[2]["url"] != "https://cdn.example/video.mp4" {
		t.Errorf("http stream not passed through unchanged: %v", out[2])
	}

	out = Rewriter{BaseURL: "http://h", Token: "t"}.Rewrite(sourced(in, 0))
	if len(out) != 2 {
		t.Fatalf("without passthrough: got %d streams, want 2", len(out))
	}
}

func TestTrackerCap(t *testing.T) {
	var sources []string
	for i := range 50 {
		sources = append(sources, "tracker:udp://t"+string(rune('a'+i%26))+string(rune('a'+i/26))+".example:1/announce")
	}
	b, _ := json.Marshal([]map[string]any{{"infoHash": ih, "sources": sources}})
	p, ok := ExtractP2P(decode(t, string(b))[0])
	if !ok || len(p.Trackers) != maxTrackersPerStream {
		t.Fatalf("ok=%v trackers=%d", ok, len(p.Trackers))
	}
}

func TestRewriteDedupesAcrossUpstreamsKeepingFirstSource(t *testing.T) {
	a := decode(t, `[{"infoHash": "`+ih+`", "fileIdx": 0}]`)
	b := decode(t, `[{"infoHash": "`+ih+`", "fileIdx": 0}]`)
	out := Rewriter{BaseURL: "http://h", Token: "t"}.Rewrite(append(sourced(a, 1), sourced(b, 2)...))
	if len(out) != 1 {
		t.Fatalf("got %d streams, want 1", len(out))
	}
	u, _ := url.Parse(out[0]["url"].(string))
	if u.Query().Get("up") != "1" {
		t.Errorf("up = %q, want the first upstream", u.Query().Get("up"))
	}
}
