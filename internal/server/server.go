// Package server exposes Plunder's Stremio addon over HTTP: per-user manifest and stream lists,
// and the torrent-backed file streams they point to.
package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent/metainfo"

	"plunder/internal/addon"
	"plunder/internal/app"
	"plunder/internal/engine"
	"plunder/internal/store"
	"plunder/internal/web"
)

const maxTrackersPerRequest = 30

type Server struct {
	app *app.App
	log *slog.Logger

	// Numbers stream requests so a request's open and closed log lines can be matched.
	streamSeq atomic.Uint64
}

func New(a *app.App) *Server {
	return &Server{app: a, log: a.Log.With("component", "http")}
}

// Handler serves /{token}/manifest.json, /{token}/stream/… and /{token}/play/….
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{token}/manifest.json", s.auth(s.manifest))
	mux.HandleFunc("GET /{token}/stream/{type}/{id}", s.auth(s.streams))
	mux.HandleFunc("GET /{token}/play/{infohash}/{file}", s.auth(s.play))
	mux.HandleFunc("GET /{token}/play/{infohash}/{file}/{name}", s.auth(s.play))
	return cors(mux)
}

type userHandler func(http.ResponseWriter, *http.Request, store.User)

// auth resolves the token path segment to a user. Unknown tokens get 404 rather than 401 so the
// server doesn't confirm that a path is guarded.
func (s *Server) auth(next userHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, err := s.app.Store.UserByToken(r.Context(), r.PathValue("token"))
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				s.log.Error("looking up user", "err", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			http.NotFound(w, r)
			return
		}
		s.app.Seen(u)
		next(w, r, u)
	}
}

