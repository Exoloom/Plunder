package engine

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// hashCounter counts how often the client hashes a piece of stored data.
type hashCounter struct {
	storage.ClientImpl
	hashes *atomic.Int64
}

func (h hashCounter) OpenTorrent(ctx context.Context, info *metainfo.Info, ih metainfo.Hash) (storage.TorrentImpl, error) {
	t, err := h.ClientImpl.OpenTorrent(ctx, info, ih)
	if err != nil {
		return t, err
	}
	if piece := t.Piece; piece != nil {
		t.Piece = func(p metainfo.Piece) storage.PieceImpl { return countedPiece{piece(p), h.hashes} }
	}
	if piece := t.PieceWithHash; piece != nil {
		t.PieceWithHash = func(p metainfo.Piece, hash g.Option[[]byte]) storage.PieceImpl {
			return countedPiece{piece(p, hash), h.hashes}
		}
	}
	return t, nil
}

type countedPiece struct {
	storage.PieceImpl
	hashes *atomic.Int64
}

// The client hashes a piece by copying it out with WriteTo.
func (p countedPiece) WriteTo(w io.Writer) (int64, error) {
	p.hashes.Add(1)
	return p.PieceImpl.(io.WriterTo).WriteTo(w)
}

// restartOptions are engine options for a cache in dir that tests restart; hashes counts the
// piece hashes of every engine opened with them.
func restartOptions(dir string, hashes *atomic.Int64) Options {
	return Options{
		DataDir: dir,
		Upload:  true,
		Policy:  Policy{CacheSize: gb, IdleTimeout: time.Minute, SeedRatio: 1.5, SeedTime: 24 * time.Hour},
		Logger:  discardLogger(),
		configure: func(cfg *torrent.ClientConfig) {
			offline(cfg)
			cfg.DefaultStorage = hashCounter{cfg.DefaultStorage, hashes}
		},
	}
}

// openEngine starts an engine and returns it with the function that shuts it down cleanly, which
// also runs when the test ends.
func openEngine(t *testing.T, opts Options) (*Engine, func()) {
	t.Helper()
	e, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	closeEngine := sync.OnceFunc(e.Close)
	t.Cleanup(closeEngine)
	return e, closeEngine
}

// contentTorrent makes a single-file torrent over generated data, with real piece hashes.
func contentTorrent(t *testing.T, name string, pieceLen, size int) (infoBytes []byte, ih metainfo.Hash, data []byte) {
	t.Helper()
	data = make([]byte, size)
	for i := range data {
		data[i] = byte(i*7 + i>>9)
	}
	var pieces []byte
	for off := 0; off < size; off += pieceLen {
		h := metainfo.HashBytes(data[off:min(off+pieceLen, size)])
		pieces = append(pieces, h[:]...)
	}
	infoBytes, err := bencode.Marshal(metainfo.Info{Name: name, Length: int64(size), PieceLength: int64(pieceLen), Pieces: pieces})
	if err != nil {
		t.Fatal(err)
	}
	return infoBytes, metainfo.HashBytes(infoBytes), data
}

// fetch acquires a torrent the way playback does, cold and by infohash, and hands the client its
// metadata as a peer would.
func fetch(t *testing.T, e *Engine, ih metainfo.Hash, infoBytes []byte, pieceLayers map[string]string) (*torrent.Torrent, func()) {
	t.Helper()
	type result struct {
		tor     *torrent.Torrent
		release func()
		err     error
	}
	done := make(chan result, 1)
	go func() {
		tor, release, err := e.Acquire(context.Background(), ih, nil, 5*time.Second)
		done <- result{tor, release, err}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		// Under the lock, so Acquire can't go on between the info and the piece layers arriving.
		e.mu.Lock()
		en := e.byHash[ih]
		var err error
		if en != nil {
			err = en.t.MergeSpec(&torrent.TorrentSpec{
				AddTorrentOpts: torrent.AddTorrentOpts{InfoBytes: infoBytes},
				PieceLayers:    pieceLayers,
			})
		}
		e.mu.Unlock()
		if err != nil {
			t.Fatalf("delivering metadata: %v", err)
		}
		if en != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the torrent was never added")
		}
		time.Sleep(5 * time.Millisecond)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("Acquire: %v", r.err)
	}
	return r.tor, r.release
}

