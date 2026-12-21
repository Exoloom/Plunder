package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"plunder/internal/app"
	"plunder/internal/store"
)

const (
	sessionCookie = "plunder_session"
	sessionTTL    = 30 * 24 * time.Hour
	// Sliding expiry is written at most this often, not on every request.
	touchEvery = time.Minute
	// Same rule as `plunder set-password`.
	minPassword = 8

	maxFailures = 5
	lockout     = 60 * time.Second
	// Failures a minute from one connecting address that names its clients in forwarded headers. It
	// is well above what one client gets, so locking out everyone behind a proxy takes several.
	maxProxyFailures = 20
)

type ctxKey int

const (
	ctxAdmin ctxKey = iota
	ctxSession
)

func adminName(r *http.Request) string {
	s, _ := r.Context().Value(ctxAdmin).(string)
	return s
}

func sessionID(r *http.Request) string {
	s, _ := r.Context().Value(ctxSession).(string)
	return s
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func secureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	p, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return strings.EqualFold(strings.TrimSpace(p), "https")
}

func setSessionCookie(rw http.ResponseWriter, r *http.Request, tok string, expires time.Time) {
	http.SetCookie(rw, &http.Cookie{
		Name: sessionCookie, Value: tok, Path: "/", Expires: expires, MaxAge: int(time.Until(expires).Seconds()),
		HttpOnly: true, Secure: secureRequest(r), SameSite: http.SameSiteLaxMode,
	})
}

// startSession signs the browser in. Only the token's hash is stored, so a copy of the database
// doesn't hold working sessions.
func (w *Web) startSession(ctx context.Context, rw http.ResponseWriter, r *http.Request) error {
	tok := rand.Text() + rand.Text()
	n := time.Now()
	se := store.Session{
		ID: hashToken(tok), CreatedAt: n, LastSeen: n, ExpiresAt: n.Add(sessionTTL),
		IP: app.ClientIP(r), UserAgent: r.UserAgent(),
	}
	if err := w.app.Store.CreateSession(ctx, se); err != nil {
		return err
	}
	setSessionCookie(rw, r, tok, se.ExpiresAt)
	return nil
}

// session returns the signed-in session, sliding its expiry forward at most once a minute.
func (w *Web) session(rw http.ResponseWriter, r *http.Request) (store.Session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return store.Session{}, false
	}
	ctx := r.Context()
	se, err := w.app.Store.Session(ctx, hashToken(c.Value))
	n := time.Now()
	if err != nil || !n.Before(se.ExpiresAt) {
		return store.Session{}, false
	}
	if n.Sub(se.LastSeen) >= touchEvery {
		se.LastSeen, se.ExpiresAt, se.IP = n, n.Add(sessionTTL), app.ClientIP(r)
		err := w.app.Store.TouchSession(ctx, se.ID, se.LastSeen, se.ExpiresAt, se.IP)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return store.Session{}, false // signed out by another request meanwhile
		case err != nil:
			w.log.Warn("extending admin session", "err", err)
		default:
			setSessionCookie(rw, r, c.Value, se.ExpiresAt)
		}
	}
	return se, true
}

func (w *Web) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		se, ok := w.session(rw, r)
		if !ok {
			to := "/login"
			if r.Method == http.MethodGet && !isHTMX(r) && r.URL.Path != "/admin/" {
				to += "?next=" + url.QueryEscape(r.URL.RequestURI())
			}
			redirect(rw, r, to)
			return
		}
		adm, err := w.app.Store.Admin(r.Context())
		if err != nil {
			w.serverError(rw, r, err)
			return
		}
		ctx := context.WithValue(r.Context(), ctxAdmin, adm.Username)
		ctx = context.WithValue(ctx, ctxSession, se.ID)
		next.ServeHTTP(rw, r.WithContext(ctx))
	})
}

type loginData struct {
	Username, Next, Error string
}

