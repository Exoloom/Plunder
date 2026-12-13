// Package store persists Plunder's configuration, users and history in a SQLite database.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned by lookups and by updates or deletes of a row that does not exist.
var ErrNotFound = errors.New("not found")

type Store struct {
	db *sql.DB
}

// Open creates or opens the database at path and brings its schema up to date.
func Open(path string) (*Store, error) {
	// Transactions take the write lock up front (_txlock=immediate): read-then-write transactions such
	// as AcceptInvite then queue on busy_timeout instead of failing to upgrade a read lock.
	dsn := path + "?" + url.Values{
		"_pragma": {"busy_timeout(10000)", "journal_mode(WAL)", "foreign_keys(1)", "synchronous(NORMAL)"},
		"_txlock": {"immediate"},
	}.Encode()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

const schemaVersion = 1

func (s *Store) migrate(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var v int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
			return err
		}
		switch {
		case v == schemaVersion:
			return nil
		case v > schemaVersion:
			return fmt.Errorf("database schema version %d is newer than this Plunder supports (%d)", v, schemaVersion)
		}
		if _, err := tx.ExecContext(ctx, schemaV1); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion))
		return err
	})
}

// Times are unix milliseconds, durations nanoseconds, limits JSON.
const schemaV1 = `
CREATE TABLE settings (
	id   INTEGER PRIMARY KEY CHECK (id = 1),
	data TEXT NOT NULL
);
CREATE TABLE admin (
	id            INTEGER PRIMARY KEY CHECK (id = 1),
	username      TEXT NOT NULL,
	password_hash BLOB NOT NULL
);
CREATE TABLE sessions (
	id         TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL,
	last_seen  INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	ip         TEXT NOT NULL,
	user_agent TEXT NOT NULL
);
CREATE TABLE presets (
	id         INTEGER PRIMARY KEY,
	name       TEXT NOT NULL,
	limits     TEXT NOT NULL,
	is_default INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX presets_single_default ON presets (is_default) WHERE is_default;
CREATE TABLE users (
	id                INTEGER PRIMARY KEY,
	name              TEXT NOT NULL,
	token             TEXT NOT NULL UNIQUE,
	disabled          INTEGER NOT NULL DEFAULT 0,
	expires_at        INTEGER,
	notes             TEXT NOT NULL,
	preset_id         INTEGER REFERENCES presets (id) ON DELETE SET NULL,
	limits            TEXT NOT NULL,
	invite_code       TEXT UNIQUE, -- NULL once accepted
	invite_expires_at INTEGER,
	joined_at         INTEGER,
	created_at        INTEGER NOT NULL,
	last_seen         INTEGER
);
CREATE INDEX users_preset ON users (preset_id);
CREATE TABLE upstreams (
	id         INTEGER PRIMARY KEY,
	url        TEXT NOT NULL,
	label      TEXT NOT NULL,
	enabled    INTEGER NOT NULL,
	position   INTEGER NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE usage (
	user_id INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	day     INTEGER NOT NULL,
	bytes   INTEGER NOT NULL,
	PRIMARY KEY (user_id, day)
) WITHOUT ROWID;
CREATE INDEX usage_day ON usage (day);
CREATE TABLE playbacks (
	id           INTEGER PRIMARY KEY,
	user_id      INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	upstream_id  INTEGER REFERENCES upstreams (id) ON DELETE SET NULL,
	info_hash    TEXT NOT NULL,
	torrent_name TEXT NOT NULL,
	file_name    TEXT NOT NULL,
	started_at   INTEGER NOT NULL,
	ended_at     INTEGER NOT NULL,
	bytes_sent   INTEGER NOT NULL,
	first_byte   INTEGER NOT NULL,
	stalls       INTEGER NOT NULL,
	stalled      INTEGER NOT NULL,
	client_ip    TEXT NOT NULL,
	user_agent   TEXT NOT NULL
);
CREATE INDEX playbacks_started ON playbacks (started_at);
CREATE INDEX playbacks_user ON playbacks (user_id, started_at);
CREATE INDEX playbacks_upstream ON playbacks (upstream_id);
CREATE TABLE metrics (
	at               INTEGER NOT NULL,
	down_bytes       INTEGER NOT NULL,
	up_bytes         INTEGER NOT NULL,
	served_bytes     INTEGER NOT NULL,
	streams          INTEGER NOT NULL,
	torrents         INTEGER NOT NULL,
	peers            INTEGER NOT NULL,
	cache_bytes      INTEGER NOT NULL,
	first_byte_sum   INTEGER NOT NULL,
	first_byte_count INTEGER NOT NULL,
	stalls           INTEGER NOT NULL
);
CREATE INDEX metrics_at ON metrics (at);
`

// querier is what *sql.DB and *sql.Tx share, so row helpers work inside and outside transactions.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// affected turns an update or delete that matched no row into ErrNotFound.
func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// notFound maps sql.ErrNoRows from a single-row lookup to ErrNotFound.
func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// collect scans every row with scan and closes rows.
func collect[T any](rows *sql.Rows, err error, scan func(*sql.Rows) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func nullMS(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

func fromNullMS(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	return new(time.UnixMilli(v.Int64))
}

// nowIfZero lets callers leave creation times unset.
func nowIfZero(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}

// randomHex returns n random bytes as lowercase hex.
func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// randomCode returns 16 random bytes as 22 URL-safe characters.
func randomCode() string {
	b := make([]byte, 16)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
