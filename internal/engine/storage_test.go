package engine

import (
	"context"
	"io"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

func TestPlainReadStorageHidesWriterTo(t *testing.T) {
	info := &metainfo.Info{Name: "f", Length: 1 << 15, PieceLength: 1 << 14, Pieces: make([]byte, 40)}
	file := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   t.TempDir(),
		PieceCompletion: storage.NewMapPieceCompletion(),
	})
	defer file.Close()

	open := func(c storage.ClientImpl) storage.PieceImpl {
		ti, err := c.OpenTorrent(context.Background(), info, metainfo.Hash{1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ti.Close() })
		return ti.Piece(info.Piece(0))
	}
	if _, ok := open(file).(io.WriterTo); !ok {
		t.Skip("file storage pieces no longer implement io.WriterTo; plainReadStorage may be obsolete")
	}
	p := open(plainReadStorage{file})
	if _, ok := p.(io.WriterTo); ok {
		t.Fatal("wrapped piece still implements io.WriterTo")
	}

	// Data still round-trips through the wrapper.
	want := []byte("plunder")
	if _, err := p.WriteAt(want, 100); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(want))
	if _, err := p.ReadAt(got, 100); err != nil || string(got) != string(want) {
		t.Fatalf("ReadAt = %q, %v", got, err)
	}
}
