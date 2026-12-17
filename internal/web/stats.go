package web

import (
	"net/http"
	"net/url"
	"strconv"
	"time"

	"plunder/internal/app"
	"plunder/internal/store"
)

type statsRange struct {
	Key, Label string
	Span, Step time.Duration
	Available  bool
}

var statsRanges = []statsRange{
	{Key: "24h", Label: "24 hours", Span: 24 * time.Hour, Step: 15 * time.Minute},
	{Key: "7d", Label: "7 days", Span: 7 * 24 * time.Hour, Step: time.Hour},
	{Key: "30d", Label: "30 days", Span: 30 * 24 * time.Hour, Step: 6 * time.Hour},
	{Key: "90d", Label: "90 days", Span: 90 * 24 * time.Hour, Step: 24 * time.Hour},
}

const historyPage = 25

type statsData struct {
	Ranges    []statsRange
	Range     statsRange
	Served    int64
	Plays     int
	FirstByte time.Duration
	Stalls    int
	HasFB     bool
	Charts    []chartView
	Tab       string
	Breakdown []store.Breakdown
	Users     []store.User
	UserID    int64
	History   []store.Playback
	Page      int
	More      bool
	Upstreams map[int64]string
	Query     url.Values
}

// Link builds a stats URL that keeps the current choices and changes one.
func (d statsData) Link(key, val string) string {
	q := url.Values{}
	for k, v := range d.Query {
		q[k] = v
	}
	q.Set(key, val)
	if key != "page" {
		q.Del("page")
	}
	return "/admin/stats?" + q.Encode()
}

