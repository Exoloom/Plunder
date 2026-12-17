package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"plunder/internal/settings"
)

// Settings returns the saved settings; keys the saved blob lacks (or the whole blob, before the first
// save) take their default value.
func (s *Store) Settings(ctx context.Context) (settings.Settings, error) {
	return loadSettings(ctx, s.db)
}

func loadSettings(ctx context.Context, q querier) (settings.Settings, error) {
	st := settings.Defaults()
	var data []byte
	err := q.QueryRowContext(ctx, "SELECT data FROM settings WHERE id = 1").Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	err = json.Unmarshal(data, &st)
	return st, err
}

// SaveSettings validates st and stores it.
func (s *Store) SaveSettings(ctx context.Context, st settings.Settings) error {
	return saveSettings(ctx, s.db, st)
}

func saveSettings(ctx context.Context, q querier, st settings.Settings) error {
	if err := st.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx,
		"INSERT INTO settings (id, data) VALUES (1, ?) ON CONFLICT (id) DO UPDATE SET data = excluded.data", data)
	return err
}

// Admin is the single administrator account.
type Admin struct {
	Username     string
	PasswordHash []byte
}

func (s *Store) Admin(ctx context.Context) (Admin, error) {
	var a Admin
	err := s.db.QueryRowContext(ctx, "SELECT username, password_hash FROM admin WHERE id = 1").Scan(&a.Username, &a.PasswordHash)
	return a, notFound(err)
}

func (s *Store) SetAdmin(ctx context.Context, a Admin) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO admin (id, username, password_hash) VALUES (1, ?, ?)
		ON CONFLICT (id) DO UPDATE SET username = excluded.username, password_hash = excluded.password_hash`,
		a.Username, a.PasswordHash)
	return err
}

// Session is an admin login. ID is the hex sha256 of the cookie token, so a leaked database does not
// leak usable cookies.
type Session struct {
	ID                             string
	CreatedAt, LastSeen, ExpiresAt time.Time
	IP, UserAgent                  string
}

const sessionCols = "id, created_at, last_seen, expires_at, ip, user_agent"

func scanSession(r interface{ Scan(...any) error }) (Session, error) {
	var se Session
	var created, seen, expires int64
	err := r.Scan(&se.ID, &created, &seen, &expires, &se.IP, &se.UserAgent)
	se.CreatedAt, se.LastSeen, se.ExpiresAt = time.UnixMilli(created), time.UnixMilli(seen), time.UnixMilli(expires)
	return se, err
}

func (s *Store) CreateSession(ctx context.Context, se Session) error {
	created := nowIfZero(se.CreatedAt)
	lastSeen := se.LastSeen
	if lastSeen.IsZero() {
		lastSeen = created
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO sessions ("+sessionCols+") VALUES (?, ?, ?, ?, ?, ?)",
		se.ID, ms(created), ms(lastSeen), ms(se.ExpiresAt), se.IP, se.UserAgent)
	return err
}

func (s *Store) Session(ctx context.Context, id string) (Session, error) {
	se, err := scanSession(s.db.QueryRowContext(ctx, "SELECT "+sessionCols+" FROM sessions WHERE id = ?", id))
	return se, notFound(err)
}

// TouchSession records a session's latest use and moves its expiry, for sliding expiration.
func (s *Store) TouchSession(ctx context.Context, id string, lastSeen, expiresAt time.Time, ip string) error {
	return affected(s.db.ExecContext(ctx, "UPDATE sessions SET last_seen = ?, expires_at = ?, ip = ? WHERE id = ?",
		ms(lastSeen), ms(expiresAt), ip, id))
}

// ListSessions returns every session, newest first.
func (s *Store) ListSessions(ctx context.Context) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+sessionCols+" FROM sessions ORDER BY created_at DESC, id")
	return collect(rows, err, func(r *sql.Rows) (Session, error) { return scanSession(r) })
}

func (s *Store) DeleteSession(ctx context.Context, id string) error {
	return affected(s.db.ExecContext(ctx, "DELETE FROM sessions WHERE id = ?", id))
}

// DeleteSessions logs every browser out, e.g. after a password change.
func (s *Store) DeleteSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM sessions")
	return err
}

func (s *Store) DeleteExpiredSessions(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE expires_at <= ?", ms(now))
	return err
}
