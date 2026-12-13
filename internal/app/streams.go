package app

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"plunder/internal/store"
)

const (
	// A playback session outlives its last request by this long, so the requests players open on
	// seek or buffer refill continue the same session instead of counting as a new one.
	sessionGrace = 15 * time.Second
	// After the admin stops a stream, the same user can't restart that file for this long, so the
	// player's automatic retries don't bring it straight back.
	killBlock = time.Minute
	// Bandwidth limiter burst; writes are split into chunks of at most this size.
	bandwidthBurst = 256 << 10
	// Data quotas are re-checked after this many bytes of a response.
	quotaCheckEvery = 8 << 20
)

var (
	ErrStreamLimit  = errors.New("stream limit reached")
	ErrTorrentLimit = errors.New("torrent limit reached")
	ErrStopped      = errors.New("this stream was stopped by the server owner")
	ErrShuttingDown = errors.New("Plunder is restarting")
	errQuotaUsedUp  = errors.New("data quota used up")
)

// PlayRequest describes a /play request for limit checks and the live stream registry.
type PlayRequest struct {
	User   store.User
	Limits store.Limits // the user's effective limits
	// Session identity: the torrent (lowercase hex) and the file index, or -1 for "pick the file"
	// with FileHint as the name hint. Equivalent requests must produce equal values.
	InfoHash            string
	FileIdx             int
	FileHint            string
	UpstreamID          int64 // 0: unknown
	ClientIP, UserAgent string
	Start               time.Time // when the request arrived
}

// LiveStream is one playback session as shown on the dashboard.
type LiveStream struct {
	ID                    uint64
	UserID                int64
	UserName              string
	UpstreamID            int64
	InfoHash              string
	TorrentName, FileName string
	ClientIP, UserAgent   string
	StartedAt, LastActive time.Time
	BytesSent             int64
	RateBps               float64
	FirstByte             time.Duration
	Stalls                int
	Stalled               time.Duration
	Peers, OpenRequests   int
}

type sessionKey struct {
	userID   int64
	infoHash string
	fileIdx  int
	fileHint string // only with fileIdx -1
}

// session is one playback: a user watching one file, across however many requests the player
// makes. Fields below mu are guarded by registry.mu.
type session struct {
	id                  uint64
	key                 sessionKey
	userName            string
	upstreamID          int64
	clientIP, userAgent string
	startedAt           time.Time
	bytes               atomic.Int64

	lastActive            time.Time
	torrentName, fileName string
	peers                 func() int
	firstByte             time.Duration
	stalls                int
	stalled               time.Duration
	open                  map[*Stream]struct{}
	grace                 *time.Timer
	ended                 bool
	// For the sampler's rate estimate.
	lastBytes int64
	rate      float64
}

type userState struct {
	limiter atomic.Pointer[rate.Limiter] // nil: no bandwidth limit
}

type registry struct {
	app   *App
	grace time.Duration
	wg    sync.WaitGroup // open Streams

	mu       sync.Mutex
	closing  bool
	nextID   uint64
	sessions map[sessionKey]*session
	byID     map[uint64]*session
	blocked  map[sessionKey]time.Time
	users    map[int64]*userState
	touched  map[int64]time.Time // last LastSeen update per user
}

func (r *registry) init(a *App) {
	r.app = a
	r.grace = sessionGrace
	r.sessions = map[sessionKey]*session{}
	r.byID = map[uint64]*session{}
	r.blocked = map[sessionKey]time.Time{}
	r.users = map[int64]*userState{}
	r.touched = map[int64]time.Time{}
}

func keyOf(req PlayRequest) sessionKey {
	k := sessionKey{userID: req.User.ID, infoHash: strings.ToLower(req.InfoHash), fileIdx: max(req.FileIdx, -1)}
	if k.fileIdx < 0 {
		// The engine matches hints by base name, case-insensitively.
		k.fileHint = strings.ToLower(path.Base(strings.ReplaceAll(req.FileHint, "\\", "/")))
	}
	return k
}

