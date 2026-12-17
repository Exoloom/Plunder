package engine

import (
	"sync"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// completion records which pieces of each torrent are complete, as the file storage tells and
// asks it. It lives in memory like the library's map implementation, and adds what keeping the
// cache across a restart needs: a torrent's complete pieces can be read out (bitmap) and put back
// (load), and an evicted torrent is forgotten.
type completion struct {
	mu       sync.RWMutex
	torrents map[metainfo.Hash][]pieceStatus
}

type pieceStatus uint8

const (
	pieceUnknown pieceStatus = iota
	pieceIncomplete
	pieceComplete
)

var _ interface {
	storage.PieceCompletion
	storage.PieceCompletionPersistenter
} = (*completion)(nil)

func newCompletion() *completion {
	return &completion{torrents: map[metainfo.Hash][]pieceStatus{}}
}

// Persistent reports false: nothing is written while Plunder runs, so the storage has no reason
// to flush every piece to disk as it completes. Close saves the state instead (see state.go).
func (c *completion) Persistent() bool { return false }

func (c *completion) Get(pk metainfo.PieceKey) (storage.Completion, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	pieces := c.torrents[pk.InfoHash]
	if pk.Index < 0 || pk.Index >= len(pieces) {
		return storage.Completion{}, nil
	}
	switch pieces[pk.Index] {
	case pieceComplete:
		return storage.Completion{Ok: true, Complete: true}, nil
	case pieceIncomplete:
		return storage.Completion{Ok: true}, nil
	}
	return storage.Completion{}, nil
}

// Set records a piece as complete or incomplete, or as unknown when complete is None.
func (c *completion) Set(pk metainfo.PieceKey, complete g.Option[bool]) error {
	status := pieceUnknown
	switch {
	case complete.Ok && complete.Value:
		status = pieceComplete
	case complete.Ok:
		status = pieceIncomplete
	}
	if pk.Index < 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	pieces := c.torrents[pk.InfoHash]
	if pk.Index >= len(pieces) {
		if status == pieceUnknown {
			return nil
		}
		pieces = append(pieces, make([]pieceStatus, pk.Index+1-len(pieces))...)
		c.torrents[pk.InfoHash] = pieces
	}
	pieces[pk.Index] = status
	return nil
}

func (c *completion) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.torrents)
	return nil
}

// bitmap returns a torrent's complete pieces as a bitmap (piece i is bit i%8 of byte i/8), and
// how many there are.
func (c *completion) bitmap(ih metainfo.Hash, numPieces int) (bits []byte, complete int) {
	bits = make([]byte, (numPieces+7)/8)
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i, status := range c.torrents[ih] {
		if i < numPieces && status == pieceComplete {
			bits[i/8] |= 1 << (i % 8)
			complete++
		}
	}
	return bits, complete
}

// load sets every piece of a torrent from a bitmap made by bitmap. Pieces outside the bitmap
// become incomplete rather than unknown: the library hashes pieces of unknown state when it opens
// a torrent, and would read through whole sparse files to learn that they hold nothing.
func (c *completion) load(ih metainfo.Hash, numPieces int, bits []byte) {
	pieces := make([]pieceStatus, numPieces)
	for i := range pieces {
		pieces[i] = pieceIncomplete
		if i/8 < len(bits) && bits[i/8]&(1<<(i%8)) != 0 {
			pieces[i] = pieceComplete
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.torrents[ih] = pieces
}

// forget drops everything known about a torrent, for when its data is deleted.
func (c *completion) forget(ih metainfo.Hash) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.torrents, ih)
}
