package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"

	"plunder/internal/settings"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "plunder.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

var ctx = context.Background()

func TestReopenKeepsData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plunder.db")
	s, err := Open(path)
	check(t, err)
	check(t, s.SetAdmin(ctx, Admin{Username: "captain", PasswordHash: []byte("hash")}))
	check(t, s.Close())

	s, err = Open(path)
	check(t, err)
	defer s.Close()
	if a, err := s.Admin(ctx); err != nil || a.Username != "captain" || string(a.PasswordHash) != "hash" {
		t.Errorf("Admin() after reopen = %+v, %v", a, err)
	}

	var mode string
	check(t, s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode))
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}

	_, err = s.db.ExecContext(ctx, "PRAGMA user_version = 99")
	check(t, err)
	check(t, s.Close())
	if s, err := Open(path); err == nil {
		s.Close()
		t.Error("a database from a newer version should be refused")
	}
}

func TestSettings(t *testing.T) {
	s := open(t)
	if st, err := s.Settings(ctx); err != nil || st != settings.Defaults() {
		t.Fatalf("fresh Settings() = %+v, %v; want defaults", st, err)
	}

	st := settings.Defaults()
	st.BaseURL = "http://192.168.1.10:8080"
	st.CacheSize = 50 << 30
	st.SeedTime = 2 * time.Hour
	st.Upload = false
	check(t, s.SaveSettings(ctx, st))
	if got, err := s.Settings(ctx); err != nil || got != st {
		t.Errorf("Settings() = %+v, %v; want %+v", got, err, st)
	}

	// A blob saved before a setting existed: the missing key takes its default.
	_, err := s.db.ExecContext(ctx, `UPDATE settings SET data = '{"cacheSize": 1073741824, "upload": false}'`)
	check(t, err)
	want := settings.Defaults()
	want.CacheSize = 1 << 30
	want.Upload = false
	if got, err := s.Settings(ctx); err != nil || got != want {
		t.Errorf("Settings() with missing keys = %+v, %v; want %+v", got, err, want)
	}

	bad := settings.Defaults()
	bad.TorrentPort = -1
	if err := s.SaveSettings(ctx, bad); err == nil {
		t.Error("SaveSettings should reject invalid settings")
	}
	if got, _ := s.Settings(ctx); got != want {
		t.Error("rejected settings were stored")
	}
}

func TestAdminAndSessions(t *testing.T) {
	s := open(t)
	if _, err := s.Admin(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Admin() before setup: %v, want ErrNotFound", err)
	}
	check(t, s.SetAdmin(ctx, Admin{Username: "a", PasswordHash: []byte("1")}))
	check(t, s.SetAdmin(ctx, Admin{Username: "b", PasswordHash: []byte("2")}))
	if a := must[Admin](t)(s.Admin(ctx)); a.Username != "b" || string(a.PasswordHash) != "2" {
		t.Errorf("Admin() = %+v", a)
	}

	now := time.UnixMilli(time.Now().UnixMilli())
	check(t, s.CreateSession(ctx, Session{ID: "old", CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(-time.Minute), IP: "1.1.1.1"}))
	check(t, s.CreateSession(ctx, Session{ID: "new", CreatedAt: now, ExpiresAt: now.Add(time.Hour), UserAgent: "ua"}))
	if ids := sessionIDs(must[[]Session](t)(s.ListSessions(ctx))); !slices.Equal(ids, []string{"new", "old"}) {
		t.Errorf("ListSessions() = %v, want newest first", ids)
	}
	check(t, s.TouchSession(ctx, "new", now.Add(time.Minute), now.Add(2*time.Hour), "2.2.2.2"))
	if se := must[Session](t)(s.Session(ctx, "new")); !se.LastSeen.Equal(now.Add(time.Minute)) || se.IP != "2.2.2.2" ||
		!se.CreatedAt.Equal(now) || !se.ExpiresAt.Equal(now.Add(2*time.Hour)) || se.UserAgent != "ua" {
		t.Errorf("Session() = %+v", se)
	}
	if err := s.TouchSession(ctx, "gone", now, now, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("TouchSession(unknown) = %v", err)
	}

	check(t, s.DeleteExpiredSessions(ctx, now))
	if ids := sessionIDs(must[[]Session](t)(s.ListSessions(ctx))); !slices.Equal(ids, []string{"new"}) {
		t.Errorf("after DeleteExpiredSessions: %v", ids)
	}
	check(t, s.CreateSession(ctx, Session{ID: "x", ExpiresAt: now.Add(time.Hour)}))
	check(t, s.DeleteSession(ctx, "x"))
	if _, err := s.Session(ctx, "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Session(deleted) = %v", err)
	}
	check(t, s.DeleteSessions(ctx))
	if n := len(must[[]Session](t)(s.ListSessions(ctx))); n != 0 {
		t.Errorf("%d sessions left after DeleteSessions", n)
	}
}

