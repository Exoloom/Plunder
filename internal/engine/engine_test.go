package engine

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

func TestEvictReason(t *testing.T) {
	seed := Options{Upload: true, IdleTimeout: 30 * time.Minute, SeedRatio: 1, SeedTime: 24 * time.Hour}
	noRatio := seed
	noRatio.SeedRatio = 0
	noUpload := seed
	noUpload.Upload = false

	const gb = 1 << 30
	cases := []struct {
		name       string
		opts       Options
		idle       time.Duration
		hasInfo    bool
		up, down   int64
		wantReason string
	}{
		{"no metadata, recent", seed, time.Minute, false, 0, 0, ""},
		{"no metadata, stale", seed, 3 * time.Minute, false, 0, 0, "no metadata"},
		{"within idle timeout, ratio met", seed, 10 * time.Minute, true, 2 * gb, gb, ""},
		{"seeding below ratio", seed, time.Hour, true, gb / 2, gb, ""},
		{"ratio reached", seed, time.Hour, true, gb, gb, "seed ratio reached"},
		{"seed time reached", seed, 25 * time.Hour, true, gb / 2, gb, "seed time reached"},
		{"nothing downloaded", seed, time.Hour, true, 0, 0, "seed ratio reached"},
		{"seeding off", noRatio, time.Hour, true, 0, gb, "idle"},
		{"upload off", noUpload, time.Hour, true, 0, gb, "idle"},
	}
	for _, c := range cases {
		if got := c.opts.evictReason(c.idle, c.hasInfo, c.up, c.down); got != c.wantReason {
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

	// Mark piece 10 complete and advance past prefetchTTL: piece 10 is dropped without cancel,
	// while incomplete piece 19 is cancelled.
	ops.complete[10] = true
	ops.cancelled = nil
	pt.prune(t0.Add(time.Second+prefetchTTL), ops)
	if !slices.Equal(ops.cancelled, []int{19}) {
		t.Fatalf("prune should cancel only incomplete expired piece [19], got %v", ops.cancelled)
	}
	if len(pt.pieces) != 0 {
		t.Fatalf("expected empty tracker after prune, got %v", pt.pieces)
	}
}

func newOfflineEngine(t *testing.T) *Engine {
	t.Helper()
	dir := t.TempDir()
	st := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: dir,
		TorrentDirMaker: func(base string, _ *metainfo.Info, ih metainfo.Hash) string {
			return base + "/" + ih.HexString()
		},
		PieceCompletion: storage.NewMapPieceCompletion(),
	})
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = dir
	cfg.DefaultStorage = st
	cfg.NoDHT = true
	cfg.DisableTrackers = true
	cfg.DisableTCP = true
	cfg.DisableUTP = true
	cfg.NoDefaultPortForwarding = true
	cfg.Slogger = slog.New(slog.NewTextHandler(io.Discard, nil))

	cl, err := torrent.NewClient(cfg)
	if err != nil {
		st.Close()
		t.Fatal(err)
	}
	e := &Engine{
		opts: Options{
			DataDir:     dir,
			CacheSize:   100 * gb,
			IdleTimeout: time.Minute,
			Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
		dir:     dir,
		log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		cl:      cl,
		storage: st,
		entries: map[*torrent.Torrent]*entry{},
		byHash:  map[metainfo.Hash]*entry{},
	}
	t.Cleanup(e.Close)
	return e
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

func TestEngineMultiFilePrefetchCapAndActiveReaderExpiry(t *testing.T) {
	e := newOfflineEngine(t)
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
	en := &entry{t: tor, readers: 1, lastUsed: time.Now()}
	e.entries[tor] = en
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

	// Sweep past prefetchTTL while readers == 1 (overlapping stream): ep2's stale prefetch
	// pieces must expire independently of active streams without evicting the torrent.
	e.sweep(time.Now().Add(prefetchTTL + time.Second))
	for _, pi := range []int{4, 7} {
		if got := tor.Piece(pi).State().Priority; got != torrent.PiecePriorityNone {
			t.Fatalf("ep2 piece %d priority = %v after TTL sweep, want None", pi, got)
		}
	}
	if len(e.Status()) != 1 {
		t.Fatalf("active torrent was unexpectedly evicted")
	}
}

func TestEngineHashAliasesShareEntryAndEvictSafely(t *testing.T) {
	e := newOfflineEngine(t)
	infoBytes, canonHash := makeMultiFileInfo(t, 256<<10, 4*mb)
	aliasHash := metainfo.NewHashFromHex("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	tor, _, err := e.cl.AddTorrentSpec(&torrent.TorrentSpec{
		AddTorrentOpts: torrent.AddTorrentOpts{InfoHash: canonHash, InfoBytes: infoBytes},
	})
	if err != nil {
		t.Fatal(err)
	}
	<-tor.GotInfo()

	// Seed engine with an entry registered under aliasHash (simulating a hybrid torrent initially
	// acquired by its truncated v2 hash whose canonical InfoHash() switched to canonHash).
	e.mu.Lock()
	en := &entry{t: tor, lastUsed: time.Now()}
	e.entries[tor] = en
	e.registerAliasLocked(en, aliasHash)
	e.mu.Unlock()

	// Acquire via aliasHash and via canonHash: both must resolve to the same entry.
	t1, rel1, err := e.Acquire(context.Background(), aliasHash, nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t2, rel2, err := e.Acquire(context.Background(), canonHash, nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if t1 != t2 {
		t.Fatalf("expected same *torrent.Torrent for alias and canonical hash")
	}
	if len(e.Status()) != 1 || e.Status()[0].ActiveStreams != 2 {
		t.Fatalf("expected 1 status entry with 2 active streams, got %+v", e.Status())
	}

	// PrefetchVideo must find the shared entry even though it was originally added under aliasHash.
	e.PrefetchVideo(t1, t1.Files()[0])
	e.mu.Lock()
	tracked := len(en.prefetch.pieces)
	e.mu.Unlock()
	if tracked == 0 {
		t.Fatalf("expected PrefetchVideo to track pieces on aliased entry")
	}

	// Releasing only one alias must NOT allow sweep to evict the torrent while the other is active.
	rel1()
	e.sweep(time.Now().Add(2 * time.Hour))
	if len(e.Status()) != 1 || e.Status()[0].ActiveStreams != 1 {
		t.Fatalf("torrent evicted while second alias still active: %+v", e.Status())
	}

	// Once both release and IdleTimeout passes, sweep evicts the torrent and cleans both aliases.
	rel2()
	e.sweep(time.Now().Add(2 * time.Hour))
	if len(e.Status()) != 0 {
		t.Fatalf("expected torrent evicted, got %+v", e.Status())
	}
	e.mu.Lock()
	remainingHashes := len(e.byHash)
	e.mu.Unlock()
	if remainingHashes != 0 {
		t.Fatalf("expected all hash aliases removed, %d remaining", remainingHashes)
	}
}
