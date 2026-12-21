// Package engine wraps an anacrolix/torrent client: it adds torrents on demand, tracks which ones
// are being streamed, seeds them for a while after playback, and evicts them to keep disk usage
// under the cache limit. The cache is kept across a clean restart.
package engine

import (
	"context"
	"crypto/sha256"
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

// Peer dialing, tuned from the library defaults (10 dials/s, 25 half-open / 50 established per
// torrent, 100 total half-open, 20s nominal / 3s min dial timeout, 4s handshake timeout) so
// playback finds live seeders within a second or two. Peer lists are full of stale addresses:
// anacrolix/torrent only shortens NominalDialTimeout once pending peers outnumber half-open
// slots, so a high nominal timeout locks the first tracker wave for its full duration even after
// hundreds more peers arrive milliseconds later; MinDialTimeout floors the timeout even when the
// queue is deep; and maxHalfOpen is bounded by (EstablishedConnsPerTorrent - active) +
// max(5, extraIncoming). HandshakesTimeout applies to both inbound and outbound connections. Dial
// rate and half-open limits stay moderate so bursts through gluetun and home routers remain well
// under their connection-tracking limits.
const (
	dialsPerSecond             = 50
	halfOpenConnsPerTorrent    = 60
	establishedConnsPerTorrent = 80
	totalHalfOpenConns         = 200
	nominalDialTimeout         = 3 * time.Second
	minDialTimeout             = 1500 * time.Millisecond
	handshakesTimeout          = 2500 * time.Millisecond
)

// Video players (mpv, ffmpeg, AVPlayer) probe the tail of MP4/MKV/AVI/WMV files for their index
// (moov atom, Cues, idx1) right after reading the header. Prefetching this many trailing bytes
// lets the tail download in parallel with the initial header read. Bounded per torrent at half of
// anacrolix/torrent's 64 MiB MaxUnverifiedBytes request-order budget so large pieces or
// multi-file probes on a torrent cannot saturate it and starve readahead.
const (
	videoTailPrefetchBytes = 1 << 20
	maxTailPrefetchBytes   = 16 << 20
	maxPrefetchBytes       = 32 << 20
	// Age threshold after which the 30s sweep cancels a prefetched piece's PiecePriorityNext
	// (typically observed at age 30-60s). Long enough to span HEAD->GET and head->EOF probes
	// without leaking background downloads.
	prefetchTTL = 30 * time.Second
)

// Options are fixed for the life of an engine: the torrent client can't change them at runtime.
type Options struct {
	DataDir    string
	ListenPort int
	Upload     bool
	Policy     Policy
	Logger     *slog.Logger

	// Adjusts the torrent client's configuration, for tests that must stay off the network.
	configure func(*torrent.ClientConfig)
}

// Policy is the part of the configuration that can change while the engine runs.
type Policy struct {
	// Soft limit for torrent data on disk; idle torrents are evicted above it.
	CacheSize int64
	// Torrents without open streams are dropped after this long (unless they are seeding).
	IdleTimeout time.Duration
	// Seeding after the last stream closes; see evictReason.
	SeedRatio float64
	SeedTime  time.Duration
	// Bytes per second uploaded to peers, across all torrents; 0 is unlimited.
	UploadLimit float64
}

// Stands in for "unlimited". With an infinite limit the library accepts requests for chunks of any
// size, and one larger than the limiter's burst makes it panic if a real limit is set before the
// chunk is sent.
const unlimitedUpload rate.Limit = 1 << 40

func (p Policy) uploadLimit() rate.Limit {
	if p.UploadLimit <= 0 {
		return unlimitedUpload
	}
	return min(rate.Limit(p.UploadLimit), unlimitedUpload)
}

type Engine struct {
	opts    Options
	dir     string
	log     *slog.Logger
	cl      *torrent.Client
	storage storage.ClientImplCloser
	// Which pieces the storage holds complete.
	completion *completion
	upload     *rate.Limiter

	mu     sync.Mutex
	policy Policy
	// One entry per live *torrent.Torrent, indexed by every requested/canonical hash alias (byHash)
	// and by canonical post-metadata hash (byCanon) so concurrent cold acquisitions of a hybrid
	// torrent under v1 and truncated-v2 hashes merge onto one owner before opening shared storage.
	entries map[*torrent.Torrent]*entry
	byHash  map[metainfo.Hash]*entry
	byCanon map[metainfo.Hash]*entry
}

type entry struct {
	t           *torrent.Torrent
	initialHash metainfo.Hash
	hasCanon    bool
	canon       metainfo.Hash
	aliases     []metainfo.Hash // every hash registered in byHash for this entry
	readers     int
	lastUsed    time.Time
	prefetch    prefetchTracker
	// Bytes uploaded and downloaded in earlier runs, for a torrent restored from the saved cache.
	// The library's counters start at zero again, and the seed ratio is over the torrent's life.
	upBase, downBase int64

	// When concurrent cold acquisitions of a hybrid torrent (v1 + truncated v2) collide, all
	// colliding cold entries are replaced by one fresh canonical entry before storage opens;
	// merged is closed to wake waiters and mergedInto redirects them (and their release funcs).
	merged     chan struct{}
	mergedInto *entry
	mergeErr   error

	// Storage is opened lazily after GotInfo + canonical deduplication so two cold hybrid
	// instances can never open the same canonical storage directory.
	deferStorage  bool
	openMu        sync.Mutex
	openedStorage bool
}

func (en *entry) target() *entry {
	for en.mergedInto != nil {
		en = en.mergedInto
	}
	return en
}

func (en *entry) ensureStorage(e *Engine) error {
	en.openMu.Lock()
	defer en.openMu.Unlock()
	if !en.deferStorage || en.openedStorage {
		return nil
	}
	if err := en.t.OpenStorage(context.Background(), nil); err != nil {
		return err
	}
	e.mu.Lock()
	en.openedStorage = true
	e.mu.Unlock()
	return nil
}

func (en *entry) addAlias(ih metainfo.Hash) bool {
	if slices.Contains(en.aliases, ih) {
		return false
	}
	en.aliases = append(en.aliases, ih)
	return true
}

// canonicalHash returns the torrent's canonical hash if metadata has arrived (via GotInfo's
// happens-before channel close), otherwise the hash it was originally added under.
func (en *entry) canonicalHash() (metainfo.Hash, bool) {
	if en.hasCanon {
		return en.canon, true
	}
	select {
	case <-en.t.GotInfo():
		return en.t.InfoHash(), true
	default:
		return en.initialHash, false
	}
}

func New(opts Options) (*Engine, error) {
	// Plunder owns this subdirectory: one directory of data per torrent and, between runs, the
	// state file that says what a clean shutdown left in them (see state.go).
	dir := filepath.Join(opts.DataDir, "torrents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating %s: %w", dir, err)
	}

	// The library is chatty below warn level; only let that through when debugging.
	lib := slog.New(&quietHandler{opts.Logger.Handler()}).With("lib", "anacrolix")
	st, completion := newStorage(dir, lib)

	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = dir
	cfg.DefaultStorage = st
	cfg.ListenPort = opts.ListenPort
	cfg.NoUpload = !opts.Upload
	cfg.Seed = opts.Upload
	cfg.UploadRateLimiter = rate.NewLimiter(opts.Policy.uploadLimit(), 0) // the library sets the burst
	// UPnP/NAT-PMP is pointless behind a VPN or Docker NAT; gluetun handles forwarding instead.
	cfg.NoDefaultPortForwarding = true
	cfg.DialRateLimiter = rate.NewLimiter(dialsPerSecond, dialsPerSecond)
	cfg.HalfOpenConnsPerTorrent = halfOpenConnsPerTorrent
	cfg.EstablishedConnsPerTorrent = establishedConnsPerTorrent
	cfg.TotalHalfOpenConns = totalHalfOpenConns
	cfg.NominalDialTimeout = nominalDialTimeout
	cfg.MinDialTimeout = minDialTimeout
	cfg.HandshakesTimeout = handshakesTimeout
	cfg.Slogger = lib
	if opts.configure != nil {
		opts.configure(cfg)
	}

	cl, err := torrent.NewClient(cfg)
	if err != nil {
		// The saved cache state is untouched, so the next attempt can still restore it.
		st.Close()
		return nil, fmt.Errorf("starting torrent client: %w", err)
	}
	e := &Engine{
		opts:       opts,
		policy:     opts.Policy,
		dir:        dir,
		log:        opts.Logger,
		cl:         cl,
		storage:    st,
		completion: completion,
		upload:     cfg.UploadRateLimiter,
		entries:    map[*torrent.Torrent]*entry{},
		byHash:     map[metainfo.Hash]*entry{},
		byCanon:    map[metainfo.Hash]*entry{},
	}
	e.restore(time.Now())
	return e, nil
}

