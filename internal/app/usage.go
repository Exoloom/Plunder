package app

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"plunder/internal/settings"
	"plunder/internal/store"
)

// usage accumulates bytes served per user and local day in memory; flush writes them to the store.
type usage struct {
	mu      sync.Mutex
	pending map[usageKey]int64
	// Last successful read of a user's stored usage, kept current by flush, so a quota check
	// during a database hiccup can still count what it knew.
	stored map[int64]storedUsage
}

type storedUsage struct {
	since time.Time
	bytes int64
}

type usageKey struct {
	userID int64
	day    time.Time // local midnight
}

func (u *usage) init() {
	u.pending = map[usageKey]int64{}
	u.stored = map[int64]storedUsage{}
}

func dayOf(t time.Time) time.Time {
	y, m, d := t.In(time.Local).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.Local)
}

func (u *usage) add(userID int64, now time.Time, n int64) {
	k := usageKey{userID, dayOf(now)}
	u.mu.Lock()
	u.pending[k] += n
	u.mu.Unlock()
}

// flush writes pending usage to the store. Entries that fail stay pending for the next flush (the
// store itself drops usage of deleted users without an error). It holds the lock throughout so
// usedSince never sees bytes that are in neither place.
func (u *usage) flush(ctx context.Context, st *store.Store, log *slog.Logger) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var failed int
	var lastErr error
	for k, n := range u.pending {
		if err := st.AddUsage(ctx, k.userID, k.day, n); err != nil {
			failed++
			lastErr = err
			continue
		}
		delete(u.pending, k)
		if c, ok := u.stored[k.userID]; ok && !k.day.Before(c.since) {
			c.bytes += n
			u.stored[k.userID] = c
		}
	}
	if failed > 0 {
		log.Warn("recording usage; will retry", "component", "app", "entries", failed, "err", lastErr)
	}
}

func (u *usage) pendingLocked(userID int64, since time.Time) int64 {
	var n int64
	for k, b := range u.pending {
		if k.userID == userID && !k.day.Before(since) {
			n += b
		}
	}
	return n
}

// usedSince is the bytes served to a user since a local midnight: stored plus pending.
func (a *App) usedSince(ctx context.Context, userID int64, since time.Time) (int64, error) {
	a.usage.mu.Lock()
	defer a.usage.mu.Unlock()
	used, err := a.Store.UsageSince(ctx, userID, since)
	if err != nil {
		return 0, err
	}
	a.usage.stored[userID] = storedUsage{since: since, bytes: used}
	return used + a.usage.pendingLocked(userID, since), nil
}

// usedForQuota is usedSince for checks that must neither fail open nor cut a stream over a
// transient database error: when the read fails, it counts the last stored usage it read for the
// same period plus what is pending.
func (a *App) usedForQuota(ctx context.Context, userID int64, since time.Time) int64 {
	used, err := a.usedSince(ctx, userID, since)
	if err == nil {
		return used
	}
	if ctx.Err() == nil {
		a.Log.Warn("reading usage for a quota check; using the last known value", "component", "app", "err", err)
	}
	a.usage.mu.Lock()
	defer a.usage.mu.Unlock()
	used = a.usage.pendingLocked(userID, since)
	if c, ok := a.usage.stored[userID]; ok && c.since.Equal(since) {
		used += c.bytes
	}
	return used
}

// UserUsage returns a user's effective limits, and the bytes served in the current quota period
// (which starts at periodStart; a month when the user has no quota).
func (a *App) UserUsage(ctx context.Context, u store.User) (used int64, limits store.Limits, periodStart time.Time, err error) {
	limits, err = a.Store.EffectiveLimits(ctx, u)
	if err != nil {
		return 0, store.Limits{}, time.Time{}, err
	}
	periodStart = store.PeriodStart(quotaPeriod(limits), time.Now())
	used, err = a.usedSince(ctx, u.ID, periodStart)
	return used, limits, periodStart, err
}

func quotaPeriod(l store.Limits) store.Period {
	if l.QuotaPeriod != nil {
		return *l.QuotaPeriod
	}
	return store.Month
}

// Access is what a user may do right now.
type Access struct {
	Limits      store.Limits
	Used        int64 // bytes served this quota period
	PeriodStart time.Time
	// Why the user can't stream ("" when they can), worded for the user.
	Denied string
}

// Access checks whether u may stream: not disabled, not expired, and within the data quota.
func (a *App) Access(ctx context.Context, u store.User) (Access, error) {
	used, limits, start, err := a.UserUsage(ctx, u)
	if err != nil {
		return Access{}, err
	}
	acc := Access{Limits: limits, Used: used, PeriodStart: start}
	now := time.Now()
	switch {
	case u.Disabled:
		acc.Denied = "Your access to Plunder is paused. Ask the server owner to turn it back on."
	case u.ExpiresAt != nil && !now.Before(*u.ExpiresAt):
		acc.Denied = "Your access to Plunder expired on " + u.ExpiresAt.In(time.Local).Format("2 January 2006") + "."
	case limits.QuotaBytes != nil && used >= *limits.QuotaBytes:
		acc.Denied = quotaMessage(quotaPeriod(limits), start, *limits.QuotaBytes)
	}
	return acc, nil
}

func quotaMessage(p store.Period, start time.Time, quota int64) string {
	var span string
	var next time.Time
	switch p {
	case store.Day:
		span, next = "today", start.AddDate(0, 0, 1)
	case store.Week:
		span, next = "this week", start.AddDate(0, 0, 7)
	default:
		span, next = "this month", start.AddDate(0, 1, 0)
	}
	return fmt.Sprintf("You've used your %s of streaming for %s. It resets on %s.",
		settings.FormatSize(quota), span, next.Format("Monday 2 January"))
}
