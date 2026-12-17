package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Preset is a named set of limits users can be assigned. At most one preset is the default, which the
// admin UI preselects for new users.
type Preset struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Limits    Limits    `json:"limits"`
	IsDefault bool      `json:"isDefault,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

const presetCols = "id, name, limits, is_default, created_at"

func scanPreset(r interface{ Scan(...any) error }) (Preset, error) {
	var p Preset
	var limits []byte
	var created int64
	if err := r.Scan(&p.ID, &p.Name, &limits, &p.IsDefault, &created); err != nil {
		return p, err
	}
	p.CreatedAt = time.UnixMilli(created)
	return p, json.Unmarshal(limits, &p.Limits)
}

// ListPresets returns every preset by name.
func (s *Store) ListPresets(ctx context.Context) ([]Preset, error) {
	return listPresets(ctx, s.db)
}

func listPresets(ctx context.Context, q querier) ([]Preset, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+presetCols+" FROM presets ORDER BY name COLLATE NOCASE, id")
	return collect(rows, err, func(r *sql.Rows) (Preset, error) { return scanPreset(r) })
}

func (s *Store) Preset(ctx context.Context, id int64) (Preset, error) {
	return preset(ctx, s.db, id)
}

func preset(ctx context.Context, q querier, id int64) (Preset, error) {
	p, err := scanPreset(q.QueryRowContext(ctx, "SELECT "+presetCols+" FROM presets WHERE id = ?", id))
	return p, notFound(err)
}

// DefaultPreset returns the default preset, or ErrNotFound when none is marked default.
func (s *Store) DefaultPreset(ctx context.Context) (Preset, error) {
	p, err := scanPreset(s.db.QueryRowContext(ctx, "SELECT "+presetCols+" FROM presets WHERE is_default"))
	return p, notFound(err)
}

// CreatePreset stores p; when p.IsDefault it takes the default over from the previous one.
func (s *Store) CreatePreset(ctx context.Context, p Preset) (int64, error) {
	limits, err := json.Marshal(p.Limits)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if p.IsDefault {
			if _, err := tx.ExecContext(ctx, "UPDATE presets SET is_default = 0 WHERE is_default"); err != nil {
				return err
			}
		}
		return tx.QueryRowContext(ctx, "INSERT INTO presets (name, limits, is_default, created_at) VALUES (?, ?, ?, ?) RETURNING id",
			p.Name, limits, p.IsDefault, ms(nowIfZero(p.CreatedAt))).Scan(&id)
	})
	return id, err
}

// UpdatePreset stores everything but CreatedAt; IsDefault set takes the default over, unset clears it.
func (s *Store) UpdatePreset(ctx context.Context, p Preset) error {
	limits, err := json.Marshal(p.Limits)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if p.IsDefault {
			if _, err := tx.ExecContext(ctx, "UPDATE presets SET is_default = 0 WHERE is_default AND id != ?", p.ID); err != nil {
				return err
			}
		}
		return affected(tx.ExecContext(ctx, "UPDATE presets SET name = ?, limits = ?, is_default = ? WHERE id = ?",
			p.Name, limits, p.IsDefault, p.ID))
	})
}

// DeletePreset removes a preset; users that used it are left without one.
func (s *Store) DeletePreset(ctx context.Context, id int64) error {
	return affected(s.db.ExecContext(ctx, "DELETE FROM presets WHERE id = ?", id))
}

// SetDefaultPreset makes id the only default preset, or leaves no default when id is 0.
func (s *Store) SetDefaultPreset(ctx context.Context, id int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE presets SET is_default = 0 WHERE is_default"); err != nil {
			return err
		}
		if id == 0 {
			return nil
		}
		return affected(tx.ExecContext(ctx, "UPDATE presets SET is_default = 1 WHERE id = ?", id))
	})
}

type User struct {
	ID        int64      `json:"id"`
	Name      string     `json:"name"`
	Token     string     `json:"token"` // 32 lowercase hex chars; the secret in the user's addon URLs
	Disabled  bool       `json:"disabled,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	Notes     string     `json:"notes,omitempty"`
	PresetID  *int64     `json:"presetId,omitempty"`
	Limits    Limits     `json:"limits"` // per-user overrides over the preset's
	// InviteCode is the secret in the user's invite link: 22 URL-safe random chars while the link is
	// open, "" once accepted.
	InviteCode      string     `json:"inviteCode,omitempty"`
	InviteExpiresAt *time.Time `json:"inviteExpiresAt,omitempty"` // nil = the open invite link doesn't expire
	JoinedAt        *time.Time `json:"joinedAt,omitempty"`        // first acceptance of an invite; nil = not joined yet
	CreatedAt       time.Time  `json:"createdAt"`
	LastSeen        *time.Time `json:"-"` // history, like usage: not in a backup
}