// Acquire returns the torrent for ih once its metadata is available, adding it if needed. The
// caller must call release when done streaming; until then the torrent is never evicted.
func (e *Engine) Acquire(ctx context.Context, ih metainfo.Hash, trackers []string, timeout time.Duration) (t *torrent.Torrent, release func(), err error) {
	tiers := [][]string{append(slices.Clone(trackers), defaultTrackers...)}

	e.mu.Lock()
	en, ok := e.byHash[ih]
	if ok {
		en.t.AddTrackers(tiers)
	} else {
		t, added, err := e.cl.AddTorrentSpec(&torrent.TorrentSpec{
			AddTorrentOpts: torrent.AddTorrentOpts{
				InfoHash:         ih,
				DeferStorageOpen: true,
			},
			Trackers: tiers,
		})
		if err != nil {
			e.mu.Unlock()
			return nil, nil, fmt.Errorf("adding torrent: %w", err)
		}
		if existing, exists := e.entries[t]; exists {
			en = existing
		} else {
			en = &entry{
				t:            t,
				initialHash:  ih,
				merged:       make(chan struct{}),
				deferStorage: added,
			}
			e.entries[t] = en
			e.log.Info("torrent added", "infohash", ih.HexString())
		}
		e.registerAliasLocked(en, ih)
	}
	en.readers++
	en.lastUsed = time.Now()
	mergedC := en.merged
	gotInfoC := en.t.GotInfo()
	e.mu.Unlock()

	release = sync.OnceFunc(func() {
		e.mu.Lock()
		cur := en.target()
		cur.readers--
		cur.lastUsed = time.Now()
		e.mu.Unlock()
	})

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-gotInfoC:
	case <-mergedC:
	case <-ctx.Done():
		release()
		return nil, nil, ctx.Err()
	case <-timer.C:
		release()
		return nil, nil, ErrMetadataTimeout
	}

	e.mu.Lock()
	winner, err := e.resolveCanonicalLocked(en)
	e.mu.Unlock()
	if err != nil {
		release()
		return nil, nil, err
	}
	if err := winner.ensureStorage(e); err != nil {
		release()
		return nil, nil, fmt.Errorf("opening torrent storage: %w", err)
	}
	return winner.t, release, nil
}

