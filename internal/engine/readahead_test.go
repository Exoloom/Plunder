package engine

import (
	"bytes"
	"io"
	"testing"
)

const (
	mb = int64(1 << 20)
	gb = int64(1 << 30)
)

func TestReadaheadFor(t *testing.T) {
	cases := []struct {
		name                string
		fileLen, pieceLen   int64
		fixed               int64
		wantFloor, wantCeil int64
	}{
		{"small episode starts small and ramps to 32MB", 1500 * mb, 2 * mb, 0, 4 * mb, 32 * mb},
		{"small pieces keep 2MB start", 263 * mb, 256 << 10, 0, 2 * mb, 32 * mb},
		{"1080p remux", 10 * gb, 8 * mb, 0, 16 * mb, 10 * gb / 5400 * 60},
		{"4k web", 27 * gb, 16 * mb, 0, 32 * mb, 27 * gb / 5400 * 60},
		{"huge file is capped", 80 * gb, 16 * mb, 0, 32 * mb, 512 * mb},
		{"big pieces raise the floor", 20 * gb, 64 * mb, 0, 128 * mb, 20 * gb / 5400 * 60},
		{"fixed size", 27 * gb, 16 * mb, 64 * mb, 64 * mb, 64 * mb},
	}
	for _, c := range cases {
		ra := ReadaheadFor(c.fileLen, c.pieceLen, c.fixed)
		if ra.Floor != c.wantFloor || ra.Ceiling != c.wantCeil {
			t.Errorf("%s: got floor=%dMB ceiling=%dMB, want %dMB/%dMB", c.name,
				ra.Floor/mb, ra.Ceiling/mb, c.wantFloor/mb, c.wantCeil/mb)
		}
	}
}

func TestReadaheadWindowRamps(t *testing.T) {
	ra := Readahead{Floor: 2 * mb, Ceiling: 300 * mb}
	steps := []struct{ start, pos, want int64 }{
		{0, 0, 2 * mb},                   // just opened
		{5 * gb, 5 * gb, 2 * mb},         // just seeked
		{5 * gb, 5*gb + 4*mb, 32 * mb},   // reaches 32MB after 4MB read
		{5 * gb, 5*gb + 20*mb, 160 * mb}, // growing with contiguous reads
		{0, 2 * gb, 300 * mb},            // capped
	}
	for _, s := range steps {
		if got := ra.Window(s.start, s.pos); got != s.want {
			t.Errorf("Window(%d, %d) = %dMB, want %dMB", s.start, s.pos, got/mb, s.want/mb)
		}
	}
}

type fakeReadaheadReader struct {
	*bytes.Reader
	setCalls []int64
}

func (f *fakeReadaheadReader) SetReadahead(n int64) {
	f.setCalls = append(f.setCalls, n)
}

func TestSteppedReadaheadRampsAndResetsOnSeek(t *testing.T) {
	data := make([]byte, 10*mb)
	ra := Readahead{Floor: 2 * mb, Ceiling: 32 * mb}

	// Fixed readahead sets once and does not wrap.
	fixed := &fakeReadaheadReader{Reader: bytes.NewReader(data)}
	fixedRA := Readahead{Floor: 64 * mb, Ceiling: 64 * mb}
	if got := fixedRA.wrap(fixed, 256<<10); got != fixed {
		t.Fatalf("fixed readahead should not wrap reader")
	}
	if len(fixed.setCalls) != 1 || fixed.setCalls[0] != 64*mb {
		t.Fatalf("fixed setCalls = %v, want [64MB]", fixed.setCalls)
	}

	// Mirror http.ServeContent's Seek sequence: SeekEnd (size), SeekStart (0), SeekStart (range).
	src := &fakeReadaheadReader{Reader: bytes.NewReader(data)}
	r := ra.wrap(src, 256<<10)
	if _, err := r.Seek(0, io.SeekEnd); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Seek(2*mb, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if len(src.setCalls) != 1 {
		t.Fatalf("ServeContent probe seeks should not redundantly call SetReadahead, got %v", src.setCalls)
	}

	// Stream 5 MiB in 32 KiB reads (like http.ServeContent) from offset 2 MiB.
	buf := make([]byte, 32<<10)
	for range 160 {
		if _, err := r.Read(buf); err != nil {
			t.Fatal(err)
		}
	}
	if got := src.setCalls[len(src.setCalls)-1]; got != 32*mb {
		t.Errorf("final readahead = %dMB, want 32MB (calls=%v)", got/mb, src.setCalls)
	}
	if len(src.setCalls) > 15 {
		t.Errorf("too many SetReadahead calls (%d): %v", len(src.setCalls), src.setCalls)
	}

	// Seeking resets the window back to Floor.
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if got := src.setCalls[len(src.setCalls)-1]; got != 2*mb {
		t.Errorf("after seek readahead = %dMB, want 2MB", got/mb)
	}
}
