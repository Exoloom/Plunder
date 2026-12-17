package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"plunder/internal/settings"
)

// backupFile is the backup of s as the file the admin downloads, without the time it was made.
func backupFile(t *testing.T, s *Store) string {
	t.Helper()
	b := must[Backup](t)(s.Backup(ctx))
	b.CreatedAt = time.Time{}
	data, err := json.Marshal(b)
	check(t, err)
	return string(data)
}

func TestBackupRestoresOntoAnotherServer(t *testing.T) {
	src := open(t)
	st := settings.Defaults()
	st.BaseURL = "https://plunder.example"
	st.GluetunAPIKey = "key"
	check(t, src.SaveSettings(ctx, st))
	pid := must[int64](t)(src.CreatePreset(ctx, Preset{Name: "Friends", IsDefault: true, Limits: Limits{MaxStreams: new(2)}}))
	must[int64](t)(src.CreatePreset(ctx, Preset{Name: "Guests"}))
	up := must[Upstream](t)(src.CreateUpstream(ctx, Upstream{URL: "https://a.example/key/manifest.json", Label: "A", Enabled: true}))
	must[Upstream](t)(src.CreateUpstream(ctx, Upstream{URL: "https://b.example/manifest.json"}))
	exp := time.Now().Add(48 * time.Hour)
	mia := must[User](t)(src.CreateUser(ctx, User{Name: "Mia", PresetID: &pid, Notes: "n", ExpiresAt: &exp,
		Limits: Limits{Upstreams: &[]int64{up.ID}}}))
	ada := must[User](t)(src.CreateUser(ctx, User{Name: "Ada"}))
	ada = must[User](t)(src.AcceptInvite(ctx, ada.InviteCode, time.Now()))
	must[User](t)(src.CreateUser(ctx, User{Name: "Eli", Disabled: true}))
	check(t, src.TouchUser(ctx, mia.ID, time.Now()))

	file := backupFile(t, src)
	if strings.Contains(file, "lastSeen") || !strings.Contains(file, mia.Token) {
		t.Fatalf("backup file: %s", file)
	}
	dst := open(t)
	// What a new server has after setup and a first try: rows of its own under the same ids.
	earlier := time.Now().Add(-time.Hour)
	test := must[User](t)(dst.CreateUser(ctx, User{Name: "test", CreatedAt: earlier}))
	check(t, dst.AddUsage(ctx, test.ID, earlier, 100))
	must[Upstream](t)(dst.CreateUpstream(ctx, Upstream{URL: "https://other.example/manifest.json", Enabled: true, CreatedAt: earlier}))
	check(t, dst.Restore(ctx, must[Backup](t)(ParseBackup([]byte(file)))))
	if got := backupFile(t, dst); got != file {
		t.Fatalf("after restoring:\n%s\nwant:\n%s", got, file)
	}
	if usage := must[map[int64]int64](t)(dst.UsageByUser(ctx, time.Time{})); len(usage) != 0 {
		t.Errorf("the replaced user's usage passed to a restored user: %v", usage)
	}

	got := must[User](t)(dst.UserByToken(ctx, mia.Token))
	if l := must[Limits](t)(dst.EffectiveLimits(ctx, got)); l.MaxStreams == nil || *l.MaxStreams != 2 || got.LastSeen != nil {
		t.Errorf("restored user %+v with limits %+v", got, l)
	}
	if p := must[Preset](t)(dst.DefaultPreset(ctx)); p.Name != "Friends" {
		t.Errorf("default preset = %+v", p)
	}
	// An open invite still works, and a used one stays used.
	if u, err := dst.AcceptInvite(ctx, mia.InviteCode, time.Now()); err != nil || u.ID != mia.ID {
		t.Errorf("accepting a restored invite = %+v, %v", u, err)
	}
	if u := must[User](t)(dst.User(ctx, ada.ID)); !u.Joined() || u.InviteCode != "" {
		t.Errorf("restored member = %+v", u)
	}
}