// access answers 500 itself when the user's limits can't be read.
func (s *Server) access(w http.ResponseWriter, r *http.Request, u store.User) (app.Access, bool) {
	acc, err := s.app.Access(r.Context(), u)
	if err != nil {
		s.log.Error("reading user limits", "user", u.Name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return app.Access{}, false
	}
	return acc, true
}

func (s *Server) manifest(w http.ResponseWriter, r *http.Request, u store.User) {
	acc, ok := s.access(w, r, u)
	if !ok {
		return
	}
	types, idPrefixes := s.app.Upstreams().Supported(app.AllowedUpstreams(acc.Limits))
	m := map[string]any{
		"id":          "community.plunder",
		"version":     manifestVersion(s.app.Version),
		"name":        "Plunder",
		"description": "Streams torrents from your upstream addons through your own server, as plain HTTP.",
		"logo":        s.app.BaseURL(r) + web.AssetURL("brand/icon-512.png"),
		"resources":   []string{"stream"},
		"types":       types,
		"catalogs":    []any{},
		"behaviorHints": map[string]any{
			"configurable": false,
		},
	}
	if idPrefixes != nil {
		m["idPrefixes"] = idPrefixes
	}
	writeJSON(w, m)
}

func (s *Server) streams(w http.ResponseWriter, r *http.Request, u store.User) {
	typ := r.PathValue("type")
	id, ok := strings.CutSuffix(r.PathValue("id"), ".json")
	if !ok || id == "" || typ == "" {
		http.NotFound(w, r)
		return
	}
	acc, ok := s.access(w, r, u)
	if !ok {
		return
	}
	base := s.app.BaseURL(r)
	if acc.Denied != "" {
		// Players show a stream's title, so this is how the user learns why nothing plays.
		writeJSON(w, map[string]any{"streams": []any{map[string]any{
			"name":        "Plunder",
			"title":       "⚠ " + acc.Denied,
			"externalUrl": base + "/u/" + u.Token,
		}}})
		return
	}
	upstream := s.app.Upstreams().Streams(r.Context(), typ, id, app.AllowedUpstreams(acc.Limits))
	rw := addon.Rewriter{BaseURL: base, Token: u.Token, PassthroughHTTP: s.app.Settings().PassthroughHTTP}
	out := rw.Rewrite(upstream)
	s.log.Info("streams", "user", u.Name, "type", typ, "id", id, "upstream", len(upstream), "returned", len(out))
	writeJSON(w, map[string]any{"streams": out})
}

func (s *Server) play(w http.ResponseWriter, r *http.Request, u store.User) {
	start := time.Now()
	ihHex := strings.ToLower(r.PathValue("infohash"))
	if b, err := hex.DecodeString(ihHex); err != nil || len(b) != 20 {
		http.Error(w, "invalid infohash", http.StatusBadRequest)
		return
	}
	ih := metainfo.NewHashFromHex(ihHex)

	fileIdx := -1
	fileParam := r.PathValue("file")
	if fileParam != "auto" {
		n, err := strconv.Atoi(fileParam)
		if err != nil || n < 0 {
			http.Error(w, "file must be an index or \"auto\"", http.StatusBadRequest)
			return
		}
		fileIdx = n
	}
	q := r.URL.Query()
	trackers := q["tr"]
	if len(trackers) > maxTrackersPerRequest {
		trackers = trackers[:maxTrackersPerRequest]
	}
	upstreamID, _ := strconv.ParseInt(q.Get("up"), 10, 64)

	acc, ok := s.access(w, r, u)
	if !ok {
		return
	}
	if acc.Denied != "" {
		http.Error(w, acc.Denied, http.StatusForbidden)
		return
	}
	req := app.PlayRequest{
		User:       u,
		Limits:     acc.Limits,
		InfoHash:   ihHex,
		FileIdx:    fileIdx,
		UpstreamID: upstreamID,
		ClientIP:   app.ClientIP(r),
		UserAgent:  r.UserAgent(),
		Start:      start,
	}
	if fileIdx < 0 {
		req.FileHint = q.Get("fn")
	}
	// Checked before the torrent is added, so a user over a limit can't make the server fetch one.
	if err := s.app.CheckPlayback(req); err != nil {
		playError(w, err)
		return
	}
	eng := s.app.Engine()
	if eng == nil {
		w.Header().Set("Retry-After", "10")
		http.Error(w, "Plunder is starting", http.StatusServiceUnavailable)
		return
	}

	ctx := r.Context()
	var stream *app.Stream
	// HEAD probes don't count as playback.
	if r.Method == http.MethodGet {
		var err error
		if stream, err = s.app.StartPlayback(ctx, req); err != nil {
			playError(w, err)
			return
		}
		defer stream.Close()
		ctx = stream.Context()
		r = r.WithContext(ctx)
	}

	metadataTimeout := s.app.Settings().MetadataTimeout
	t, release, err := eng.Acquire(ctx, ih, trackers, metadataTimeout)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			// Client went away, or the stream was stopped.
		case errors.Is(err, engine.ErrMetadataTimeout):
			s.log.Warn("no metadata from peers", "infohash", ihHex, "timeout", metadataTimeout)
			http.Error(w, "timed out fetching torrent metadata (no peers?)", http.StatusGatewayTimeout)
		default:
			s.log.Error("adding torrent", "infohash", ihHex, "err", err)
			http.Error(w, "could not add torrent", http.StatusInternalServerError)
		}
		return
	}
	defer release()

	f, err := engine.PickFile(t, fileIdx, q.Get("fn"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	eng.PrefetchVideo(t, f)

	readahead := engine.ReadaheadFor(f.Length(), t.Info().PieceLength, s.app.Settings().Readahead)
	reader := f.NewReader()
	defer reader.Close()
	reader.SetContext(ctx)
	// Return data as soon as it arrives instead of waiting for whole verified pieces: lower
	// latency on start and after seeks.
	reader.SetResponsive()
	content := readahead.Wrap(reader, t.Info().PieceLength)

	name := path.Base(f.DisplayPath())
	if ct := contentType(name); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	// Stable per file, so players can resume with If-Range.
	w.Header().Set("ETag", `"`+ihHex+"-"+strconv.Itoa(indexOf(t.Files(), f))+`"`)

	peers := func() int { return t.Stats().ActivePeers }
	if stream != nil {
		stream.SetMedia(t.Name(), name, peers)
		w = stream.Writer(w)
	}
	s.serveMetered(w, r, u, stream, peers, f.Length(), name, readahead, content, start)
}

func playError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, app.ErrStreamLimit), errors.Is(err, app.ErrTorrentLimit):
		http.Error(w, err.Error(), http.StatusTooManyRequests)
	case errors.Is(err, app.ErrStopped):
		http.Error(w, err.Error(), http.StatusForbidden)
	default:
		w.Header().Set("Retry-After", "10")
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	}
}

