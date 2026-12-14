package web

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"plunder/internal/app"
	"plunder/internal/engine"
	"plunder/internal/store"
)

type healthRow struct {
	Icon, Name, Detail string
	State, Tone        string // Tone: ok | warn | bad | "" (neutral)
	Action             *rowAction
}

// rowAction is a button on a health row that opens a confirmation.
type rowAction struct{ Label, Href string }

// reconnectAfter is how long gluetun goes without a forwarded port before the dashboard offers to
// reconnect the VPN. Providers usually hand one out within a minute of connecting.
const reconnectAfter = 3 * time.Minute

type streamRow struct {
	S      app.LiveStream
	Source string
}

type dashData struct {
	Live      app.Live
	Engine    app.EngineState
	Running   bool
	Users     int
	Streams   []streamRow
	Torrents  []engine.TorrentStatus
	Health    []healthRow
	Overall   userStatus
	Traffic   chartView
	CachePct  int
	CacheTone string
	Updated   time.Time
}

func (w *Web) dashData(r *http.Request) (dashData, error) {
	d := dashData{Live: w.app.Live(), Engine: w.app.EngineState(), Updated: time.Now()}
	d.Running = d.Engine.Phase == app.PhaseRunning
	if eng := w.app.Engine(); eng != nil {
		d.Torrents = eng.Status()
		// The live snapshot lags up to two seconds; the totals are cheap to read now.
		d.Live.Totals = eng.Totals()
	}
	if d.Live.Totals.CacheLimit == 0 {
		d.Live.Totals.CacheLimit = w.app.Settings().CacheSize
	}
	d.CachePct = pct(d.Live.Totals.CacheBytes, d.Live.Totals.CacheLimit)
	d.CacheTone = meterClass(d.Live.Totals.CacheBytes, d.Live.Totals.CacheLimit)
	ups, err := w.app.Store.ListUpstreams(r.Context())
	if err != nil {
		return d, err
	}
	names := map[int64]string{}
	for _, u := range ups {
		names[u.ID] = upstreamName(u)
	}
	var users []int64
	for _, s := range w.app.LiveStreams() {
		d.Streams = append(d.Streams, streamRow{S: s, Source: names[s.UpstreamID]})
		if !slices.Contains(users, s.UserID) {
			users = append(users, s.UserID)
		}
	}
	d.Users = len(users)
	d.Health, d.Overall = w.health(ups, d.Torrents)
	return d, nil
}

func (w *Web) health(ups []store.Upstream, torrents []engine.TorrentStatus) ([]healthRow, userStatus) {
	es := w.app.EngineState()
	var rows []healthRow
	bad, warn := 0, 0
	eng := healthRow{Icon: "server", Name: "Torrent engine"}
	switch es.Phase {
	case app.PhaseRunning:
		eng.Detail, eng.State, eng.Tone = "Port "+strconv.Itoa(es.TorrentPort), "Running", "ok"
		// Peers only connect to us when the port is reachable, so one incoming peer proves it.
		if slices.ContainsFunc(torrents, func(t engine.TorrentStatus) bool { return t.IncomingPeers > 0 }) {
			eng.Detail += " · reachable"
		}
	case app.PhaseWaitingForGluetun:
		eng.Detail, eng.State, eng.Tone = "Asking Gluetun for a port", "Starting", "warn"
		warn++
	case app.PhaseFailed:
		eng.Detail, eng.State, eng.Tone = es.Err, "Failed", "bad"
		bad++
	default:
		eng.Detail, eng.State, eng.Tone = "Since "+es.Since.In(time.Local).Format("15:04"), "Starting", "warn"
		warn++
	}
	rows = append(rows, eng)

	gl := healthRow{Icon: "shield", Name: "Gluetun"}
	switch {
	case w.app.Settings().GluetunURL == "":
		gl.Detail, gl.State = "Not set up", "Off"
	case es.GluetunErr != "":
		gl.Detail, gl.State, gl.Tone = "Can't reach Gluetun: "+es.GluetunErr, "Error", "bad"
		bad++
	case es.Forwarding():
		gl.Detail, gl.State, gl.Tone = "Port "+strconv.Itoa(es.GluetunPort), "Forwarding", "ok"
	case es.GluetunPort > 0:
		gl.Detail, gl.State, gl.Tone = "Port "+strconv.Itoa(es.GluetunPort)+" · switches over when nothing is playing", "Switching", "warn"
		warn++
	case es.NoPortSince.IsZero():
		gl.Detail, gl.State, gl.Tone = "Checking", "Waiting", "warn"
		warn++
	default:
		gl.Detail, gl.State, gl.Tone = "Your VPN hasn’t forwarded a port yet. Streaming works; peers just can’t connect in.", "No port", "warn"
		if time.Since(es.NoPortSince) >= reconnectAfter {
			gl.Detail = "Your VPN hasn’t forwarded a port for " + formatDuration(time.Since(es.NoPortSince).Truncate(time.Minute)) + ". Reconnecting usually gets one."
			gl.Action = &rowAction{Label: "Reconnect VPN", Href: "/admin/vpn/reconnect"}
		}
		warn++
	}
	rows = append(rows, gl)

	status := w.app.Upstreams().Status()
	byID := map[int64]int{}
	for i, s := range status {
		byID[s.ID] = i
	}
	var failed, loaded []healthRow
	enabled := 0
	for _, u := range ups {
		if !u.Enabled {
			continue
		}
		enabled++
		row := healthRow{Icon: "upstreams", Name: upstreamName(u), Detail: "Upstream"}
		i, ok := byID[u.ID]
		switch {
		case !ok:
			row.State, row.Tone = "Starting", "warn"
		case status[i].Loaded:
			row.State, row.Tone = formatSeconds(status[i].LastLatency), ""
			if status[i].LastLatency == 0 {
				row.State = "Loaded"
			}
			if status[i].Name != "" && status[i].Name != row.Name {
				row.Detail = status[i].Name
			}
			loaded = append(loaded, row)
			continue
		case status[i].LastErr != "":
			row.Detail, row.State, row.Tone = status[i].LastErr, "Failed", "bad"
		default:
			row.State, row.Tone = "Loading", "warn"
		}
		failed = append(failed, row)
	}
	bad += len(failed)
	switch {
	case enabled == 0:
		rows = append(rows, healthRow{Icon: "upstreams", Name: "Upstreams", Detail: "None enabled", State: "Off", Tone: "warn"})
		warn++
	case len(failed)+len(loaded) <= 3:
		rows = append(append(rows, failed...), loaded...)
	default:
		rows = append(rows, healthRow{Icon: "upstreams", Name: "Upstreams", Detail: strconv.Itoa(len(loaded)) + " of " + strconv.Itoa(enabled) + " loaded",
			State: strconv.Itoa(len(loaded)) + "/" + strconv.Itoa(enabled)})
		rows = append(rows, failed[:min(len(failed), 2)]...)
	}
	switch {
	case bad > 0:
		return rows, userStatus{"Problem", "bad"}
	case warn > 0:
		return rows, userStatus{"Warning", "warning"}
	}
	return rows, userStatus{"OK", "ok"}
}

