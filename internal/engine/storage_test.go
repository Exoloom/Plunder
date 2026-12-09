package engine

import (
	"bytes"
	"context"
	"io"
	"testing"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

func TestPlainReadStorage(t *testing.T) {
	// A piece spans several hash reads.
	const pieceLen = 2*hashReadSize + hashReadSize/2
	info := &metainfo.Info{Name: "f", Length: pieceLen + 1000, PieceLength: pieceLen, Pieces: make([]byte, 40)}
	file := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   t.TempDir(),
		PieceCompletion: storage.NewMapPieceCompletion(),
	})
	defer file.Close()

	// Get pieces the way the library does, so a wrapper it bypasses fails the test.
	open := func(c storage.ClientImpl) *storage.Torrent {
		st, err := storage.NewClient(c).OpenTorrent(context.Background(), info, metainfo.Hash{1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		return st
	}
	piece := func(st *storage.Torrent, i int) storage.Piece {
		return st.PieceWithHash(info.Piece(i), g.None[[]byte]())
	}

	inner := piece(open(file), 0).PieceImpl
	if _, ok := inner.(io.WriterTo); !ok {
		t.Skip("file storage pieces no longer implement io.WriterTo; plainReadStorage may be obsolete")
	}
	// The wrapper hides every optional interface. These are the others the library looks for.
	if _, ok := inner.(storage.PieceReaderer); ok {
		t.Error("file storage pieces now implement PieceReaderer, which plainReadPiece hides")
	}
	if _, ok := inner.(storage.SelfHashing); ok {
		t.Error("file storage pieces now implement SelfHashing, which plainReadPiece hides")
	}

	st := open(plainReadStorage{file})
	p0, p1 := piece(st, 0), piece(st, 1)
	if _, ok := p0.PieceImpl.(plainReadPiece); !ok {
		t.Fatalf("library got a %T, bypassing plainReadPiece", p0.PieceImpl)
	}

	copyPiece := func(p storage.Piece) []byte {
		t.Helper()
		var buf bytes.Buffer
		n, err := p.WriteTo(&buf)
		if err != nil || n != int64(buf.Len()) {
			t.Fatalf("WriteTo = %d, %v after copying %d bytes", n, err, buf.Len())
		}
		return buf.Bytes()
	}

	// A missing file is a short read, not an error.
	if got := copyPiece(p1); len(got) != 0 {
		t.Fatalf("copied %d bytes of a missing file", len(got))
	}

	full := make([]byte, pieceLen)
	for i := range full {
		full[i] = byte(i % 251)
	}
	if _, err := p0.WriteAt(full, 0); err != nil {
		t.Fatal(err)
	}
	if got := copyPiece(p0); !bytes.Equal(got, full) {
		t.Fatalf("copied %d bytes that don't match the %d written", len(got), len(full))
	}
}
