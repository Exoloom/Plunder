// Package server exposes Plunder over HTTP: the Stremio addon endpoints, the torrent-backed file
// streams they point to, and the admin dashboard.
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
	"plunder/internal/reload"
)

const maxTrackersPerRequest = 30

type Options struct {
	Config    *config.Config
	Engine    *engine.Engine
	Upstreams *addon.Upstreams
	Log       *slog.Logger
	Version   string
	// The port peers reach this server on, and whether it is gluetun's forwarded port.
	TorrentPort   int
	PortForwarded bool
}

type Server struct {
	cfg       *config.Config // settings that need a restart; people and the admin token are in access
	engine    *engine.Engine
	upstreams *addon.Upstreams
	rewriter  addon.Rewriter
	log       *slog.Logger
	version   string
	started   time.Time

	torrentPort   int
	portForwarded bool

	// Who may stream and who may sign in to the dashboard. Swapped whole by Apply.
	access atomic.Pointer[access]
	// Numbers stream requests so a request's open and closed log lines can be matched.
	streamSeq atomic.Uint64
	tracker   tracker
	rates     rateMeter
	compose   atomic.Pointer[ComposeStatus]
}

type access struct {
	users []config.User
	// The dashboard's sign-in token, and the key its session cookies are signed with. Both are
	// empty when the dashboard is off.
	adminToken string
	sessionKey []byte
}

func newAccess(c *config.Config) *access {
	a := &access{users: c.Users, adminToken: c.AdminToken}
	if c.AdminToken != "" {
		a.sessionKey = deriveKey(c.AdminToken)
	}
	return a
}

func New(o Options) *Server {
	s := &Server{
		cfg:       o.Config,
		engine:    o.Engine,
		upstreams: o.Upstreams,
		rewriter: addon.Rewriter{
			BaseURL:         o.Config.BaseURL,
			PassthroughHTTP: o.Config.PassthroughHTTP,
		},
		log:           o.Log,
		version:       o.Version,
		started:       time.Now(),
		torrentPort:   o.TorrentPort,
		portForwarded: o.PortForwarded,
	}
	s.access.Store(newAccess(o.Config))
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /{token}/manifest.json", s.auth(s.manifest))
	mux.HandleFunc("GET /{token}/stream/{type}/{id}", s.auth(s.streams))
	mux.HandleFunc("GET /{token}/play/{infohash}/{file}", s.auth(s.play))
	mux.HandleFunc("GET /{token}/play/{infohash}/{file}/{name}", s.auth(s.play))
	mux.HandleFunc("GET /admin", s.adminOnly(func(w http.ResponseWriter, _ *http.Request) { seeOther(w, "admin/") }))
	mux.HandleFunc("GET /admin/{$}", s.adminOnly(s.dashboard))
	mux.HandleFunc("POST /admin/login", s.adminOnly(s.login))
	mux.HandleFunc("POST /admin/logout", s.adminOnly(s.logout))
	mux.HandleFunc("GET /admin/status.json", s.adminOnly(s.statusJSON))
	return cors(mux)
}

// caller is who a request's token belongs to.
type caller struct {
	name  string
	token string
}

// callerHandler serves a request from c.
type callerHandler func(w http.ResponseWriter, r *http.Request, c caller)

func (s *Server) index(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte("Plunder is running. Install the addon from <BASE_URL>/<your token>/manifest.json\n"))
}