// admitLocked checks whether req may play: an existing session always may; a new one must fit the
// user's stream and torrent limits.
func (r *registry) admitLocked(req PlayRequest, now time.Time) error {
	if r.closing {
		return ErrShuttingDown
	}
	key := keyOf(req)
	if until, ok := r.blocked[key]; ok {
		if now.Before(until) {
			return ErrStopped
		}
		delete(r.blocked, key)
	}
	if _, ok := r.sessions[key]; ok {
		return nil
	}
	streams := 0
	torrents := map[string]bool{}
	for k := range r.sessions {
		if k.userID == key.userID {
			streams++
			torrents[k.infoHash] = true
		}
	}
	if l := req.Limits.MaxStreams; l != nil && streams >= *l {
		return ErrStreamLimit
	}
	if l := req.Limits.MaxTorrents; l != nil && !torrents[key.infoHash] && len(torrents) >= *l {
		return ErrTorrentLimit
	}
	return nil
}

// CheckPlayback reports whether req could play now, without starting anything. Used for HEAD
// probes, which don't count as playback, and to refuse a request before adding its torrent.
func (a *App) CheckPlayback(req PlayRequest) error {
	r := &a.streams
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.admitLocked(req, time.Now())
}

// StartPlayback admits a GET /play request into its playback session, creating the session if
// needed. The returned Stream must be closed when the response is done. Its Context ends when the
// request's does, or when the admin stops the stream.
func (a *App) StartPlayback(ctx context.Context, req PlayRequest) (*Stream, error) {
	r := &a.streams
	now := time.Now()
	limiter := a.limiterFor(req.User.ID, req.Limits.BandwidthMbps)

	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.admitLocked(req, now); err != nil {
		return nil, err
	}
	key := keyOf(req)
	s := r.sessions[key]
	if s == nil {
		r.nextID++
		s = &session{
			id:         r.nextID,
			key:        key,
			userName:   req.User.Name,
			upstreamID: req.UpstreamID,
			clientIP:   req.ClientIP,
			userAgent:  req.UserAgent,
			startedAt:  now,
			open:       map[*Stream]struct{}{},
		}
		r.sessions[key] = s
		r.byID[s.id] = s
	}
	if s.grace != nil {
		s.grace.Stop()
		s.grace = nil
	}
	s.lastActive = now
	st := &Stream{app: a, s: s, start: req.Start, limiter: limiter, userID: req.User.ID}
	if req.Limits.QuotaBytes != nil {
		st.quota = *req.Limits.QuotaBytes
		p := store.Month
		if req.Limits.QuotaPeriod != nil {
			p = *req.Limits.QuotaPeriod
		}
		st.periodStart = store.PeriodStart(p, now)
	}
	st.ctx, st.cancel = context.WithCancel(ctx)
	s.open[st] = struct{}{}
	r.wg.Add(1)
	return st, nil
}

// limiterFor returns the user's shared bandwidth limiter, updated to mbps (nil: unlimited).
func (a *App) limiterFor(userID int64, mbps *float64) *rate.Limiter {
	r := &a.streams
	r.mu.Lock()
	us := r.users[userID]
	if us == nil {
		us = &userState{}
		r.users[userID] = us
	}
	r.mu.Unlock()
	if mbps == nil || *mbps <= 0 {
		us.limiter.Store(nil)
		return nil
	}
	limit := rate.Limit(*mbps * 1e6 / 8)
	for {
		cur := us.limiter.Load()
		if cur != nil {
			if cur.Limit() != limit {
				cur.SetLimit(limit)
			}
			return cur
		}
		if l := rate.NewLimiter(limit, bandwidthBurst); us.limiter.CompareAndSwap(nil, l) {
			return l
		}
	}
}

// Seen records that a user's addon was used, updating LastSeen at most once a minute.
func (a *App) Seen(u store.User) {
	r := &a.streams
	now := time.Now()
	r.mu.Lock()
	if now.Sub(r.touched[u.ID]) < time.Minute {
		r.mu.Unlock()
		return
	}
	r.touched[u.ID] = now
	r.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.Store.TouchUser(ctx, u.ID, now); err != nil && !errors.Is(err, store.ErrNotFound) {
			a.Log.Warn("updating user last seen", "component", "app", "err", err)
		}
	}()
}