func (w *Web) loginPage(rw http.ResponseWriter, r *http.Request) {
	if _, ok := w.session(rw, r); ok {
		http.Redirect(rw, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}
	w.renderPublic(rw, r, http.StatusOK, "login", "Sign in", loginData{Next: r.URL.Query().Get("next")})
}

func (w *Web) loginPost(rw http.ResponseWriter, r *http.Request) {
	d := loginData{Username: strings.TrimSpace(r.PostFormValue("username")), Next: r.PostFormValue("next")}
	peer := remoteIP(r)
	client := forwardedIP(r)
	proxied := client != ""
	if !proxied {
		client = peer
	}
	n := time.Now()
	wait := w.throttle.blocked(client, n)
	if proxied {
		wait = max(wait, w.proxyThrottle.blocked(peer, n))
	}
	if wait > 0 {
		d.Error = "Too many attempts. Try again in " + plural(int(wait.Seconds()+0.99), "second", "seconds") + "."
		w.renderPublic(rw, r, http.StatusTooManyRequests, "login", "Sign in", d)
		return
	}
	adm, err := w.app.Store.Admin(r.Context())
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	userOK := subtle.ConstantTimeCompare([]byte(d.Username), []byte(adm.Username)) == 1
	// Always run bcrypt, so a wrong username takes as long as a wrong password.
	pwOK := bcrypt.CompareHashAndPassword(adm.PasswordHash, []byte(r.PostFormValue("password"))) == nil
	if !userOK || !pwOK {
		w.throttle.fail(client, time.Now())
		if proxied {
			w.proxyThrottle.fail(peer, time.Now())
		}
		w.log.Warn("failed admin sign-in", "ip", app.ClientIP(r))
		d.Error = "Wrong username or password."
		w.renderPublic(rw, r, http.StatusUnauthorized, "login", "Sign in", d)
		return
	}
	w.throttle.reset(client)
	if err := w.startSession(r.Context(), rw, r); err != nil {
		w.serverError(rw, r, err)
		return
	}
	http.Redirect(rw, r, safeNext(d.Next), http.StatusSeeOther)
}

func (w *Web) logout(rw http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := w.app.Store.DeleteSession(r.Context(), hashToken(c.Value)); err != nil && !errors.Is(err, store.ErrNotFound) {
			w.log.Warn("deleting admin session", "err", err)
		}
	}
	http.SetCookie(rw, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: secureRequest(r), SameSite: http.SameSiteLaxMode})
	setFlash(rw, "ok", "Signed out.")
	http.Redirect(rw, r, "/login", http.StatusSeeOther)
}

// safeNext keeps post-login redirects inside the admin pages.
func safeNext(next string) string {
	if strings.HasPrefix(next, "/admin/") && !strings.HasPrefix(next, "//") && !strings.ContainsAny(next, "\\\r\n") {
		return next
	}
	return "/admin/"
}

// remoteIP is the connecting address: the client, or the reverse proxy in front of Plunder.
func remoteIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// forwardedIP is the client address a reverse proxy reports, or "" without a usable one. Proxies
// append the address they saw, so only the last one counts: the client can send the others itself.
// Someone connecting directly can still forge it, which is why proxyThrottle exists.
func forwardedIP(r *http.Request) string {
	v := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
	if v == "" {
		v = r.Header.Get("X-Real-Ip")
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(v[strings.LastIndexByte(v, ',')+1:]))
	if err != nil {
		return ""
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		// One IPv6 client usually has a whole /64 to pick addresses from.
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}

// throttle locks an address out of signing in for a while after max failures.
type throttle struct {
	max    int
	window time.Duration // failures only add up within this long; 0 means they always do

	mu      sync.Mutex
	entries map[string]*attempts
}

type attempts struct {
	fails       int
	lockedUntil time.Time
	first, last time.Time
}

func newThrottle(max int, window time.Duration) *throttle {
	return &throttle{max: max, window: window, entries: map[string]*attempts{}}
}

func (t *throttle) blocked(ip string, n time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e := t.entries[ip]; e != nil && n.Before(e.lockedUntil) {
		return e.lockedUntil.Sub(n)
	}
	return 0
}

func (t *throttle) fail(ip string, n time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) > 10000 {
		for k, e := range t.entries {
			if n.Sub(e.last) > 10*time.Minute {
				delete(t.entries, k)
			}
		}
	}
	e := t.entries[ip]
	if e == nil {
		e = &attempts{}
		t.entries[ip] = e
	}
	if t.window > 0 && n.Sub(e.first) > t.window {
		e.fails = 0
	}
	if e.fails == 0 {
		e.first = n
	}
	e.last = n
	e.fails++
	if e.fails >= t.max {
		e.fails = 0
		e.lockedUntil = n.Add(lockout)
	}
}

func (t *throttle) reset(ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, ip)
}

func hashPassword(pw string) ([]byte, error) {
	return bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
}
