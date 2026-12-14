package web

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"plunder/internal/addon"
	"plunder/internal/gluetun"
	"plunder/internal/settings"
	"plunder/internal/store"
)

const (
	setupCookie = "plunder_setup"
	wizardTTL   = 2 * time.Hour
	setupSteps  = 4
)

// wizard is first-run setup in progress. It lives on the server so Back and validation errors
// never lose input, and the password never travels back to the browser; nothing is saved until
// Finish.
type wizard struct {
	touched time.Time
	Reached int // furthest step completed

	Username string
	passHash []byte

	FixedURL    bool
	BaseURL     string
	Gluetun     bool
	GluetunURL  string
	gluetunKey  string
	TorrentPort int
	detected    bool // gluetun was looked for

	Upstreams []wizUpstream
}

type wizUpstream struct {
	URL, Label, Name string
}

func (z wizard) HasPassword() bool   { return len(z.passHash) > 0 }
func (z wizard) HasGluetunKey() bool { return z.gluetunKey != "" }

type setupData struct {
	Step    int
	Steps   []int
	W       wizard
	Derived string // base URL as seen from this request
	Errors  map[string]string
	Form    map[string]string
	Probe   *probeView
	Gluetun *gluetunView
	S       settings.Settings // current settings, for the defaults in the review
}

func (d setupData) Err(k string) string { return d.Errors[k] }
func (d setupData) Val(k string) string { return d.Form[k] }

// wizardFor returns this browser's wizard, starting one when needed.
func (w *Web) wizardFor(rw http.ResponseWriter, r *http.Request) *wizard {
	w.wizardMu.Lock()
	defer w.wizardMu.Unlock()
	n := time.Now()
	for id, z := range w.wizards {
		if n.Sub(z.touched) > wizardTTL {
			delete(w.wizards, id)
		}
	}
	if c, err := r.Cookie(setupCookie); err == nil {
		if z := w.wizards[c.Value]; z != nil {
			z.touched = n
			return z
		}
	}
	id := rand.Text()
	z := &wizard{touched: n, TorrentPort: settings.Defaults().TorrentPort}
	w.wizards[id] = z
	http.SetCookie(rw, &http.Cookie{Name: setupCookie, Value: id, Path: "/setup", HttpOnly: true, Secure: secureRequest(r), SameSite: http.SameSiteStrictMode})
	return z
}

func (w *Web) derivedBase(r *http.Request) string {
	return strings.TrimRight(w.app.BaseURL(r), "/")
}

func (w *Web) setupPage(rw http.ResponseWriter, r *http.Request) {
	z := w.wizardFor(rw, r)
	step, _ := strconv.Atoi(r.URL.Query().Get("step"))
	if step < 1 || step > z.Reached+1 || step > setupSteps {
		step = min(z.Reached+1, setupSteps)
	}
	var gv *gluetunView
	if step == 2 {
		gv = w.detectGluetun(r.Context(), z)
	}
	w.renderSetup(rw, r, http.StatusOK, z, step, nil, nil, nil, gv)
}

// detectGluetun looks for gluetun's control server the first time the network step opens. When it
// answers, the step starts with Gluetun chosen, its URL filled in and the test already run, so the
// usual setup needs nothing typed.
func (w *Web) detectGluetun(ctx context.Context, z *wizard) *gluetunView {
	w.wizardMu.Lock()
	skip := z.detected || z.GluetunURL != ""
	z.detected = true
	w.wizardMu.Unlock()
	if skip {
		return nil
	}
	u := gluetun.Detect(ctx, gluetun.Candidates)
	if u == "" {
		return nil
	}
	w.wizardMu.Lock()
	z.Gluetun, z.GluetunURL = true, u
	w.wizardMu.Unlock()
	gv := testGluetun(ctx, u, "")
	gv.Found = true
	return &gv
}

func (w *Web) renderSetup(rw http.ResponseWriter, r *http.Request, status int, z *wizard, step int, errs, form map[string]string, pv *probeView, gv *gluetunView) {
	w.wizardMu.Lock()
	snapshot := *z
	w.wizardMu.Unlock()
	if form == nil {
		form = setupForm(&snapshot, step)
	}
	d := setupData{
		Step: step, Steps: []int{1, 2, 3, 4}, W: snapshot, Derived: w.derivedBase(r),
		Errors: errs, Form: form, Probe: pv, Gluetun: gv, S: w.app.Settings(),
	}
	w.renderPublic(rw, r, status, "setup", "Set up Plunder", d)
}

