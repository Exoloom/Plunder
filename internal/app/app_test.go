package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"plunder/internal/logbuf"
	"plunder/internal/store"
)

const (
	hashA = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"
	hashB = "08ada5a7a6183aae1e09d831df6748d566095a10"
)

func newTestApp(t *testing.T) *App {
	t.Helper()
	return newTestAppAt(t, filepath.Join(t.TempDir(), "plunder.db"))
}

func newTestAppAt(t *testing.T, dbPath string) *App {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	a, err := New(Config{
		Store:   st,
		Version: "1.2.3",
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Logs:    logbuf.New(100),
		Level:   new(slog.LevelVar),
		DataDir: t.TempDir(),
		Listen:  "127.0.0.1:0",
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func newUser(t *testing.T, a *App, u store.User) store.User {
	t.Helper()
	if u.Name == "" {
		u.Name = "alice"
	}
	u, err := a.Store.CreateUser(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func playReq(u store.User, infoHash string, fileIdx int) PlayRequest {
	return PlayRequest{User: u, Limits: u.Limits, InfoHash: infoHash, FileIdx: fileIdx, Start: time.Now()}
}

func start(t *testing.T, a *App, req PlayRequest) *Stream {
	t.Helper()
	st, err := a.StartPlayback(context.Background(), req)
	if err != nil {
		t.Fatalf("StartPlayback(%s/%d): %v", req.InfoHash, req.FileIdx, err)
	}
	return st
}

// waitFor polls cond until it holds or a second passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestStreamLimitCountsSessionsNotRequests(t *testing.T) {
	a := newTestApp(t)
	a.streams.grace = 50 * time.Millisecond
	u := newUser(t, a, store.User{Limits: store.Limits{MaxStreams: new(1)}})

	first := start(t, a, playReq(u, hashA, 0))
	first.Close()
	// A seek reopens the request within the grace period: same session, not a second stream.
	seek := start(t, a, playReq(u, hashA, 0))
	if err := a.CheckPlayback(playReq(u, hashA, 1)); !errors.Is(err, ErrStreamLimit) {
		t.Fatalf("CheckPlayback of a second file = %v, want ErrStreamLimit", err)
	}
	if _, err := a.StartPlayback(context.Background(), playReq(u, hashA, 1)); !errors.Is(err, ErrStreamLimit) {
		t.Fatalf("StartPlayback of a second file = %v, want ErrStreamLimit", err)
	}

	other := newUser(t, a, store.User{Name: "bob", Limits: store.Limits{MaxStreams: new(1)}})
	start(t, a, playReq(other, hashA, 1)).Close()

	seek.Close()
	waitFor(t, "the session to end after the grace period", func() bool { return a.CheckPlayback(playReq(u, hashA, 1)) == nil })
}

func TestTorrentLimit(t *testing.T) {
	a := newTestApp(t)
	u := newUser(t, a, store.User{Limits: store.Limits{MaxTorrents: new(1)}})

	defer start(t, a, playReq(u, hashA, 0)).Close()
	// Another file of the same torrent is fine.
	defer start(t, a, playReq(u, hashA, 1)).Close()
	if err := a.CheckPlayback(playReq(u, hashB, 0)); !errors.Is(err, ErrTorrentLimit) {
		t.Fatalf("second torrent: %v, want ErrTorrentLimit", err)
	}
}

func TestQuotaEndsStreamMidway(t *testing.T) {
	a := newTestApp(t)
	u := newUser(t, a, store.User{Limits: store.Limits{QuotaBytes: new(int64(10 << 20))}})
	st := start(t, a, playReq(u, hashA, 0))
	defer st.Close()

	w := st.Writer(httptest.NewRecorder())
	chunk := make([]byte, 1<<20)
	var sent int
	var err error
	for sent < 32<<20 {
		var n int
		n, err = w.Write(chunk)
		sent += n
		if err != nil {
			break
		}
	}
	if !errors.Is(err, errQuotaUsedUp) {
		t.Fatalf("write error = %v after %d bytes, want the quota error", err, sent)
	}
	// Checked every 8 MiB: the 16 MiB check is the first one past the 10 MiB quota.
	if sent != 16<<20 {
		t.Errorf("sent %d bytes before stopping, want %d", sent, 16<<20)
	}

	acc, err := a.Access(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	if acc.Used != 16<<20 || !strings.Contains(acc.Denied, "this month") {
		t.Errorf("Access after the quota = %+v", acc)
	}
}

func TestAccessDenied(t *testing.T) {
	a := newTestApp(t)
	past := time.Now().Add(-time.Hour)
	future := time.Now().Add(time.Hour)
	cases := []struct {
		user store.User
		want string
	}{
		{store.User{Name: "ok", ExpiresAt: &future}, ""},
		{store.User{Name: "off", Disabled: true}, "paused"},
		{store.User{Name: "late", ExpiresAt: &past}, "expired"},
	}
	for _, c := range cases {
		acc, err := a.Access(context.Background(), newUser(t, a, c.user))
		if err != nil {
			t.Fatal(err)
		}
		if (c.want == "") != (acc.Denied == "") || !strings.Contains(acc.Denied, c.want) {
			t.Errorf("%s: Denied = %q, want it to mention %q", c.user.Name, acc.Denied, c.want)
		}
	}
}

func TestPlaybackSessionRecordedOnceAfterGrace(t *testing.T) {
	a := newTestApp(t)
	a.streams.grace = 20 * time.Millisecond
	ctx := context.Background()
	up, err := a.Store.CreateUpstream(ctx, store.Upstream{URL: "https://a.example/manifest.json", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	u := newUser(t, a, store.User{})
	req := playReq(u, hashA, 0)
	req.UpstreamID = up.ID

	first := start(t, a, req)
	first.SetMedia("Big Buck Bunny", "bbb.mkv", func() int { return 3 })
	first.Writer(httptest.NewRecorder()).Write(make([]byte, 100))
	second := start(t, a, req)
	second.Writer(httptest.NewRecorder()).Write(make([]byte, 200))
	second.Stall(3 * time.Second)
	first.Close()

	live := a.LiveStreams()
	if len(live) != 1 || live[0].BytesSent != 300 || live[0].OpenRequests != 1 || live[0].Peers != 3 ||
		live[0].FileName != "bbb.mkv" || live[0].Stalls != 1 || live[0].FirstByte <= 0 {
		t.Fatalf("LiveStreams() = %+v", live)
	}
	second.Close()

	var pbs []store.Playback
	waitFor(t, "the playback to be recorded", func() bool {
		pbs, err = a.Store.ListPlaybacks(ctx, store.PlaybackFilter{})
		return err == nil && len(pbs) > 0
	})
	pb := pbs[0]
	if len(pbs) != 1 || pb.BytesSent != 300 || pb.UpstreamID == nil || *pb.UpstreamID != up.ID ||
		pb.TorrentName != "Big Buck Bunny" || pb.Stalls != 1 || pb.InfoHash != hashA {
		t.Errorf("playbacks = %+v", pbs)
	}
	if len(a.LiveStreams()) != 0 {
		t.Error("session still live after it was recorded")
	}

	a.usage.flush(ctx, a.Store, a.Log)
	if used, _ := a.Store.UsageSince(ctx, u.ID, dayOf(time.Now())); used != 300 {
		t.Errorf("flushed usage = %d, want 300", used)
	}
}

func TestUsageSurvivesDatabaseErrors(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "plunder.db")
	a := newTestAppAt(t, dbPath)
	ctx := context.Background()
	u := newUser(t, a, store.User{})
	now := time.Now()
	since := store.PeriodStart(store.Month, now)
	if err := a.Store.AddUsage(ctx, u.ID, now, 1000); err != nil {
		t.Fatal(err)
	}
	if used, err := a.usedSince(ctx, u.ID, since); err != nil || used != 1000 {
		t.Fatalf("usedSince = %d, %v", used, err)
	}
	a.usage.add(u.ID, now, 500)

	a.Store.Close() // every read and write now fails
	a.usage.flush(ctx, a.Store, a.Log)
	// The quota check falls back to the last stored value plus what is pending: neither 0 (fail
	// open) nor an error that would cut the stream.
	if got := a.usedForQuota(ctx, u.ID, since); got != 1500 {
		t.Errorf("usedForQuota with the database down = %d, want 1500", got)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	a.Store = st
	a.usage.flush(ctx, a.Store, a.Log)
	if used, err := st.UsageSince(ctx, u.ID, since); err != nil || used != 1500 {
		t.Errorf("stored usage after the database recovered = %d, %v; want the failed flush retried", used, err)
	}
	if len(a.usage.pending) != 0 {
		t.Errorf("pending after a successful flush: %v", a.usage.pending)
	}
}

func TestKillStreamStopsAndBlocks(t *testing.T) {
	a := newTestApp(t)
	u := newUser(t, a, store.User{})
	st := start(t, a, playReq(u, hashA, 0))
	defer st.Close()

	live := a.LiveStreams()
	if len(live) != 1 || !a.KillStream(live[0].ID) {
		t.Fatalf("KillStream of %+v failed", live)
	}
	select {
	case <-st.Context().Done():
	default:
		t.Fatal("killed stream's context is still live")
	}
	if _, err := st.Writer(httptest.NewRecorder()).Write([]byte("x")); err == nil {
		t.Error("write after kill succeeded")
	}
	if err := a.CheckPlayback(playReq(u, hashA, 0)); !errors.Is(err, ErrStopped) {
		t.Errorf("restarting a killed stream: %v, want ErrStopped", err)
	}
	if a.KillStream(live[0].ID) {
		t.Error("KillStream of an ended session reported true")
	}
}

func TestUpdateSettingsAppliesLive(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()

	s := a.Settings()
	s.LogLevel = "debug"
	s.Readahead = 64 << 20
	restart, err := a.UpdateSettings(ctx, s)
	if err != nil || restart {
		t.Fatalf("UpdateSettings = %v, %v; want no restart", restart, err)
	}
	if a.level.Level() != slog.LevelDebug || a.Settings().Readahead != 64<<20 {
		t.Errorf("not applied: level %v, readahead %d", a.level.Level(), a.Settings().Readahead)
	}
	if stored, _ := a.Store.Settings(ctx); stored.Readahead != 64<<20 {
		t.Error("settings not saved")
	}

	s.TorrentPort++
	if restart, err := a.UpdateSettings(ctx, s); err != nil || !restart || !a.RestartPending() {
		t.Errorf("changing the torrent port: restart %v, pending %v, err %v", restart, a.RestartPending(), err)
	}

	bad := s
	bad.LogLevel = "loud"
	if _, err := a.UpdateSettings(ctx, bad); err == nil || a.Settings().LogLevel != "debug" {
		t.Errorf("invalid settings: err %v, level now %q", err, a.Settings().LogLevel)
	}
}

func TestRestoreAppliesLive(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	kept := newUser(t, a, store.User{Name: "kept"})
	changed := newUser(t, a, store.User{Name: "changed"})
	b, err := a.Store.Backup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b.Settings.LogLevel = "debug"
	b.Upstreams = []store.Upstream{{ID: 7, URL: "https://up.example/manifest.json", Enabled: true, CreatedAt: time.Now()}}

	// Since the backup, one user got a new token and another was added.
	if _, err := a.Store.RegenerateToken(ctx, changed.ID); err != nil {
		t.Fatal(err)
	}
	added := newUser(t, a, store.User{Name: "added"})
	streams := map[string]*Stream{}
	for i, u := range []store.User{kept, changed, added} {
		streams[u.Name] = start(t, a, playReq(u, hashA, i))
		defer streams[u.Name].Close()
	}

	restart, err := a.Restore(ctx, b)
	if err != nil || restart {
		t.Fatalf("Restore = %v, %v; want no restart", restart, err)
	}
	for name, st := range streams {
		if stopped := st.Context().Err() != nil; stopped != (name != "kept") {
			t.Errorf("stream of the %s user: stopped = %v", name, stopped)
		}
	}
	if a.level.Level() != slog.LevelDebug || a.Settings().LogLevel != "debug" {
		t.Errorf("settings not applied: level %v", a.level.Level())
	}
	if ups := a.Upstreams().Status(); len(ups) != 1 || ups[0].ID != 7 {
		t.Errorf("upstreams after restoring = %+v", ups)
	}

	b.Settings.TorrentPort++
	if restart, err := a.Restore(ctx, b); err != nil || !restart || !a.RestartPending() {
		t.Errorf("restoring another torrent port: restart %v, pending %v, err %v", restart, a.RestartPending(), err)
	}
}

func TestBaseURL(t *testing.T) {
	a := newTestApp(t)
	r := httptest.NewRequest("GET", "/x", nil)
	r.Host = "10.0.0.2:8080"
	if got := a.BaseURL(r); got != "http://10.0.0.2:8080" {
		t.Errorf("from Host: %q", got)
	}
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-Host", "plunder.example, proxy.internal")
	if got := a.BaseURL(r); got != "https://plunder.example" {
		t.Errorf("from forwarded headers: %q", got)
	}
	s := a.Settings()
	s.BaseURL = "https://configured.example"
	if _, err := a.UpdateSettings(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if got := a.BaseURL(r); got != "https://configured.example" {
		t.Errorf("with the setting: %q", got)
	}
}