// serveMetered streams the file and logs the request: an "open" line with where playback starts,
// and a "closed" line with throughput, time to first byte and stalls. Players also send HEAD
// probes; those are logged at debug level only.
func (s *Server) serveMetered(w http.ResponseWriter, r *http.Request, u store.User, stream *app.Stream,
	peers func() int, size int64, name string, readahead engine.Readahead, content io.ReadSeeker, start time.Time) {
	level := slog.LevelInfo
	if r.Method == http.MethodHead {
		level = slog.LevelDebug
	}
	log := s.log.With("stream", s.streamSeq.Add(1), "user", u.Name, "file", name)

	log.Log(r.Context(), level, "stream open",
		"at", percent(rangeStart(r.Header.Get("Range"), size), size),
		"size", humanBytes(size),
		"readahead", humanBytes(readahead.Floor)+"-"+humanBytes(readahead.Ceiling),
		"waited_for_torrent", roundDur(time.Since(start)),
		"peers", peers())

	m := newStreamMeter(start)
	m.onStall = func(d time.Duration) {
		log.Warn("stream stalled waiting for torrent data", "waited", roundDur(d), "peers", peers())
		if stream != nil {
			stream.Stall(d)
		}
	}
	http.ServeContent(m.writer(w), r, name, time.Time{}, m.reader(content))

	elapsed := time.Since(start)
	log.Log(context.Background(), level, "stream closed",
		"outcome", m.outcome(r.Context().Err() != nil),
		"sent", humanBytes(m.sent),
		"took", roundDur(elapsed),
		"rate", m.rate(elapsed-m.firstByte),
		"first_byte", roundDur(m.firstByte),
		"stalls", m.stalls,
		"stalled", roundDur(m.stalled),
		"peers", peers())
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

// cors allows browser-based clients (Stremio Web) to call the addon and stream endpoints.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Headers", "*")
		h.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges, ETag")
		if r.Method == http.MethodOptions {
			h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Go's built-in MIME table has no video types and minimal images have no /etc/mime.types.
var contentTypes = map[string]string{
	".mkv": "video/x-matroska", ".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm",
	".avi": "video/x-msvideo", ".mov": "video/quicktime", ".ts": "video/mp2t", ".m2ts": "video/mp2t",
	".mts": "video/mp2t", ".wmv": "video/x-ms-wmv", ".flv": "video/x-flv", ".mpg": "video/mpeg",
	".mpeg": "video/mpeg", ".srt": "application/x-subrip", ".vtt": "text/vtt",
	".ass": "text/x-ssa", ".ssa": "text/x-ssa",
}

func contentType(name string) string { return contentTypes[strings.ToLower(path.Ext(name))] }

// manifestVersion turns a build version into the semver Stremio requires.
func manifestVersion(v string) string {
	v = strings.TrimPrefix(v, "v")
	parts := strings.SplitN(strings.SplitN(v, "-", 2)[0], ".", 3)
	if len(parts) != 3 {
		return "0.0.0"
	}
	for _, p := range parts {
		if _, err := strconv.Atoi(p); err != nil {
			return "0.0.0"
		}
	}
	return strings.Join(parts, ".")
}

func indexOf[T comparable](list []T, v T) int {
	for i, x := range list {
		if x == v {
			return i
		}
	}
	return -1
}
