// Package engine wraps an anacrolix/torrent client: it adds torrents on demand, tracks which ones
// are being streamed, seeds them for a while after playback, and evicts them to keep disk usage
// under the cache limit.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

// ErrMetadataTimeout is returned when no peer sent the torrent's metadata in time.
var ErrMetadataTimeout = errors.New("timed out waiting for torrent metadata")

// ErrFileNotFound is returned when the requested file isn't in the torrent.
var ErrFileNotFound = errors.New("file not found in torrent")

// Used in addition to whatever trackers the stream supplies; DHT covers the rest.
var defaultTrackers = []string{
	"udp://tracker.opentrackr.org:1337/announce",
	"udp://open.demonii.com:1337/announce",
	"udp://open.stealth.si:80/announce",
	"udp://exodus.desync.com:6969/announce",
}

// Torrents that never got metadata are dropped sooner than ones that played.
const noInfoIdleTimeout = 2 * time.Minute

// Peer dialing, raised from the library defaults (10 dials/s, 25 half-open per torrent, 100 in
// total, 20s timeout) so playback finds good peers within a second or two. Peer lists are full of
// stale addresses: with the defaults, dials waiting on the rate limit or on dead peers hold every
// half-open slot while live peers further down the list wait their turn. Kept moderate so bursts
// through gluetun and home routers stay well under their connection-tracking limits.
const (
	dialsPerSecond          = 50
	halfOpenConnsPerTorrent = 60
	totalHalfOpenConns      = 200
	// Dial timeout when few peers are queued; the library shortens it as the queue grows, down to
	// its 3s minimum. Live peers answer well within this, even through a VPN.
	nominalDialTimeout = 8 * time.Second
)

type Options struct {
	DataDir     string
	ListenPort  int
	Upload      bool
	CacheSize   int64
	IdleTimeout time.Duration
	// Seeding after the last stream closes; see evictReason.
	SeedRatio float64
	SeedTime  time.Duration
	Logger    *slog.Logger
}

type Engine struct {
	opts    Options
	dir     string
	log     *slog.Logger
	cl      *torrent.Client
	storage storage.ClientImplCloser

	mu      sync.Mutex
	entries map[metainfo.Hash]*entry
}

type entry struct {
	t        *torrent.Torrent
	readers  int
	lastUsed time.Time
}

func New(opts Options) (*Engine, error) {
	// Plunder owns this subdirectory and wipes it at startup: piece completion is kept in memory,
	// so data left over from a previous run couldn't be trusted without rehashing anyway.
	dir := filepath.Join(opts.DataDir, "torrents")
	if err := os.RemoveAll(dir); err != nil {
		return nil, fmt.Errorf("clearing %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating %s: %w", dir, err)
	}

	st := plainReadStorage{storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: dir,
		// One directory per infohash, so eviction can delete exactly one torrent's data.
		TorrentDirMaker: func(base string, _ *metainfo.Info, ih metainfo.Hash) string {
			return filepath.Join(base, ih.HexString())
		},
		PieceCompletion: storage.NewMapPieceCompletion(),
	})}

	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = dir
	cfg.DefaultStorage = st
	cfg.ListenPort = opts.ListenPort
	cfg.NoUpload = !opts.Upload
	cfg.Seed = opts.Upload
	// UPnP/NAT-PMP is pointless behind a VPN or Docker NAT; gluetun handles forwarding instead.
	cfg.NoDefaultPortForwarding = true
	cfg.DialRateLimiter = rate.NewLimiter(dialsPerSecond, dialsPerSecond)
	cfg.HalfOpenConnsPerTorrent = halfOpenConnsPerTorrent
	cfg.TotalHalfOpenConns = totalHalfOpenConns
	cfg.NominalDialTimeout = nominalDialTimeout
	// The library is chatty below warn level; only let that through when debugging.
	libHandler := opts.Logger.Handler()
	if !opts.Logger.Enabled(context.Background(), slog.LevelDebug) {
		libHandler = &minLevelHandler{libHandler, slog.LevelWarn}
	}
	cfg.Slogger = slog.New(libHandler).With("lib", "anacrolix")

	cl, err := torrent.NewClient(cfg)
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("starting torrent client: %w", err)
	}
	return &Engine{
		opts:    opts,
		dir:     dir,
		log:     opts.Logger,
		cl:      cl,
		storage: st,
		entries: map[metainfo.Hash]*entry{},
	}, nil
}

