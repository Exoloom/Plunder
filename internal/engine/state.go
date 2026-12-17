package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
)

// The cache survives a restart through a state file in the cache directory. Close writes it,
// after the cached data is flushed to disk, and New reads and deletes it before any torrent is
// active. So the file only ever exists between a clean shutdown and the next start, and while it
// exists it describes the data exactly: pieces it lists are served without being hashed again.
// After anything else (a crash, a kill, a power cut) there is no file and New clears the cache,
// because data nothing vouches for could only be trusted by reading and hashing all of it.
const (
	stateFile    = "state.json"
	stateVersion = 1
)

// The state file is a stateHeader followed by that many savedTorrents, one JSON value per line.
type stateHeader struct {
	Version  int `json:"version"`
	Torrents int `json:"torrents"`
}

type savedTorrent struct {
	// Canonical infohash in hex: the name of the torrent's data directory.
	InfoHash string `json:"infoHash"`
	// The torrent as a bencoded .torrent file: info, trackers and v2 piece layers.
	Metainfo []byte `json:"metainfo"`
	// Complete pieces, as completion.bitmap makes them.
	Complete []byte `json:"complete"`
	// How long the torrent had been without a stream. Time spent shut down doesn't count as idle.
	IdleFor time.Duration `json:"idleFor"`
	// Totals for the seed ratio.
	Uploaded   int64 `json:"uploaded"`
	Downloaded int64 `json:"downloaded"`
}

// snapshot describes every torrent that has complete pieces, for writeState.
func (e *Engine) snapshot(now time.Time) []savedTorrent {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []savedTorrent
	for _, en := range e.entries {
		info := en.t.Info()
		if info == nil || !en.hasCanon || !en.openedStorage {
			continue
		}
		bits, complete := e.completion.bitmap(en.canon, info.NumPieces())
		if complete == 0 {
			continue
		}
		mi := en.t.Metainfo()
		var encoded bytes.Buffer
		if err := mi.Write(&encoded); err != nil {
			e.log.Warn("saving torrent metadata", "infohash", en.canon.HexString(), "err", err)
			continue
		}
		st := en.t.Stats()
		s := savedTorrent{
			InfoHash:   en.canon.HexString(),
			Metainfo:   encoded.Bytes(),
			Complete:   bits,
			Uploaded:   en.upBase + st.BytesWrittenData.Int64(),
			Downloaded: en.downBase + st.BytesReadUsefulData.Int64(),
		}
		if en.readers == 0 {
			s.IdleFor = max(now.Sub(en.lastUsed), 0)
		}
		out = append(out, s)
	}
	return out
}

// writeState flushes the data of the given torrents to disk and then writes the state file. The
// order matters: a state file that reached the disk before the data it describes would vouch for
// pieces a power cut could still lose.
func writeState(dir string, torrents []savedTorrent) error {
	for _, s := range torrents {
		if err := syncTree(filepath.Join(dir, s.InfoHash)); err != nil {
			return fmt.Errorf("flushing cached data: %w", err)
		}
	}
	tmp := filepath.Join(dir, stateFile+".tmp")
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	err = enc.Encode(stateHeader{Version: stateVersion, Torrents: len(torrents)})
	for i := 0; err == nil && i < len(torrents); i++ {
		err = enc.Encode(torrents[i])
	}
	if err == nil {
		err = w.Flush()
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, stateFile))
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	syncDir(dir)
	return nil
}

// takeState reads the state file and deletes it, so that it can't be read again once the cache
// has changed. found is false when there is no file: the last run didn't shut down cleanly.
func takeState(dir string) (torrents []savedTorrent, found bool, err error) {
	path := filepath.Join(dir, stateFile)
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	torrents, err = readState(f)
	f.Close()
	// A state file that can't be deleted would still be there after the cache has moved on.
	if rmErr := os.Remove(path); rmErr != nil {
		return nil, true, rmErr
	}
	syncDir(dir)
	if err != nil {
		return nil, true, err
	}
	return torrents, true, nil
}

func readState(r io.Reader) ([]savedTorrent, error) {
	dec := json.NewDecoder(bufio.NewReader(r))
	var h stateHeader
	if err := dec.Decode(&h); err != nil {
		return nil, fmt.Errorf("reading the header: %w", err)
	}
	if h.Version != stateVersion {
		return nil, fmt.Errorf("version %d, and this Plunder reads version %d", h.Version, stateVersion)
	}
	var torrents []savedTorrent
	for {
		var s savedTorrent
		err := dec.Decode(&s)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		torrents = append(torrents, s)
	}
	if len(torrents) != h.Torrents {
		return nil, fmt.Errorf("lists %d torrents and should list %d", len(torrents), h.Torrents)
	}
	return torrents, nil
}

