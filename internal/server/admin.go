package server

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"plunder/internal/addon"
	"plunder/internal/engine"
)

// The dashboard at BASE_URL/admin is read-only: people are managed in docker-compose.yml. It's
// off (404) unless ADMIN_TOKEN is set, and that token is only ever typed into its sign-in form,
// never put in a URL.

//go:embed admin.html
var adminHTML string

var adminTemplates = template.Must(template.New("admin").Parse(adminHTML))

const (
	sessionCookie = "plunder_admin"
	sessionLength = 30 * 24 * time.Hour
)

func (s *Server) adminOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.access.Load().adminToken == "" {
			http.NotFound(w, r)
			return
		}
		next(w, r)
	}
}

// Sessions are a signed expiry time, so they survive restarts, and changing ADMIN_TOKEN signs
// everyone out.
func deriveKey(adminToken string) []byte {
	k := sha256.Sum256([]byte("plunder dashboard session\x00" + adminToken))
	return k[:]
}

func sign(key []byte, msg string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Server) signedIn(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	exp, sig, ok := strings.Cut(c.Value, ".")
	until, err := strconv.ParseInt(exp, 10, 64)
	if !ok || err != nil || time.Now().Unix() > until {
		return false
	}
	key := s.access.Load().sessionKey
	return key != nil && hmac.Equal([]byte(sig), []byte(sign(key, exp)))
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	r.ParseForm()
	a := s.access.Load()
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(r.PostForm.Get("token"))), []byte(a.adminToken)) != 1 {
		s.log.Warn("dashboard sign-in failed", "ip", clientIP(r))
		time.Sleep(time.Second) // slows down guessing
		s.render(w, http.StatusUnauthorized, "login", "That isn't the admin token.")
		return
	}
	exp := strconv.FormatInt(time.Now().Add(sessionLength).Unix(), 10)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: exp + "." + sign(a.sessionKey, exp),
		Path: "/", MaxAge: int(sessionLength.Seconds()),
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
	s.log.Info("dashboard sign-in", "ip", clientIP(r))
	seeOther(w, "./")
}

func (s *Server) logout(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true})
	seeOther(w, "./")
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	if !s.signedIn(r) {
		s.render(w, http.StatusOK, "login", "")
		return
	}
	s.render(w, http.StatusOK, "dashboard", s.dashboardView())
}

// statusJSON is the dashboard's data for scripts and monitoring. Besides a session it accepts
// the admin token as `Authorization: Bearer <ADMIN_TOKEN>`.
func (s *Server) statusJSON(w http.ResponseWriter, r *http.Request) {
	bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !s.signedIn(r) && subtle.ConstantTimeCompare([]byte(bearer), []byte(s.access.Load().adminToken)) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "sign in to the dashboard or send the admin token", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, s.dashboardView())
}

func (s *Server) render(w http.ResponseWriter, status int, page string, data any) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// The page holds people's addon URLs: keep it out of caches, other sites' frames and Referer
	// headers.
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; "+
		"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.WriteHeader(status)
	if err := adminTemplates.ExecuteTemplate(w, page, data); err != nil {
		s.log.Error("rendering dashboard", "err", err)
	}
}

// seeOther redirects to a URL relative to the current one, so it keeps working behind a reverse
// proxy that serves Plunder under a path prefix (http.Redirect would make it absolute).
func seeOther(w http.ResponseWriter, location string) {
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusSeeOther)
}

type dashboardView struct {
	Version  string `json:"version"`
	Uptime   string `json:"uptime"`
	PeerPort int    `json:"peerPort"`
	// The peer port is gluetun's forwarded port.
	Forwarded bool `json:"forwarded"`
	// Peers that connected to us: none means the peer port isn't reachable (yet).
	IncomingPeers int `json:"incomingPeers"`

	CacheUsed    string `json:"cacheUsed"`
	CacheLimit   string `json:"cacheLimit"`
	CachePercent int    `json:"cachePercent"`
	DownRate     string `json:"downloadSpeed"`
	UpRate       string `json:"uploadSpeed"`
	Downloaded   string `json:"downloaded"` // since Plunder started
	Uploaded     string `json:"uploaded"`

	Watching    int `json:"watching"` // people with a stream open
	ActiveToday int `json:"activeToday"`
	Seeding     int `json:"seeding"`

	// The compose file: where people are managed, and whether its latest edit applied.
	ComposeFile  string   `json:"composeFile,omitempty"`
	ComposeError string   `json:"composeError,omitempty"`
	NeedsRestart []string `json:"needsRestart,omitempty"`

	Playing   []playingRow           `json:"playing"`
	People    []personRow            `json:"people"`
	Torrents  []torrentRow           `json:"torrents"`
	Upstreams []addon.UpstreamStatus `json:"upstreams"`
}

type playingRow struct {
	Person   string `json:"person"`
	Title    string `json:"title"`
	Percent  int    `json:"percent"`
	Position string `json:"position"`
	Speed    string `json:"downloadSpeed"` // of the torrent, from the swarm
	Since    string `json:"since"`
	Peers    int    `json:"peers"`
}

type personRow struct {
	Name     string `json:"name"`
	Watching bool   `json:"watching"`
	Status   string `json:"status"`
	Watched  string `json:"lastWatched,omitempty"`
	Networks int    `json:"networks"` // in the last 24 hours
	Shared   bool   `json:"maybeShared"`
	Streamed string `json:"streamed"`
	URL      string `json:"-"`
	ShortURL string `json:"-"`
}

type torrentRow struct {
	Name    string `json:"name"`
	Size    string `json:"size"`
	Percent int    `json:"percent"`
	State   string `json:"state"`
	Peers   int    `json:"peers"`
	Seeders int    `json:"seeders"`
	Speed   string `json:"speed"`
	Ratio   string `json:"ratio"`
}

