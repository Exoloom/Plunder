package logbuf

import (
	"io"
	"log/slog"
	"slices"
	"strconv"
	"testing"
)

func TestBufferKeepsNewestAndFilters(t *testing.T) {
	b := New(3)
	log := slog.New(b.Handler(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug})))
	engine := log.With("component", "engine")

	log.Debug("dropped by the ring", "n", 0)
	engine.Info("torrent added", "infohash", "abc")
	log.WithGroup("req").Warn("slow", "path", "/a b", "component", "http")
	engine.Error("evict failed", "err", io.ErrUnexpectedEOF)

	all := b.Records(slog.LevelDebug, "", 0)
	if len(all) != 3 || all[0].Msg != "evict failed" || all[2].Msg != "torrent added" {
		t.Fatalf("Records = %+v", all)
	}
	if all[0].Component != "engine" || all[0].Attrs != "err="+strconv.Quote("unexpected EOF") {
		t.Errorf("newest record = %+v", all[0])
	}
	// "component" inside a group is an ordinary attribute.
	if all[1].Component != "" || all[1].Attrs != `req.path="/a b" req.component=http` {
		t.Errorf("grouped record = %+v", all[1])
	}

	if got := b.Records(slog.LevelWarn, "engine", 0); len(got) != 1 || got[0].Msg != "evict failed" {
		t.Errorf("warn+ engine records = %+v", got)
	}
	if got := b.Records(slog.LevelDebug, "", 1); len(got) != 1 {
		t.Errorf("limit 1 returned %d records", len(got))
	}
	if got := b.Components(); !slices.Equal(got, []string{"engine"}) {
		t.Errorf("Components() = %v", got)
	}
}