// restore brings back the torrents a clean shutdown saved and deletes everything else in the
// cache directory. It runs before the engine is shared, so it needs no lock.
func (e *Engine) restore(now time.Time) {
	saved, clean, err := takeState(e.dir)
	if err != nil {
		e.log.Warn("reading the saved cache state; starting with an empty cache", "err", err)
		saved = nil
	}
	keep := map[string]bool{}
	var size int64
	for _, s := range saved {
		n, err := e.restoreTorrent(s, now)
		if err != nil {
			e.log.Warn("dropping a cached torrent that can't be restored", "infohash", s.InfoHash, "err", err)
			continue
		}
		keep[s.InfoHash] = true
		size += n
	}

	// What is left belongs to no torrent: the data of a run that didn't shut down cleanly, or of
	// a torrent that had nothing complete or couldn't be restored.
	leftovers, err := os.ReadDir(e.dir)
	if err != nil {
		e.log.Warn("listing the cache directory", "err", err)
	}
	removed := 0
	for _, d := range leftovers {
		if keep[d.Name()] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(e.dir, d.Name())); err != nil {
			e.log.Warn("removing leftover cache data", "name", d.Name(), "err", err)
			continue
		}
		removed++
	}
	switch {
	case len(keep) > 0:
		e.log.Info("cache restored", "torrents", len(keep), "bytes", size)
	case !clean && removed > 0:
		e.log.Info("cache cleared: the last run didn't shut down cleanly, so its data can't be trusted")
	}
}

// restoreTorrent adds a saved torrent back with its metadata and complete pieces, and returns how
// many bytes of it are cached.
func (e *Engine) restoreTorrent(s savedTorrent, now time.Time) (int64, error) {
	var ih metainfo.Hash
	if err := ih.FromHexString(s.InfoHash); err != nil || ih.HexString() != s.InfoHash {
		return 0, errors.New("invalid infohash")
	}
	if _, dup := e.byHash[ih]; dup {
		return 0, errors.New("listed twice")
	}
	if fi, err := os.Stat(filepath.Join(e.dir, s.InfoHash)); err != nil || !fi.IsDir() {
		return 0, errors.New("its data directory is missing")
	}
	mi, err := metainfo.Load(bytes.NewReader(s.Metainfo))
	if err != nil {
		return 0, fmt.Errorf("reading its metadata: %w", err)
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return 0, fmt.Errorf("reading its metadata: %w", err)
	}
	numPieces := info.NumPieces()
	if len(s.Complete) != (numPieces+7)/8 {
		return 0, errors.New("its piece map doesn't fit its metadata")
	}

	// The storage asks for the state of every piece as it opens, so that comes first.
	e.completion.load(ih, numPieces, s.Complete)
	t, added, err := e.cl.AddTorrentSpec(&torrent.TorrentSpec{
		AddTorrentOpts: torrent.AddTorrentOpts{
			InfoHash:         ih,
			InfoBytes:        mi.InfoBytes,
			DeferStorageOpen: true,
		},
		PieceLayers: mi.PieceLayers,
		Trackers:    mi.UpvertedAnnounceList(),
	})
	if err == nil && (!added || t.InfoHash() != ih) {
		err = errors.New("its metadata belongs to another torrent")
	}
	if err == nil {
		err = t.OpenStorage(context.Background(), nil)
	}
	if err != nil {
		if added {
			t.Drop()
		}
		e.completion.forget(ih)
		return 0, err
	}

	en := &entry{
		t:             t,
		initialHash:   ih,
		hasCanon:      true,
		canon:         ih,
		lastUsed:      now.Add(-max(s.IdleFor, 0)),
		merged:        make(chan struct{}),
		deferStorage:  true,
		openedStorage: true,
		upBase:        s.Uploaded,
		downBase:      s.Downloaded,
	}
	e.entries[t] = en
	e.byCanon[ih] = en
	for _, h := range shortInfoHashes(ih, t.Info(), mi.InfoBytes) {
		e.registerAliasLocked(en, h)
	}
	return t.BytesCompleted(), nil
}

// syncTree flushes every file under root to disk.
func syncTree(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			syncDir(path)
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		err = f.Sync()
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return err
	})
}

// syncDir flushes a directory's entries, so a rename or delete in it survives a power cut. Not
// every platform can do this; the error is ignored.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}