// setupForm fills a step's fields from what the wizard already holds.
func setupForm(z *wizard, step int) map[string]string {
	f := map[string]string{}
	switch step {
	case 1:
		f["username"] = z.Username
		if f["username"] == "" {
			f["username"] = "admin"
		}
	case 2:
		f["base_url"] = z.BaseURL
		f["url_mode"] = "auto"
		if z.FixedURL {
			f["url_mode"] = "fixed"
		}
		f["vpn"] = "none"
		if z.Gluetun {
			f["vpn"] = "gluetun"
		}
		f["gluetun_url"] = z.GluetunURL
		f["torrent_port"] = strconv.Itoa(z.TorrentPort)
	}
	return f
}

func (w *Web) setupPost(rw http.ResponseWriter, r *http.Request) {
	z := w.wizardFor(rw, r)
	step, _ := strconv.Atoi(r.PostFormValue("step"))
	if step < 1 || step > z.Reached+1 || step > setupSteps {
		http.Redirect(rw, r, "/setup", http.StatusSeeOther)
		return
	}
	action := r.PostFormValue("action")
	switch step {
	case 1:
		w.setupAccount(rw, r, z)
	case 2:
		w.setupNetwork(rw, r, z, action)
	case 3:
		w.setupUpstreams(rw, r, z, action)
	case 4:
		if action == "finish" {
			w.finishSetup(rw, r, z)
			return
		}
		http.Redirect(rw, r, "/setup?step=4", http.StatusSeeOther)
	}
}

func (w *Web) advance(rw http.ResponseWriter, r *http.Request, z *wizard, step int) {
	w.wizardMu.Lock()
	z.Reached = max(z.Reached, step)
	w.wizardMu.Unlock()
	next := step + 1
	if z.Reached >= 3 && step < 4 && r.PostFormValue("return") == "review" {
		next = 4
	}
	http.Redirect(rw, r, "/setup?step="+strconv.Itoa(next), http.StatusSeeOther)
}

func (w *Web) setupAccount(rw http.ResponseWriter, r *http.Request, z *wizard) {
	user := strings.TrimSpace(r.PostFormValue("username"))
	pw, confirm := r.PostFormValue("password"), r.PostFormValue("confirm")
	errs := map[string]string{}
	switch {
	case user == "":
		errs["username"] = "Enter a username."
	case len(user) > 64:
		errs["username"] = "At most 64 characters."
	}
	keep := pw == "" && confirm == "" && z.HasPassword()
	if !keep {
		switch {
		case len(pw) < minPassword:
			errs["password"] = "At least " + strconv.Itoa(minPassword) + " characters."
		case pw != confirm:
			errs["confirm"] = "Passwords don’t match."
		}
	}
	if len(errs) > 0 {
		w.renderSetup(rw, r, http.StatusUnprocessableEntity, z, 1, errs, map[string]string{"username": user}, nil, nil)
		return
	}
	var hash []byte
	if !keep {
		var err error
		if hash, err = hashPassword(pw); err != nil {
			w.serverError(rw, r, err)
			return
		}
	}
	w.wizardMu.Lock()
	z.Username = user
	if hash != nil {
		z.passHash = hash
	}
	w.wizardMu.Unlock()
	w.advance(rw, r, z, 1)
}

func (w *Web) setupNetwork(rw http.ResponseWriter, r *http.Request, z *wizard, action string) {
	form := map[string]string{
		"url_mode": r.PostFormValue("url_mode"), "base_url": strings.TrimRight(strings.TrimSpace(r.PostFormValue("base_url")), "/"),
		"vpn": r.PostFormValue("vpn"), "gluetun_url": strings.TrimRight(strings.TrimSpace(r.PostFormValue("gluetun_url")), "/"),
		"torrent_port": strings.TrimSpace(r.PostFormValue("torrent_port")),
	}
	key := r.PostFormValue("gluetun_key")
	w.wizardMu.Lock()
	if key == "" {
		key = z.gluetunKey
	}
	w.wizardMu.Unlock()

	if action == "test" {
		gv := testGluetun(r.Context(), form["gluetun_url"], key)
		w.renderSetup(rw, r, http.StatusOK, z, 2, nil, form, nil, &gv)
		return
	}

	errs := map[string]string{}
	s := settings.Defaults()
	if form["url_mode"] == "fixed" {
		s.BaseURL = form["base_url"]
		if s.BaseURL == "" {
			errs["base_url"] = "Enter a URL or choose Automatic."
		}
	}
	port, err := strconv.Atoi(form["torrent_port"])
	if err != nil {
		errs["torrent_port"] = "Port 0–65535."
	}
	s.TorrentPort = port
	if form["vpn"] == "gluetun" {
		s.GluetunURL = form["gluetun_url"]
		if s.GluetunURL == "" {
			errs["gluetun_url"] = "Enter a URL or choose None."
		}
		s.GluetunAPIKey = key
	}
	for k, v := range settingsErrors(s.Validate()) {
		if _, ok := errs[k]; !ok {
			errs[k] = v
		}
	}
	if action == "back" || len(errs) == 0 {
		w.wizardMu.Lock()
		z.FixedURL, z.BaseURL = form["url_mode"] == "fixed", form["base_url"]
		z.Gluetun, z.GluetunURL, z.gluetunKey = form["vpn"] == "gluetun", form["gluetun_url"], key
		if err == nil {
			z.TorrentPort = port
		}
		w.wizardMu.Unlock()
	}
	if action == "back" {
		http.Redirect(rw, r, "/setup?step=1", http.StatusSeeOther)
		return
	}
	if len(errs) > 0 {
		w.renderSetup(rw, r, http.StatusUnprocessableEntity, z, 2, errs, form, nil, nil)
		return
	}
	w.advance(rw, r, z, 2)
}