// resolveCanonicalLocked finalizes canonical hash registration for en once metadata has arrived
// (or returns the already-merged target if another cold alias merged en first). If concurrent
// cold acquisitions of a hybrid torrent created two *torrent.Torrent instances (v1 and truncated
// v2), both are dropped before opening storage and replaced by one fresh *torrent.Torrent with
// the metadata and merged trackers so anacrolix's internal hash registry stays intact for both
// hashes.
func (e *Engine) resolveCanonicalLocked(en *entry) (*entry, error) {
	if en.mergeErr != nil {
		return nil, en.mergeErr
	}
	if en.mergedInto != nil {
		return en.target(), nil
	}
	if en.hasCanon {
		return en, nil
	}

	canon := en.t.InfoHash()
	mi := en.t.Metainfo()
	hashes := shortInfoHashes(canon, en.t.Info(), mi.InfoBytes)

	// Find any other live entries claiming any short hash of this torrent.
	colliding := []*entry{en}
	seen := map[*entry]bool{en: true}
	addCollider := func(other *entry) {
		if other != nil && !seen[other] {
			seen[other] = true
			colliding = append(colliding, other)
		}
	}
	addCollider(e.byCanon[canon])
	for _, h := range hashes {
		addCollider(e.byHash[h])
	}

	allRouted := true
	for _, h := range hashes {
		if cur, ok := e.cl.Torrent(h); !ok || cur != en.t {
			allRouted = false
			break
		}
	}

	if len(colliding) == 1 && allRouted {
		en.hasCanon = true
		en.canon = canon
		e.byCanon[canon] = en
		for _, h := range hashes {
			e.registerAliasLocked(en, h)
		}
		return en, nil
	}

	// Merge colliding cold entries (or replace an entry whose client route was erased by a prior
	// idle duplicate's Drop) into one fresh canonical *torrent.Torrent so anacrolix's
	// torrentsByShortHash resolves every short hash to the winner.
	var mergedTrackers [][]string
	var totalReaders int
	var latestUsed time.Time
	for _, c := range colliding {
		mergedTrackers = append(mergedTrackers, c.t.Metainfo().AnnounceList...)
		totalReaders += c.readers
		if c.lastUsed.After(latestUsed) {
			latestUsed = c.lastUsed
		}
		delete(e.entries, c.t)
		if c.hasCanon && e.byCanon[c.canon] == c {
			delete(e.byCanon, c.canon)
		}
		for _, h := range c.aliases {
			if e.byHash[h] == c {
				delete(e.byHash, h)
			}
		}
		c.t.Drop()
	}

	fresh, _, err := e.cl.AddTorrentSpec(&torrent.TorrentSpec{
		AddTorrentOpts: torrent.AddTorrentOpts{
			InfoHash:         canon,
			InfoBytes:        mi.InfoBytes,
			DeferStorageOpen: true,
		},
		PieceLayers: mi.PieceLayers,
		Trackers:    mergedTrackers,
	})
	if err != nil {
		mergeErr := fmt.Errorf("merging hybrid torrent: %w", err)
		for _, c := range colliding {
			c.mergeErr = mergeErr
			if c.merged != nil {
				close(c.merged)
			}
		}
		return nil, mergeErr
	}
	winner := &entry{
		t:            fresh,
		initialHash:  canon,
		hasCanon:     true,
		canon:        canon,
		readers:      totalReaders,
		lastUsed:     latestUsed,
		merged:       make(chan struct{}),
		deferStorage: true,
	}
	e.entries[fresh] = winner
	e.byCanon[canon] = winner
	for _, h := range hashes {
		e.registerAliasLocked(winner, h)
	}
	for _, c := range colliding {
		for _, h := range c.aliases {
			e.registerAliasLocked(winner, h)
		}
		c.readers = 0
		c.mergedInto = winner
		if c.merged != nil {
			close(c.merged)
		}
	}
	return winner, nil
}

