package server

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// A Read on the torrent that blocks this long counts as a stall: the player was starved of data
// because the swarm didn't deliver in time (a paused player blocks in Write instead, not here).
const stallThreshold = 2 * time.Second

// streamMeter measures one stream request: bytes sent, time to first byte, and how long reads
// waited on the swarm. Its wrappers sit between http.ServeContent and the torrent reader.
//
// Not safe for concurrent use; ServeContent reads and writes from a single goroutine.
type streamMeter struct {
	start time.Time

	status    int
	sent      int64
	firstByte time.Duration

	stalls  int
	stalled time.Duration
	// Set by the caller; called when a stall ends, with its duration.
	onStall func(time.Duration)
	// Set by the caller; also counts bytes sent, for readers on other goroutines (the dashboard).
	live *atomic.Int64
}

func newStreamMeter(start time.Time) *streamMeter { return &streamMeter{start: start} }

func (m *streamMeter) writer(w http.ResponseWriter) http.ResponseWriter {
	return &meteredWriter{ResponseWriter: w, m: m}
}

func (m *streamMeter) reader(r io.ReadSeeker) io.ReadSeeker {
	return &meteredReader{r: r, m: m}
}

type meteredWriter struct {
	http.ResponseWriter
	m *streamMeter
}

func (w *meteredWriter) WriteHeader(code int) {
	if w.m.status == 0 {
		w.m.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *meteredWriter) Write(b []byte) (int, error) {
	if w.m.status == 0 {
		w.m.status = http.StatusOK
	}
	if w.m.firstByte == 0 && len(b) > 0 {
		w.m.firstByte = time.Since(w.m.start)
	}
	n, err := w.ResponseWriter.Write(b)
	w.m.sent += int64(n)
	if w.m.live != nil {
		w.m.live.Add(int64(n))
	}
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *meteredWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type meteredReader struct {
	r io.ReadSeeker
	m *streamMeter
}

func (r *meteredReader) Read(p []byte) (int, error) {
	start := time.Now()
	n, err := r.r.Read(p)
	// Waiting before the first byte is startup, reported as time to first byte instead.
	if d := time.Since(start); d >= stallThreshold && r.m.sent > 0 {
		r.m.stalls++
		r.m.stalled += d
		if r.m.onStall != nil {
			r.m.onStall(d)
		}
	}
	return n, err
}

func (r *meteredReader) Seek(offset int64, whence int) (int64, error) {
	return r.r.Seek(offset, whence)
}

// outcome describes how the request ended.
func (m *streamMeter) outcome(clientGone bool) string {
	switch {
	case m.status >= 400:
		return "error " + strconv.Itoa(m.status)
	case clientGone:
		// Normal: players close connections on seek, stop, or when their buffer is full.
		return "client closed"
	default:
		return "complete"
	}
}

func (m *streamMeter) rate(elapsed time.Duration) string {
	if elapsed <= 0 {
		return "-"
	}
	return humanBytes(int64(float64(m.sent)/elapsed.Seconds())) + "/s"
}

// rangeStart returns the first byte offset a Range header asks for (0 when absent or invalid).
func rangeStart(header string, size int64) int64 {
	spec, ok := strings.CutPrefix(strings.TrimSpace(header), "bytes=")
	if !ok {
		return 0
	}
	spec, _, _ = strings.Cut(spec, ",")
	first, last, _ := strings.Cut(strings.TrimSpace(spec), "-")
	if first == "" { // suffix range: the last N bytes
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n <= 0 {
			return 0
		}
		return max(size-n, 0)
	}
	n, err := strconv.ParseInt(first, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func percent(part, whole int64) string {
	if whole <= 0 {
		return "0%"
	}
	return fmt.Sprintf("%.1f%%", float64(part)/float64(whole)*100)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// roundDur rounds durations for logs: milliseconds below a second, tenths above.
func roundDur(d time.Duration) time.Duration {
	if d < time.Second {
		return d.Round(time.Millisecond)
	}
	return d.Round(100 * time.Millisecond)
}