// Joined reports whether the user has accepted an invite.
func (u User) Joined() bool { return u.JoinedAt != nil }

// InviteUsable reports whether u's invite link can be accepted at now.
func (u User) InviteUsable(now time.Time) bool {
	return u.InviteCode != "" && !u.Disabled && (u.InviteExpiresAt == nil || now.Before(*u.InviteExpiresAt)) &&
		(u.ExpiresAt == nil || now.Before(*u.ExpiresAt))
}

var ErrInviteUnusable = errors.New("invite is no longer valid")

const userCols = "id, name, token, disabled, expires_at, notes, preset_id, limits, invite_code, invite_expires_at, joined_at, created_at, last_seen"

func scanUser(r interface{ Scan(...any) error }) (User, error) {
	var u User
	var expires, inviteExpires, joined, lastSeen sql.NullInt64
	var code sql.NullString
	var limits []byte
	var created int64
	if err := r.Scan(&u.ID, &u.Name, &u.Token, &u.Disabled, &expires, &u.Notes, &u.PresetID, &limits,
		&code, &inviteExpires, &joined, &created, &lastSeen); err != nil {
		return u, err
	}
	u.ExpiresAt, u.LastSeen, u.CreatedAt = fromNullMS(expires), fromNullMS(lastSeen), time.UnixMilli(created)
	u.InviteCode, u.InviteExpiresAt, u.JoinedAt = code.String, fromNullMS(inviteExpires), fromNullMS(joined)
	return u, json.Unmarshal(limits, &u.Limits)
}

// ListUsers returns every user by name.
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	return listUsers(ctx, s.db)
}

func listUsers(ctx context.Context, q querier) ([]User, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+userCols+" FROM users ORDER BY name COLLATE NOCASE, id")
	return collect(rows, err, func(r *sql.Rows) (User, error) { return scanUser(r) })
}

func (s *Store) User(ctx context.Context, id int64) (User, error) {
	return user(ctx, s.db, id)
}

func user(ctx context.Context, q querier, id int64) (User, error) {
	u, err := scanUser(q.QueryRowContext(ctx, "SELECT "+userCols+" FROM users WHERE id = ?", id))
	return u, notFound(err)
}

func (s *Store) UserByToken(ctx context.Context, token string) (User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, "SELECT "+userCols+" FROM users WHERE token = ?", token))
	return u, notFound(err)
}

// UserByInviteCode returns the user whose invite link holds code, whether or not it is still usable.
func (s *Store) UserByInviteCode(ctx context.Context, code string) (User, error) {
	return userByInviteCode(ctx, s.db, code)
}

func userByInviteCode(ctx context.Context, q querier, code string) (User, error) {
	u, err := scanUser(q.QueryRowContext(ctx, "SELECT "+userCols+" FROM users WHERE invite_code = ?", code))
	return u, notFound(err)
}

