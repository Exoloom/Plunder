package engine

import (
	"io"

	"github.com/anacrolix/torrent"
)

// Readahead bounds. Streams start with a small window (startReadahead) so, for torrents with
// small-to-moderate pieces, anacrolix/torrent does not flood peer request queues with dozens of
// readahead pieces and starve steals on the active read piece during startup; the window then
// ramps quickly up to at least minCeiling (32 MiB) or about a minute of video. (Torrents with
// very large pieces still keep a two-piece floor.)
const (
	startReadahead = 2 << 20
	minCeiling     = 32 << 20
	maxReadahead   = 512 << 20
	// Contiguous-read growth factor: reading 4 MiB reaches the 32 MiB target.
	readaheadRamp = 8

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
	// Largest window, reached after reading contiguously.
	Ceiling int64
}

// ReadaheadFor picks the window for streaming a file of fileLen bytes from a torrent with
// pieceLen-byte pieces. fixed > 0 (a fixed readahead setting) disables the automatic policy.
//
// Automatic policy: the window starts small (the larger of 2 MiB or two pieces) right after
// opening or seeking so header probes and seeks don't immediately queue dozens of readahead
// pieces ahead of the read position, then ramps rapidly with contiguous reads toward roughly
// bufferSeconds of video (bounded to 32–512 MiB).
func ReadaheadFor(fileLen, pieceLen, fixed int64) Readahead {
	if fixed > 0 {
		return Readahead{Floor: fixed, Ceiling: fixed}
	}
	// At least two pieces, so the next piece is already requested while the current one finishes.
	floor := min(max(startReadahead, 2*pieceLen), maxReadahead)
	ceiling := min(max(fileLen/assumedRuntimeSeconds*bufferSeconds, max(minCeiling, floor)), maxReadahead)
	return Readahead{Floor: floor, Ceiling: ceiling}
}

// Window returns the readahead for a reader that has read contiguously from start to pos.
func (ra Readahead) Window(start, pos int64) int64 {
	contiguous := max(pos-start, 0)
	// Guard against int64 overflow for huge reads.
	if contiguous > ra.Ceiling/readaheadRamp {
		return ra.Ceiling
	}
	return min(max(contiguous*readaheadRamp, ra.Floor), ra.Ceiling)
}

// readaheadSetter is the subset of torrent.Reader used by Wrap, kept narrow for unit tests.
type readaheadSetter interface {
	io.ReadSeeker
	SetReadahead(int64)
}

// Wrap installs the readahead policy on r using stepped static SetReadahead calls rather than
// SetReadaheadFunc. In anacrolix/torrent, SetReadaheadFunc acquires the global Client lock twice
// on every Read even when the piece window hasn't changed; static SetReadahead avoids that lock
// completely between piece boundaries.
func (ra Readahead) Wrap(r torrent.Reader, pieceLen int64) io.ReadSeeker {
	return ra.wrap(r, pieceLen)
}

func (ra Readahead) wrap(r readaheadSetter, pieceLen int64) io.ReadSeeker {
	r.SetReadahead(ra.Floor)
	if ra.Floor >= ra.Ceiling {
		return r
	}
	return &steppedReader{
		r:        r,
		ra:       ra,
		pieceLen: max(pieceLen, 1),
		applied:  ra.Floor,
	}
}

type steppedReader struct {
	r        readaheadSetter
	ra       Readahead
	pieceLen int64

	start   int64
	pos     int64
	applied int64
}

func (s *steppedReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.pos += int64(n)
		if s.applied < s.ra.Ceiling {
			want := s.ra.Window(s.start, s.pos)
			step := max(s.pieceLen, s.applied/4)
			if want >= s.ra.Ceiling || want >= s.applied+step {
				s.r.SetReadahead(want)
				s.applied = want
			}
		}
	}
	return n, err
}

func (s *steppedReader) Seek(offset int64, whence int) (int64, error) {
	pos, err := s.r.Seek(offset, whence)
	if err == nil && pos != s.pos {
		s.start = pos
		s.pos = pos
		if s.ra.Floor != s.applied {
			s.r.SetReadahead(s.ra.Floor)
			s.applied = s.ra.Floor
		}
	}
	return pos, err
}
