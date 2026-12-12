package app

import (
	"context"
	"sync/atomic"
	"time"

	"plunder/internal/engine"
	"plunder/internal/store"
)

const (
	liveInterval   = 2 * time.Second
	flushInterval  = 10 * time.Second
	metricInterval = time.Minute
	houseInterval  = time.Hour
	pruneInterval  = 24 * time.Hour
)

// stats are counters the stream path updates and the sampler reads.
type stats struct {
	served         atomic.Int64 // bytes served since start
	firstByteSum   atomic.Int64 // nanoseconds, since the last metric sample
	firstByteCount atomic.Int64
	stalls         atomic.Int64

	live atomic.Pointer[Live]
}

// Live is a snapshot of current activity, refreshed every two seconds.
type Live struct {
	At                       time.Time
	DownBps, UpBps, ServeBps float64
	Streams                  int
	Totals                   engine.Totals
}

func (a *App) Live() Live {
	if l := a.stats.live.Load(); l != nil {
		return *l
	}
	return Live{}
}

func (a *App) totals() engine.Totals {
	if eng := a.engine.Load(); eng != nil {
		return eng.Totals()
	}
	return engine.Totals{CacheLimit: a.Settings().CacheSize}
}

// runSampler keeps Live current, flushes usage, writes a metric sample every minute and does the
// database housekeeping, until ctx ends.
func (a *App) runSampler(ctx context.Context) {
	live := time.NewTicker(liveInterval)
	defer live.Stop()
	flush := time.NewTicker(flushInterval)
	defer flush.Stop()
	metric := time.NewTicker(metricInterval)
	defer metric.Stop()
	house := time.NewTicker(houseInterval)
	defer house.Stop()

	prev := sample{at: time.Now(), totals: a.totals(), served: a.stats.served.Load()}
	minute := prev
	var lastPrune time.Time
	lastPrune = a.housekeeping(ctx, lastPrune)
	for {
		select {
		case <-ctx.Done():
			return
		case <-live.C:
			cur := sample{at: time.Now(), totals: a.totals(), served: a.stats.served.Load()}
			a.updateLive(prev, cur)
			prev = cur
		case <-flush.C:
			a.usage.flush(ctx, a.Store, a.Log)
		case <-metric.C:
			cur := sample{at: time.Now(), totals: a.totals(), served: a.stats.served.Load()}
			// A failed insert keeps the baseline, so the next sample covers both intervals.
			if a.writeMetric(ctx, minute, cur) {
				minute = cur
			}
		case <-house.C:
			lastPrune = a.housekeeping(ctx, lastPrune)
		}
	}
}

type sample struct {
	at     time.Time
	totals engine.Totals
	served int64
}

// delta is the growth of a cumulative counter; the engine starting late resets it to zero.
func delta(cur, prev int64) int64 { return max(cur-prev, 0) }

func (a *App) updateLive(prev, cur sample) {
	secs := cur.at.Sub(prev.at).Seconds()
	if secs <= 0 {
		return
	}
	r := &a.streams
	r.mu.Lock()
	n := len(r.sessions)
	for _, s := range r.sessions {
		b := s.bytes.Load()
		s.rate = float64(b-s.lastBytes) / secs
		s.lastBytes = b
	}
	for k, until := range r.blocked {
		if cur.at.After(until) {
			delete(r.blocked, k)
		}
	}
	r.mu.Unlock()

	a.stats.live.Store(&Live{
		At:       cur.at,
		DownBps:  float64(delta(cur.totals.DownBytes, prev.totals.DownBytes)) / secs,
		UpBps:    float64(delta(cur.totals.UpBytes, prev.totals.UpBytes)) / secs,
		ServeBps: float64(delta(cur.served, prev.served)) / secs,
		Streams:  n,
		Totals:   cur.totals,
	})
}

// writeMetric stores the interval from prev to cur and reports whether it did. The interval
// counters are only consumed on success.
func (a *App) writeMetric(ctx context.Context, prev, cur sample) bool {
	firstByteSum := a.stats.firstByteSum.Load()
	firstByteCount := a.stats.firstByteCount.Load()
	stalls := a.stats.stalls.Load()
	a.streams.mu.Lock()
	streams := len(a.streams.sessions)
	a.streams.mu.Unlock()
	m := store.MetricSample{
		At:             cur.at,
		DownBytes:      delta(cur.totals.DownBytes, prev.totals.DownBytes),
		UpBytes:        delta(cur.totals.UpBytes, prev.totals.UpBytes),
		ServedBytes:    delta(cur.served, prev.served),
		Streams:        streams,
		Torrents:       cur.totals.Torrents,
		Peers:          cur.totals.Peers,
		CacheBytes:     cur.totals.CacheBytes,
		FirstByteSum:   time.Duration(firstByteSum),
		FirstByteCount: int(firstByteCount),
		Stalls:         int(stalls),
	}
	if err := a.Store.AddMetric(ctx, m); err != nil {
		if ctx.Err() == nil {
			a.Log.Warn("recording metrics", "component", "app", "err", err)
		}
		return false
	}
	// Subtract rather than reset: streams may have added to the counters meanwhile.
	a.stats.firstByteSum.Add(-firstByteSum)
	a.stats.firstByteCount.Add(-firstByteCount)
	a.stats.stalls.Add(-stalls)
	return true
}

// housekeeping drops expired admin sessions, and once a day history older than the retention
// setting. It returns when it last pruned.
func (a *App) housekeeping(ctx context.Context, lastPrune time.Time) time.Time {
	now := time.Now()
	if err := a.Store.DeleteExpiredSessions(ctx, now); err != nil && ctx.Err() == nil {
		a.Log.Warn("deleting expired admin sessions", "component", "app", "err", err)
	}
	if now.Sub(lastPrune) < pruneInterval {
		return lastPrune
	}
	before := now.Add(-a.Settings().HistoryRetention)
	if err := a.Store.PrunePlaybacks(ctx, before); err != nil && ctx.Err() == nil {
		a.Log.Warn("pruning playback history", "component", "app", "err", err)
	}
	if err := a.Store.PruneMetrics(ctx, before); err != nil && ctx.Err() == nil {
		a.Log.Warn("pruning metrics", "component", "app", "err", err)
	}
	return now
}