// traffic charts the last hour of swarm transfer from the per-minute metrics.
func (w *Web) traffic(r *http.Request, live app.Live) (chartView, error) {
	to := time.Now()
	from := to.Add(-time.Hour).Truncate(time.Minute)
	ms, err := w.app.Store.Metrics(r.Context(), from, time.Minute)
	if err != nil {
		return chartView{}, err
	}
	return rateChart("traffic", "Swarm traffic", from, to, time.Minute, ms, live, "No data yet"), nil
}

func rateChart(id, title string, from, to time.Time, step time.Duration, ms []store.MetricSample, live app.Live, empty string) chartView {
	peak := max(live.DownBps, live.UpBps)
	for _, m := range ms {
		peak = max(peak, float64(max(m.DownBytes, m.UpBytes))/step.Seconds())
	}
	unit, div := byteUnit(peak)
	var downNow, upNow string
	if !live.At.IsZero() {
		downNow, upNow = formatRate(live.DownBps), formatRate(live.UpBps)
	}
	var down, up []point
	for _, m := range ms {
		secs := coveredSeconds(m.At, step, to)
		down = append(down, point{m.At, float64(m.DownBytes) / secs / div})
		up = append(up, point{m.At, float64(m.UpBytes) / secs / div})
	}
	return buildChart(chartSpec{
		ID: id, Title: title + " in " + unit + "/s", Unit: unit + "/s", From: from, To: to, Step: step,
		Format: func(v float64) string { return trimFloat(v, 2) }, Empty: empty,
		Series: []series{
			{Name: "Download", Class: "teal", Kind: area, Glyph: "down", Now: downNow, Pts: down},
			{Name: "Upload", Class: "gold", Kind: line, Glyph: "up", Now: upNow, Pts: up},
		},
	})
}

// coveredSeconds is how much of a bucket has passed: the newest bucket is still filling.
func coveredSeconds(at time.Time, step time.Duration, now time.Time) float64 {
	end := at.Add(step)
	if end.After(now) {
		end = now
	}
	return max(end.Sub(at).Seconds(), 1)
}

func (w *Web) dashboard(rw http.ResponseWriter, r *http.Request) {
	d, err := w.dashData(r)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	if d.Traffic, err = w.traffic(r, d.Live); err != nil {
		w.serverError(rw, r, err)
		return
	}
	w.renderAdmin(rw, r, http.StatusOK, "dashboard", "Dashboard", "dashboard", d)
}

func (w *Web) dashboardLive(rw http.ResponseWriter, r *http.Request) {
	d, err := w.dashData(r)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	w.fragment(rw, r, http.StatusOK, "dashboard", "live", d)
}