func sessionIDs(ss []Session) []string {
	var ids []string
	for _, se := range ss {
		ids = append(ids, se.ID)
	}
	return ids
}

func TestSingleDefaultPreset(t *testing.T) {
	s := open(t)
	if _, err := s.DefaultPreset(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DefaultPreset() with no presets: %v", err)
	}
	a := must[int64](t)(s.CreatePreset(ctx, Preset{Name: "Friends", IsDefault: true, Limits: Limits{MaxStreams: new(2)}}))
	b := must[int64](t)(s.CreatePreset(ctx, Preset{Name: "Family", IsDefault: true}))
	c := must[int64](t)(s.CreatePreset(ctx, Preset{Name: "crew"}))
	defaultIs := func(want int64) {
		t.Helper()
		var defaults []int64
		for _, p := range must[[]Preset](t)(s.ListPresets(ctx)) {
			if p.IsDefault {
				defaults = append(defaults, p.ID)
			}
		}
		if want == 0 && len(defaults) == 0 {
			return
		}
		if !slices.Equal(defaults, []int64{want}) {
			t.Fatalf("default presets = %v, want only %d", defaults, want)
		}
		if p := must[Preset](t)(s.DefaultPreset(ctx)); p.ID != want {
			t.Fatalf("DefaultPreset() = %d, want %d", p.ID, want)
		}
	}
	defaultIs(b)
	check(t, s.SetDefaultPreset(ctx, a))
	defaultIs(a)
	check(t, s.UpdatePreset(ctx, Preset{ID: c, Name: "Crew", IsDefault: true, Limits: Limits{MaxTorrents: new(1)}}))
	defaultIs(c)
	if p := must[Preset](t)(s.Preset(ctx, c)); p.Name != "Crew" || p.Limits.MaxTorrents == nil || *p.Limits.MaxTorrents != 1 {
		t.Errorf("Preset() after update = %+v", p)
	}
	if err := s.SetDefaultPreset(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetDefaultPreset(unknown) = %v", err)
	}
	defaultIs(c)
	check(t, s.SetDefaultPreset(ctx, 0))
	defaultIs(0)
	if _, err := s.DefaultPreset(ctx); !errors.Is(err, ErrNotFound) {
		t.Errorf("DefaultPreset() after clearing: %v", err)
	}

	var names []string
	for _, p := range must[[]Preset](t)(s.ListPresets(ctx)) {
		names = append(names, p.Name)
	}
	if !slices.Equal(names, []string{"Crew", "Family", "Friends"}) {
		t.Errorf("ListPresets() names = %v, want by name", names)
	}
}

func TestDeletePresetNullsReferences(t *testing.T) {
	s := open(t)
	p := must[int64](t)(s.CreatePreset(ctx, Preset{Name: "p", Limits: Limits{MaxStreams: new(1)}}))
	u := must[User](t)(s.CreateUser(ctx, User{Name: "u", PresetID: &p, Limits: Limits{MaxTorrents: new(3)}}))

	check(t, s.DeletePreset(ctx, p))
	if got := must[User](t)(s.User(ctx, u.ID)); got.PresetID != nil || got.Limits.MaxTorrents == nil {
		t.Errorf("user after preset delete = %+v", got)
	}
	if l := must[Limits](t)(s.EffectiveLimits(ctx, u)); l.MaxStreams != nil || *l.MaxTorrents != 3 {
		t.Errorf("EffectiveLimits with a stale preset id = %+v", l)
	}
	if err := s.DeletePreset(ctx, p); !errors.Is(err, ErrNotFound) {
		t.Errorf("second DeletePreset = %v", err)
	}
}

