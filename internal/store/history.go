package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"time"
)

// AddUsage counts bytes served to a user on the local calendar day containing day. Usage of a user
// deleted meanwhile is dropped.
func (s *Store) AddUsage(ctx context.Context, userID int64, day time.Time, bytes int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO usage (user_id, day, bytes)
		SELECT id, ?, ? FROM users WHERE id = ?
		ON CONFLICT (user_id, day) DO UPDATE SET bytes = bytes + excluded.bytes`,
		ms(PeriodStart(Day, day)), bytes, userID)
	return err
}

// UsageSince sums the user's bytes served on days starting at or after since, which should be a
// local midnight such as a PeriodStart.
func (s *Store) UsageSince(ctx context.Context, userID int64, since time.Time) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(bytes), 0) FROM usage WHERE user_id = ? AND day >= ?",
		userID, ms(since)).Scan(&n)
	return n, err
}

// UsageByUser is UsageSince for every user with usage, keyed by user id.
func (s *Store) UsageByUser(ctx context.Context, since time.Time) (map[int64]int64, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT user_id, SUM(bytes) FROM usage WHERE day >= ? GROUP BY user_id", ms(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// resumeGap is how long a user can be away from a file and still continue the same playback.
// Players drop the connection while paused or while playing from a full buffer.
const resumeGap = 30 * time.Minute

// Playback is a user watching one file of one torrent, including pauses up to resumeGap.
type Playback struct {
	ID         int64
	UserID     int64
	UserName   string // filled by reads
	UpstreamID *int64
	InfoHash   string
	// Names as shown when the playback ran.
	TorrentName, FileName string
	StartedAt, EndedAt    time.Time
	BytesSent             int64
	FirstByte             time.Duration // request to first byte written
	Stalls                int
	Stalled               time.Duration // total time spent stalled
	ClientIP, UserAgent   string
}

// PlaybackFilter selects playbacks started at or after Since, optionally for one user. Limit 0 means
// no limit.
type PlaybackFilter struct {
	UserID        *int64
	Since         time.Time
	Limit, Offset int
}

// AddPlayback records a finished playback session. If it continues the user's last playback of the
// same file, that playback is extended instead, keeping its first-byte time. Playbacks of a user
// deleted meanwhile are dropped; an upstream deleted meanwhile is recorded as unknown.
func (s *Store) AddPlayback(ctx context.Context, p Playback) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		err := affected(tx.ExecContext(ctx, `UPDATE playbacks SET started_at = MIN(started_at, ?1), ended_at = MAX(ended_at, ?2),
				bytes_sent = bytes_sent + ?3, stalls = stalls + ?4, stalled = stalled + ?5
			WHERE id = (SELECT id FROM playbacks
				WHERE user_id = ?6 AND info_hash = ?7 AND file_name = ?8 AND ended_at >= ?1 - ?9 AND started_at <= ?2 + ?9
				ORDER BY started_at DESC, id DESC LIMIT 1)`,
			ms(p.StartedAt), ms(p.EndedAt), p.BytesSent, p.Stalls, int64(p.Stalled),
			p.UserID, p.InfoHash, p.FileName, resumeGap.Milliseconds()))
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		return insertPlayback(ctx, tx, p)
	})
}

func insertPlayback(ctx context.Context, q querier, p Playback) error {
	_, err := q.ExecContext(ctx, `INSERT INTO playbacks (user_id, upstream_id, info_hash, torrent_name, file_name,
			started_at, ended_at, bytes_sent, first_byte, stalls, stalled, client_ip, user_agent)
		SELECT id, (SELECT id FROM upstreams WHERE id = ?), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ? FROM users WHERE id = ?`,
		p.UpstreamID, p.InfoHash, p.TorrentName, p.FileName, ms(p.StartedAt), ms(p.EndedAt), p.BytesSent,
		int64(p.FirstByte), p.Stalls, int64(p.Stalled), p.ClientIP, p.UserAgent, p.UserID)
	return err
}

// ListPlaybacks returns the playbacks matching f, newest first.
func (s *Store) ListPlaybacks(ctx context.Context, f PlaybackFilter) ([]Playback, error) {
	limit := -1 // SQLite's "no limit"
	if f.Limit > 0 {
		limit = f.Limit
	}
	rows, err := s.db.QueryContext(ctx, `SELECT p.id, p.user_id, u.name, p.upstream_id, p.info_hash, p.torrent_name, p.file_name,
			p.started_at, p.ended_at, p.bytes_sent, p.first_byte, p.stalls, p.stalled, p.client_ip, p.user_agent
		FROM playbacks p JOIN users u ON u.id = p.user_id
		WHERE p.started_at >= ? AND (? IS NULL OR p.user_id = ?)
		ORDER BY p.started_at DESC, p.id DESC LIMIT ? OFFSET ?`,
		ms(f.Since), f.UserID, f.UserID, limit, f.Offset)
	return collect(rows, err, func(r *sql.Rows) (Playback, error) {
		var p Playback
		var started, ended, firstByte, stalled int64
		err := r.Scan(&p.ID, &p.UserID, &p.UserName, &p.UpstreamID, &p.InfoHash, &p.TorrentName, &p.FileName,
			&started, &ended, &p.BytesSent, &firstByte, &p.Stalls, &stalled, &p.ClientIP, &p.UserAgent)
		p.StartedAt, p.EndedAt = time.UnixMilli(started), time.UnixMilli(ended)
		p.FirstByte, p.Stalled = time.Duration(firstByte), time.Duration(stalled)
		return p, err
	})
}

// Breakdown aggregates playbacks per user, upstream or title.
type Breakdown struct {
	ID           int64
	Key          string
	Plays        int
	Bytes        int64
	AvgFirstByte time.Duration // over playbacks that sent any data
	Stalls       int
}

// Aggregate columns shared by the breakdowns, in Breakdown field order after ID and Key.
const breakdownAggs = `COUNT(*), SUM(p.bytes_sent), CAST(COALESCE(AVG(NULLIF(p.first_byte, 0)), 0) AS INTEGER), SUM(p.stalls)`

func scanBreakdown(r *sql.Rows, dest ...any) (Breakdown, error) {
	var b Breakdown
	var avg int64
	err := r.Scan(append(dest, &b.Plays, &b.Bytes, &avg, &b.Stalls)...)
	b.AvgFirstByte = time.Duration(avg)
	return b, err
}

// BreakdownByUser aggregates playbacks started since, per user, most bytes first. Key is the user name.
func (s *Store) BreakdownByUser(ctx context.Context, since time.Time) ([]Breakdown, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT u.id, u.name, `+breakdownAggs+`
		FROM playbacks p JOIN users u ON u.id = p.user_id WHERE p.started_at >= ?
		GROUP BY u.id ORDER BY 4 DESC, 3 DESC, u.name`, ms(since))
	return collect(rows, err, func(r *sql.Rows) (Breakdown, error) {
		var id int64
		var name string
		b, err := scanBreakdown(r, &id, &name)
		b.ID, b.Key = id, name
		return b, err
	})
}