func (w *Web) dashboardTraffic(rw http.ResponseWriter, r *http.Request) {
	c, err := w.traffic(r, w.app.Live())
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	w.fragment(rw, r, http.StatusOK, "dashboard", "traffic", dashData{Traffic: c})
}

func (w *Web) stopStream(rw http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	var s *app.LiveStream
	if err == nil {
		for _, ls := range w.app.LiveStreams() {
			if ls.ID == id {
				s = &ls
			}
		}
	}
	if s == nil {
		if r.Method == http.MethodPost {
			done(rw, r, "/admin/", "Stream already ended.")
			return
		}
		w.notFound(rw, r)
		return
	}
	if r.Method == http.MethodGet {
		w.confirm(rw, r, confirmation{
			Title:  "Stop " + s.UserName + "’s stream?",
			Body:   s.FileName + " stops now.",
			Action: r.URL.Path, Button: "Stop stream", Back: "/admin/",
		})
		return
	}
	w.app.KillStream(id)
	done(rw, r, "/admin/", "Stream stopped.")
}

func (w *Web) evictTorrent(rw http.ResponseWriter, r *http.Request) {
	hash := strings.ToLower(r.PathValue("hash"))
	eng := w.app.Engine()
	var t *engine.TorrentStatus
	if eng != nil {
		for _, ts := range eng.Status() {
			if ts.InfoHash == hash {
				t = &ts
			}
		}
	}
	if t == nil {
		if r.Method == http.MethodPost {
			done(rw, r, "/admin/", "Torrent already gone.")
			return
		}
		w.notFound(rw, r)
		return
	}
	name := t.Name
	if name == "" {
		name = t.InfoHash
	}
	if r.Method == http.MethodGet {
		body := "Its cached data is deleted."
		if t.ActiveStreams > 0 {
			body = plural(t.ActiveStreams, "stream of it stops", "streams of it stop") + " now, and its cached data is deleted."
		}
		w.confirm(rw, r, confirmation{
			Title: "Evict " + name + "?", Body: body,
			Action: r.URL.Path, Button: "Evict torrent", Back: "/admin/",
		})
		return
	}
	if !eng.Evict(hash) {
		done(rw, r, "/admin/", "Torrent already gone.")
		return
	}
	done(rw, r, "/admin/", "Torrent evicted.")
}

func (w *Web) clearCache(rw http.ResponseWriter, r *http.Request) {
	eng := w.app.Engine()
	back := "/admin/"
	if strings.Contains(r.Referer(), "/admin/settings") || r.URL.Query().Get("from") == "settings" {
		back = "/admin/settings#playback"
	}
	if r.Method == http.MethodGet {
		if eng == nil {
			w.confirm(rw, r, confirmation{Title: "Engine not running", Body: "Nothing to clear.", Back: back})
			return
		}
		w.confirm(rw, r, confirmation{
			Title:  "Clear cache?",
			Body:   "Removes every torrent not playing now.",
			Action: r.URL.Path, Button: "Clear cache", Back: back,
			Fields: map[string]string{"back": back},
		})
		return
	}
	if eng == nil {
		done(rw, r, backTo(r, "/admin/"), "")
		return
	}
	n := eng.ClearCache()
	done(rw, r, backTo(r, "/admin/"), "Cache cleared ("+plural(n, "torrent", "torrents")+").")
}

func (w *Web) restart(rw http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		w.confirm(rw, r, confirmation{
			Title:  "Restart Plunder?",
			Body:   "All streams stop and the cache is cleared.",
			Action: r.URL.Path, Button: "Restart now", Back: "/admin/settings",
		})
		return
	}
	w.log.Info("restart requested from the admin UI")
	w.restartSoon()
	w.renderPublic(rw, r, http.StatusOK, "restarting", "Restarting Plunder", nil)
}

// reconnectVPN has gluetun reconnect the VPN, so the provider hands out a forwarded port.
func (w *Web) reconnectVPN(rw http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		w.confirm(rw, r, confirmation{
			Title:  "Reconnect the VPN?",
			Body:   "Gluetun drops the VPN for a few seconds and connects again, which asks your VPN provider for a new port. Playing streams pause meanwhile.",
			Action: r.URL.Path, Button: "Reconnect", Back: "/admin/", Plain: true,
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	if err := w.app.ReconnectVPN(ctx); err != nil {
		w.log.Warn("reconnecting the VPN", "err", err)
		setFlash(rw, "bad", "Couldn’t reconnect the VPN: "+err.Error()+".")
		redirect(rw, r, "/admin/")
		return
	}
	done(rw, r, "/admin/", "VPN reconnected. Plunder switches to the new port as soon as Gluetun has one.")
}

// restartSoon gives the browser a moment to load the waiting page's scripts before the server
// goes away, so the page can tell when Plunder is back.
func (w *Web) restartSoon() {
	time.AfterFunc(restartDelay, w.app.Restart)
}

const restartDelay = time.Second
