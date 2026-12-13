package store

import "time"

// Period is the calendar span a data quota resets on, in local time.
type Period string

const (
	Day   Period = "day"
	Week  Period = "week" // starts on Monday
	Month Period = "month"
)

// Limits caps what a user may do. A nil field is unset: it inherits from the layer below (user overrides
// over preset over unlimited).
type Limits struct {
	MaxStreams    *int     `json:"maxStreams,omitempty"`    // concurrent playbacks (distinct files)
	MaxTorrents   *int     `json:"maxTorrents,omitempty"`   // concurrent distinct torrents
	BandwidthMbps *float64 `json:"bandwidthMbps,omitempty"` // shared across the user's streams
	QuotaBytes    *int64   `json:"quotaBytes,omitempty"`    // bytes served per QuotaPeriod
	QuotaPeriod   *Period  `json:"quotaPeriod,omitempty"`   // month when QuotaBytes is set without it
	// nil inherits (nil all the way down allows every upstream); an empty list allows every upstream
	// even if the layer below restricts them; otherwise only the listed upstream ids.
	Upstreams *[]int64 `json:"upstreams,omitempty"`
}

// Over returns base with every field set in l replaced by l's.
func (l Limits) Over(base Limits) Limits {
	if l.MaxStreams != nil {
		base.MaxStreams = l.MaxStreams
	}
	if l.MaxTorrents != nil {
		base.MaxTorrents = l.MaxTorrents
	}
	if l.BandwidthMbps != nil {
		base.BandwidthMbps = l.BandwidthMbps
	}
	if l.QuotaBytes != nil {
		base.QuotaBytes = l.QuotaBytes
	}
	if l.QuotaPeriod != nil {
		base.QuotaPeriod = l.QuotaPeriod
	}
	if l.Upstreams != nil {
		base.Upstreams = l.Upstreams
	}
	return base
}

// PeriodStart returns the local midnight that opens the calendar period containing now. Anything other
// than day or week counts as month, the default quota period.
func PeriodStart(p Period, now time.Time) time.Time {
	y, m, d := now.In(time.Local).Date()
	switch p {
	case Day:
		return time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	case Week:
		sinceMonday := (int(now.In(time.Local).Weekday()) + 6) % 7
		return time.Date(y, m, d-sinceMonday, 0, 0, 0, 0, time.Local)
	default:
		return time.Date(y, m, 1, 0, 0, 0, 0, time.Local)
	}
}