// store writes the given pieces of data into the torrent and has the client verify them, as if
// they had been downloaded.
func store(t *testing.T, tor *torrent.Torrent, data []byte, pieces ...int) {
	t.Helper()
	pieceLen := int(tor.Info().PieceLength)
	for _, i := range pieces {
		p := tor.Piece(i)
		begin := i * pieceLen
		if _, err := p.Storage().WriteAt(data[begin:min(begin+pieceLen, len(data))], 0); err != nil {
			t.Fatalf("writing piece %d: %v", i, err)
		}
		if err := p.VerifyDataContext(context.Background()); err != nil {
			t.Fatalf("verifying piece %d: %v", i, err)
		}
		if !p.State().Complete {
			t.Fatalf("piece %d did not verify", i)
		}
	}
}

// readAt reads n bytes of the torrent's first file at off, failing instead of waiting for data
// that isn't cached.
func readAt(t *testing.T, tor *torrent.Torrent, off int64, n int) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := tor.Files()[0].NewReader()
	defer r.Close()
	r.SetContext(ctx)
	if _, err := r.Seek(off, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatalf("reading %d bytes at %d: %v", n, off, err)
	}
	return buf
}

func TestCacheSurvivesRestart(t *testing.T) {
	const pieceLen = 256 << 10
	const tail = 1000 // the sixth piece is short
	dir := t.TempDir()
	var hashes atomic.Int64
	opts := restartOptions(dir, &hashes)
	statePath := filepath.Join(dir, "torrents", stateFile)
	infoBytes, ih, data := contentTorrent(t, "movie.mkv", pieceLen, 5*pieceLen+tail)
	cached := []int{0, 1, 5}

	e1, close1 := openEngine(t, opts)
	tor, release := fetch(t, e1, ih, infoBytes, nil)
	store(t, tor, data, cached...)
	if hashes.Load() == 0 {
		t.Fatal("verifying pieces wasn't counted as hashing; the counter is not wired up")
	}
	release()
	e1.mu.Lock()
	en := e1.entries[tor]
	// As if it had been seeding for ten minutes, with some of it uploaded.
	en.lastUsed = time.Now().Add(-10 * time.Minute)
	en.upBase, en.downBase = 400, 1000
	e1.mu.Unlock()
	close1()
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("no cache state after a clean shutdown: %v", err)
	}

	hashes.Store(0)
	e2, close2 := openEngine(t, opts)
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("the cache state must be gone once it is restored, stat err = %v", err)
	}
	status := e2.Status()
	if len(status) != 1 {
		t.Fatalf("restored %d torrents, want 1: %+v", len(status), status)
	}
	got := status[0]
	if got.InfoHash != ih.HexString() || got.Name != "movie.mkv" || got.State != StateSeeding {
		t.Errorf("restored torrent = %+v", got)
	}
	if want := int64(2*pieceLen + tail); got.BytesCompleted != want {
		t.Errorf("BytesCompleted = %d, want %d", got.BytesCompleted, want)
	}
	if got.BytesRead != 1000 || got.BytesWritten != 400 {
		t.Errorf("transfer totals = %d down, %d up, want 1000 and 400", got.BytesRead, got.BytesWritten)
	}
	if got.IdleSeconds < 600 || got.IdleSeconds > 660 {
		t.Errorf("IdleSeconds = %d, want the ten minutes it had been idle", got.IdleSeconds)
	}
	// Below the seed ratio only with the saved totals: without them 0 >= 1.5 * 0 evicts it.
	e2.sweep(time.Now())
	if len(e2.Status()) != 1 {
		t.Fatal("a restored torrent below its seed ratio was evicted")
	}

	// Metadata comes from the cache: offline, nothing else could answer within the timeout.
	tor2, release2, err := e2.Acquire(context.Background(), ih, nil, time.Second)
	if err != nil {
		t.Fatalf("Acquire after restart: %v", err)
	}
	for i := range tor2.NumPieces() {
		ps := tor2.Piece(i).State()
		wantComplete := i == 0 || i == 1 || i == 5
		if !ps.Ok || ps.Complete != wantComplete {
			t.Errorf("piece %d: known=%v complete=%v, want known and complete=%v", i, ps.Ok, ps.Complete, wantComplete)
		}
	}
	if got := readAt(t, tor2, 0, 2*pieceLen); !bytes.Equal(got, data[:2*pieceLen]) {
		t.Error("the start of the file read back differently after the restart")
	}
	if got := readAt(t, tor2, 5*pieceLen, tail); !bytes.Equal(got, data[5*pieceLen:]) {
		t.Error("the end of the file read back differently after the restart")
	}
	if n := hashes.Load(); n != 0 {
		t.Errorf("%d pieces were hashed to restore and read the cache, want none", n)
	}
	release2()

	// A torrent evicted in this run must not come back in the next.
	if !e2.Evict(ih.HexString()) {
		t.Fatal("Evict of the restored torrent failed")
	}
	if _, err := os.Stat(filepath.Join(dir, "torrents", ih.HexString())); !os.IsNotExist(err) {
		t.Fatalf("evicted torrent's data still on disk, stat err = %v", err)
	}
	if _, n := e2.completion.bitmap(ih, 6); n != 0 {
		t.Errorf("%d pieces of the evicted torrent are still recorded as complete", n)
	}
	close2()
	e3, _ := openEngine(t, opts)
	if s := e3.Status(); len(s) != 0 {
		t.Fatalf("evicted torrent restored: %+v", s)
	}
}

