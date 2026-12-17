package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"plunder/internal/settings"
)

// Backup is what the admin has set up: the settings, presets, users and upstreams. The admin login,
// sessions and history are not part of it. Its JSON form is the backup file, so the JSON tags of
// Preset, User and Upstream are part of the file format.
type Backup struct {
	Version   int               `json:"version"`
	CreatedAt time.Time         `json:"createdAt"`
	Settings  settings.Settings `json:"settings"`
	Presets   []Preset          `json:"presets,omitempty"`
	Users     []User            `json:"users,omitempty"`
	Upstreams []Upstream        `json:"upstreams,omitempty"`
}

// backupVersion is the file format's version. Raise it for a change that an older Plunder would
// misread, and keep reading the older versions.
const backupVersion = 1

// Backup returns the current settings, presets, users and upstreams as of one moment.
func (s *Store) Backup(ctx context.Context) (Backup, error) {
	b := Backup{Version: backupVersion, CreatedAt: time.Now().Truncate(time.Second)}
	err := s.tx(ctx, func(tx *sql.Tx) (err error) {
		if b.Settings, err = loadSettings(ctx, tx); err != nil {
			return err
		}
		if b.Presets, err = listPresets(ctx, tx); err != nil {
			return err
		}
		if b.Users, err = listUsers(ctx, tx); err != nil {
			return err
		}
		b.Upstreams, err = listUpstreams(ctx, tx)
		return err
	})
	return b, err
}

// ParseBackup reads a backup file and checks that Restore can take it. Its errors are worded for
// the admin.
func ParseBackup(data []byte) (Backup, error) {
	// Like the stored settings, a file from before a setting existed takes that setting's default.
	b := Backup{Settings: settings.Defaults()}
	if err := json.Unmarshal(data, &b); err != nil || b.Version < 1 {
		return Backup{}, errors.New("this isn't a Plunder backup file")
	}
	if b.Version > backupVersion {
		return Backup{}, errors.New("this backup was made by a newer Plunder; update Plunder, then restore it")
	}
	if err := b.validate(); err != nil {
		return Backup{}, err
	}
	return b, nil
}

var tokenPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// validate reports the first thing in b that the database would refuse or that would break a
// user's links.
func (b Backup) validate() error {
	if err := b.Settings.Validate(); err != nil {
		return fmt.Errorf("its settings are invalid: %s", strings.ReplaceAll(err.Error(), "\n", "; "))
	}
	presets, defaults := map[int64]bool{}, 0
	for _, p := range b.Presets {
		if p.ID < 1 || !first(presets, p.ID) {
			return fmt.Errorf("preset %q has a missing or repeated id", p.Name)
		}
		if p.IsDefault {
			defaults++
		}
	}
	if defaults > 1 {
		return errors.New("more than one preset is marked as the default")
	}
	upstreams := map[int64]bool{}
	for _, u := range b.Upstreams {
		if u.ID < 1 || !first(upstreams, u.ID) {
			return fmt.Errorf("upstream %q has a missing or repeated id", u.URL)
		}
	}
	users, tokens, invites := map[int64]bool{}, map[string]bool{}, map[string]bool{}
	for _, u := range b.Users {
		switch {
		case u.ID < 1 || !first(users, u.ID):
			return fmt.Errorf("user %q has a missing or repeated id", u.Name)
		case !tokenPattern.MatchString(u.Token) || !first(tokens, u.Token):
			return fmt.Errorf("user %q has a missing, malformed or repeated token", u.Name)
		case u.InviteCode != "" && !first(invites, u.InviteCode):
			return fmt.Errorf("user %q has another user's invite code", u.Name)
		case u.PresetID != nil && !presets[*u.PresetID]:
			return fmt.Errorf("user %q has a preset that the backup doesn't hold", u.Name)
		}
	}
	return nil
}

