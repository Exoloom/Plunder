package store

import (
	"context"
	"database/sql"
	"time"
)

// Upstream is a Stremio addon whose torrent streams Plunder wraps.
type Upstream struct {
	ID        int64     `json:"id"`
	URL       string    `json:"url"`
	Label     string    `json:"label,omitempty"`
	Enabled   bool      `json:"enabled"`
	Position  int       `json:"position"`
	CreatedAt time.Time `json:"createdAt"`
}

const upstreamCols = "id, url, label, enabled, position, created_at"

func scanUpstream(r interface{ Scan(...any) error }) (Upstream, error) {
	var u Upstream
	var created int64
	err := r.Scan(&u.ID, &u.URL, &u.Label, &u.Enabled, &u.Position, &created)
	u.CreatedAt = time.UnixMilli(created)
	return u, err
}

// ListUpstreams returns every upstream in display order.
func (s *Store) ListUpstreams(ctx context.Context) ([]Upstream, error) {
	return listUpstreams(ctx, s.db)
}

func listUpstreams(ctx context.Context, q querier) ([]Upstream, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+upstreamCols+" FROM upstreams ORDER BY position, id")
	return collect(rows, err, func(r *sql.Rows) (Upstream, error) { return scanUpstream(r) })
}

// CreateUpstream appends u after the existing upstreams and returns the stored row.
func (s *Store) CreateUpstream(ctx context.Context, u Upstream) (Upstream, error) {
	row := s.db.QueryRowContext(ctx, `INSERT INTO upstreams (url, label, enabled, position, created_at)
		SELECT ?, ?, ?, COALESCE(MAX(position) + 1, 0), ? FROM upstreams
		RETURNING `+upstreamCols,
		u.URL, u.Label, u.Enabled, ms(nowIfZero(u.CreatedAt)))
	return scanUpstream(row)
}

// UpdateUpstream stores URL, Label and Enabled; positions change only through ReorderUpstreams.
func (s *Store) UpdateUpstream(ctx context.Context, u Upstream) error {
	return affected(s.db.ExecContext(ctx, "UPDATE upstreams SET url = ?, label = ?, enabled = ? WHERE id = ?",
		u.URL, u.Label, u.Enabled, u.ID))
}

// DeleteUpstream removes an upstream; playbacks it served keep their history without it.
func (s *Store) DeleteUpstream(ctx context.Context, id int64) error {
	return affected(s.db.ExecContext(ctx, "DELETE FROM upstreams WHERE id = ?", id))
}

// ReorderUpstreams puts the upstreams in the order of ids. Any unknown id fails the whole reorder.
func (s *Store) ReorderUpstreams(ctx context.Context, ids []int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for pos, id := range ids {
			if err := affected(tx.ExecContext(ctx, "UPDATE upstreams SET position = ? WHERE id = ?", pos, id)); err != nil {
				return err
			}
		}
		return nil
	})
}