func (w *Web) setupUpstreams(rw http.ResponseWriter, r *http.Request, z *wizard, action string) {
	form := map[string]string{"url": strings.TrimSpace(r.PostFormValue("url")), "label": strings.TrimSpace(r.PostFormValue("label"))}
	if strings.HasPrefix(action, "remove-") {
		i, _ := strconv.Atoi(strings.TrimPrefix(action, "remove-"))
		w.wizardMu.Lock()
		if i >= 0 && i < len(z.Upstreams) {
			z.Upstreams = append(z.Upstreams[:i], z.Upstreams[i+1:]...)
		}
		w.wizardMu.Unlock()
		w.renderSetup(rw, r, http.StatusOK, z, 3, nil, form, nil, nil)
		return
	}
	if action == "back" {
		http.Redirect(rw, r, "/setup?step=2", http.StatusSeeOther)
		return
	}
	if form["url"] != "" {
		u, err := addon.NormalizeURL(form["url"])
		if err != nil {
			w.renderSetup(rw, r, http.StatusUnprocessableEntity, z, 3, map[string]string{"url": capitalize(err.Error()) + "."}, form, nil, nil)
			return
		}
		pv := w.probe(r.Context(), u)
		// Test only shows the result; adding needs a working addon unless the admin insists.
		if action == "test" || (pv.Err != "" && action != "force") {
			w.renderSetup(rw, r, http.StatusOK, z, 3, nil, form, &pv, nil)
			return
		}
		w.wizardMu.Lock()
		z.Upstreams = append(z.Upstreams, wizUpstream{URL: u, Label: form["label"], Name: pv.Name})
		w.wizardMu.Unlock()
		if action != "continue" {
			w.renderSetup(rw, r, http.StatusOK, z, 3, nil, map[string]string{}, &pv, nil)
			return
		}
	}
	w.advance(rw, r, z, 3)
}

func (w *Web) finishSetup(rw http.ResponseWriter, r *http.Request, z *wizard) {
	ctx := r.Context()
	// Two browsers finishing at once must not both create the admin.
	w.finishMu.Lock()
	defer w.finishMu.Unlock()
	if done, err := w.isSetUp(ctx); err != nil || done {
		http.Redirect(rw, r, "/login", http.StatusSeeOther)
		return
	}
	w.wizardMu.Lock()
	snap := *z
	w.wizardMu.Unlock()
	if snap.Reached < 3 || snap.Username == "" || len(snap.passHash) == 0 {
		http.Redirect(rw, r, "/setup", http.StatusSeeOther)
		return
	}
	s := w.app.Settings()
	s.BaseURL = ""
	if snap.FixedURL {
		s.BaseURL = snap.BaseURL
	}
	s.TorrentPort = snap.TorrentPort
	s.GluetunURL, s.GluetunAPIKey = "", ""
	if snap.Gluetun {
		s.GluetunURL, s.GluetunAPIKey = snap.GluetunURL, snap.gluetunKey
	}
	if err := s.Validate(); err != nil {
		w.renderSetup(rw, r, http.StatusUnprocessableEntity, z, 4, map[string]string{"_form": err.Error()}, nil, nil, nil)
		return
	}
	if err := w.app.Store.SetAdmin(ctx, store.Admin{Username: snap.Username, PasswordHash: snap.passHash}); err != nil {
		w.serverError(rw, r, err)
		return
	}
	restart, err := w.app.UpdateSettings(ctx, s)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	for _, u := range snap.Upstreams {
		if _, err := w.app.Store.CreateUpstream(ctx, store.Upstream{URL: u.URL, Label: u.Label, Enabled: true}); err != nil {
			w.serverError(rw, r, err)
			return
		}
	}
	if err := w.app.ReloadUpstreams(ctx); err != nil {
		w.log.Error("loading upstreams", "err", err)
	}
	w.setUp.Store(true)
	w.wizardMu.Lock()
	clear(w.wizards)
	w.wizardMu.Unlock()
	http.SetCookie(rw, &http.Cookie{Name: setupCookie, Path: "/setup", MaxAge: -1})
	if err := w.startSession(ctx, rw, r); err != nil {
		w.serverError(rw, r, err)
		return
	}
	w.log.Info("setup finished", "admin", snap.Username, "upstreams", len(snap.Upstreams))
	if restart {
		w.restartSoon()
		w.renderPublic(rw, r, http.StatusOK, "restarting", "Restarting Plunder", nil)
		return
	}
	setFlash(rw, "ok", "Setup complete.")
	http.Redirect(rw, r, "/admin/", http.StatusSeeOther)
}