func TestUsers(t *testing.T) {
	s := open(t)
	exp := time.UnixMilli(time.Now().Add(48 * time.Hour).UnixMilli())
	u := must[User](t)(s.CreateUser(ctx, User{Name: "bob", Notes: "n", ExpiresAt: &exp}))
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(u.Token) || u.ID == 0 || u.CreatedAt.IsZero() ||
		u.ExpiresAt == nil || !u.ExpiresAt.Equal(exp) || u.LastSeen != nil {
		t.Fatalf("CreateUser() = %+v", u)
	}
	must[User](t)(s.CreateUser(ctx, User{Name: "Alice"}))
	if got := must[User](t)(s.UserByToken(ctx, u.Token)); got.ID != u.ID {
		t.Errorf("UserByToken() = %+v", got)
	}
	if _, err := s.UserByToken(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("UserByToken(unknown) = %v", err)
	}
	var names []string
	for _, x := range must[[]User](t)(s.ListUsers(ctx)) {
		names = append(names, x.Name)
	}
	if !slices.Equal(names, []string{"Alice", "bob"}) {
		t.Errorf("ListUsers() = %v, want by name", names)
	}

	u.Name, u.Disabled, u.ExpiresAt, u.Token = "Bob", true, nil, "ignored"
	u.Limits = Limits{BandwidthMbps: new(12.5)}
	check(t, s.UpdateUser(ctx, u))
	got := must[User](t)(s.User(ctx, u.ID))
	if got.Name != "Bob" || !got.Disabled || got.ExpiresAt != nil || got.Token == "ignored" || *got.Limits.BandwidthMbps != 12.5 {
		t.Errorf("User() after update = %+v", got)
	}

	seen := time.UnixMilli(time.Now().UnixMilli())
	check(t, s.TouchUser(ctx, u.ID, seen))
	tok := must[string](t)(s.RegenerateToken(ctx, u.ID))
	if tok == got.Token {
		t.Error("RegenerateToken kept the old token")
	}
	if _, err := s.UserByToken(ctx, got.Token); !errors.Is(err, ErrNotFound) {
		t.Error("old token still resolves")
	}
	if got := must[User](t)(s.UserByToken(ctx, tok)); got.LastSeen == nil || !got.LastSeen.Equal(seen) {
		t.Errorf("after TouchUser: %+v", got)
	}
	if err := s.UpdateUser(ctx, User{ID: 999, Name: "x"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateUser(unknown) = %v", err)
	}
}

func TestDeleteUserCascades(t *testing.T) {
	s := open(t)
	u := must[User](t)(s.CreateUser(ctx, User{Name: "gone"}))
	keep := must[User](t)(s.CreateUser(ctx, User{Name: "kept"}))
	now := time.Now()
	for _, id := range []int64{u.ID, keep.ID} {
		check(t, s.AddUsage(ctx, id, now, 100))
		check(t, s.AddPlayback(ctx, Playback{UserID: id, InfoHash: "h", StartedAt: now, EndedAt: now}))
	}
	check(t, s.DeleteUser(ctx, u.ID))

	if usage := must[map[int64]int64](t)(s.UsageByUser(ctx, time.Time{})); len(usage) != 1 || usage[keep.ID] != 100 {
		t.Errorf("usage after delete = %v", usage)
	}
	if ps := must[[]Playback](t)(s.ListPlaybacks(ctx, PlaybackFilter{})); len(ps) != 1 || ps[0].UserID != keep.ID {
		t.Errorf("playbacks after delete = %+v", ps)
	}
	// Usage flushed for a user deleted meanwhile is dropped, not an error.
	check(t, s.AddUsage(ctx, u.ID, now, 5))
	check(t, s.AddPlayback(ctx, Playback{UserID: u.ID, StartedAt: now, EndedAt: now}))
	if n := must[int64](t)(s.UsageSince(ctx, u.ID, time.Time{})); n != 0 {
		t.Errorf("usage of deleted user = %d", n)
	}
}

func TestEffectiveLimits(t *testing.T) {
	s := open(t)
	all := []int64{}
	p := must[int64](t)(s.CreatePreset(ctx, Preset{Name: "p", Limits: Limits{
		MaxStreams: new(2), MaxTorrents: new(2), QuotaBytes: new(int64(100)), QuotaPeriod: new(Week), Upstreams: &[]int64{1, 2},
	}}))
	pNoUp := must[int64](t)(s.CreatePreset(ctx, Preset{Name: "q", Limits: Limits{QuotaBytes: new(int64(5))}}))

	cases := []struct {
		name string
		user User
		want Limits
	}{
		{"no preset, no overrides: unlimited", User{}, Limits{}},
		{"preset only", User{PresetID: &p}, Limits{MaxStreams: new(2), MaxTorrents: new(2), QuotaBytes: new(int64(100)), QuotaPeriod: new(Week), Upstreams: &[]int64{1, 2}}},
		{"user overrides some fields", User{PresetID: &p, Limits: Limits{MaxStreams: new(5), BandwidthMbps: new(8.0), QuotaBytes: new(int64(7))}},
			Limits{MaxStreams: new(5), MaxTorrents: new(2), BandwidthMbps: new(8.0), QuotaBytes: new(int64(7)), QuotaPeriod: new(Week), Upstreams: &[]int64{1, 2}}},
		{"empty upstream list lifts the preset's restriction", User{PresetID: &p, Limits: Limits{Upstreams: &all}},
			Limits{MaxStreams: new(2), MaxTorrents: new(2), QuotaBytes: new(int64(100)), QuotaPeriod: new(Week), Upstreams: &all}},
		{"user subset replaces the preset's", User{PresetID: &p, Limits: Limits{Upstreams: &[]int64{3}}},
			Limits{MaxStreams: new(2), MaxTorrents: new(2), QuotaBytes: new(int64(100)), QuotaPeriod: new(Week), Upstreams: &[]int64{3}}},
		{"quota without period defaults to month", User{PresetID: &pNoUp}, Limits{QuotaBytes: new(int64(5)), QuotaPeriod: new(Month)}},
		{"user subset without preset", User{Limits: Limits{Upstreams: &[]int64{4}}}, Limits{Upstreams: &[]int64{4}}},
	}
	for _, c := range cases {
		got := must[Limits](t)(s.EffectiveLimits(ctx, c.user))
		if !limitsEqual(got, c.want) {
			t.Errorf("%s: got %s, want %s", c.name, fmtLimits(got), fmtLimits(c.want))
		}
	}
	// nil Upstreams all the way down means every upstream; an empty list is distinguishable but means the same.
	if got := must[Limits](t)(s.EffectiveLimits(ctx, User{PresetID: &pNoUp})); got.Upstreams != nil {
		t.Errorf("inherited Upstreams = %v, want nil", *got.Upstreams)
	}
}

func limitsEqual(a, b Limits) bool {
	return eqPtr(a.MaxStreams, b.MaxStreams) && eqPtr(a.MaxTorrents, b.MaxTorrents) && eqPtr(a.BandwidthMbps, b.BandwidthMbps) &&
		eqPtr(a.QuotaBytes, b.QuotaBytes) && eqPtr(a.QuotaPeriod, b.QuotaPeriod) &&
		(a.Upstreams == nil) == (b.Upstreams == nil) && (a.Upstreams == nil || slices.Equal(*a.Upstreams, *b.Upstreams))
}

func eqPtr[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func fmtLimits(l Limits) string {
	b, _ := json.Marshal(l)
	return string(b)
}

func TestInvites(t *testing.T) {
	s := open(t)
	now := time.UnixMilli(time.Now().UnixMilli())
	week := now.Add(7 * 24 * time.Hour)
	u := must[User](t)(s.CreateUser(ctx, User{Name: "Anne", InviteExpiresAt: &week, CreatedAt: now}))
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`).MatchString(u.InviteCode) || !u.InviteExpiresAt.Equal(week) || u.Joined() {
		t.Fatalf("CreateUser() = %+v", u)
	}
	if got := must[User](t)(s.UserByInviteCode(ctx, u.InviteCode)); got.ID != u.ID {
		t.Errorf("UserByInviteCode() = %+v", got)
	}
	if _, err := s.UserByInviteCode(ctx, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("UserByInviteCode(\"\") = %v", err)
	}

	// Accepting is single use and keeps the token.
	joined := must[User](t)(s.AcceptInvite(ctx, u.InviteCode, now.Add(time.Minute)))
	if joined.ID != u.ID || joined.InviteCode != "" || joined.InviteExpiresAt != nil || joined.JoinedAt == nil ||
		!joined.JoinedAt.Equal(now.Add(time.Minute)) || joined.Token != u.Token {
		t.Errorf("AcceptInvite() = %+v", joined)
	}
	if _, err := s.AcceptInvite(ctx, u.InviteCode, now); !errors.Is(err, ErrNotFound) {
		t.Errorf("second AcceptInvite of the same code: %v", err)
	}
	if _, err := s.AcceptInvite(ctx, "no-such-code", now); !errors.Is(err, ErrNotFound) {
		t.Errorf("AcceptInvite(unknown) = %v", err)
	}

	// A new link for a joined user replaces the old one; accepting it keeps the first JoinedAt.
	first := must[string](t)(s.NewInvite(ctx, u.ID, nil))
	second := must[string](t)(s.NewInvite(ctx, u.ID, nil))
	if first == second || len(second) != 22 {
		t.Fatalf("NewInvite() codes %q, %q", first, second)
	}
	if _, err := s.AcceptInvite(ctx, first, now); !errors.Is(err, ErrNotFound) {
		t.Errorf("AcceptInvite of a replaced code: %v", err)
	}
	again := must[User](t)(s.AcceptInvite(ctx, second, now.Add(time.Hour)))
	if !again.JoinedAt.Equal(*joined.JoinedAt) {
		t.Errorf("re-accepted JoinedAt = %v, want first %v", again.JoinedAt, joined.JoinedAt)
	}
	if _, err := s.NewInvite(ctx, 999, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("NewInvite(unknown user) = %v", err)
	}

	// Expired links, disabled and expired accounts can't accept; the code stays for the admin to see.
	late := must[User](t)(s.CreateUser(ctx, User{Name: "late", InviteExpiresAt: &week}))
	if _, err := s.AcceptInvite(ctx, late.InviteCode, week); !errors.Is(err, ErrInviteUnusable) {
		t.Errorf("AcceptInvite at expiry: %v", err)
	}
	must[User](t)(s.AcceptInvite(ctx, late.InviteCode, week.Add(-time.Second)))
	off := must[User](t)(s.CreateUser(ctx, User{Name: "off", Disabled: true}))
	if _, err := s.AcceptInvite(ctx, off.InviteCode, now); !errors.Is(err, ErrInviteUnusable) {
		t.Errorf("AcceptInvite for a disabled user: %v", err)
	}
	if got := must[User](t)(s.User(ctx, off.ID)); got.InviteCode != off.InviteCode || got.Joined() {
		t.Errorf("refused acceptance changed the user: %+v", got)
	}
	gone := must[User](t)(s.CreateUser(ctx, User{Name: "gone", ExpiresAt: &now}))
	if _, err := s.AcceptInvite(ctx, gone.InviteCode, now); !errors.Is(err, ErrInviteUnusable) {
		t.Errorf("AcceptInvite for an expired account: %v", err)
	}
}

func TestConcurrentAcceptanceSucceedsOnce(t *testing.T) {
	s := open(t)
	u := must[User](t)(s.CreateUser(ctx, User{Name: "racer"}))
	const tries = 20
	var wg sync.WaitGroup
	errs := make(chan error, tries)
	for range tries {
		wg.Go(func() {
			_, err := s.AcceptInvite(ctx, u.InviteCode, time.Now())
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	ok := 0
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, ErrNotFound):
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 {
		t.Errorf("%d acceptances succeeded, want 1", ok)
	}
}

func TestPeriodStart(t *testing.T) {
	loc := time.Local
	now := time.Date(2026, 12, 10, 15, 4, 5, 0, loc) // a Thursday
	cases := map[Period]time.Time{
		Day:   time.Date(2026, 12, 10, 0, 0, 0, 0, loc),
		Week:  time.Date(2026, 12, 7, 0, 0, 0, 0, loc),
		Month: time.Date(2026, 12, 1, 0, 0, 0, 0, loc),
		"":    time.Date(2026, 12, 1, 0, 0, 0, 0, loc),
	}
	for p, want := range cases {
		if got := PeriodStart(p, now); !got.Equal(want) {
			t.Errorf("PeriodStart(%q) = %v, want %v", p, got, want)
		}
	}
	sunday := time.Date(2026, 12, 13, 23, 0, 0, 0, loc)
	monday := time.Date(2026, 12, 14, 0, 0, 0, 0, loc)
	if got := PeriodStart(Week, sunday); !got.Equal(time.Date(2026, 12, 7, 0, 0, 0, 0, loc)) {
		t.Errorf("week of a Sunday starts %v", got)
	}
	if got := PeriodStart(Week, monday); !got.Equal(monday) {
		t.Errorf("week of a Monday starts %v", got)
	}
	if got := PeriodStart(Week, time.Date(2027, 1, 2, 12, 0, 0, 0, loc)); !got.Equal(time.Date(2026, 12, 28, 0, 0, 0, 0, loc)) {
		t.Errorf("week across a year boundary starts %v", got)
	}
}

func TestUsageAcrossPeriods(t *testing.T) {
	s := open(t)
	a := must[User](t)(s.CreateUser(ctx, User{Name: "a"}))
	b := must[User](t)(s.CreateUser(ctx, User{Name: "b"}))
	loc := time.Local
	lastMonth := time.Date(2026, 11, 30, 23, 59, 0, 0, loc)
	firstOfMonth := time.Date(2026, 12, 1, 0, 0, 1, 0, loc)
	sunday := time.Date(2026, 12, 6, 22, 0, 0, 0, loc)
	monday := time.Date(2026, 12, 7, 9, 0, 0, 0, loc)
	now := time.Date(2026, 12, 8, 20, 0, 0, 0, loc)

	check(t, s.AddUsage(ctx, a.ID, lastMonth, 1000))
	check(t, s.AddUsage(ctx, a.ID, firstOfMonth, 100))
	check(t, s.AddUsage(ctx, a.ID, sunday, 10))
	check(t, s.AddUsage(ctx, a.ID, monday, 1))
	check(t, s.AddUsage(ctx, a.ID, monday.Add(time.Hour), 2)) // same day: accumulates
	check(t, s.AddUsage(ctx, a.ID, now, 4))
	check(t, s.AddUsage(ctx, b.ID, now, 7))

	for p, want := range map[Period]int64{Day: 4, Week: 7, Month: 117} {
		if got := must[int64](t)(s.UsageSince(ctx, a.ID, PeriodStart(p, now))); got != want {
			t.Errorf("usage this %s = %d, want %d", p, got, want)
		}
	}
	if got := must[map[int64]int64](t)(s.UsageByUser(ctx, PeriodStart(Week, now))); len(got) != 2 || got[a.ID] != 7 || got[b.ID] != 7 {
		t.Errorf("UsageByUser(week) = %v", got)
	}
}

func TestUpstreams(t *testing.T) {
	s := open(t)
	a := must[Upstream](t)(s.CreateUpstream(ctx, Upstream{URL: "https://torrentio.strem.fun/manifest.json", Enabled: true}))
	b := must[Upstream](t)(s.CreateUpstream(ctx, Upstream{URL: "https://comet.example/manifest.json", Label: "Comet", Enabled: true}))
	c := must[Upstream](t)(s.CreateUpstream(ctx, Upstream{URL: "https://c.example/manifest.json"}))
	if a.Position != 0 || b.Position != 1 || c.Position != 2 || a.ID == 0 || a.CreatedAt.IsZero() || c.Enabled {
		t.Errorf("created = %+v %+v %+v", a, b, c)
	}
	check(t, s.ReorderUpstreams(ctx, []int64{c.ID, a.ID, b.ID}))
	if ids := upstreamIDs(must[[]Upstream](t)(s.ListUpstreams(ctx))); !slices.Equal(ids, []int64{c.ID, a.ID, b.ID}) {
		t.Errorf("after reorder: %v", ids)
	}
	if err := s.ReorderUpstreams(ctx, []int64{a.ID, c.ID, 999}); !errors.Is(err, ErrNotFound) {
		t.Errorf("reorder with unknown id = %v", err)
	}
	if ids := upstreamIDs(must[[]Upstream](t)(s.ListUpstreams(ctx))); !slices.Equal(ids, []int64{c.ID, a.ID, b.ID}) {
		t.Errorf("failed reorder changed the order: %v", ids)
	}
	c.Enabled, c.Label, c.URL = true, "C", "https://c2.example/manifest.json"
	check(t, s.UpdateUpstream(ctx, c))
	check(t, s.DeleteUpstream(ctx, a.ID))
	list := must[[]Upstream](t)(s.ListUpstreams(ctx))
	if len(list) != 2 || list[0].URL != c.URL || !list[0].Enabled || list[0].Label != "C" {
		t.Errorf("ListUpstreams() = %+v", list)
	}
	if d := must[Upstream](t)(s.CreateUpstream(ctx, Upstream{URL: "https://d.example/manifest.json"})); d.Position != 3 {
		t.Errorf("new upstream position = %d, want after the rest", d.Position)
	}
}

func upstreamIDs(us []Upstream) []int64 {
	var ids []int64
	for _, u := range us {
		ids = append(ids, u.ID)
	}
	return ids
}

func TestPlaybacksAndBreakdowns(t *testing.T) {
	s := open(t)
	anne := must[User](t)(s.CreateUser(ctx, User{Name: "Anne"}))
	jack := must[User](t)(s.CreateUser(ctx, User{Name: "Jack"}))
	torrentio := must[Upstream](t)(s.CreateUpstream(ctx, Upstream{URL: "https://torrentio.strem.fun/opts/manifest.json"}))
	comet := must[Upstream](t)(s.CreateUpstream(ctx, Upstream{URL: "https://comet.example/manifest.json", Label: "Comet"}))
	gone := must[Upstream](t)(s.CreateUpstream(ctx, Upstream{URL: "https://gone.example/manifest.json"}))
	base := time.UnixMilli(time.Now().Add(-time.Hour).UnixMilli())
	add := func(u User, up *int64, name string, minute int, bytes int64, firstByte time.Duration, stalls int) {
		t.Helper()
		start := base.Add(time.Duration(minute) * time.Minute)
		check(t, s.AddPlayback(ctx, Playback{UserID: u.ID, UpstreamID: up, InfoHash: name, TorrentName: name, FileName: fmt.Sprintf("%s %d.mkv", name, minute),
			StartedAt: start, EndedAt: start.Add(time.Minute), BytesSent: bytes, FirstByte: firstByte, Stalls: stalls,
			Stalled: time.Second, ClientIP: "10.0.0.1", UserAgent: "Stremio"}))
	}
	add(anne, &torrentio.ID, "Treasure Island", 0, 100, 0, 0) // never started playing: excluded from the average
	add(anne, &torrentio.ID, "Treasure Island", 1, 300, 2*time.Second, 1)
	add(jack, &comet.ID, "Treasure Island", 2, 50, 4*time.Second, 2)
	add(jack, &gone.ID, "Black Sails", 3, 500, time.Second, 0)
	add(jack, nil, "Black Sails", 4, 5, time.Second, 0)
	add(anne, new(int64(999)), "Old", -120, 1, time.Second, 0) // before the window; unknown upstream id
	check(t, s.DeleteUpstream(ctx, gone.ID))

	ps := must[[]Playback](t)(s.ListPlaybacks(ctx, PlaybackFilter{Since: base}))
	if len(ps) != 5 || ps[0].TorrentName != "Black Sails" || ps[0].UserName != "Jack" || ps[0].UpstreamID != nil ||
		ps[4].FirstByte != 0 || ps[3].FirstByte != 2*time.Second || ps[3].Stalled != time.Second || ps[3].ClientIP != "10.0.0.1" ||
		!ps[3].StartedAt.Equal(base.Add(time.Minute)) {
		t.Errorf("ListPlaybacks() = %+v", ps)
	}
	page := must[[]Playback](t)(s.ListPlaybacks(ctx, PlaybackFilter{UserID: &anne.ID, Limit: 2, Offset: 1}))
	if len(page) != 2 || page[0].BytesSent != 100 || page[1].TorrentName != "Old" {
		t.Errorf("ListPlaybacks(anne, page 2) = %+v", page)
	}

	byUser := must[[]Breakdown](t)(s.BreakdownByUser(ctx, base))
	wantUser := []Breakdown{
		{ID: jack.ID, Key: "Jack", Plays: 3, Bytes: 555, AvgFirstByte: 2 * time.Second, Stalls: 2},
		{ID: anne.ID, Key: "Anne", Plays: 2, Bytes: 400, AvgFirstByte: 2 * time.Second, Stalls: 1},
	}
	if !slices.Equal(byUser, wantUser) {
		t.Errorf("BreakdownByUser() = %+v, want %+v", byUser, wantUser)
	}
	byUp := must[[]Breakdown](t)(s.BreakdownByUpstream(ctx, base))
	wantUp := []Breakdown{
		{ID: 0, Key: UnknownUpstream, Plays: 2, Bytes: 505, AvgFirstByte: time.Second},
		{ID: torrentio.ID, Key: "torrentio.strem.fun", Plays: 2, Bytes: 400, AvgFirstByte: 2 * time.Second, Stalls: 1},
		{ID: comet.ID, Key: "Comet", Plays: 1, Bytes: 50, AvgFirstByte: 4 * time.Second, Stalls: 2},
	}
	if !slices.Equal(byUp, wantUp) {
		t.Errorf("BreakdownByUpstream() = %+v, want %+v", byUp, wantUp)
	}
	byTitle := must[[]Breakdown](t)(s.BreakdownByTitle(ctx, base, 1))
	if want := []Breakdown{{Key: "Black Sails", Plays: 2, Bytes: 505, AvgFirstByte: time.Second}}; !slices.Equal(byTitle, want) {
		t.Errorf("BreakdownByTitle(limit 1) = %+v, want %+v", byTitle, want)
	}
	if n := len(must[[]Breakdown](t)(s.BreakdownByTitle(ctx, time.Time{}, 0))); n != 3 {
		t.Errorf("BreakdownByTitle(all) = %d titles, want 3", n)
	}

	check(t, s.PrunePlaybacks(ctx, base))
	if n := len(must[[]Playback](t)(s.ListPlaybacks(ctx, PlaybackFilter{}))); n != 5 {
		t.Errorf("%d playbacks after prune, want 5", n)
	}
}

func TestAddPlaybackContinuesTheSameViewing(t *testing.T) {
	s := open(t)
	anne := must[User](t)(s.CreateUser(ctx, User{Name: "Anne"}))
	jack := must[User](t)(s.CreateUser(ctx, User{Name: "Jack"}))
	base := time.UnixMilli(time.Now().Add(-5 * time.Hour).UnixMilli())
	at := func(minute int) time.Time { return base.Add(time.Duration(minute) * time.Minute) }
	add := func(u User, file string, from, to int) {
		t.Helper()
		check(t, s.AddPlayback(ctx, Playback{UserID: u.ID, InfoHash: "h", FileName: file, StartedAt: at(from), EndedAt: at(to),
			BytesSent: 100, FirstByte: time.Duration(from+1) * time.Second, Stalls: 1, Stalled: time.Second}))
	}
	add(anne, "e1", 0, 10)
	add(jack, "e1", 12, 13) // someone else
	add(anne, "e2", 14, 15) // another file
	add(anne, "e1", 40, 50) // 30 minutes later: the same viewing
	add(anne, "e1", 81, 90) // 31 minutes later: a new one

	ps := must[[]Playback](t)(s.ListPlaybacks(ctx, PlaybackFilter{UserID: &anne.ID}))
	if len(ps) != 3 || ps[0].BytesSent != 100 || ps[1].FileName != "e2" {
		t.Fatalf("Anne's playbacks = %+v", ps)
	}
	if p := ps[2]; !p.StartedAt.Equal(at(0)) || !p.EndedAt.Equal(at(50)) || p.BytesSent != 200 || p.Stalls != 2 ||
		p.Stalled != 2*time.Second || p.FirstByte != time.Second {
		t.Errorf("continued playback = %+v", p)
	}
	if n := len(must[[]Playback](t)(s.ListPlaybacks(ctx, PlaybackFilter{UserID: &jack.ID}))); n != 1 {
		t.Errorf("Jack has %d playbacks, want 1", n)
	}
}

func TestMigrationMergesSplitPlaybacks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plunder.db")
	db := must[*sql.DB](t)(sql.Open("sqlite", path))
	must[sql.Result](t)(db.ExecContext(ctx, schemaV1+`PRAGMA user_version = 1;
		INSERT INTO users (id, name, token, notes, limits, created_at) VALUES (1, 'Anne', 'a', '', '{}', 0), (2, 'Jack', 'b', '', '{}', 0);`))
	add := func(id, user int, file string, from, to int) {
		t.Helper()
		must[sql.Result](t)(db.ExecContext(ctx, `INSERT INTO playbacks VALUES (?, ?, NULL, 'h', 't', ?, ?, ?, 100, ?, 1, 10, '', '')`,
			id, user, file, from*60000, to*60000, id))
	}
	add(1, 1, "e1", 0, 60)
	add(2, 1, "e1", 5, 10) // overlaps the first
	add(3, 2, "e1", 61, 62)
	add(4, 1, "e2", 61, 62)
	add(5, 1, "e1", 90, 95)   // 30 minutes after the first ended
	add(6, 1, "e1", 126, 130) // 31 minutes later
	add(7, 1, "e1", 131, 140)
	check(t, db.Close())

	s := must[*Store](t)(Open(path))
	defer s.Close()
	type play struct{ id, from, to, bytes, firstByte, stalls, stalled int64 }
	var got []play
	for _, p := range must[[]Playback](t)(s.ListPlaybacks(ctx, PlaybackFilter{})) {
		got = append(got, play{p.ID, p.StartedAt.UnixMilli() / 60000, p.EndedAt.UnixMilli() / 60000, p.BytesSent,
			int64(p.FirstByte), int64(p.Stalls), int64(p.Stalled)})
	}
	want := []play{{6, 126, 140, 200, 6, 2, 20}, {4, 61, 62, 100, 4, 1, 10}, {3, 61, 62, 100, 3, 1, 10}, {1, 0, 95, 300, 1, 3, 30}}
	if !slices.Equal(got, want) {
		t.Errorf("merged playbacks = %+v, want %+v", got, want)
	}
}

func TestMetricsBucketing(t *testing.T) {
	s := open(t)
	// On the hour, so the hourly check after pruning never sees the samples split across two hours.
	since := time.UnixMilli(time.Now().Add(-2 * time.Hour).Truncate(time.Hour).UnixMilli())
	sample := func(minute int, down int64, streams, stalls int, firstByte time.Duration) {
		t.Helper()
		m := MetricSample{At: since.Add(time.Duration(minute) * time.Minute), DownBytes: down, UpBytes: down / 2, ServedBytes: down,
			Streams: streams, Torrents: streams, Peers: streams * 10, CacheBytes: int64(streams) << 20, Stalls: stalls}
		if firstByte > 0 {
			m.FirstByteSum, m.FirstByteCount = firstByte, 1
		}
		check(t, s.AddMetric(ctx, m))
	}
	sample(-1, 999, 9, 9, 0) // before since: excluded
	sample(0, 10, 1, 0, time.Second)
	sample(1, 20, 3, 1, 0)
	sample(4, 30, 2, 0, 3*time.Second)
	sample(5, 40, 1, 2, 0) // second bucket
	sample(14, 50, 4, 0, time.Second)

	got := must[[]MetricSample](t)(s.Metrics(ctx, since, 5*time.Minute))
	want := []MetricSample{
		{At: since, DownBytes: 60, UpBytes: 30, ServedBytes: 60, Streams: 3, Torrents: 3, Peers: 30, CacheBytes: 3 << 20,
			FirstByteSum: 4 * time.Second, FirstByteCount: 2, Stalls: 1},
		{At: since.Add(5 * time.Minute), DownBytes: 40, UpBytes: 20, ServedBytes: 40, Streams: 1, Torrents: 1, Peers: 10, CacheBytes: 1 << 20, Stalls: 2},
		{At: since.Add(10 * time.Minute), DownBytes: 50, UpBytes: 25, ServedBytes: 50, Streams: 4, Torrents: 4, Peers: 40, CacheBytes: 4 << 20,
			FirstByteSum: time.Second, FirstByteCount: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("Metrics() = %+v, want %+v", got, want)
	}
	for i := range want {
		if !got[i].At.Equal(want[i].At) {
			t.Errorf("bucket %d at %v, want %v", i, got[i].At, want[i].At)
		}
		got[i].At = want[i].At
		if got[i] != want[i] {
			t.Errorf("bucket %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	check(t, s.PruneMetrics(ctx, since.Add(5*time.Minute)))
	if got := must[[]MetricSample](t)(s.Metrics(ctx, time.Time{}, time.Hour)); len(got) != 1 || got[0].DownBytes != 90 {
		t.Errorf("after prune: %+v", got)
	}
	if _, err := s.Metrics(ctx, since, 0); err == nil {
		t.Error("Metrics with a zero step should fail")
	}
}