func TestRestoreKeepsHistoryOfTheSameUser(t *testing.T) {
	s := open(t)
	day := func(n int) time.Time { return time.Date(2026, 1, n, 12, 0, 0, 0, time.Local) }
	one := must[int64](t)(s.CreatePreset(ctx, Preset{Name: "one", IsDefault: true}))
	two := must[int64](t)(s.CreatePreset(ctx, Preset{Name: "two"}))
	up := must[Upstream](t)(s.CreateUpstream(ctx, Upstream{URL: "https://a.example/manifest.json", Enabled: true}))
	kept := must[User](t)(s.CreateUser(ctx, User{Name: "kept", PresetID: &one, CreatedAt: day(1)}))
	gone := must[User](t)(s.CreateUser(ctx, User{Name: "gone", CreatedAt: day(2)}))
	b := must[Backup](t)(s.Backup(ctx))

	// Since the backup: history, edits, and a new user who got the id of a deleted one.
	seen := time.UnixMilli(day(5).UnixMilli())
	check(t, s.TouchUser(ctx, kept.ID, seen))
	check(t, s.DeleteUser(ctx, gone.ID))
	added := must[User](t)(s.CreateUser(ctx, User{Name: "added", CreatedAt: day(3)}))
	if added.ID != gone.ID {
		t.Fatalf("the new user got id %d, want the deleted user's %d", added.ID, gone.ID)
	}
	for _, id := range []int64{kept.ID, added.ID} {
		check(t, s.AddUsage(ctx, id, day(5), 100))
		check(t, s.AddPlayback(ctx, Playback{UserID: id, UpstreamID: &up.ID, InfoHash: "h", StartedAt: day(5), EndedAt: day(5)}))
	}
	check(t, s.SetDefaultPreset(ctx, two))
	check(t, s.DeletePreset(ctx, one))
	kept.Name, kept.PresetID = "renamed", nil
	check(t, s.UpdateUser(ctx, kept))
	newToken := must[string](t)(s.RegenerateToken(ctx, kept.ID))
	st := b.Settings
	st.CacheSize = 1 << 30
	check(t, s.SaveSettings(ctx, st))

	check(t, s.Restore(ctx, b))
	if got := must[settings.Settings](t)(s.Settings(ctx)); got != b.Settings {
		t.Errorf("settings = %+v", got)
	}
	if p := must[Preset](t)(s.DefaultPreset(ctx)); p.ID != one {
		t.Errorf("default preset = %+v", p)
	}
	users := must[[]User](t)(s.ListUsers(ctx))
	if len(users) != 2 || users[0].Name != "gone" || users[1].Name != "kept" {
		t.Fatalf("users = %+v", users)
	}
	if u := users[1]; u.Token != kept.Token || u.PresetID == nil || *u.PresetID != one || u.LastSeen == nil || !u.LastSeen.Equal(seen) {
		t.Errorf("kept user = %+v", u)
	}
	if _, err := s.UserByToken(ctx, newToken); err == nil {
		t.Error("a token made after the backup still works")
	}
	// The kept user's history stays; the new user's doesn't pass to whoever has the id in the backup.
	if usage := must[map[int64]int64](t)(s.UsageByUser(ctx, time.Time{})); len(usage) != 1 || usage[kept.ID] != 100 {
		t.Errorf("usage = %v", usage)
	}
	ps := must[[]Playback](t)(s.ListPlaybacks(ctx, PlaybackFilter{}))
	if len(ps) != 1 || ps[0].UserID != kept.ID || ps[0].UpstreamID == nil || *ps[0].UpstreamID != up.ID {
		t.Errorf("playbacks = %+v", ps)
	}

	// An empty backup leaves nothing but the settings.
	check(t, s.Restore(ctx, Backup{Version: backupVersion, Settings: settings.Defaults()}))
	if left := must[Backup](t)(s.Backup(ctx)); len(left.Users)+len(left.Presets)+len(left.Upstreams) != 0 {
		t.Errorf("after restoring an empty backup: %+v", left)
	}
}

func TestParseBackupRefusals(t *testing.T) {
	s := open(t)
	pid := must[int64](t)(s.CreatePreset(ctx, Preset{Name: "p", IsDefault: true}))
	must[int64](t)(s.CreatePreset(ctx, Preset{Name: "q"}))
	must[Upstream](t)(s.CreateUpstream(ctx, Upstream{URL: "https://a.example/manifest.json"}))
	must[User](t)(s.CreateUser(ctx, User{Name: "a", PresetID: &pid}))
	must[User](t)(s.CreateUser(ctx, User{Name: "b"}))
	edited := func(edit func(*Backup)) string {
		b := must[Backup](t)(s.Backup(ctx))
		edit(&b)
		data, err := json.Marshal(b)
		check(t, err)
		return string(data)
	}
	if _, err := ParseBackup([]byte(edited(func(*Backup) {}))); err != nil {
		t.Fatalf("the unedited backup: %v", err)
	}
	// A file from before a setting existed takes that setting's default.
	if b, err := ParseBackup([]byte(`{"version": 1, "settings": {"cacheSize": 1073741824}}`)); err != nil ||
		b.Settings.CacheSize != 1<<30 || b.Settings.LogLevel != settings.Defaults().LogLevel {
		t.Errorf("backup with few settings = %+v, %v", b.Settings, err)
	}

	cases := []struct{ name, file, want string }{
		{"not JSON", "PK\x03\x04", "isn't a Plunder backup"},
		{"other JSON", `{"users": []}`, "isn't a Plunder backup"},
		{"newer format", edited(func(b *Backup) { b.Version++ }), "newer Plunder"},
		{"invalid settings", edited(func(b *Backup) { b.Settings.CacheSize, b.Settings.LogLevel = 1, "loud" }), "Log level must be one of debug, info, warn or error; Cache size must be at least 256 MB"},
		{"two default presets", edited(func(b *Backup) { b.Presets[1].IsDefault = true }), "default"},
		{"repeated preset id", edited(func(b *Backup) { b.Presets[1].ID = b.Presets[0].ID }), `preset "q"`},
		{"upstream without id", edited(func(b *Backup) { b.Upstreams[0].ID = 0 }), "upstream"},
		{"repeated user id", edited(func(b *Backup) { b.Users[1].ID = b.Users[0].ID }), `user "b" has a missing or repeated id`},
		{"malformed token", edited(func(b *Backup) { b.Users[0].Token = "admin" }), `user "a" has a missing, malformed or repeated token`},
		{"shared token", edited(func(b *Backup) { b.Users[1].Token = b.Users[0].Token }), `user "b"`},
		{"shared invite code", edited(func(b *Backup) { b.Users[1].InviteCode = b.Users[0].InviteCode }), "invite code"},
		{"unknown preset", edited(func(b *Backup) { b.Users[1].PresetID = new(int64(99)) }), `user "b" has a preset`},
	}
	before := backupFile(t, s)
	for _, c := range cases {
		if _, err := ParseBackup([]byte(c.file)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: ParseBackup = %v, want an error with %q", c.name, err, c.want)
		}
		// Restore refuses the same content when it gets it without ParseBackup.
		var b Backup
		if json.Unmarshal([]byte(c.file), &b) == nil && b.Version == backupVersion && s.Restore(ctx, b) == nil {
			t.Errorf("%s: Restore took it", c.name)
		}
	}
	if after := backupFile(t, s); after != before {
		t.Errorf("refused backups changed the store:\n%s\nwas:\n%s", after, before)
	}
}
