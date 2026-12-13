// Package addon implements the Stremio addon side of Plunder: it asks upstream addons for streams
// and rewrites peer-to-peer ones into HTTP URLs served by Plunder itself.
package addon

import (
	"encoding/hex"
	"maps"
	"net/url"
	"strconv"
	"strings"

	"github.com/anacrolix/torrent/metainfo"
)

// Cap on trackers carried in each stream URL, to keep URLs a sane length.
const maxTrackersPerStream = 20

// Stream source keys removed when a stream is rewritten to a plain `url` stream.
var sourceKeys = []string{
	"infoHash", "fileIdx", "sources", "announce", "fileMustInclude", "url",
	"ytId", "externalUrl", "androidTvUrl", "tizenUrl", "webosUrl", "playerFrameUrl",
	"nzbUrl", "nzbUrls", "servers", "rarUrls", "zipUrls", "7zipUrls", "tgzUrls", "tarUrls",
}

// Rewriter turns upstream streams into streams served by Plunder, for one user's request.
type Rewriter struct {
	BaseURL         string // without a trailing slash
	Token           string // the user's token
	PassthroughHTTP bool
}

// P2P is a peer-to-peer source taken from an upstream stream.
type P2P struct {
	InfoHash string // 40 lowercase hex digits
	FileIdx  int    // -1 when unknown
	Trackers []string
	Filename string
}

// Rewrite converts upstream streams into streams every client can play: P2P sources (infoHash or
// magnet links) become HTTP URLs on this server, HTTP(S) streams pass through if enabled, and
// anything else is dropped. Order is kept and duplicate torrent files are removed (the first
// upstream to list one gets the credit).
func (rw Rewriter) Rewrite(streams []SourcedStream) []map[string]any {
	out := make([]map[string]any, 0, len(streams))
	seen := map[string]bool{}
	for _, src := range streams {
		s := src.Stream
		if p, ok := ExtractP2P(s); ok {
			key := p.InfoHash + "/" + strconv.Itoa(p.FileIdx)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, rw.toHTTP(s, p, src.UpstreamID))
			continue
		}
		if rw.PassthroughHTTP {
			if u, _ := s["url"].(string); isHTTP(u) {
				out = append(out, s)
			}
		}
	}
	return out
}

// ExtractP2P reads a peer-to-peer source from a Stremio stream object: an `infoHash` field or a
// `magnet:` link in `url`.
func ExtractP2P(s map[string]any) (P2P, bool) {
	p := P2P{FileIdx: -1}
	if ih, _ := s["infoHash"].(string); validInfoHash(ih) {
		p.InfoHash = strings.ToLower(ih)
		if f, ok := s["fileIdx"].(float64); ok && f >= 0 && f == float64(int(f)) {
			p.FileIdx = int(f)
		}
		p.Trackers = append(trackersFrom(s["sources"]), trackersFrom(s["announce"])...)
	} else if u, _ := s["url"].(string); strings.HasPrefix(strings.ToLower(u), "magnet:") {
		m, err := metainfo.ParseMagnetUri(u)
		if err != nil {
			return P2P{}, false
		}
		p.InfoHash = m.InfoHash.HexString()
		p.Trackers = trackersFrom(toAnySlice(m.Trackers))
		p.Filename = m.DisplayName
	} else {
		return P2P{}, false
	}
	if bh, ok := s["behaviorHints"].(map[string]any); ok {
		if fn, _ := bh["filename"].(string); strings.TrimSpace(fn) != "" {
			p.Filename = fn
		}
	}
	p.Trackers = dedupe(p.Trackers)
	if len(p.Trackers) > maxTrackersPerStream {
		p.Trackers = p.Trackers[:maxTrackersPerStream]
	}
	return p, true
}

// PlayURL is the HTTP URL on this server that streams p. upstreamID (0: unknown) attributes the
// playback to the upstream that listed it.
func (rw Rewriter) PlayURL(p P2P, upstreamID int64) string {
	idx := "auto"
	if p.FileIdx >= 0 {
		idx = strconv.Itoa(p.FileIdx)
	}
	// The trailing name is cosmetic: it gives players a file extension to look at.
	name := "stream"
	if p.Filename != "" {
		name = lastPathElem(p.Filename)
	}
	q := url.Values{}
	for _, tr := range p.Trackers {
		q.Add("tr", tr)
	}
	if p.FileIdx < 0 && p.Filename != "" {
		q.Set("fn", p.Filename)
	}
	if upstreamID > 0 {
		q.Set("up", strconv.FormatInt(upstreamID, 10))
	}
	u := rw.BaseURL + "/" + rw.Token + "/play/" + p.InfoHash + "/" + idx + "/" + url.PathEscape(name)
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func (rw Rewriter) toHTTP(s map[string]any, p P2P, upstreamID int64) map[string]any {
	out := maps.Clone(s)
	for _, k := range sourceKeys {
		delete(out, k)
	}
	out["url"] = rw.PlayURL(p, upstreamID)

	bh := map[string]any{}
	if old, ok := s["behaviorHints"].(map[string]any); ok {
		bh = maps.Clone(old)
	}
	delete(bh, "proxyHeaders")
	// Plunder serves the raw file (often MKV/HEVC). Stremio's web player then routes it through its
	// streaming server for transcoding; native players such as mpv (Tortuga) ignore this.
	bh["notWebReady"] = true
	out["behaviorHints"] = bh
	return out
}

func validInfoHash(s string) bool {
	if len(s) != 40 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// trackersFrom reads Stremio `sources` / `announce` entries: "tracker:<url>" or a bare tracker
// URL. "dht:<hash>" entries are skipped; DHT is always on.
func trackersFrom(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, item := range list {
		s, _ := item.(string)
		s = strings.TrimSpace(strings.TrimPrefix(s, "tracker:"))
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			continue
		}
		switch u.Scheme {
		case "udp", "http", "https", "ws", "wss":
			out = append(out, s)
		}
	}
	return out
}

func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func dedupe(ss []string) []string {
	seen := map[string]bool{}
	out := ss[:0:0]
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func isHTTP(u string) bool {
	parsed, err := url.Parse(u)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

func lastPathElem(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		p = p[i+1:]
	}
	if p == "" || p == "." || p == ".." {
		return "stream"
	}
	return p
}
