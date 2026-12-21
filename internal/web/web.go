// Package web is Plunder's HTML interface: first-run setup, the admin pages through which all
// configuration happens, and the public invite and install pages for viewers.
package web

import (
	"context"
	"embed"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"plunder/internal/app"
	"plunder/internal/store"
)

//go:embed all:templates static
var assets embed.FS

type Web struct {
	app   *app.App
	log   *slog.Logger
	pages map[string]*template.Template
	// Set once an admin exists; the admin can't be removed, so it never goes back.
	setUp atomic.Bool

	throttle      *throttle // failed sign-ins per client
	proxyThrottle *throttle // and per connecting address, when that reports other clients

	finishMu sync.Mutex
	wizardMu sync.Mutex
	wizards  map[string]*wizard
}

func New(a *app.App) *Web {
	w := &Web{
		app:     a,
		log:     a.Log.With("component", "web"),
		wizards: map[string]*wizard{},

		throttle:      newThrottle(maxFailures, 0),
		proxyThrottle: newThrottle(maxProxyFailures, time.Minute),
	}
	w.pages = loadTemplates()
	return w
}

// Handler serves every UI route; main sends it the paths whose first segment the UI owns.
func (w *Web) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /static/", staticHandler())
	mux.HandleFunc("GET /{$}", w.root)

	mux.HandleFunc("GET /setup", w.setupPage)
	mux.HandleFunc("POST /setup", w.setupPost)
	mux.HandleFunc("POST /setup/probe", w.setupProbe)
	mux.HandleFunc("POST /setup/gluetun", w.gluetunTest)

	mux.HandleFunc("GET /login", w.loginPage)
	mux.HandleFunc("POST /login", w.loginPost)
	mux.HandleFunc("POST /logout", w.logout)

	mux.HandleFunc("GET /invite/{code}", w.invitePage)
	mux.HandleFunc("POST /invite/{code}", w.invitePost)
	mux.HandleFunc("GET /u/{token}", w.installPage)

	admin := http.NewServeMux()
	admin.HandleFunc("GET /admin/{$}", w.dashboard)
	admin.HandleFunc("GET /admin/live", w.dashboardLive)
	admin.HandleFunc("GET /admin/traffic", w.dashboardTraffic)
	admin.HandleFunc("GET /admin/streams/{id}/stop", w.stopStream)
	admin.HandleFunc("POST /admin/streams/{id}/stop", w.stopStream)
	admin.HandleFunc("GET /admin/torrents/{hash}/evict", w.evictTorrent)
	admin.HandleFunc("POST /admin/torrents/{hash}/evict", w.evictTorrent)
	admin.HandleFunc("GET /admin/cache/clear", w.clearCache)
	admin.HandleFunc("POST /admin/cache/clear", w.clearCache)
	admin.HandleFunc("GET /admin/restart", w.restart)
	admin.HandleFunc("POST /admin/restart", w.restart)

	admin.HandleFunc("GET /admin/users", w.users)
	admin.HandleFunc("GET /admin/users/new", w.newUser)
	admin.HandleFunc("POST /admin/users", w.createUser)
	admin.HandleFunc("GET /admin/users/{id}", w.userPage)
	admin.HandleFunc("POST /admin/users/{id}/profile", w.userProfile)
	admin.HandleFunc("POST /admin/users/{id}/limits", w.userLimits)
	admin.HandleFunc("GET /admin/users/{id}/disable", w.userDisable)
	admin.HandleFunc("POST /admin/users/{id}/disable", w.userDisable)
	admin.HandleFunc("POST /admin/users/{id}/enable", w.userEnable)
	admin.HandleFunc("GET /admin/users/{id}/token", w.userToken)
	admin.HandleFunc("POST /admin/users/{id}/token", w.userToken)
	admin.HandleFunc("GET /admin/users/{id}/invite", w.userInvite)
	admin.HandleFunc("POST /admin/users/{id}/invite", w.userInvite)
	admin.HandleFunc("GET /admin/users/{id}/delete", w.userDelete)
	admin.HandleFunc("POST /admin/users/{id}/delete", w.userDelete)

	admin.HandleFunc("GET /admin/presets", w.presets)
	admin.HandleFunc("GET /admin/presets/new", w.presetPage)
	admin.HandleFunc("POST /admin/presets", w.savePreset)
	admin.HandleFunc("GET /admin/presets/{id}", w.presetPage)
	admin.HandleFunc("POST /admin/presets/{id}", w.savePreset)
	admin.HandleFunc("POST /admin/presets/{id}/default", w.presetDefault)
	admin.HandleFunc("GET /admin/presets/{id}/delete", w.deletePreset)
	admin.HandleFunc("POST /admin/presets/{id}/delete", w.deletePreset)

	admin.HandleFunc("GET /admin/upstreams", w.upstreams)
	admin.HandleFunc("GET /admin/upstreams/new", w.upstreamPage)
	admin.HandleFunc("POST /admin/upstreams", w.saveUpstream)
	admin.HandleFunc("POST /admin/upstreams/probe", w.upstreamProbe)
	admin.HandleFunc("GET /admin/upstreams/{id}", w.upstreamPage)
	admin.HandleFunc("POST /admin/upstreams/{id}", w.saveUpstream)
	admin.HandleFunc("POST /admin/upstreams/{id}/enabled", w.upstreamEnabled)
	admin.HandleFunc("POST /admin/upstreams/{id}/move", w.moveUpstream)
	admin.HandleFunc("POST /admin/upstreams/{id}/test", w.testUpstream)
	admin.HandleFunc("GET /admin/upstreams/{id}/delete", w.deleteUpstream)
	admin.HandleFunc("POST /admin/upstreams/{id}/delete", w.deleteUpstream)

	admin.HandleFunc("GET /admin/settings", w.settingsPage)
	admin.HandleFunc("POST /admin/settings", w.saveSettings)
	admin.HandleFunc("POST /admin/settings/gluetun", w.gluetunTest)
	admin.HandleFunc("POST /admin/settings/password", w.changePassword)
	admin.HandleFunc("POST /admin/sessions/{id}/revoke", w.revokeSession)
	admin.HandleFunc("POST /admin/sessions/others", w.revokeOtherSessions)
	admin.HandleFunc("GET /admin/backup", w.downloadBackup)
	admin.HandleFunc("POST /admin/backup", w.uploadBackup)
	admin.HandleFunc("POST /admin/backup/restore", w.restoreBackup)

	admin.HandleFunc("GET /admin/stats", w.stats)
	admin.HandleFunc("GET /admin/logs", w.logs)
	admin.HandleFunc("GET /admin/logs/list", w.logList)

	mux.Handle("/admin", http.RedirectHandler("/admin/", http.StatusMovedPermanently))
	mux.Handle("/admin/", w.requireAdmin(admin))
	mux.Handle("/", http.HandlerFunc(w.notFound))

	return w.gate(w.sameOrigin(mux))
}