// Stream is one GET /play request within a playback session.
type Stream struct {
	app     *App
	s       *session
	ctx     context.Context
	cancel  context.CancelFunc
	start   time.Time
	userID  int64
	limiter *rate.Limiter

	quota       int64 // 0: none
	periodStart time.Time
	sinceCheck  int64
	sentAny     bool
	closed      bool
}

func (st *Stream) Context() context.Context { return st.ctx }

// SetMedia records what is playing, once the torrent is known; peers reports its live peer count.
func (st *Stream) SetMedia(torrentName, fileName string, peers func() int) {
	r := &st.app.streams
	r.mu.Lock()
	defer r.mu.Unlock()
	st.s.torrentName, st.s.fileName, st.s.peers = torrentName, fileName, peers
}

// Stall records that the response waited d on the swarm.
func (st *Stream) Stall(d time.Duration) {
	r := &st.app.streams
	r.mu.Lock()
	st.s.stalls++
	st.s.stalled += d
	r.mu.Unlock()
	st.app.stats.stalls.Add(1)
}

// Writer wraps w so writes are counted, throttled to the user's bandwidth limit and stopped once
// the user's data quota is used up.
func (st *Stream) Writer(w http.ResponseWriter) http.ResponseWriter {
	return &streamWriter{ResponseWriter: w, st: st}
}

// Close ends the request. The session ends after a grace period unless another request continues it.
func (st *Stream) Close() {
	r := &st.app.streams
	r.mu.Lock()
	if st.closed {
		r.mu.Unlock()
		return
	}
	st.closed = true
	s := st.s
	delete(s.open, st)
	s.lastActive = time.Now()
	if len(s.open) == 0 && !s.ended {
		s.grace = time.AfterFunc(r.grace, func() { r.end(s, false) })
	}
	r.mu.Unlock()
	st.cancel()
	r.wg.Done()
}

func (st *Stream) beforeWrite(n int) error {
	if st.quota > 0 && st.sinceCheck >= quotaCheckEvery {
		st.sinceCheck = 0
		if st.app.usedForQuota(st.ctx, st.userID, st.periodStart) >= st.quota {
			return errQuotaUsedUp
		}
	}
	if st.limiter != nil {
		return st.limiter.WaitN(st.ctx, n)
	}
	return st.ctx.Err()
}

func (st *Stream) wrote(n int) {
	if n <= 0 {
		return
	}
	st.s.bytes.Add(int64(n))
	st.sinceCheck += int64(n)
	st.app.stats.served.Add(int64(n))
	st.app.usage.add(st.userID, time.Now(), int64(n))
	if !st.sentAny {
		st.sentAny = true
		r := &st.app.streams
		r.mu.Lock()
		first := st.s.firstByte == 0
		if first {
			st.s.firstByte = time.Since(st.start)
		}
		fb := st.s.firstByte
		r.mu.Unlock()
		if first {
			st.app.stats.firstByteSum.Add(int64(fb))
			st.app.stats.firstByteCount.Add(1)
		}
	}
}

type streamWriter struct {
	http.ResponseWriter
	st *Stream
}

