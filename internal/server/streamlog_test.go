package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRangeStart(t *testing.T) {
	cases := map[string]int64{
		"":                0,
		"bytes=0-":        0,
		"bytes=1000-":     1000,
		"bytes=1000-1999": 1000,
		"bytes=-500":      9500,
		"bytes=-50000":    0,
		"bytes=10-20,30-": 10,
		"items=5-":        0,
		"bytes=abc-":      0,
	}
	for h, want := range cases {
		if got := rangeStart(h, 10000); got != want {
			t.Errorf("rangeStart(%q) = %d, want %d", h, got, want)
		}
	}
}

func TestHumanBytes(t *testing.T) {
	cases := map[int64]string{
		512:            "512 B",
		2048:           "2.0 KiB",
		32 << 20:       "32.0 MiB",
		29_635_742_105: "27.6 GiB",
	}
	for n, want := range cases {
		if got := humanBytes(n); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

// slowReader blocks for delay on the given read call (counted from 1).
type slowReader struct {
	*bytes.Reader
	calls  int
	slowOn int
	delay  time.Duration
}

func (r *slowReader) Read(p []byte) (int, error) {
	r.calls++
	if r.calls == r.slowOn {
		time.Sleep(r.delay)
	}
	return r.Reader.Read(p[:min(len(p), 1024)])
}

func TestStreamMeterCountsBytesAndStalls(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 8*1024)
	src := &slowReader{Reader: bytes.NewReader(data), slowOn: 3, delay: stallThreshold + 100*time.Millisecond}

	m := newStreamMeter(time.Now())
	var stallsSeen int
	m.onStall = func(time.Duration) { stallsSeen++ }

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x.mkv", nil)
	req.Header.Set("Range", "bytes=0-")
	http.ServeContent(m.writer(rec), req, "x.mkv", time.Time{}, m.reader(src))

	if m.status != http.StatusPartialContent {
		t.Errorf("status = %d, want 206", m.status)
	}
	if m.sent != int64(len(data)) {
		t.Errorf("sent = %d, want %d", m.sent, len(data))
	}
	if m.stalls != 1 || stallsSeen != 1 || m.stalled < stallThreshold {
		t.Errorf("stalls = %d (callback %d), stalled = %v; want 1 stall over %v", m.stalls, stallsSeen, m.stalled, stallThreshold)
	}
	if m.firstByte <= 0 {
		t.Error("first byte time not recorded")
	}
	if got := m.outcome(false); got != "complete" {
		t.Errorf("outcome = %q", got)
	}
}

func TestStreamMeterIgnoresStartupWait(t *testing.T) {
	src := &slowReader{Reader: bytes.NewReader([]byte("hello")), slowOn: 1, delay: stallThreshold + 100*time.Millisecond}
	m := newStreamMeter(time.Now())
	io.Copy(m.writer(httptest.NewRecorder()), m.reader(src))
	if m.stalls != 0 {
		t.Errorf("waiting for the first byte counted as a stall")
	}
	if m.firstByte < stallThreshold {
		t.Errorf("first byte = %v, should include the startup wait", m.firstByte)
	}
}