// UnknownUpstream is the breakdown key for playbacks whose upstream is unknown or deleted (ID 0).
const UnknownUpstream = "Unknown"

// BreakdownByUpstream aggregates playbacks started since, per upstream, most bytes first. Key is the
// upstream's label, or its URL host when it has none.
func (s *Store) BreakdownByUpstream(ctx context.Context, since time.Time) ([]Breakdown, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(up.id, 0), COALESCE(up.label, ''), COALESCE(up.url, ''), `+breakdownAggs+`
		FROM playbacks p LEFT JOIN upstreams up ON up.id = p.upstream_id WHERE p.started_at >= ?
		GROUP BY up.id ORDER BY 5 DESC, 4 DESC, 1`, ms(since))
	return collect(rows, err, func(r *sql.Rows) (Breakdown, error) {
		var id int64
		var label, rawURL string
		b, err := scanBreakdown(r, &id, &label, &rawURL)
		b.ID, b.Key = id, label
		switch {
		case id == 0:
			b.Key = UnknownUpstream
		case label == "":
			if u, perr := url.Parse(rawURL); perr == nil && u.Host != "" {
				b.Key = u.Host
			} else {
				b.Key = rawURL
			}
		}
		return b, err
	})
}

// BreakdownByTitle aggregates playbacks started since, per torrent name, most bytes first, returning at
// most limit rows (0 = all). ID is always 0.
func (s *Store) BreakdownByTitle(ctx context.Context, since time.Time, limit int) ([]Breakdown, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := s.db.QueryContext(ctx, `SELECT p.torrent_name, `+breakdownAggs+`
		FROM playbacks p WHERE p.started_at >= ?
		GROUP BY p.torrent_name ORDER BY 3 DESC, 2 DESC, 1 LIMIT ?`, ms(since), limit)
	return collect(rows, err, func(r *sql.Rows) (Breakdown, error) {
		var name string
		b, err := scanBreakdown(r, &name)
		b.Key = name
		return b, err
	})
}

func (s *Store) PrunePlaybacks(ctx context.Context, before time.Time) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM playbacks WHERE started_at < ?", ms(before))
	return err
}

// MetricSample covers one minute; bucketed reads merge several.
type MetricSample struct {
	At                              time.Time
	DownBytes, UpBytes, ServedBytes int64 // transferred during the sample
	Streams, Torrents, Peers        int   // at sample time
	CacheBytes                      int64
	// Average time to first byte is FirstByteSum / FirstByteCount.
	FirstByteSum   time.Duration
	FirstByteCount int
	Stalls         int
}

func (s *Store) AddMetric(ctx context.Context, m MetricSample) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO metrics (at, down_bytes, up_bytes, served_bytes, streams, torrents, peers,
			cache_bytes, first_byte_sum, first_byte_count, stalls)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ms(m.At), m.DownBytes, m.UpBytes, m.ServedBytes, m.Streams, m.Torrents, m.Peers,
		m.CacheBytes, int64(m.FirstByteSum), m.FirstByteCount, m.Stalls)
	return err
}

// Metrics merges the samples taken since into buckets of step, the first starting at since. A bucket's
// At is its start; transfers, stalls and first-byte figures are summed, gauges take their maximum.
// Buckets without samples are omitted.
func (s *Store) Metrics(ctx context.Context, since time.Time, step time.Duration) ([]MetricSample, error) {
	if step < time.Millisecond {
		return nil, errors.New("metrics step must be at least 1ms")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT ?1 + (at - ?1) / ?2 * ?2 AS bucket,
			SUM(down_bytes), SUM(up_bytes), SUM(served_bytes), MAX(streams), MAX(torrents), MAX(peers),
			MAX(cache_bytes), SUM(first_byte_sum), SUM(first_byte_count), SUM(stalls)
		FROM metrics WHERE at >= ?1 GROUP BY bucket ORDER BY bucket`,
		ms(since), step.Milliseconds())
	return collect(rows, err, func(r *sql.Rows) (MetricSample, error) {
		var m MetricSample
		var at, firstByteSum int64
		err := r.Scan(&at, &m.DownBytes, &m.UpBytes, &m.ServedBytes, &m.Streams, &m.Torrents, &m.Peers,
			&m.CacheBytes, &firstByteSum, &m.FirstByteCount, &m.Stalls)
		m.At, m.FirstByteSum = time.UnixMilli(at), time.Duration(firstByteSum)
		return m, err
	})
}

func (s *Store) PruneMetrics(ctx context.Context, before time.Time) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM metrics WHERE at < ?", ms(before))
	return err
}