// shortInfoHashes returns the 20-byte routing hashes for a torrent whose metadata is available
// (v1 hash and/or truncated v2 hash for hybrid torrents).
func shortInfoHashes(canon metainfo.Hash, info *metainfo.Info, infoBytes []byte) []metainfo.Hash {
	hashes := []metainfo.Hash{canon}
	if info == nil || len(infoBytes) == 0 {
		return hashes
	}
	if info.HasV1() {
		if v1 := metainfo.HashBytes(infoBytes); !slices.Contains(hashes, v1) {
			hashes = append(hashes, v1)
		}
	}
	if info.HasV2() {
		sum := sha256.Sum256(infoBytes)
		var v2Short metainfo.Hash
		copy(v2Short[:], sum[:20])
		if !slices.Contains(hashes, v2Short) {
			hashes = append(hashes, v2Short)
		}
	}
	return hashes
}

func (e *Engine) registerAliasLocked(en *entry, ih metainfo.Hash) {
	en.addAlias(ih)
	e.byHash[ih] = en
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

var trailingIndexExts = map[string]bool{
	".mp4": true, ".m4v": true, ".mov": true, ".mkv": true, ".webm": true, ".avi": true, ".wmv": true,
}

func IsVideo(name string) bool { return videoExts[strings.ToLower(path.Ext(name))] }

func hasTrailingIndex(name string) bool { return trailingIndexExts[strings.ToLower(path.Ext(name))] }

type pieceRange struct{ begin, end int }

// prefetchPieceRanges chooses the head and tail piece ranges [begin, end) to prioritize for a
// video file within maxPrefetchBytes (and maxTailPrefetchBytes for the tail). Head is prioritized
// for all video files; tail is only prioritized for containers that carry a trailing index.
func prefetchPieceRanges(name string, offset, length, pieceLen int64) (head, tail pieceRange) {
	if !IsVideo(name) || length <= 0 || pieceLen <= 0 {
		return pieceRange{}, pieceRange{}
	}
	var used int64
	firstPiece := int(offset / pieceLen)
	if pieceLen <= maxPrefetchBytes {
		head = pieceRange{begin: firstPiece, end: firstPiece + 1}
		used = pieceLen
	}
	if !hasTrailingIndex(name) {
		return head, pieceRange{}
	}
	lastByte := offset + length - 1
	tailStart := max(offset, lastByte-videoTailPrefetchBytes+1)
	tailFirst := int(tailStart / pieceLen)
	tailLast := int(lastByte / pieceLen)
	if head.end > head.begin && tailFirst < head.end {
		tailFirst = head.end
	}
	if tailFirst > tailLast {
		return head, pieceRange{}
	}
	tailBytes := int64(tailLast-tailFirst+1) * pieceLen
	if tailBytes <= maxTailPrefetchBytes && used+tailBytes <= maxPrefetchBytes {
		tail = pieceRange{begin: tailFirst, end: tailLast + 1}
	}
	return head, tail
}

type pieceOps interface {
	isComplete(piece int) bool
	raiseNext(piece int)
	cancel(piece int)
}

type torrentPieceOps struct{ t *torrent.Torrent }

func (o torrentPieceOps) isComplete(pi int) bool { return o.t.Piece(pi).State().Complete }
func (o torrentPieceOps) raiseNext(pi int)       { o.t.Piece(pi).SetPriority(torrent.PiecePriorityNext) }
func (o torrentPieceOps) cancel(pi int)          { o.t.CancelPieces(pi, pi+1) }

// prefetchTracker owns the union of pieces raised by PrefetchVideo for one torrent, enforcing the
// per-torrent maxPrefetchBytes cap and expiring stale pieces independently of active readers.
type prefetchTracker struct {
	pieces map[int]time.Time
}

func (pt *prefetchTracker) prune(now time.Time, ops pieceOps) {
	for pi, ts := range pt.pieces {
		if ops.isComplete(pi) || now.Sub(ts) >= prefetchTTL {
			// Clear the explicit prefetch priority even for completed pieces so an invalidated
			// completion can never resume downloading outside the cap and TTL.
			ops.cancel(pi)
			delete(pt.pieces, pi)
		}
	}
}

func (pt *prefetchTracker) apply(now time.Time, pieceLen int64, head, tail pieceRange, ops pieceOps) {
	if pieceLen <= 0 {
		return
	}
	pt.prune(now, ops)
	maxPieces := int(maxPrefetchBytes / pieceLen)
	if maxPieces <= 0 {
		return
	}

	desired := make([]int, 0, (head.end-head.begin)+(tail.end-tail.begin))
	desiredSet := make(map[int]bool, cap(desired))
	addRange := func(r pieceRange) {
		for pi := r.begin; pi < r.end; pi++ {
			if desiredSet[pi] || ops.isComplete(pi) {
				continue
			}
			desiredSet[pi] = true
			desired = append(desired, pi)
		}
	}
	addRange(head)
	addRange(tail)
	if len(desired) == 0 {
		return
	}

	var toAdd []int
	for _, pi := range desired {
		if _, ok := pt.pieces[pi]; ok {
			pt.pieces[pi] = now
		} else {
			toAdd = append(toAdd, pi)
		}
	}
	if len(toAdd) == 0 {
		return
	}

	if excess := len(pt.pieces) + len(toAdd) - maxPieces; excess > 0 {
		type aged struct {
			pi int
			ts time.Time
		}
		var evictable []aged
		for pi, ts := range pt.pieces {
			if !desiredSet[pi] {
				evictable = append(evictable, aged{pi, ts})
			}
		}
		slices.SortFunc(evictable, func(a, b aged) int {
			if c := a.ts.Compare(b.ts); c != 0 {
				return c
			}
			return a.pi - b.pi
		})
		for i := 0; i < min(excess, len(evictable)); i++ {
			ops.cancel(evictable[i].pi)
			delete(pt.pieces, evictable[i].pi)
		}
	}

	room := max(0, maxPieces-len(pt.pieces))
	if len(toAdd) > room {
		toAdd = toAdd[:room]
	}
	if len(toAdd) == 0 {
		return
	}
	if pt.pieces == nil {
		pt.pieces = make(map[int]time.Time, len(toAdd))
	}
	for _, pi := range toAdd {
		ops.raiseNext(pi)
		pt.pieces[pi] = now
	}
}

// PrefetchVideo prioritizes the file's first piece (and, for containers with a trailing index,
// the last ~1 MiB) at PiecePriorityNext: below the active reader's PiecePriorityNow and above
// PiecePriorityReadahead, so MP4 moov atoms and MKV Cues download in parallel with the initial
// header probe. Until those pieces complete, this also keeps needData true across a HEAD->GET
// gap before any piece has finished, so peer dialing does not pause. Outstanding prefetch pieces
// are capped at maxPrefetchBytes per torrent and expire after prefetchTTL during sweep.
func (e *Engine) PrefetchVideo(t *torrent.Torrent, f *torrent.File) {
	info := t.Info()
	if info == nil {
		return
	}
	head, tail := prefetchPieceRanges(f.DisplayPath(), f.Offset(), f.Length(), info.PieceLength)
	if head.begin >= head.end && tail.begin >= tail.end {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	en, ok := e.entries[t]
	if !ok {
		return
	}
	en.prefetch.apply(time.Now(), info.PieceLength, head, tail, torrentPieceOps{t})
}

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
		en   *entry
		size int64
	}
	var idle []candidate
	var total int64
	for _, en := range e.entries {
		if len(en.prefetch.pieces) > 0 && en.t.Info() != nil {
			en.prefetch.prune(now, torrentPieceOps{en.t})
		}
		size := en.t.BytesCompleted()
		total += size
		if en.readers > 0 {
			continue
		}
		st := en.t.Stats()
		reason := e.policy.evictReason(e.opts.Upload, now.Sub(en.lastUsed), en.t.Info() != nil,
			en.upBase+st.BytesWrittenData.Int64(), en.downBase+st.BytesReadUsefulData.Int64())
		if reason != "" {
			e.evictLocked(en, reason)
			total -= size
			continue
		}
		idle = append(idle, candidate{en, size})
	}

	if total <= e.policy.CacheSize {
		return
	}
	slices.SortFunc(idle, func(a, b candidate) int { return a.en.lastUsed.Compare(b.en.lastUsed) })
	for _, c := range idle {
		if total <= e.policy.CacheSize {
			return
		}
		e.evictLocked(c.en, "cache full")
		total -= c.size
	}
	e.log.Warn("cache size exceeded by torrents that are still streaming; raise the cache size setting if this persists",
		"used_bytes", total, "limit_bytes", e.policy.CacheSize)
}