// Acquire returns the torrent for ih once its metadata is available, adding it if needed. The
// caller must call release when done streaming; until then the torrent is never evicted.
func (e *Engine) Acquire(ctx context.Context, ih metainfo.Hash, trackers []string, timeout time.Duration) (t *torrent.Torrent, release func(), err error) {
	tiers := [][]string{append(slices.Clone(trackers), defaultTrackers...)}

	e.mu.Lock()
	en, ok := e.entries[ih]
	if ok {
		en.t.AddTrackers(tiers)
	} else {
		t, _, err := e.cl.AddTorrentSpec(&torrent.TorrentSpec{
			AddTorrentOpts: torrent.AddTorrentOpts{InfoHash: ih},
			Trackers:       tiers,
		})
		if err != nil {
			e.mu.Unlock()
			return nil, nil, fmt.Errorf("adding torrent: %w", err)
		}
		en = &entry{t: t}
		e.entries[ih] = en
		e.log.Info("torrent added", "infohash", ih.HexString())
	}
	en.readers++
	en.lastUsed = time.Now()
	e.mu.Unlock()

	release = sync.OnceFunc(func() {
		e.mu.Lock()
		en.readers--
		en.lastUsed = time.Now()
		e.mu.Unlock()
	})

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-en.t.GotInfo():
		return en.t, release, nil
	case <-ctx.Done():
		release()
		return nil, nil, ctx.Err()
	case <-timer.C:
		release()
		return nil, nil, ErrMetadataTimeout
	}
}

// PickFile chooses the file to stream: by index when given (idx >= 0), else by the filename hint,
// else the largest video file, else the largest file.
func PickFile(t *torrent.Torrent, idx int, filenameHint string) (*torrent.File, error) {
	files := t.Files()
	if idx >= 0 {
		if idx < len(files) {
			return files[idx], nil
		}
		return nil, ErrFileNotFound
	}
	if hint := strings.ToLower(path.Base(filepath.ToSlash(filenameHint))); hint != "" && hint != "." && hint != "/" {
		for _, f := range files {
			if strings.ToLower(path.Base(f.DisplayPath())) == hint {
				return f, nil
			}
		}
	}
	var best *torrent.File
	bestVideo := false
	for _, f := range files {
		video := IsVideo(f.DisplayPath())
		if best == nil || (video && !bestVideo) || (video == bestVideo && f.Length() > best.Length()) {
			best, bestVideo = f, video
		}
	}
	if best == nil {
		return nil, ErrFileNotFound
	}
	return best, nil
}

var videoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".m4v": true, ".avi": true, ".webm": true, ".mov": true,
	".ts": true, ".m2ts": true, ".mts": true, ".wmv": true, ".flv": true, ".mpg": true, ".mpeg": true,
}

func IsVideo(name string) bool { return videoExts[strings.ToLower(path.Ext(name))] }

// Run evicts idle torrents until ctx is cancelled.
func (e *Engine) Run(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.sweep(time.Now())
		}
	}
}

func (e *Engine) sweep(now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()

	type candidate struct {
		ih   metainfo.Hash
		en   *entry
		size int64
	}
	var idle []candidate
	var total int64
	for ih, en := range e.entries {
		size := en.t.BytesCompleted()
		total += size
		if en.readers > 0 {
			continue
		}
		st := en.t.Stats()
		reason := e.opts.evictReason(now.Sub(en.lastUsed), en.t.Info() != nil,
			st.BytesWrittenData.Int64(), st.BytesReadUsefulData.Int64())
		if reason != "" {
			e.evictLocked(ih, en, reason)
			total -= size
			continue
		}
		idle = append(idle, candidate{ih, en, size})
	}

	if total <= e.opts.CacheSize {
		return
	}
	slices.SortFunc(idle, func(a, b candidate) int { return a.en.lastUsed.Compare(b.en.lastUsed) })
	for _, c := range idle {
		if total <= e.opts.CacheSize {
			return
		}
		e.evictLocked(c.ih, c.en, "cache full")
		total -= c.size
	}
	e.log.Warn("cache size exceeded by torrents that are still streaming; raise CACHE_SIZE if this persists",
		"used_bytes", total, "limit_bytes", e.opts.CacheSize)
}