func (w *Web) stats(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	retention := w.app.Settings().HistoryRetention
	d := statsData{Tab: q.Get("tab"), Query: url.Values{}}
	for _, rg := range statsRanges {
		rg.Available = rg.Span <= retention || rg.Key == "24h"
		d.Ranges = append(d.Ranges, rg)
		if rg.Key == q.Get("range") && rg.Available {
			d.Range = rg
		}
	}
	if d.Range.Key == "" {
		d.Range = d.Ranges[0]
	}
	switch d.Tab {
	case "upstreams", "titles":
	default:
		d.Tab = "users"
	}
	d.Query.Set("range", d.Range.Key)
	d.Query.Set("tab", d.Tab)
	if id, err := strconv.ParseInt(q.Get("user"), 10, 64); err == nil && id > 0 {
		d.UserID = id
		d.Query.Set("user", q.Get("user"))
	}
	d.Page, _ = strconv.Atoi(q.Get("page"))
	d.Page = max(d.Page, 1)

	to := time.Now()
	from := to.Add(-d.Range.Span).Truncate(d.Range.Step)
	ms, err := w.app.Store.Metrics(ctx, from, d.Range.Step)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	var fbSum time.Duration
	var fbCount int
	for _, m := range ms {
		d.Served += m.ServedBytes
		d.Stalls += m.Stalls
		fbSum += m.FirstByteSum
		fbCount += m.FirstByteCount
	}
	if fbCount > 0 {
		d.FirstByte, d.HasFB = fbSum/time.Duration(fbCount), true
	}
	d.Charts = statsCharts(from, to, d.Range.Step, ms)

	switch d.Tab {
	case "users":
		d.Breakdown, err = w.app.Store.BreakdownByUser(ctx, from)
	case "upstreams":
		d.Breakdown, err = w.app.Store.BreakdownByUpstream(ctx, from)
	case "titles":
		d.Breakdown, err = w.app.Store.BreakdownByTitle(ctx, from, 50)
	}
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	byUser, err := w.app.Store.BreakdownByUser(ctx, from)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	for _, b := range byUser {
		d.Plays += b.Plays
	}
	if d.Users, err = w.app.Store.ListUsers(ctx); err != nil {
		w.serverError(rw, r, err)
		return
	}
	f := store.PlaybackFilter{Since: from, Limit: historyPage + 1, Offset: (d.Page - 1) * historyPage}
	if d.UserID != 0 {
		f.UserID = &d.UserID
	}
	if d.History, err = w.app.Store.ListPlaybacks(ctx, f); err != nil {
		w.serverError(rw, r, err)
		return
	}
	if len(d.History) > historyPage {
		d.History, d.More = d.History[:historyPage], true
	}
	ups, err := w.app.Store.ListUpstreams(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	d.Upstreams = map[int64]string{}
	for _, u := range ups {
		d.Upstreams[u.ID] = upstreamName(u)
	}
	w.renderAdmin(rw, r, http.StatusOK, "stats", "Usage stats", "stats", d)
}

func statsCharts(from, to time.Time, step time.Duration, ms []store.MetricSample) []chartView {
	var served, uploaded, streams, torrents, ttfb, stalls, cache []point
	var peakServed, peakUp, peakCache float64
	for _, m := range ms {
		peakServed = max(peakServed, float64(m.ServedBytes))
		peakUp = max(peakUp, float64(m.UpBytes))
		peakCache = max(peakCache, float64(m.CacheBytes))
	}
	sUnit, sDiv := byteUnit(peakServed)
	uUnit, uDiv := byteUnit(peakUp)
	cUnit, cDiv := byteUnit(peakCache)
	for _, m := range ms {
		served = append(served, point{m.At, float64(m.ServedBytes) / sDiv})
		uploaded = append(uploaded, point{m.At, float64(m.UpBytes) / uDiv})
		streams = append(streams, point{m.At, float64(m.Streams)})
		torrents = append(torrents, point{m.At, float64(m.Torrents)})
		stalls = append(stalls, point{m.At, float64(m.Stalls)})
		cache = append(cache, point{m.At, float64(m.CacheBytes) / cDiv})
		if m.FirstByteCount > 0 {
			ttfb = append(ttfb, point{m.At, (m.FirstByteSum / time.Duration(m.FirstByteCount)).Seconds()})
		}
	}
	two := func(v float64) string { return trimFloat(v, 2) }
	count := func(v float64) string { return strconv.Itoa(int(v)) }
	every := "per " + formatDuration(step)
	return []chartView{
		rateChart("rates", "Swarm traffic", from, to, step, ms, app.Live{}, ""),
		buildChart(chartSpec{ID: "served", Title: "Served, " + sUnit + " " + every, Unit: sUnit, From: from, To: to, Step: step, Format: two,
			Series: []series{{Name: "Served", Class: "teal", Kind: bars, Pts: served}}}),
		buildChart(chartSpec{ID: "uploaded", Title: "Uploaded, " + uUnit + " " + every, Unit: uUnit, From: from, To: to, Step: step, Format: two,
			Series: []series{{Name: "Uploaded", Class: "gold", Kind: bars, Pts: uploaded}}}),
		buildChart(chartSpec{ID: "concurrency", Title: "Peak streams and torrents", Unit: "count", From: from, To: to, Step: step, Format: count,
			Series: []series{{Name: "Streams", Class: "teal", Kind: area, Pts: streams}, {Name: "Torrents", Class: "gold", Kind: line, Pts: torrents}}}),
		buildChart(chartSpec{ID: "ttfb", Title: "Time to first byte, s", Unit: "s", From: from, To: to, Step: step, Format: two,
			// Bars: only buckets where a playback started have a value, and a line between them invents a trend.
			Series: []series{{Name: "First byte", Class: "teal", Kind: bars, Pts: ttfb}}}),
		buildChart(chartSpec{ID: "stalls", Title: "Stalls " + every, Unit: "stalls", From: from, To: to, Step: step, Format: count,
			Series: []series{{Name: "Stalls", Class: "gold", Kind: bars, Pts: stalls}}}),
		buildChart(chartSpec{ID: "cache", Title: "Cache used, " + cUnit, Unit: cUnit, From: from, To: to, Step: step, Format: two,
			Series: []series{{Name: "Cache", Class: "teal", Kind: area, Pts: cache}}}),
	}
}