func TestCacheRestoresHybridTorrentUnderBothHashes(t *testing.T) {
	infoBytes, pieceLayers, v1Hash, v2ShortHash := makeHybridInfo(t)
	const pieceLen = 16 << 10
	data := make([]byte, 2*pieceLen)
	data[pieceLen] = 1 // as makeHybridInfo hashed it
	dir := t.TempDir()
	var hashes atomic.Int64
	opts := restartOptions(dir, &hashes)

	e1, close1 := openEngine(t, opts)
	tor, release := fetch(t, e1, v2ShortHash, infoBytes, pieceLayers)
	store(t, tor, data, 0, 1)
	release()
	close1()

	e2, _ := openEngine(t, opts)
	status := e2.Status()
	if len(status) != 1 || status[0].InfoHash != v1Hash.HexString() || status[0].BytesCompleted != 2*pieceLen {
		t.Fatalf("restored hybrid torrent = %+v", status)
	}
	byV1, releaseV1, err := e2.Acquire(context.Background(), v1Hash, nil, time.Second)
	if err != nil {
		t.Fatalf("Acquire by v1 hash: %v", err)
	}
	defer releaseV1()
	byV2, releaseV2, err := e2.Acquire(context.Background(), v2ShortHash, nil, time.Second)
	if err != nil {
		t.Fatalf("Acquire by truncated v2 hash: %v", err)
	}
	defer releaseV2()
	if byV1 != byV2 {
		t.Fatal("the two hashes of a restored hybrid torrent lead to different torrents")
	}
	if got := readAt(t, byV1, 0, len(data)); !bytes.Equal(got, data) {
		t.Error("hybrid torrent data read back differently after the restart")
	}
	if got := byV1.Metainfo().PieceLayers; len(got) != len(pieceLayers) {
		t.Errorf("restored %d v2 piece layers, want %d", len(got), len(pieceLayers))
	}
}

func TestCacheClearedAfterUncleanShutdown(t *testing.T) {
	const pieceLen = 256 << 10
	dir := t.TempDir()
	var hashes atomic.Int64
	opts := restartOptions(dir, &hashes)
	infoBytes, ih, data := contentTorrent(t, "movie.mkv", pieceLen, 2*pieceLen)

	e1, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	// What is left of a process that was killed: the client is gone and no state was written.
	kill := sync.OnceFunc(func() {
		e1.cl.Close()
		e1.storage.Close()
	})
	t.Cleanup(kill)
	tor, release := fetch(t, e1, ih, infoBytes, nil)
	store(t, tor, data, 0, 1)
	release()
	kill()
	dataDir := filepath.Join(dir, "torrents", ih.HexString())
	if _, err := os.Stat(dataDir); err != nil {
		t.Fatalf("the killed run left no data to clear: %v", err)
	}

	e2, _ := openEngine(t, opts)
	if s := e2.Status(); len(s) != 0 {
		t.Fatalf("restored torrents without a saved state: %+v", s)
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("data nothing vouches for was kept, stat err = %v", err)
	}
}