// evictReason says why a torrent without open streams should be removed, or "" to keep it. It
// stays for IdleTimeout in case playback resumes, then keeps seeding until it has uploaded
// SeedRatio times what it downloaded, or until SeedTime has passed since its last stream closed.
// Seeding torrents are still evicted early when the cache is full.
func (p Policy) evictReason(upload bool, idleFor time.Duration, hasInfo bool, uploaded, downloaded int64) string {
	switch {
	case !hasInfo:
		if idleFor > min(noInfoIdleTimeout, p.IdleTimeout) {
			return "no metadata"
		}
		return ""
	case idleFor <= p.IdleTimeout:
		return ""
	case !upload || p.SeedRatio == 0:
		return "idle"
	case float64(uploaded) >= p.SeedRatio*float64(downloaded):
		return "seed ratio reached"
	case idleFor > p.SeedTime:
		return "seed time reached"
	}
	return ""
}

// evictLocked drops a torrent and deletes its data. Done under the lock so a concurrent Acquire
// can't re-add the same torrent while its files are being removed.
func (e *Engine) evictLocked(en *entry, reason string) {
	delete(e.entries, en.t)
	if en.hasCanon && e.byCanon[en.canon] == en {
		delete(e.byCanon, en.canon)
	}
	for _, ih := range en.aliases {
		if e.byHash[ih] == en {
			delete(e.byHash, ih)
		}
	}
	en.t.Drop()
	// Drop() stops metadata processing, so reading canonicalHash() afterwards is race-free.
	logHash, _ := en.canonicalHash()
	if en.openedStorage && en.hasCanon {
		if err := os.RemoveAll(filepath.Join(e.dir, en.canon.HexString())); err != nil {
			e.log.Warn("removing torrent data", "infohash", en.canon.HexString(), "err", err)
		}
	}
	if en.hasCanon {
		// The pieces are gone with the data: adding the torrent again must start from nothing.
		e.completion.forget(en.canon)
	}
	e.log.Info("torrent evicted", "infohash", logHash.HexString(), "reason", reason)
}