func (w *streamWriter) Write(b []byte) (int, error) {
	written := 0
	for len(b) > 0 {
		chunk := b[:min(len(b), bandwidthBurst)]
		if err := w.st.beforeWrite(len(chunk)); err != nil {
			return written, err
		}
		n, err := w.ResponseWriter.Write(chunk)
		w.st.wrote(n)
		written += n
		if err != nil {
			return written, err
		}
		b = b[n:]
	}
	return written, nil
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *streamWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// end finishes a session and records it in the playback history. Unless forced, a session that
// was continued by a new request meanwhile is left alone.
func (r *registry) end(s *session, force bool) {
	r.mu.Lock()
	if s.ended || (!force && len(s.open) > 0) {
		r.mu.Unlock()
		return
	}
	pb := r.endLocked(s, time.Now())
	r.mu.Unlock()
	r.record(pb)
}

// endLocked removes s and cancels its requests. It returns the playback to record (zero UserID:
// nothing to record, because nothing was sent).
func (r *registry) endLocked(s *session, now time.Time) store.Playback {
	s.ended = true
	if s.grace != nil {
		s.grace.Stop()
		s.grace = nil
	}
	for st := range s.open {
		st.cancel()
	}
	delete(r.sessions, s.key)
	delete(r.byID, s.id)
	bytes := s.bytes.Load()
	if bytes == 0 {
		return store.Playback{}
	}
	pb := store.Playback{
		UserID:      s.key.userID,
		InfoHash:    s.key.infoHash,
		TorrentName: s.torrentName,
		FileName:    s.fileName,
		StartedAt:   s.startedAt,
		EndedAt:     s.lastActive,
		BytesSent:   bytes,
		FirstByte:   s.firstByte,
		Stalls:      s.stalls,
		Stalled:     s.stalled,
		ClientIP:    s.clientIP,
		UserAgent:   s.userAgent,
	}
	if len(s.open) > 0 {
		pb.EndedAt = now
	}
	if s.upstreamID > 0 {
		pb.UpstreamID = &s.upstreamID
	}
	return pb
}

func (r *registry) record(pb store.Playback) {
	if pb.UserID == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.app.Store.AddPlayback(ctx, pb); err != nil {
		r.app.Log.Warn("recording playback", "component", "app", "err", err)
	}
}

// LiveStreams lists the current playback sessions, newest first.
func (a *App) LiveStreams() []LiveStream {
	r := &a.streams
	r.mu.Lock()
	out := make([]LiveStream, 0, len(r.sessions))
	peerFuncs := make([]func() int, 0, len(r.sessions))
	for _, s := range r.sessions {
		out = append(out, LiveStream{
			ID:           s.id,
			UserID:       s.key.userID,
			UserName:     s.userName,
			UpstreamID:   s.upstreamID,
			InfoHash:     s.key.infoHash,
			TorrentName:  s.torrentName,
			FileName:     s.fileName,
			ClientIP:     s.clientIP,
			UserAgent:    s.userAgent,
			StartedAt:    s.startedAt,
			LastActive:   s.lastActive,
			BytesSent:    s.bytes.Load(),
			RateBps:      s.rate,
			FirstByte:    s.firstByte,
			Stalls:       s.stalls,
			Stalled:      s.stalled,
			OpenRequests: len(s.open),
		})
		peerFuncs = append(peerFuncs, s.peers)
	}
	r.mu.Unlock()
	// Peer counts take the torrent client's lock; don't hold ours meanwhile.
	for i, f := range peerFuncs {
		if f != nil {
			out[i].Peers = f()
		}
	}
	slices.SortFunc(out, func(x, y LiveStream) int {
		if c := y.StartedAt.Compare(x.StartedAt); c != 0 {
			return c
		}
		return cmp.Compare(y.ID, x.ID)
	})
	return out
}

// KillStream stops a playback session: its open requests end, and the user can't restart that
// file for a minute. It reports whether the session existed.
func (a *App) KillStream(id uint64) bool {
	r := &a.streams
	r.mu.Lock()
	s, ok := r.byID[id]
	if !ok {
		r.mu.Unlock()
		return false
	}
	r.blocked[s.key] = time.Now().Add(killBlock)
	pb := r.endLocked(s, time.Now())
	file := s.fileName
	r.mu.Unlock()
	r.record(pb)
	a.Log.Info("stream stopped by admin", "component", "app", "user", s.userName, "file", file)
	return true
}

// KillUserStreams stops every playback session of a user, for when the user is disabled, deleted
// or gets a new token.
func (a *App) KillUserStreams(userID int64) {
	r := &a.streams
	r.mu.Lock()
	var pbs []store.Playback
	for k, s := range r.sessions {
		if k.userID == userID {
			pbs = append(pbs, r.endLocked(s, time.Now()))
		}
	}
	r.mu.Unlock()
	for _, pb := range pbs {
		r.record(pb)
	}
}

// shutdown refuses new playback and cancels every open request.
func (r *registry) shutdown() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closing = true
	for _, s := range r.sessions {
		for st := range s.open {
			st.cancel()
		}
	}
}

// wait blocks until every Stream is closed or timeout passes.
func (r *registry) wait(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// endAll ends every session now, recording them.
func (r *registry) endAll() {
	r.mu.Lock()
	var pbs []store.Playback
	for _, s := range r.sessions {
		pbs = append(pbs, r.endLocked(s, time.Now()))
	}
	r.mu.Unlock()
	for _, pb := range pbs {
		r.record(pb)
	}
}