// first reports whether k is new to seen, and adds it.
func first[K comparable](seen map[K]bool, k K) bool {
	if seen[k] {
		return false
	}
	seen[k] = true
	return true
}

// Restore replaces the settings, presets, users and upstreams with b's, all or nothing. A user
// that b also holds keeps their usage, playbacks and last-seen time, and an upstream its playbacks;
// every other user is deleted along with their history.
func (s *Store) Restore(ctx context.Context, b Backup) error {
	if err := b.validate(); err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := saveSettings(ctx, tx, b.Settings); err != nil {
			return err
		}

		rows := make([]row, len(b.Presets))
		for i, p := range b.Presets {
			limits, err := json.Marshal(p.Limits)
			if err != nil {
				return err
			}
			rows[i] = row{p.ID, p.CreatedAt, []any{p.Name, limits, p.IsDefault}}
		}
		// The default may move to a preset that is written before the current default gives it up.
		if _, err := tx.ExecContext(ctx, "UPDATE presets SET is_default = 0 WHERE is_default"); err != nil {
			return err
		}
		if err := replaceRows(ctx, tx, "presets", "name, limits, is_default", rows); err != nil {
			return err
		}

		rows = make([]row, len(b.Upstreams))
		for i, u := range b.Upstreams {
			rows[i] = row{u.ID, u.CreatedAt, []any{u.URL, u.Label, u.Enabled, u.Position}}
		}
		if err := replaceRows(ctx, tx, "upstreams", "url, label, enabled, position", rows); err != nil {
			return err
		}

		// Users come last: they refer to presets.
		rows = make([]row, len(b.Users))
		for i, u := range b.Users {
			limits, err := json.Marshal(u.Limits)
			if err != nil {
				return err
			}
			rows[i] = row{u.ID, u.CreatedAt, []any{u.Name, u.Token, u.Disabled, nullMS(u.ExpiresAt), u.Notes, u.PresetID, limits,
				sql.NullString{String: u.InviteCode, Valid: u.InviteCode != ""}, nullMS(u.InviteExpiresAt), nullMS(u.JoinedAt)}}
		}
		return replaceRows(ctx, tx, "users",
			"name, token, disabled, expires_at, notes, preset_id, limits, invite_code, invite_expires_at, joined_at", rows)
	})
}

// row is one table row of a backup: the id and creation time that identify it, and the values of
// its other columns.
type row struct {
	id      int64
	created time.Time
	vals    []any
}

// replaceRows makes table hold exactly rows, whose vals are the columns named in cols. A row that
// is there already with the same id and creation time is the same row: it is updated in place, so
// whatever refers to it stays. Everything else is deleted first, including a row that only shares
// its id with one of rows: the backup then comes from another server, and that row's history must
// not pass to a stranger.
func replaceRows(ctx context.Context, tx *sql.Tx, table, cols string, rows []row) error {
	keep := make([][2]int64, len(rows))
	for i, r := range rows {
		keep[i] = [2]int64{r.id, ms(r.created)}
	}
	pairs, err := json.Marshal(keep)
	if err != nil {
		return err
	}
	// json_each has an id column of its own, hence the qualified names.
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %[1]s WHERE NOT EXISTS (
		SELECT 1 FROM json_each(?) AS kept WHERE kept.value ->> 0 = %[1]s.id AND kept.value ->> 1 = %[1]s.created_at)`, table),
		string(pairs))
	if err != nil {
		return err
	}

	names := strings.Split(cols, ", ")
	set := make([]string, len(names))
	for i, c := range names {
		set[i] = c + " = excluded." + c
	}
	upsert := fmt.Sprintf("INSERT INTO %s (id, created_at, %s) VALUES (?, ?%s) ON CONFLICT (id) DO UPDATE SET %s",
		table, cols, strings.Repeat(", ?", len(names)), strings.Join(set, ", "))
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx, upsert, append([]any{r.id, ms(r.created)}, r.vals...)...); err != nil {
			return err
		}
	}
	return nil
}