func (s *Server) dashboardView() dashboardView {
	now := time.Now()
	torrents := s.engine.Status()
	streams, activity := s.tracker.snapshot()
	v := dashboardView{
		Version:    s.version,
		Uptime:     longDuration(now.Sub(s.started)),
		PeerPort:   s.torrentPort,
		Forwarded:  s.portForwarded,
		CacheLimit: humanBytes(s.cfg.CacheSize),
		Upstreams:  s.upstreams.Status(),
	}
	if c := s.compose.Load(); c != nil {
		v.ComposeFile, v.ComposeError, v.NeedsRestart = c.File, c.Error, c.NeedsRestart
	}

	peers := map[string]int{}
	speeds := map[string]string{}
	var used int64
	for _, t := range torrents {
		peers[t.InfoHash] = t.Peers
		used += t.BytesCompleted
		v.IncomingPeers += t.IncomingPeers
		if t.State == "seeding" {
			v.Seeding++
		}
		row := newTorrentRow(t)
		downRate, upRate := s.rates.rate(t.InfoHash, now, t.BytesRead, t.BytesWritten)
		speeds[t.InfoHash] = humanRate(downRate)
		row.Speed = "↓ " + humanRate(downRate) + " ↑ " + humanRate(upRate)
		v.Torrents = append(v.Torrents, row)
	}
	slices.SortStableFunc(v.Torrents, func(a, b torrentRow) int {
		return cmp.Or(cmp.Compare(stateOrder(a.State), stateOrder(b.State)), strings.Compare(a.Name, b.Name))
	})
	down, up := s.engine.Totals()
	downRate, upRate := s.rates.rate("", now, down, up)
	v.CacheUsed, v.Downloaded, v.Uploaded = humanBytes(used), humanBytes(down), humanBytes(up)
	v.DownRate, v.UpRate = humanRate(downRate), humanRate(upRate)
	if s.cfg.CacheSize > 0 {
		v.CachePercent = int(min(100, used*100/s.cfg.CacheSize))
	}

	// A player opens several requests per video (probes, seeks): one row per person and file,
	// showing the newest request, which is where playback is now.
	newest := map[string]streamInfo{}
	for _, st := range streams {
		key := st.User + "\x00" + st.InfoHash + "\x00" + st.File
		if cur, ok := newest[key]; !ok || st.Started.After(cur.Started) {
			newest[key] = st
		}
	}
	watching := map[string]bool{}
	for _, st := range newest {
		watching[strings.ToLower(st.User)] = true
		row := playingRow{
			Person:   st.User,
			Title:    st.File,
			Position: humanBytes(st.Position) + " of " + humanBytes(st.Size),
			Speed:    cmp.Or(speeds[st.InfoHash], "–"),
			Since:    shortDuration(now.Sub(st.Started)),
			Peers:    peers[st.InfoHash],
		}
		if st.Size > 0 {
			row.Percent = int(min(100, st.Position*100/st.Size))
		}
		v.Playing = append(v.Playing, row)
	}
	slices.SortFunc(v.Playing, func(a, b playingRow) int {
		return cmp.Or(strings.Compare(a.Person, b.Person), strings.Compare(a.Title, b.Title))
	})
	v.Watching = len(watching)

	for _, u := range s.access.Load().users {
		key := strings.ToLower(u.Name)
		act := activity[key]
		p := personRow{
			Name:     u.Name,
			Watching: watching[key],
			Watched:  act.LastWatched,
			Networks: act.Networks,
			Shared:   act.Networks >= sharedNetworks,
			Streamed: humanBytes(act.Streamed),
			URL:      s.cfg.BaseURL + "/" + u.Token + "/manifest.json",
			ShortURL: s.cfg.BaseURL + "/" + u.Token[:4] + "…" + u.Token[len(u.Token)-4:] + "/manifest.json",
		}
		switch {
		case p.Watching:
			p.Status = "Watching"
		case act.LastSeen.IsZero():
			p.Status = "Not seen since start"
		default:
			p.Status = "Seen " + shortDuration(now.Sub(act.LastSeen)) + " ago"
		}
		if !act.LastSeen.IsZero() && now.Sub(act.LastSeen) < 24*time.Hour {
			v.ActiveToday++
		}
		v.People = append(v.People, p)
	}
	return v
}

func newTorrentRow(t engine.TorrentStatus) torrentRow {
	r := torrentRow{
		Name:    t.Name,
		Size:    humanBytes(t.Size),
		State:   map[string]string{"streaming": "Streaming", "metadata": "Finding peers", "idle": "Idle", "seeding": "Seeding"}[t.State],
		Peers:   t.Peers,
		Seeders: t.Seeders,
		Ratio:   "–",
	}
	if r.Name == "" {
		r.Name = t.InfoHash
		r.Size = "–"
	}
	if t.Size > 0 {
		r.Percent = int(t.BytesCompleted * 100 / t.Size)
	}
	if t.BytesRead > 0 {
		r.Ratio = strconv.FormatFloat(float64(t.BytesWritten)/float64(t.BytesRead), 'f', 2, 64)
	}
	return r
}

func stateOrder(state string) int {
	return slices.Index([]string{"Streaming", "Finding peers", "Seeding", "Idle"}, state)
}

// shortDuration reads like "45s", "12m", "3h" or "4d".
func shortDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return strconv.Itoa(int(d.Seconds())) + "s"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + "m"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d.Hours())) + "h"
	}
	return strconv.Itoa(int(d.Hours()/24)) + "d"
}

// longDuration reads like "5m", "3h 20m" or "4d 2h".
func longDuration(d time.Duration) string {
	switch {
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + "m"
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd %dh", int(d.Hours()/24), int(d.Hours())%24)
}