// evictReason says why a torrent without open streams should be removed, or "" to keep it. It
// stays for IdleTimeout in case playback resumes, then keeps seeding until it has uploaded
// SeedRatio times what it downloaded, or until SeedTime has passed since its last stream closed.
// Seeding torrents are still evicted early when the cache is full.
func (o Options) evictReason(idleFor time.Duration, hasInfo bool, uploaded, downloaded int64) string {
	switch {
	case !hasInfo:
		if idleFor > min(noInfoIdleTimeout, o.IdleTimeout) {
			return "no metadata"
		}
		return ""
	case idleFor <= o.IdleTimeout:
		return ""
	case !o.Upload || o.SeedRatio == 0:
		return "idle"
	case float64(uploaded) >= o.SeedRatio*float64(downloaded):
		return "seed ratio reached"
	case idleFor > o.SeedTime:
		return "seed time reached"
	}
	return ""
}

// evictLocked drops a torrent and deletes its data. Done under the lock so a concurrent Acquire
// can't re-add the same torrent while its files are being removed.
func (e *Engine) evictLocked(ih metainfo.Hash, en *entry, reason string) {
	delete(e.entries, ih)
	en.t.Drop()
	if err := os.RemoveAll(filepath.Join(e.dir, ih.HexString())); err != nil {
		e.log.Warn("removing torrent data", "infohash", ih.HexString(), "err", err)
	}
	e.log.Info("torrent evicted", "infohash", ih.HexString(), "reason", reason)
}

type TorrentStatus struct {
	InfoHash       string `json:"infoHash"`
	Name           string `json:"name,omitempty"`
	Size           int64  `json:"size"`
	BytesCompleted int64  `json:"bytesCompleted"`
	ActiveStreams  int    `json:"activeStreams"`
	Peers          int    `json:"peers"`
	Seeders        int    `json:"seeders"`
	BytesRead      int64  `json:"bytesDownloaded"`
	BytesWritten   int64  `json:"bytesUploaded"`
	IdleSeconds    int64  `json:"idleSeconds"`
}

func (e *Engine) Status() []TorrentStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]TorrentStatus, 0, len(e.entries))
	now := time.Now()
	for ih, en := range e.entries {
		s := TorrentStatus{InfoHash: ih.HexString(), ActiveStreams: en.readers}
		if en.readers == 0 {
			s.IdleSeconds = int64(now.Sub(en.lastUsed).Seconds())
		}
		if en.t.Info() != nil {
			s.Name = en.t.Name()
			s.Size = en.t.Length()
			s.BytesCompleted = en.t.BytesCompleted()
		}
		st := en.t.Stats()
		s.Peers = st.ActivePeers
		s.Seeders = st.ConnectedSeeders
		s.BytesRead = st.BytesReadUsefulData.Int64()
		s.BytesWritten = st.BytesWrittenData.Int64()
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b TorrentStatus) int { return strings.Compare(a.InfoHash, b.InfoHash) })
	return out
}

// Close shuts the client down and deletes all cached data.
func (e *Engine) Close() {
	e.cl.Close()
	e.storage.Close()
	if err := os.RemoveAll(e.dir); err != nil {
		e.log.Warn("removing cache directory", "err", err)
	}
}

// minLevelHandler raises the minimum level of a handler (used to quiet the torrent library).
type minLevelHandler struct {
	slog.Handler
	min slog.Level
}

func (h *minLevelHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= h.min && h.Handler.Enabled(ctx, l)
}

func (h *minLevelHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return &minLevelHandler{h.Handler.WithAttrs(as), h.min}
}

func (h *minLevelHandler) WithGroup(name string) slog.Handler {
	return &minLevelHandler{h.Handler.WithGroup(name), h.min}
}