// probeView is the outcome of testing an addon, worded for the admin.
type probeView struct {
	URL, Name, Err string
	Types          []string
	Streams, P2P   int
	Latency        time.Duration
}

func (w *Web) probe(ctx context.Context, manifestURL string) probeView {
	timeout := w.app.Settings().UpstreamTimeout
	res, err := addon.Probe(ctx, manifestURL, "Plunder/"+w.app.Version, timeout)
	pv := probeView{URL: manifestURL, Name: res.Name, Types: res.Types, Streams: res.Streams, P2P: res.P2P, Latency: res.Latency}
	if err != nil {
		msg := err.Error()
		if ctx.Err() == nil && strings.Contains(msg, "deadline exceeded") {
			msg = "no answer within " + formatDuration(timeout)
		}
		pv.Err = "Failed: " + msg + "."
	}
	return pv
}

// setupProbe and upstreamProbe answer the htmx Test button with just the result.
func (w *Web) setupProbe(rw http.ResponseWriter, r *http.Request) {
	w.probeFragment(rw, r, "setup")
}

func (w *Web) probeFragment(rw http.ResponseWriter, r *http.Request, page string) {
	u, err := addon.NormalizeURL(r.PostFormValue("url"))
	pv := probeView{}
	if err != nil {
		pv.Err = capitalize(err.Error()) + "."
	} else {
		pv = w.probe(r.Context(), u)
	}
	w.fragment(rw, r, http.StatusOK, page, "probe", &pv)
}

type gluetunView struct {
	Port  int
	Err   string
	Info  string // reachable, but no forwarded port yet
	Found bool   // the setup wizard found gluetun by itself
}

func testGluetun(ctx context.Context, rawURL, key string) gluetunView {
	if rawURL == "" {
		return gluetunView{Err: "Enter a URL first."}
	}
	s := settings.Defaults()
	s.GluetunURL = rawURL
	if errs := settingsErrors(s.Validate()); errs["gluetun_url"] != "" {
		return gluetunView{Err: errs["gluetun_url"] + "."}
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	port, err := gluetun.New(strings.TrimRight(rawURL, "/"), key).ForwardedPort(ctx)
	if err != nil {
		// The URL is already on screen; the underlying error says what went wrong.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return gluetunView{Err: "No answer: " + uerr.Err.Error() + "."}
		}
		return gluetunView{Err: capitalize(err.Error()) + "."}
	}
	if port == 0 {
		return gluetunView{Info: "Connected. Your VPN hasn’t forwarded a port yet: Plunder starts without one and switches over when it arrives."}
	}
	return gluetunView{Port: port}
}

// gluetunTest answers the htmx Test button on setup and settings. On settings an empty key field
// means the saved key.
func (w *Web) gluetunTest(rw http.ResponseWriter, r *http.Request) {
	key := r.PostFormValue("gluetun_key")
	page := "setup"
	if strings.HasPrefix(r.URL.Path, "/admin/") {
		page = "settings"
		if key == "" && r.PostFormValue("gluetun_key_clear") == "" {
			key = w.app.Settings().GluetunAPIKey
		}
	} else if key == "" {
		z := w.wizardFor(rw, r)
		w.wizardMu.Lock()
		key = z.gluetunKey
		w.wizardMu.Unlock()
	}
	gv := testGluetun(r.Context(), strings.TrimSpace(r.PostFormValue("gluetun_url")), key)
	w.fragment(rw, r, http.StatusOK, page, "gluetun", &gv)
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