// auth passes a request on to next with whoever its token path segment belongs to. Unknown tokens
// get 404 rather than 401, so the server doesn't confirm that a path is guarded.
func (s *Server) auth(next callerHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, ok := s.callerFor(r.PathValue("token"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		s.tracker.seen(c.name, clientIP(r))
		next(w, r, c)
	}
}

// callerFor finds who token belongs to. It compares against every token in constant time, so
// response times don't reveal whether a guess came close to someone's token.
func (s *Server) callerFor(token string) (caller, bool) {
	var match caller
	found := 0
	for _, u := range s.access.Load().users {
		eq := subtle.ConstantTimeCompare([]byte(token), []byte(u.Token))
		if eq == 1 {
			match = caller{name: u.Name, token: u.Token}
		}
		found |= eq
	}
	return match, found == 1
}

// ComposeStatus is what the dashboard says about the compose file.
type ComposeStatus struct {
	File         string   // empty when its folder isn't mounted
	Error        string   // why the latest edit isn't applied
	NeedsRestart []string // saved settings that apply when the container is recreated
}

// SetCompose updates what the dashboard says about the compose file.
func (s *Server) SetCompose(st ComposeStatus) { s.compose.Store(&st) }

// Apply switches to next's people and admin token while running, after the compose file was
// saved. People who were removed, or whose token changed, lose access at once and their open
// streams end.
func (s *Server) Apply(next *config.Config) reload.Result {
	// Swapped before ending streams, so a stream starting meanwhile fails its token check.
	old := s.access.Swap(newAccess(next))
	byName := func(users []config.User) map[string]config.User {
		m := make(map[string]config.User, len(users))
		for _, u := range users {
			m[strings.ToLower(u.Name)] = u
		}
		return m
	}
	before, after := byName(old.users), byName(next.Users)

	var res reload.Result
	for _, u := range old.users {
		switch n, kept := after[strings.ToLower(u.Name)]; {
		case !kept:
			res.Removed = append(res.Removed, u.Name)
			res.StreamsEnded += s.tracker.revoke(u.Token)
		case n.Token != u.Token:
			res.NewToken = append(res.NewToken, n.Name)
			res.StreamsEnded += s.tracker.revoke(u.Token)
		}
	}
	for _, u := range next.Users {
		if _, existed := before[strings.ToLower(u.Name)]; !existed {
			res.Added = append(res.Added, u.Name)
		}
	}
	res.AdminTokenChanged = old.adminToken != next.AdminToken

	keep := make(map[string]bool, len(after))
	for name := range after {
		keep[name] = true
	}
	s.tracker.forget(keep)
	return res
}

func (s *Server) manifest(w http.ResponseWriter, _ *http.Request, _ caller) {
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

func (s *Server) streams(w http.ResponseWriter, r *http.Request, c caller) {
	typ := r.PathValue("type")
	id, ok := strings.CutSuffix(r.PathValue("id"), ".json")
	if !ok || id == "" || typ == "" {
		http.NotFound(w, r)
		return
	}
	upstream := s.upstreams.Streams(r.Context(), typ, id)
	out := s.rewriter.Rewrite(upstream, c.token)
	s.log.Info("streams", "user", c.name, "type", typ, "id", id, "upstream", len(upstream), "returned", len(out))
	writeJSON(w, map[string]any{"streams": out})
}

func (s *Server) play(w http.ResponseWriter, r *http.Request, c caller) {
	start := time.Now()
	r, live, done := s.tracker.start(w, r, c)
	defer done()
	// A reload that landed between auth and start couldn't end this stream, so check again now.
	if _, ok := s.callerFor(c.token); !ok {
		http.NotFound(w, r)
		return
	}
	log := s.log.With("user", c.name)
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
			log.Warn("no metadata from peers", "infohash", ihHex, "timeout", s.cfg.MetadataTimeout)
			http.Error(w, "timed out fetching torrent metadata (no peers?)", http.StatusGatewayTimeout)
		default:
			log.Error("adding torrent", "infohash", ihHex, "err", err)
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

	s.tracker.describe(live, t.InfoHash().HexString(), name, f.Length(), rangeStart(r.Header.Get("Range"), f.Length()))
	s.serveMetered(log, w, r, t, f.Length(), name, readahead, content, start, live)
}

// serveMetered streams the file and logs the request: an "open" line with where playback starts,
// and a "closed" line with throughput, time to first byte and stalls. Players also send HEAD
// probes; those are logged at debug level only.
func (s *Server) serveMetered(log *slog.Logger, w http.ResponseWriter, r *http.Request, t *torrent.Torrent,
	size int64, name string, readahead engine.Readahead, content io.ReadSeeker, start time.Time, live *liveStream) {
	level := slog.LevelInfo
	if r.Method == http.MethodHead {
		level = slog.LevelDebug
	}
	log = log.With("stream", s.streamSeq.Add(1), "file", name)
	peers := func() int { return t.Stats().ActivePeers }

	log.Log(r.Context(), level, "stream open",
		"at", percent(rangeStart(r.Header.Get("Range"), size), size),
		"size", humanBytes(size),
		"readahead", humanBytes(readahead.Floor)+"-"+humanBytes(readahead.Ceiling),
		"waited_for_torrent", roundDur(time.Since(start)),
		"peers", peers())

	m := newStreamMeter(start)
	m.live = &live.sent
	m.onStall = func(d time.Duration) {
		log.Warn("stream stalled waiting for torrent data", "waited", roundDur(d), "peers", peers())
	}
	http.ServeContent(m.writer(w), r, name, time.Time{}, m.reader(content))

	elapsed := time.Since(start)
	outcome := m.outcome(r.Context().Err() != nil)
	if errors.Is(context.Cause(r.Context()), errRevoked) {
		outcome = "revoked"
	}
	log.Log(context.Background(), level, "stream closed",
		"outcome", outcome,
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

// cors allows browser-based clients (Stremio Web) to call the addon and stream endpoints. The
// dashboard is for this site only.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin" || strings.HasPrefix(r.URL.Path, "/admin/") {
			next.ServeHTTP(w, r)
			return
		}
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