func TestCacheClearedWhenStateIsUnreadable(t *testing.T) {
	for name, state := range map[string]string{
		"garbage":       "not json\n",
		"newer version": `{"version":99,"torrents":0}` + "\n",
		"cut short":     `{"version":1,"torrents":2}` + "\n",
		"bad torrent":   `{"version":1,"torrents":1}` + "\n" + `{"infoHash":"../../etc","metainfo":"","complete":""}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cache := filepath.Join(dir, "torrents")
			stray := filepath.Join(cache, "0123456789abcdef0123456789abcdef01234567")
			if err := os.MkdirAll(stray, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stray, "movie.mkv"), []byte("data"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cache, stateFile), []byte(state), 0o644); err != nil {
				t.Fatal(err)
			}
			var hashes atomic.Int64
			e, _ := openEngine(t, restartOptions(dir, &hashes))
			if s := e.Status(); len(s) != 0 {
				t.Fatalf("restored torrents from an unreadable state: %+v", s)
			}
			left, err := os.ReadDir(cache)
			if err != nil || len(left) != 0 {
				t.Fatalf("cache directory not cleared: %v, err = %v", left, err)
			}
		})
	}
}

func TestCompletion(t *testing.T) {
	c := newCompletion()
	if c.Persistent() {
		t.Error("Persistent() must be false, or the storage flushes every completed piece to disk")
	}
	var ih, other metainfo.Hash
	ih[0], other[0] = 1, 2
	get := func(h metainfo.Hash, i int) storage.Completion {
		t.Helper()
		got, err := c.Get(metainfo.PieceKey{InfoHash: h, Index: i})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	set := func(h metainfo.Hash, i int, v g.Option[bool]) {
		t.Helper()
		if err := c.Set(metainfo.PieceKey{InfoHash: h, Index: i}, v); err != nil {
			t.Fatal(err)
		}
	}

	if got := get(ih, 3); got.Ok {
		t.Errorf("a piece never set is %+v, want unknown", got)
	}
	set(ih, 9, g.Some(true))
	set(ih, 2, g.Some(false))
	set(ih, 0, g.Some(true))
	if got := get(ih, 9); !got.Ok || !got.Complete {
		t.Errorf("complete piece = %+v", got)
	}
	if got := get(ih, 2); !got.Ok || got.Complete {
		t.Errorf("incomplete piece = %+v", got)
	}
	if got := get(ih, 5); got.Ok {
		t.Errorf("a piece between set ones is %+v, want unknown", got)
	}
	if got := get(other, 9); got.Ok {
		t.Errorf("another torrent's piece is %+v, want unknown", got)
	}
	set(ih, 0, g.None[bool]())
	if got := get(ih, 0); got.Ok {
		t.Errorf("a piece set to unknown is %+v", got)
	}
	set(ih, 0, g.Some(true))

	bits, n := c.bitmap(ih, 10)
	if n != 2 || !bytes.Equal(bits, []byte{0b0000_0001, 0b0000_0010}) {
		t.Fatalf("bitmap = %08b with %d complete, want pieces 0 and 9", bits, n)
	}
	c.forget(ih)
	if got := get(ih, 9); got.Ok {
		t.Errorf("a forgotten torrent's piece is %+v, want unknown", got)
	}
	c.load(other, 10, bits)
	for i := range 10 {
		got := get(other, i)
		if want := i == 0 || i == 9; !got.Ok || got.Complete != want {
			t.Errorf("loaded piece %d = %+v, want known and complete=%v", i, got, want)
		}
	}
	if back, n := c.bitmap(other, 10); n != 2 || !bytes.Equal(back, bits) {
		t.Errorf("bitmap after load = %08b with %d complete, want %08b", back, n, bits)
	}
}
