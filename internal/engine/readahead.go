package engine

import (
	"github.com/anacrolix/torrent"
)

// Readahead bounds. The floor matches the old fixed default, so no file gets less than before.
const (
	minReadahead = 32 << 20
	maxReadahead = 512 << 20

	// Torrents don't carry a duration, so bitrate is estimated from size over a typical runtime.
	// Overestimating the bitrate (short episodes) only makes the window bigger, which is safe.
	assumedRuntimeSeconds = 90 * 60
	// How much playback the full window should hold.
	bufferSeconds = 60
)

// Readahead is the window policy for one stream.
type Readahead struct {
	// Window right after opening or seeking.
	Floor int64
	// Largest window, reached after reading contiguously for that many bytes.
	Ceiling int64
}

// ReadaheadFor picks the window for streaming a file of fileLen bytes from a torrent with
// pieceLen-byte pieces. fixed > 0 (READAHEAD set to a size) disables the automatic policy.
//
// Automatic policy: the ceiling is about bufferSeconds of video at the estimated bitrate, so 4K
// remuxes get a few hundred MB while small episodes keep the floor. The window starts at the
// floor after every seek and grows with each byte read, so a seek doesn't immediately queue
// hundreds of MB that the player may skip past again.
func ReadaheadFor(fileLen, pieceLen, fixed int64) Readahead {
	if fixed > 0 {
		return Readahead{Floor: fixed, Ceiling: fixed}
	}
	// At least two pieces, so the next piece is already requested while the current one finishes.
	floor := min(max(minReadahead, 2*pieceLen), maxReadahead)
	ceiling := min(max(fileLen/assumedRuntimeSeconds*bufferSeconds, floor), maxReadahead)
	return Readahead{Floor: floor, Ceiling: ceiling}
}

// Window returns the readahead for a reader that has read contiguously from start to pos.
func (ra Readahead) Window(start, pos int64) int64 {
	return min(max(pos-start, ra.Floor), ra.Ceiling)
}

// Apply installs the policy on a torrent reader.
func (ra Readahead) Apply(r torrent.Reader) {
	if ra.Floor == ra.Ceiling {
		r.SetReadahead(ra.Floor)
		return
	}
	r.SetReadaheadFunc(func(c torrent.ReadaheadContext) int64 {
		return ra.Window(c.ContiguousReadStartPos, c.CurrentPos)
	})
}
