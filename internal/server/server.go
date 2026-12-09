// Package server exposes Plunder over HTTP: the Stremio addon endpoints and the torrent-backed
// file streams they point to.
package server

import (
	"context"
	"crypto/subtle"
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

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

	"plunder/internal/addon"
	"plunder/internal/config"
	"plunder/internal/engine"
)

const maxTrackersPerRequest = 30

type Server struct {
	cfg       *config.Config
	engine    *engine.Engine
	upstreams *addon.Upstreams
	rewriter  addon.Rewriter
	log       *slog.Logger
	version   string

	// Numbers stream requests so a request's open and closed log lines can be matched.
	streamSeq atomic.Uint64
}

func New(cfg *config.Config, eng *engine.Engine, ups *addon.Upstreams, log *slog.Logger, version string) *Server {
	return &Server{
		cfg:       cfg,
		engine:    eng,
		upstreams: ups,
		rewriter: addon.Rewriter{
			BaseURL:         cfg.BaseURL,
			Token:           cfg.Token,
			PassthroughHTTP: cfg.PassthroughHTTP,
		},
		log:     log,
		version: version,
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /{token}/manifest.json", s.auth(s.manifest))
	mux.HandleFunc("GET /{token}/stream/{type}/{id}", s.auth(s.streams))
	mux.HandleFunc("GET /{token}/play/{infohash}/{file}", s.auth(s.play))
	mux.HandleFunc("GET /{token}/play/{infohash}/{file}/{name}", s.auth(s.play))
	mux.HandleFunc("GET /{token}/status", s.auth(s.status))
	return cors(mux)
}

func (s *Server) index(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte("Plunder is running. Install the addon from <BASE_URL>/<TOKEN>/manifest.json\n"))
}

// auth rejects requests whose token path segment doesn't match. It answers 404 rather than 401 so
// the server doesn't confirm that a path is guarded.
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.PathValue("token")), []byte(s.cfg.Token)) != 1 {
			http.NotFound(w, r)
			return
		}
		next(w, r)
	}
}

func (s *Server) manifest(w http.ResponseWriter, _ *http.Request) {
	types, idPrefixes := s.upstreams.Supported()
	m := map[string]any{
		"id":          "community.plunder",
		"version":     manifestVersion(s.version),
		"name":        "Plunder",
		"description": "Streams torrents from your upstream addons through your own server, as plain HTTP.",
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

func (s *Server) streams(w http.ResponseWriter, r *http.Request) {
	typ := r.PathValue("type")
	id, ok := strings.CutSuffix(r.PathValue("id"), ".json")
	if !ok || id == "" || typ == "" {
		http.NotFound(w, r)
		return
	}
	upstream := s.upstreams.Streams(r.Context(), typ, id)
	out := s.rewriter.Rewrite(upstream)
	s.log.Info("streams", "type", typ, "id", id, "upstream", len(upstream), "returned", len(out))
	writeJSON(w, map[string]any{"streams": out})
}

func (s *Server) play(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ihHex := strings.ToLower(r.PathValue("infohash"))
	if b, err := hex.DecodeString(ihHex); err != nil || len(b) != 20 {
		http.Error(w, "invalid infohash", http.StatusBadRequest)
		return
	}
	ih := metainfo.NewHashFromHex(ihHex)

	fileIdx := -1
	if v := r.PathValue("file"); v != "auto" {
		n, err := strconv.Atoi(v)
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

	t, release, err := s.engine.Acquire(r.Context(), ih, trackers, s.cfg.MetadataTimeout)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			// Client went away.
		case errors.Is(err, engine.ErrMetadataTimeout):
			s.log.Warn("no metadata from peers", "infohash", ihHex, "timeout", s.cfg.MetadataTimeout)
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

	s.engine.PrefetchVideo(t, f)

	readahead := engine.ReadaheadFor(f.Length(), t.Info().PieceLength, s.cfg.Readahead)
	reader := f.NewReader()
	defer reader.Close()
	reader.SetContext(r.Context())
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

	s.serveMetered(w, r, t, f.Length(), name, readahead, content, start)
}

// serveMetered streams the file and logs the request: an "open" line with where playback starts,
// and a "closed" line with throughput, time to first byte and stalls. Players also send HEAD
// probes; those are logged at debug level only.
func (s *Server) serveMetered(w http.ResponseWriter, r *http.Request, t *torrent.Torrent, size int64,
	name string, readahead engine.Readahead, content io.ReadSeeker, start time.Time) {
	level := slog.LevelInfo
	if r.Method == http.MethodHead {
		level = slog.LevelDebug
	}
	log := s.log.With("stream", s.streamSeq.Add(1), "file", name)
	peers := func() int { return t.Stats().ActivePeers }

	log.Log(r.Context(), level, "stream open",
		"at", percent(rangeStart(r.Header.Get("Range"), size), size),
		"size", humanBytes(size),
		"readahead", humanBytes(readahead.Floor)+"-"+humanBytes(readahead.Ceiling),
		"waited_for_torrent", roundDur(time.Since(start)),
		"peers", peers())

	m := newStreamMeter(start)
	m.onStall = func(d time.Duration) {
		log.Warn("stream stalled waiting for torrent data", "waited", roundDur(d), "peers", peers())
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

func (s *Server) status(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{
		"version":  s.version,
		"torrents": s.engine.Status(),
	})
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