// gate sends every page to /setup until an admin exists, and hides /setup afterwards.
func (w *Web) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasPrefix(path, "/static/") {
			next.ServeHTTP(rw, r)
			return
		}
		isSetup := path == "/setup" || strings.HasPrefix(path, "/setup/")
		done, err := w.isSetUp(r.Context())
		if err != nil {
			w.serverError(rw, r, err)
			return
		}
		switch {
		case done && isSetup:
			w.notFound(rw, r)
		case !done && !isSetup:
			redirect(rw, r, "/setup")
		default:
			next.ServeHTTP(rw, r)
		}
	})
}

func (w *Web) isSetUp(ctx context.Context) (bool, error) {
	if w.setUp.Load() {
		return true, nil
	}
	_, err := w.app.Store.Admin(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	w.setUp.Store(true)
	return true, nil
}

// sameOrigin rejects state-changing requests that a browser sent from another site. Browsers set
// Origin on every POST, so a request without Origin or Referer is not from a page of ours.
func (w *Web) sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		// Accepting an invite carries no cookie authority: the code in the URL is the capability, and
		// a forged request could only open its install page in the sender's own browser. Exempting it
		// keeps guests whose browsers send no Origin or Referer from a dead end.
		if r.Method == http.MethodGet || r.Method == http.MethodHead || strings.HasPrefix(r.URL.Path, "/invite/") {
			next.ServeHTTP(rw, r)
			return
		}
		src := r.Header.Get("Origin")
		if src == "" || src == "null" {
			src = r.Header.Get("Referer")
		}
		u, err := url.Parse(src)
		if src == "" || err != nil || u.Host == "" || !hostMatches(u.Host, r) {
			w.log.Warn("rejected cross-origin request", "method", r.Method, "path", r.URL.Path, "origin", src)
			http.Error(rw, "Cross-site request rejected. Reload and try again.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(rw, r)
	})
}