// SetPolicy replaces the policy. The upload limit applies right away, the rest from the next sweep.
func (e *Engine) SetPolicy(p Policy) {
	e.mu.Lock()
	e.policy = p
	e.upload.SetLimit(p.uploadLimit())
	e.mu.Unlock()
}

// Evict drops a torrent and deletes its data, even while it is streaming: open readers fail and
// their responses end. It reports whether the torrent was known.
func (e *Engine) Evict(infoHash string) bool {
	var ih metainfo.Hash
	if err := ih.FromHexString(infoHash); err != nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	en, ok := e.byHash[ih]
	if !ok {
		return false
	}
	e.evictLocked(en, "removed by admin")
	return true
}

// ClearCache evicts every torrent without open streams and returns how many it removed.
func (e *Engine) ClearCache() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, en := range e.entries {
		if en.readers == 0 {
			e.evictLocked(en, "cache cleared by admin")
			n++
		}
	}
	return n
}

// Totals is a client-wide snapshot. DownBytes and UpBytes are cumulative since the engine started.
type Totals struct {
	Torrents, Peers                            int
	DownBytes, UpBytes, CacheBytes, CacheLimit int64
}

func (e *Engine) Totals() Totals {
	st := e.cl.Stats()
	e.mu.Lock()
	defer e.mu.Unlock()
	t := Totals{
		Torrents:   len(e.entries),
		DownBytes:  st.BytesReadUsefulData.Int64(),
		UpBytes:    st.BytesWrittenData.Int64(),
		CacheLimit: e.policy.CacheSize,
	}
	for _, en := range e.entries {
		t.Peers += en.t.Stats().ActivePeers
		t.CacheBytes += en.t.BytesCompleted()
	}
	return t
}

