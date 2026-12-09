package engine

import (
	"context"
	"errors"
	"io"
	"sync"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// plainReadStorage wraps file storage so that pieces are hashed with plain reads.
//
// The library's file pieces implement io.WriterTo, which looks for sparse holes with
// lseek(SEEK_DATA) before every piece hash. On ZFS that call forces a transaction group sync
// whenever the file has unwritten changes (zfs_dmu_offset_next_sync), which a downloading torrent
// always has: every hash then waits around 100ms for the pool, and download speed is capped at a
// few pieces per second. The wrapper's pieces replace WriteTo with one built on ReadAt, which never
// seeks. Skipping holes isn't needed here: the cache starts empty, so only fully written pieces are
// hashed.
type plainReadStorage struct {
	storage.ClientImplCloser
}

func (s plainReadStorage) OpenTorrent(ctx context.Context, info *metainfo.Info, ih metainfo.Hash) (storage.TorrentImpl, error) {
	t, err := s.ClientImplCloser.OpenTorrent(ctx, info, ih)
	if err != nil {
		return t, err
	}
	// The library uses PieceWithHash when it's set and Piece otherwise, so wrap both.
	if piece := t.Piece; piece != nil {
		t.Piece = func(p metainfo.Piece) storage.PieceImpl {
			return plainReadPiece{piece(p), p.Length()}
		}
	}
	if piece := t.PieceWithHash; piece != nil {
		t.PieceWithHash = func(p metainfo.Piece, hash g.Option[[]byte]) storage.PieceImpl {
			return plainReadPiece{piece(p, hash), p.Length()}
		}
	}
	return t, nil
}

// plainReadPiece only promotes the methods of the PieceImpl interface, so its WriteTo is the only
// one the library sees.
type plainReadPiece struct {
	storage.PieceImpl
	length int64
}

// Large reads keep hashing to a handful of file opens per piece instead of one per 32 KiB.
const hashReadSize = 1 << 20

var hashBufs = sync.Pool{New: func() any {
	b := make([]byte, hashReadSize)
	return &b
}}

// WriteTo copies the piece to w, as hashing does. Like the file storage's own WriteTo, a short or
// missing file ends the copy early without an error, so the hash fails rather than the read.
func (p plainReadPiece) WriteTo(w io.Writer) (n int64, err error) {
	bp := hashBufs.Get().(*[]byte)
	defer hashBufs.Put(bp)
	buf := *bp
	for n < p.length {
		m, rerr := p.ReadAt(buf[:min(int64(len(buf)), p.length-n)], n)
		wn, werr := w.Write(buf[:m])
		n += int64(wn)
		switch {
		case werr != nil:
			return n, werr
		case errors.Is(rerr, io.EOF):
			return n, nil
		case rerr != nil:
			return n, rerr
		case m == 0:
			return n, io.ErrNoProgress
		}
	}
	return n, nil
}
