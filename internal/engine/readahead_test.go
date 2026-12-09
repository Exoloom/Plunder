package engine

import "testing"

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
		{"small episode keeps the floor", 1500 * mb, 2 * mb, 0, 32 * mb, 32 * mb},
		{"1080p remux", 10 * gb, 8 * mb, 0, 32 * mb, 10 * gb / 5400 * 60},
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
	ra := Readahead{Floor: 32 * mb, Ceiling: 300 * mb}
	steps := []struct{ start, pos, want int64 }{
		{0, 0, 32 * mb},                   // just opened
		{5 * gb, 5 * gb, 32 * mb},         // just seeked
		{5 * gb, 5*gb + 100*mb, 100 * mb}, // growing with contiguous reads
		{0, 2 * gb, 300 * mb},             // capped
	}
	for _, s := range steps {
		if got := ra.Window(s.start, s.pos); got != s.want {
			t.Errorf("Window(%d, %d) = %dMB, want %dMB", s.start, s.pos, got/mb, s.want/mb)
		}
	}
}