// ListenPort is the port the torrent client accepts peer connections on.
func (e *Engine) ListenPort() int { return e.cl.LocalPort() }

// Torrent states reported in TorrentStatus.State.
const (
	StateMetadata  = "metadata"  // waiting for the torrent's metadata from peers
	StateStreaming = "streaming" // at least one open stream
	StateIdle      = "idle"      // no streams, kept in case playback resumes
	StateSeeding   = "seeding"   // idle timeout passed, sharing until the seed goal is met
)

type TorrentStatus struct {
	InfoHash       string `json:"infoHash"`
	State          string `json:"state"`
	Name           string `json:"name,omitempty"`
	Size           int64  `json:"size"`
	BytesCompleted int64  `json:"bytesCompleted"`
	ActiveStreams  int    `json:"activeStreams"`
	Peers          int    `json:"peers"`
	Seeders        int    `json:"seeders"`
	// Peers that connected to us, which only happens if the peer port is reachable.
	IncomingPeers int   `json:"incomingPeers"`
	BytesRead     int64 `json:"bytesDownloaded"`
	BytesWritten  int64 `json:"bytesUploaded"`
	IdleSeconds   int64 `json:"idleSeconds"`
}

func (e *Engine) Status() []TorrentStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]TorrentStatus, 0, len(e.entries))
	now := time.Now()
	for _, en := range e.entries {
		ih, hasInfo := en.canonicalHash()
		s := TorrentStatus{InfoHash: ih.HexString(), ActiveStreams: en.readers}
		switch {
		case !hasInfo:
			s.State = StateMetadata
		case en.readers > 0:
			s.State = StateStreaming
		case now.Sub(en.lastUsed) <= e.policy.IdleTimeout || !e.opts.Upload || e.policy.SeedRatio == 0:
			s.State = StateIdle
		default:
			s.State = StateSeeding
		}
		if en.readers == 0 {
			s.IdleSeconds = int64(now.Sub(en.lastUsed).Seconds())
		}
		if hasInfo {
			s.Name = en.t.Name()
			s.Size = en.t.Length()
			s.BytesCompleted = en.t.BytesCompleted()
		}
		st := en.t.Stats()
		s.Peers = st.ActivePeers
		s.Seeders = st.ConnectedSeeders
		s.BytesRead = en.downBase + st.BytesReadUsefulData.Int64()
		s.BytesWritten = en.upBase + st.BytesWrittenData.Int64()
		for _, pc := range en.t.PeerConns() {
			if pc.Discovery == torrent.PeerSourceIncoming {
				s.IncomingPeers++
			}
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b TorrentStatus) int { return strings.Compare(a.InfoHash, b.InfoHash) })
	return out
}

// Close shuts the client down. The cache stays on disk, with a record of what it holds so that the
// next New can serve it again (see state.go).
func (e *Engine) Close() {
	// Taken while the torrents are still open. A piece that completes after this is downloaded
	// again next time, which costs a little and can't go wrong.
	saved := e.snapshot(time.Now())
	e.cl.Close()
	e.storage.Close()
	if err := writeState(e.dir, saved); err != nil {
		e.log.Warn("saving the cache state; the cache will be cleared at the next start", "err", err)
		return
	}
	e.log.Info("cache saved", "torrents", len(saved))
}

// quietHandler passes the torrent library's records below warn level only while the underlying
// handler is at debug level. It checks on every record, so changing the log level applies live.
type quietHandler struct{ slog.Handler }

func (h *quietHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.Handler.Enabled(ctx, l) && (l >= slog.LevelWarn || h.Handler.Enabled(ctx, slog.LevelDebug))
}

func (h *quietHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return &quietHandler{h.Handler.WithAttrs(as)}
}

func (h *quietHandler) WithGroup(name string) slog.Handler {
	return &quietHandler{h.Handler.WithGroup(name)}
}
