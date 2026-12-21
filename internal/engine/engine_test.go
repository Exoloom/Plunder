package engine

import (
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

func TestEvictReason(t *testing.T) {
	seed := Policy{IdleTimeout: 30 * time.Minute, SeedRatio: 1, SeedTime: 24 * time.Hour}
	noRatio := seed
	noRatio.SeedRatio = 0

	const gb = 1 << 30
	cases := []struct {
		name       string
		policy     Policy
		noUpload   bool
		idle       time.Duration
		hasInfo    bool
		up, down   int64
		wantReason string
	}{
		{"no metadata, recent", seed, false, time.Minute, false, 0, 0, ""},
		{"no metadata, stale", seed, false, 3 * time.Minute, false, 0, 0, "no metadata"},
		{"within idle timeout, ratio met", seed, false, 10 * time.Minute, true, 2 * gb, gb, ""},
		{"seeding below ratio", seed, false, time.Hour, true, gb / 2, gb, ""},
		{"ratio reached", seed, false, time.Hour, true, gb, gb, "seed ratio reached"},
		{"seed time reached", seed, false, 25 * time.Hour, true, gb / 2, gb, "seed time reached"},
		{"nothing downloaded", seed, false, time.Hour, true, 0, 0, "seed ratio reached"},
		{"seeding off", noRatio, false, time.Hour, true, 0, gb, "idle"},
		{"upload off", seed, true, time.Hour, true, 0, gb, "idle"},
	}
	for _, c := range cases {
		if got := c.policy.evictReason(!c.noUpload, c.idle, c.hasInfo, c.up, c.down); got != c.wantReason {
			t.Errorf("%s: got %q, want %q", c.name, got, c.wantReason)
		}
	}
}

func TestPrefetchPieceRanges(t *testing.T) {
	cases := []struct {
		name           string
		file           string
		offset, length int64
		pieceLen       int64
		wantHead       pieceRange
		wantTail       pieceRange
	}{
		{
			name:     "non-video skipped",
			file:     "subs.srt",
			offset:   0,
			length:   100 * mb,
			pieceLen: 256 << 10,
		},
		{
			name:     "mp4 small pieces prefetches head and ~1MB tail",
			file:     "Big Buck Bunny.mp4",
			offset:   0,
			length:   263 * mb,
			pieceLen: 256 << 10,
			wantHead: pieceRange{0, 1},
			wantTail: pieceRange{1048, 1052},
		},
		{
			name:     "mkv in multi-file torrent uses file offset",
			file:     "Season 1/S01E02.mkv",
			offset:   500 * mb,
			length:   500 * mb,
			pieceLen: 4 * mb,
			wantHead: pieceRange{125, 126},
			wantTail: pieceRange{249, 250},
		},
		{
			name:     "transport stream prefetches head only (no trailing index)",
			file:     "movie.m2ts",
			offset:   0,
			length:   10 * gb,
			pieceLen: 4 * mb,
			wantHead: pieceRange{0, 1},
		},
		{
			name:     "file inside single piece deduplicates tail",
			file:     "clip.mp4",
			offset:   0,
			length:   200 << 10,
			pieceLen: 256 << 10,
			wantHead: pieceRange{0, 1},
		},
		{
			name:     "16MB pieces aligned tail fits within 16MB tail / 32MB total budget",
			file:     "4k.mkv",
			offset:   0,
			length:   16 * gb,
			pieceLen: 16 * mb,
			wantHead: pieceRange{0, 1},
			wantTail: pieceRange{1023, 1024},
		},
		{
			name:     "16MB pieces straddling tail exceeds 16MB tail budget so tail skipped",
			file:     "4k.mkv",
			offset:   0,
			length:   16*gb + 100<<10, // tail 1MB straddles pieces 1023 and 1024 (32MB)
			pieceLen: 16 * mb,
			wantHead: pieceRange{0, 1},
		},
		{
			name:     "32MB pieces skips tail (>16MB) but keeps head",
			file:     "remux.mkv",
			offset:   0,
			length:   32 * gb,
			pieceLen: 32 * mb,
			wantHead: pieceRange{0, 1},
		},
		{
			name:     "64MB pieces skips both (>32MB budget)",
			file:     "huge.mkv",
			offset:   0,
			length:   64 * gb,
			pieceLen: 64 * mb,
		},
	}
	for _, c := range cases {
		head, tail := prefetchPieceRanges(c.file, c.offset, c.length, c.pieceLen)
		if head != c.wantHead || tail != c.wantTail {
			t.Errorf("%s: got head=%v tail=%v, want head=%v tail=%v",
				c.name, head, tail, c.wantHead, c.wantTail)
		}
	}
}

type fakePieceOps struct {
	complete  map[int]bool
	raised    map[int]bool
	cancelled []int
}

func (f *fakePieceOps) isComplete(pi int) bool { return f.complete[pi] }
func (f *fakePieceOps) raiseNext(pi int)       { f.raised[pi] = true }
func (f *fakePieceOps) cancel(pi int) {
	delete(f.raised, pi)
	f.cancelled = append(f.cancelled, pi)
}

func TestPrefetchTrackerEnforcesUnionCapAndExpires(t *testing.T) {
	ops := &fakePieceOps{complete: map[int]bool{}, raised: map[int]bool{}}
	var pt prefetchTracker
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	// Episode 1 on a 16 MiB-piece season pack: raises 2 pieces (32 MiB = full torrent budget).
	pt.apply(t0, 16*mb, pieceRange{0, 1}, pieceRange{9, 10}, ops)
	if len(pt.pieces) != 2 || !ops.raised[0] || !ops.raised[9] {
		t.Fatalf("after ep1: pieces=%v raised=%v", pt.pieces, ops.raised)
	}

	// Back-to-back probe of Episode 2: union must stay <= 32 MiB, evicting Episode 1's pieces.
	pt.apply(t0.Add(time.Second), 16*mb, pieceRange{10, 11}, pieceRange{19, 20}, ops)
	slices.Sort(ops.cancelled)
	if !slices.Equal(ops.cancelled, []int{0, 9}) {
		t.Fatalf("ep2 probe should cancel ep1 pieces [0 9], got %v", ops.cancelled)
	}
	if len(pt.pieces) != 2 || !ops.raised[10] || !ops.raised[19] {
		t.Fatalf("after ep2: pieces=%v raised=%v", pt.pieces, ops.raised)
	}

	// Completed piece 10 must also have its explicit PiecePriorityNext cleared on prune so an
	// invalidated completion can never resume downloading outside the cap and TTL.
	ops.complete[10] = true
	ops.cancelled = nil
	pt.prune(t0.Add(2*time.Second), ops)
	if !slices.Equal(ops.cancelled, []int{10}) {
		t.Fatalf("prune should clear explicit priority on completed piece [10], got %v", ops.cancelled)
	}
	if len(pt.pieces) != 1 || !ops.raised[19] {
		t.Fatalf("piece 19 should remain tracked before TTL, pieces=%v raised=%v", pt.pieces, ops.raised)
	}

	// Advance past prefetchTTL: incomplete piece 19 expires and is cancelled.
	ops.cancelled = nil
	pt.prune(t0.Add(time.Second+prefetchTTL), ops)
	if !slices.Equal(ops.cancelled, []int{19}) {
		t.Fatalf("prune should cancel expired piece [19], got %v", ops.cancelled)
	}
	if len(pt.pieces) != 0 {
		t.Fatalf("expected empty tracker after prune, got %v", pt.pieces)
	}
}

type countingStorage struct {
	storage.ClientImplCloser
	dir        string
	opens      int
	openedDirs []string
}

func (cs *countingStorage) OpenTorrent(ctx context.Context, info *metainfo.Info, ih metainfo.Hash) (storage.TorrentImpl, error) {
	cs.opens++
	tdir := filepath.Join(cs.dir, ih.HexString())
	if err := os.MkdirAll(tdir, 0o755); err != nil {
		return storage.TorrentImpl{}, err
	}
	// Create a marker file on open so tests can verify the opened directory survives merges and
	// partial releases, and is deleted on final eviction.
	if err := os.WriteFile(filepath.Join(tdir, "opened.marker"), []byte("ok"), 0o644); err != nil {
		return storage.TorrentImpl{}, err
	}
	cs.openedDirs = append(cs.openedDirs, tdir)
	return cs.ClientImplCloser.OpenTorrent(ctx, info, ih)
}

// offline keeps a torrent client off the network.
func offline(cfg *torrent.ClientConfig) {
	cfg.NoDHT = true
	cfg.DisableTrackers = true
	cfg.DisableTCP = true
	cfg.DisableUTP = true
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newOfflineEngine(t *testing.T) (*Engine, *countingStorage) {
	t.Helper()
	dir := t.TempDir()
	base, completion := newStorage(dir, discardLogger())
	st := &countingStorage{ClientImplCloser: base, dir: dir}
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = dir
	cfg.DefaultStorage = st
	cfg.NoDefaultPortForwarding = true
	cfg.Slogger = discardLogger()
	cfg.UploadRateLimiter = rate.NewLimiter(unlimitedUpload, 0)
	offline(cfg)

	cl, err := torrent.NewClient(cfg)
	if err != nil {
		st.Close()
		t.Fatal(err)
	}
	e := &Engine{
		opts: Options{
			DataDir: dir,
			Logger:  discardLogger(),
		},
		policy:     Policy{CacheSize: 100 * gb, IdleTimeout: time.Minute},
		dir:        dir,
		log:        discardLogger(),
		cl:         cl,
		storage:    st,
		completion: completion,
		upload:     cfg.UploadRateLimiter,
		entries:    map[*torrent.Torrent]*entry{},
		byHash:     map[metainfo.Hash]*entry{},
		byCanon:    map[metainfo.Hash]*entry{},
	}
	t.Cleanup(e.Close)
	return e, st
}

func makeMultiFileInfo(t *testing.T, pieceLen int64, sizes ...int64) ([]byte, metainfo.Hash) {
	t.Helper()
	var total int64
	files := make([]metainfo.FileInfo, len(sizes))
	for i, sz := range sizes {
		files[i] = metainfo.FileInfo{
			Length: sz,
			Path:   []string{"ep" + string(rune('1'+i)) + ".mkv"},
		}
		total += sz
	}
	numPieces := (total + pieceLen - 1) / pieceLen
	info := metainfo.Info{
		Name:        "Season1",
		PieceLength: pieceLen,
		Pieces:      make([]byte, numPieces*20),
		Files:       files,
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	return infoBytes, metainfo.HashBytes(infoBytes)
}

// makeHybridInfo builds a minimal valid multi-piece BitTorrent v1+v2 hybrid info dict (2 pieces
// so it carries a non-empty v2 piece layer) and returns its bencoded bytes, piece layers, v1
// infohash, and truncated v2 infohash (first 20 bytes of SHA-256).
func makeHybridInfo(t *testing.T) (infoBytes []byte, pieceLayers map[string]string, v1Hash, v2ShortHash metainfo.Hash) {
	t.Helper()
	const pieceLen = 16 << 10
	p0 := make([]byte, pieceLen)
	p1 := make([]byte, pieceLen)
	p1[0] = 1
	h0v2 := sha256.Sum256(p0)
	h1v2 := sha256.Sum256(p1)
	var pair [64]byte
	copy(pair[:32], h0v2[:])
	copy(pair[32:], h1v2[:])
	v2Root := sha256.Sum256(pair[:])

	h0v1 := metainfo.HashBytes(p0)
	h1v1 := metainfo.HashBytes(p1)
	v1Pieces := append(append([]byte(nil), h0v1[:]...), h1v1[:]...)

	info := metainfo.Info{
		Name:        "hybrid.mp4",
		PieceLength: pieceLen,
		Length:      2 * pieceLen,
		Pieces:      v1Pieces,
		MetaVersion: 2,
		FileTree: metainfo.FileTree{
			Dir: map[string]metainfo.FileTree{
				"hybrid.mp4": {
					File: metainfo.FileTreeFile{
						Length:     2 * pieceLen,
						PiecesRoot: string(v2Root[:]),
					},
				},
			},
		},
	}
	var err error
	infoBytes, err = bencode.Marshal(&info)
	if err != nil {
		t.Fatal(err)
	}
	pieceLayers = map[string]string{
		string(v2Root[:]): string(pair[:]),
	}
	v1Hash = metainfo.HashBytes(infoBytes)
	v2Full := sha256.Sum256(infoBytes)
	copy(v2ShortHash[:], v2Full[:20])
	if v1Hash == v2ShortHash {
		t.Fatal("v1 and truncated v2 hashes unexpectedly equal")
	}
	return infoBytes, pieceLayers, v1Hash, v2ShortHash
}

func TestEngineMultiFilePrefetchCapAndActiveReaderExpiry(t *testing.T) {
	e, _ := newOfflineEngine(t)
	// Two 64 MiB episodes, 16 MiB pieces -> 8 pieces total: ep1=[0..3], ep2=[4..7].
	infoBytes, ih := makeMultiFileInfo(t, 16*mb, 64*mb, 64*mb)
	tor, _, err := e.cl.AddTorrentSpec(&torrent.TorrentSpec{
		AddTorrentOpts: torrent.AddTorrentOpts{InfoHash: ih, InfoBytes: infoBytes},
	})
	if err != nil {
		t.Fatal(err)
	}
	<-tor.GotInfo()

	e.mu.Lock()
	en := &entry{t: tor, initialHash: ih, hasCanon: true, canon: ih, readers: 1, lastUsed: time.Now()}
	e.entries[tor] = en
	e.byCanon[ih] = en
	e.registerAliasLocked(en, ih)
	e.mu.Unlock()

	files := tor.Files()
	// Probe ep1: raises pieces 0 and 3 (32 MiB = full torrent budget).
	e.PrefetchVideo(tor, files[0])
	if got := tor.Piece(0).State().Priority; got != torrent.PiecePriorityNext {
		t.Fatalf("ep1 head priority = %v, want Next", got)
	}
	if got := tor.Piece(3).State().Priority; got != torrent.PiecePriorityNext {
		t.Fatalf("ep1 tail priority = %v, want Next", got)
	}

	// Probe ep2: must cancel ep1's unfinished pieces so torrent prefetch stays <= 32 MiB.
	e.PrefetchVideo(tor, files[1])
	for _, pi := range []int{0, 3} {
		if got := tor.Piece(pi).State().Priority; got != torrent.PiecePriorityNone {
			t.Fatalf("ep1 piece %d priority = %v after ep2 probe, want None", pi, got)
		}
	}
	for _, pi := range []int{4, 7} {
		if got := tor.Piece(pi).State().Priority; got != torrent.PiecePriorityNext {
			t.Fatalf("ep2 piece %d priority = %v, want Next", pi, got)
		}
	}

	// Open a real Reader on ep2 and start a blocked Read on piece 4 so piece 4 gets
	// PiecePriorityNow from the reader (in addition to PiecePriorityNext from prefetch).
	readCtx, cancelRead := context.WithCancel(context.Background())
	reader := files[1].NewReader()
	reader.SetContext(readCtx)
	reader.SetReadahead(0)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		var buf [16]byte
		_, _ = reader.Read(buf[:])
	}()
	deadline := time.Now().Add(2 * time.Second)
	for tor.Piece(4).State().Priority != torrent.PiecePriorityNow {
		if time.Now().After(deadline) {
			t.Fatalf("reader never raised piece 4 to Now (got %v)", tor.Piece(4).State().Priority)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Sweep past prefetchTTL while the real reader is active: piece 7 (prefetch only) must drop
	// to None, while piece 4 must KEEP PiecePriorityNow from the active reader.
	e.sweep(time.Now().Add(prefetchTTL + time.Second))
	if got := tor.Piece(7).State().Priority; got != torrent.PiecePriorityNone {
		t.Fatalf("ep2 tail piece 7 priority = %v after TTL sweep, want None", got)
	}
	if got := tor.Piece(4).State().Priority; got != torrent.PiecePriorityNow {
		t.Fatalf("active reader piece 4 priority = %v after TTL sweep, want Now", got)
	}

	// Closing the reader must drop piece 4 all the way to None (not Next), proving sweep cleared
	// the underlying explicit prefetch priority while preserving the reader's priority.
	cancelRead()
	<-readDone
	reader.Close()
	if got := tor.Piece(4).State().Priority; got != torrent.PiecePriorityNone {
		t.Fatalf("piece 4 priority = %v after reader closed, want None", got)
	}
	if len(e.Status()) != 1 {
		t.Fatalf("active torrent was unexpectedly evicted")
	}
}

func TestEngineColdHybridDuplicateMergesBeforeStorage(t *testing.T) {
	e, st := newOfflineEngine(t)
	infoBytes, pieceLayers, v1Hash, v2ShortHash := makeHybridInfo(t)
	trV1 := "udp://tracker-v1.example:1337/announce"
	trV2 := "udp://tracker-v2.example:1337/announce"

	// Concurrently acquire the same hybrid torrent cold under both its v1 hash and its truncated
	// v2 hash BEFORE metadata arrives, so anacrolix creates two separate *torrent.Torrent objects.
	type acqRes struct {
		tor *torrent.Torrent
		rel func()
		err error
	}
	ch1 := make(chan acqRes, 1)
	ch2 := make(chan acqRes, 1)
	go func() {
		tor, rel, err := e.Acquire(context.Background(), v1Hash, []string{trV1}, 5*time.Second)
		ch1 <- acqRes{tor, rel, err}
	}()
	go func() {
		tor, rel, err := e.Acquire(context.Background(), v2ShortHash, []string{trV2}, 5*time.Second)
		ch2 <- acqRes{tor, rel, err}
	}()

	// Wait until both cold entries exist before metadata arrives.
	deadline := time.Now().Add(2 * time.Second)
	for {
		e.mu.Lock()
		n := len(e.entries)
		e.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for 2 cold entries, got %d", n)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Status before metadata must not race and must report both cold entries under their requested hashes.
	if status := e.Status(); len(status) != 2 {
		t.Fatalf("expected 2 cold status entries before metadata, got %d", len(status))
	}

	// Deliver the hybrid info bytes to the truncated-v2 torrent. Both callers should merge onto
	// one fresh canonical torrent without even waiting for the v1 torrent to receive metadata.
	// Hold e.mu across MergeSpec so Acquire cannot run resolveCanonicalLocked in the gap between
	// SetInfoBytes closing GotInfo() and MergeSpec installing PieceLayers.
	e.mu.Lock()
	torV2 := e.byHash[v2ShortHash].t
	torV1 := e.byHash[v1Hash].t
	if torV1 == torV2 {
		e.mu.Unlock()
		t.Fatal("expected two distinct cold *torrent.Torrent instances before metadata")
	}
	err := torV2.MergeSpec(&torrent.TorrentSpec{
		AddTorrentOpts: torrent.AddTorrentOpts{InfoBytes: infoBytes},
		PieceLayers:    pieceLayers,
	})
	e.mu.Unlock()
	if err != nil {
		t.Fatalf("MergeSpec on v2 torrent: %v", err)
	}
	r2 := <-ch2
	if r2.err != nil {
		t.Fatalf("Acquire(v2ShortHash): %v", r2.err)
	}
	r1 := <-ch1
	if r1.err != nil {
		t.Fatalf("Acquire(v1Hash): %v", r1.err)
	}

	// Both callers must receive the single winning *torrent.Torrent, with 1 live entry and 2 readers.
	if r1.tor != r2.tor {
		t.Fatalf("cold hybrid acquisitions did not merge onto one *torrent.Torrent")
	}
	// v2 piece layers must survive the replacement.
	gotLayers := r1.tor.Metainfo().PieceLayers
	if len(gotLayers) != len(pieceLayers) {
		t.Fatalf("merged torrent PieceLayers len = %d, want %d", len(gotLayers), len(pieceLayers))
	}
	for k, want := range pieceLayers {
		if gotLayers[k] != want {
			t.Fatalf("merged torrent missing expected v2 piece layer")
		}
	}
	// anacrolix's internal client registry must still resolve BOTH hashes to the winner after the
	// cold duplicates were dropped.
	if got, ok := e.cl.Torrent(v1Hash); !ok || got != r1.tor {
		t.Fatalf("cl.Torrent(v1Hash) = (%v, %v), want winner %v", got, ok, r1.tor)
	}
	if got, ok := e.cl.Torrent(v2ShortHash); !ok || got != r1.tor {
		t.Fatalf("cl.Torrent(v2ShortHash) = (%v, %v), want winner %v", got, ok, r1.tor)
	}
	// Trackers supplied on BOTH requests must be preserved on the merged torrent.
	var gotTrackers []string
	for _, tier := range r1.tor.Metainfo().AnnounceList {
		gotTrackers = append(gotTrackers, tier...)
	}
	if !slices.Contains(gotTrackers, trV1) || !slices.Contains(gotTrackers, trV2) {
		t.Fatalf("merged torrent missing request trackers: got %v, want both %q and %q", gotTrackers, trV1, trV2)
	}
	// Storage must have been opened exactly once (for the canonical v1 hash).
	if st.opens != 1 {
		t.Fatalf("storage OpenTorrent called %d times, want 1 (dirs=%v)", st.opens, st.openedDirs)
	}
	marker := filepath.Join(e.dir, v1Hash.HexString(), "opened.marker")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected opened storage marker at %s: %v", marker, err)
	}

	status := e.Status()
	if len(status) != 1 || status[0].InfoHash != v1Hash.HexString() || status[0].ActiveStreams != 2 {
		t.Fatalf("expected 1 merged entry (%s) with 2 active streams, got %+v", v1Hash.HexString(), status)
	}

	// PrefetchVideo must track against the merged entry.
	e.PrefetchVideo(r1.tor, r1.tor.Files()[0])

	// Releasing one caller must not evict the torrent or delete its storage dir.
	r1.rel()
	e.sweep(time.Now().Add(2 * time.Hour))
	if len(e.Status()) != 1 || e.Status()[0].ActiveStreams != 1 {
		t.Fatalf("merged torrent evicted while second caller still active: %+v", e.Status())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("storage directory deleted while second caller still active: %v", err)
	}

	// Once the second caller releases and idle expires, sweep evicts cleanly and removes both
	// aliases and the canonical storage directory.
	r2.rel()
	e.sweep(time.Now().Add(2 * time.Hour))
	if len(e.Status()) != 0 {
		t.Fatalf("expected merged torrent evicted, got %+v", e.Status())
	}
	if _, err := os.Stat(filepath.Join(e.dir, v1Hash.HexString())); !os.IsNotExist(err) {
		t.Fatalf("expected storage dir removed after eviction, stat err=%v", err)
	}
	e.mu.Lock()
	remHash, remCanon := len(e.byHash), len(e.byCanon)
	e.mu.Unlock()
	if remHash != 0 || remCanon != 0 {
		t.Fatalf("expected all maps empty after eviction, byHash=%d byCanon=%d", remHash, remCanon)
	}
}

func TestEngineEvictedColdDuplicateRestoresClientRouting(t *testing.T) {
	e, st := newOfflineEngine(t)
	infoBytes, pieceLayers, v1Hash, v2ShortHash := makeHybridInfo(t)

	// Add cold v1 entry that becomes idle without metadata, and cold v2 entry that stays active.
	torV1, _, err := e.cl.AddTorrentSpec(&torrent.TorrentSpec{
		AddTorrentOpts: torrent.AddTorrentOpts{InfoHash: v1Hash, DeferStorageOpen: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	torV2, _, err := e.cl.AddTorrentSpec(&torrent.TorrentSpec{
		AddTorrentOpts: torrent.AddTorrentOpts{InfoHash: v2ShortHash, DeferStorageOpen: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	enV1 := &entry{
		t:            torV1,
		initialHash:  v1Hash,
		readers:      0,
		lastUsed:     time.Now().Add(-10 * time.Minute),
		merged:       make(chan struct{}),
		deferStorage: true,
	}
	enV2 := &entry{
		t:            torV2,
		initialHash:  v2ShortHash,
		readers:      1,
		lastUsed:     time.Now(),
		merged:       make(chan struct{}),
		deferStorage: true,
	}
	e.mu.Lock()
	e.entries[torV1] = enV1
	e.registerAliasLocked(enV1, v1Hash)
	e.entries[torV2] = enV2
	e.registerAliasLocked(enV2, v2ShortHash)
	e.mu.Unlock()

	// torV2 learns the hybrid metadata (anacrolix routes v1Hash -> torV2), then sweep evicts the
	// idle enV1 BEFORE resolveCanonicalLocked runs; torV1.Drop() erases v1Hash from anacrolix's
	// torrentsByShortHash.
	if err := torV2.MergeSpec(&torrent.TorrentSpec{
		AddTorrentOpts: torrent.AddTorrentOpts{InfoBytes: infoBytes},
		PieceLayers:    pieceLayers,
	}); err != nil {
		t.Fatalf("MergeSpec on v2 torrent: %v", err)
	}
	e.sweep(time.Now())
	if _, ok := e.cl.Torrent(v1Hash); ok {
		t.Fatalf("expected torV1.Drop() to erase v1Hash client route before resolution")
	}

	// resolveCanonicalLocked must detect the missing client route, recreate one canonical torrent
	// retaining v2 PieceLayers, and restore client routing for BOTH hashes before storage opens.
	e.mu.Lock()
	winner, err := e.resolveCanonicalLocked(enV2)
	e.mu.Unlock()
	if err != nil {
		t.Fatalf("resolveCanonicalLocked: %v", err)
	}
	if err := winner.ensureStorage(e); err != nil {
		t.Fatalf("ensureStorage: %v", err)
	}
	if st.opens != 1 {
		t.Fatalf("storage opens = %d, want 1", st.opens)
	}
	if got, ok := e.cl.Torrent(v1Hash); !ok || got != winner.t {
		t.Fatalf("cl.Torrent(v1Hash) = (%v, %v), want winner %v", got, ok, winner.t)
	}
	if got, ok := e.cl.Torrent(v2ShortHash); !ok || got != winner.t {
		t.Fatalf("cl.Torrent(v2ShortHash) = (%v, %v), want winner %v", got, ok, winner.t)
	}
	gotLayers := winner.t.Metainfo().PieceLayers
	for k, want := range pieceLayers {
		if gotLayers[k] != want {
			t.Fatalf("replaced torrent missing expected v2 piece layer")
		}
	}
}

// acquireOffline adds a torrent whose metadata is already known and acquires it.
func acquireOffline(t *testing.T, e *Engine, sizes ...int64) (metainfo.Hash, func()) {
	t.Helper()
	infoBytes, ih := makeMultiFileInfo(t, mb, sizes...)
	if _, _, err := e.cl.AddTorrentSpec(&torrent.TorrentSpec{
		AddTorrentOpts: torrent.AddTorrentOpts{InfoHash: ih, InfoBytes: infoBytes},
	}); err != nil {
		t.Fatal(err)
	}
	_, release, err := e.Acquire(context.Background(), ih, nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return ih, release
}

func TestEngineClearCacheAndEvict(t *testing.T) {
	e, _ := newOfflineEngine(t)
	streaming, release := acquireOffline(t, e, 3*mb)
	defer release()
	_, releaseIdle := acquireOffline(t, e, 5*mb)
	releaseIdle()

	if n := e.ClearCache(); n != 1 {
		t.Fatalf("ClearCache() = %d, want 1 (only the idle torrent)", n)
	}
	status := e.Status()
	if len(status) != 1 || status[0].InfoHash != streaming.HexString() || status[0].State != StateStreaming {
		t.Fatalf("after ClearCache: %+v", status)
	}

	if !e.Evict(streaming.HexString()) {
		t.Fatal("Evict of a streaming torrent should succeed")
	}
	if len(e.Status()) != 0 {
		t.Fatal("torrent still listed after Evict")
	}
	if e.Evict(streaming.HexString()) || e.Evict("not-a-hash") {
		t.Fatal("Evict of an unknown torrent should report false")
	}
}

func TestEngineSetPolicyAppliesUploadLimit(t *testing.T) {
	e, _ := openEngine(t, restartOptions(t.TempDir(), new(atomic.Int64)))
	if l := e.upload; l.Limit() != unlimitedUpload || l.Burst() < 16<<10 {
		t.Errorf("by default: limit %v, burst %d; want unlimited with room for a chunk", l.Limit(), l.Burst())
	}
	e.SetPolicy(Policy{UploadLimit: 1e6})
	if got := e.upload.Limit(); got != 1e6 {
		t.Errorf("limit = %v, want 1e6", got)
	}
	e.SetPolicy(Policy{})
	if got := e.upload.Limit(); got != unlimitedUpload {
		t.Errorf("limit = %v after turning it off", got)
	}
}

func TestEngineSetPolicyAppliesToSweep(t *testing.T) {
	e, _ := newOfflineEngine(t)
	_, release := acquireOffline(t, e, 3*mb)
	release()

	e.sweep(time.Now())
	if s := e.Status(); len(s) != 1 || s[0].State != StateIdle {
		t.Fatalf("idle torrent within the idle timeout: %+v", s)
	}

	e.SetPolicy(Policy{CacheSize: 10 * gb, IdleTimeout: time.Second})
	if got := e.Totals().CacheLimit; got != 10*gb {
		t.Errorf("Totals().CacheLimit = %d, want the new cache size", got)
	}
	e.sweep(time.Now().Add(2 * time.Second))
	if s := e.Status(); len(s) != 0 {
		t.Fatalf("torrent idle past the new timeout was kept: %+v", s)
	}
}
