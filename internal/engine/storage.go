package engine

import (
	"context"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// plainReadStorage wraps file storage so that pieces are hashed with plain reads.
//
// The library's file pieces implement io.WriterTo, which looks for sparse holes with
// lseek(SEEK_DATA) before every piece hash. On ZFS that call forces a transaction group sync
// whenever the file has unwritten changes (zfs_dmu_offset_next_sync), which a downloading torrent
// always has: every hash then waits around 100ms for the pool, and download speed is capped at a
// few pieces per second. Hiding WriterTo makes the library fall back to ReadAt, which never seeks.
// Skipping holes isn't needed here: the cache starts empty, so only fully written pieces are hashed.
type plainReadStorage struct {
	storage.ClientImplCloser
}

func (s plainReadStorage) OpenTorrent(ctx context.Context, info *metainfo.Info, ih metainfo.Hash) (storage.TorrentImpl, error) {
	t, err := s.ClientImplCloser.OpenTorrent(ctx, info, ih)
	if err != nil {
		return t, err
	}
	piece := t.Piece
	t.Piece = func(p metainfo.Piece) storage.PieceImpl {
		// The struct only promotes the methods of the PieceImpl interface.
		return struct{ storage.PieceImpl }{piece(p)}
	}
	return t, nil
}