func hostMatches(host string, r *http.Request) bool {
	if strings.EqualFold(host, r.Host) {
		return true
	}
	// Behind a reverse proxy that rewrites Host, the browser saw the forwarded host.
	fwd, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Host"), ",")
	return fwd != "" && strings.EqualFold(host, strings.TrimSpace(fwd))
}

func (w *Web) root(rw http.ResponseWriter, r *http.Request) {
	if _, ok := w.session(rw, r); ok {
		http.Redirect(rw, r, "/admin/", http.StatusSeeOther)
		return
	}
	http.Redirect(rw, r, "/login", http.StatusSeeOther)
}

// redirect answers htmx requests with HX-Redirect, so a fragment request that lost its session
// takes the whole page along instead of swapping a login form into a table.
func redirect(rw http.ResponseWriter, r *http.Request, to string) {
	if r.Header.Get("HX-Request") != "" {
		rw.Header().Set("HX-Redirect", to)
		rw.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(rw, r, to, http.StatusSeeOther)
}

func isHTMX(r *http.Request) bool { return r.Header.Get("HX-Request") != "" }

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

func (w *Web) serverError(rw http.ResponseWriter, r *http.Request, err error) {
	w.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	http.Error(rw, "Server error. See the log.", http.StatusInternalServerError)
}

func (w *Web) notFound(rw http.ResponseWriter, r *http.Request) {
	w.renderPublic(rw, r, http.StatusNotFound, "notfound", "Not found", nil)
}

// flash is a one-shot message shown on the next page, after a POST redirects.
type flash struct {
	Kind string // ok | bad | warning | info
	Msg  string
}

const flashCookie = "plunder_flash"

func setFlash(rw http.ResponseWriter, kind, msg string) {
	http.SetCookie(rw, &http.Cookie{
		Name: flashCookie, Value: url.QueryEscape(kind + "|" + msg), Path: "/",
		MaxAge: 60, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

func takeFlash(rw http.ResponseWriter, r *http.Request) *flash {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	http.SetCookie(rw, &http.Cookie{Name: flashCookie, Path: "/", MaxAge: -1})
	v, err := url.QueryUnescape(c.Value)
	if err != nil {
		return nil
	}
	kind, msg, ok := strings.Cut(v, "|")
	switch kind {
	case "ok", "bad", "warning", "info":
	default:
		return nil
	}
	if !ok || msg == "" {
		return nil
	}
	return &flash{Kind: kind, Msg: msg}
}

// done redirects after a successful POST with a confirmation for the next page.
func done(rw http.ResponseWriter, r *http.Request, to, msg string) {
	if msg != "" {
		setFlash(rw, "ok", msg)
	}
	redirect(rw, r, to)
}

func now() time.Time { return time.Now() }