// CreateUser stores u with a fresh invite code, generating its token when empty, and returns the
// stored row. u.InviteExpiresAt sets how long the invite link works.
func (s *Store) CreateUser(ctx context.Context, u User) (User, error) {
	if u.Token == "" {
		u.Token = randomHex(16)
	}
	limits, err := json.Marshal(u.Limits)
	if err != nil {
		return User{}, err
	}
	var id int64
	err = s.db.QueryRowContext(ctx, `INSERT INTO users (name, token, disabled, expires_at, notes, preset_id, limits,
		invite_code, invite_expires_at, joined_at, created_at, last_seen)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		u.Name, u.Token, u.Disabled, nullMS(u.ExpiresAt), u.Notes, u.PresetID, limits,
		randomCode(), nullMS(u.InviteExpiresAt), nullMS(u.JoinedAt), ms(nowIfZero(u.CreatedAt)), nullMS(u.LastSeen)).Scan(&id)
	if err != nil {
		return User{}, err
	}
	return s.User(ctx, id)
}

// UpdateUser stores the admin-editable fields: everything except Token, the invite fields, CreatedAt
// and LastSeen (which have their own methods or never change).
func (s *Store) UpdateUser(ctx context.Context, u User) error {
	limits, err := json.Marshal(u.Limits)
	if err != nil {
		return err
	}
	return affected(s.db.ExecContext(ctx,
		"UPDATE users SET name = ?, disabled = ?, expires_at = ?, notes = ?, preset_id = ?, limits = ? WHERE id = ?",
		u.Name, u.Disabled, nullMS(u.ExpiresAt), u.Notes, u.PresetID, limits, u.ID))
}

// DeleteUser removes a user along with their usage and playback history.
func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	return affected(s.db.ExecContext(ctx, "DELETE FROM users WHERE id = ?", id))
}

// NewInvite gives the user a fresh invite link, valid until expiresAt (nil = no expiry); any
// earlier link stops working. Joined users get one too, to find their way back to the install page.
func (s *Store) NewInvite(ctx context.Context, userID int64, expiresAt *time.Time) (string, error) {
	code := randomCode()
	return code, affected(s.db.ExecContext(ctx, "UPDATE users SET invite_code = ?, invite_expires_at = ? WHERE id = ?",
		code, nullMS(expiresAt), userID))
}

// AcceptInvite uses up the invite link holding code and marks its user joined; a user who joined
// before keeps their first JoinedAt. It returns ErrNotFound for an unknown or already used code and
// ErrInviteUnusable when the link expired or the account is disabled or expired.
func (s *Store) AcceptInvite(ctx context.Context, code string, now time.Time) (User, error) {
	var u User
	// The transaction holds the write lock from its first statement, so of concurrent acceptances
	// only the first finds the code.
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		if u, err = userByInviteCode(ctx, tx, code); err != nil {
			return err
		}
		if !u.InviteUsable(now) {
			return ErrInviteUnusable
		}
		_, err = tx.ExecContext(ctx,
			"UPDATE users SET invite_code = NULL, invite_expires_at = NULL, joined_at = COALESCE(joined_at, ?) WHERE id = ?",
			ms(now), u.ID)
		if err != nil {
			return err
		}
		u, err = user(ctx, tx, u.ID)
		return err
	})
	return u, err
}

// RegenerateToken gives the user a new token, which invalidates their installed addon URLs.
func (s *Store) RegenerateToken(ctx context.Context, id int64) (string, error) {
	token := randomHex(16)
	return token, affected(s.db.ExecContext(ctx, "UPDATE users SET token = ? WHERE id = ?", token, id))
}

func (s *Store) TouchUser(ctx context.Context, id int64, t time.Time) error {
	return affected(s.db.ExecContext(ctx, "UPDATE users SET last_seen = ? WHERE id = ?", ms(t), id))
}

// EffectiveLimits layers u's overrides over its preset's limits. QuotaPeriod is always set when
// QuotaBytes is.
func (s *Store) EffectiveLimits(ctx context.Context, u User) (Limits, error) {
	var base Limits
	if u.PresetID != nil {
		p, err := s.Preset(ctx, *u.PresetID)
		switch {
		case err == nil:
			base = p.Limits
		case !errors.Is(err, ErrNotFound): // deleted since u was read: no preset, as the store now says
			return Limits{}, err
		}
	}
	l := u.Limits.Over(base)
	if l.QuotaBytes != nil && l.QuotaPeriod == nil {
		l.QuotaPeriod = new(Month)
	}
	return l, nil
}
