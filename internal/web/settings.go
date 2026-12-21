package web

import (
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"plunder/internal/settings"
	"plunder/internal/store"
)

// settingsFields maps the start of each settings.Validate message to the form field it is about.
var settingsFields = []struct{ prefix, field string }{
	{"Public URL", "base_url"},
	{"Log level", "log_level"},
	{"Cache size", "cache_size"},
	{"Idle timeout", "idle_timeout"},
	{"Readahead", "readahead"},
	{"Metadata timeout", "metadata_timeout"},
	{"Upstream timeout", "upstream_timeout"},
	{"Upload limit", "upload_limit"},
	{"Seed ratio", "seed_ratio"},
	{"Seed time", "seed_time"},
	{"Torrent port", "torrent_port"},
	{"Gluetun control URL", "gluetun_url"},
	{"History retention", "history_retention"},
}

// settingsErrors splits a settings validation error into messages per form field.
func settingsErrors(err error) map[string]string {
	errs := map[string]string{}
	if err == nil {
		return errs
	}
	list := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		list = j.Unwrap()
	}
	for _, e := range list {
		field, msg := "_form", e.Error()
		for _, f := range settingsFields {
			if rest, ok := strings.CutPrefix(msg, f.prefix); ok {
				// The field's label already names it: "must be at least 1 GB" reads as "Must be at least 1 GB."
				field, msg = f.field, capitalize(strings.TrimSpace(rest))
				break
			}
		}
		if errs[field] != "" {
			errs[field] += " "
		}
		errs[field] += msg + "."
	}
	return errs
}

// parseDuration accepts Go durations plus whole days ("90d").
func parseDuration(s string) (time.Duration, error) {
	s = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	if d, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseFloat(d, 64)
		if err != nil || n < 0 || n > 36500 {
			return 0, errors.New("bad duration")
		}
		return time.Duration(n * float64(24*time.Hour)), nil
	}
	return time.ParseDuration(s)
}

type sessionRow struct {
	S       store.Session
	Current bool
}

type settingsData struct {
	Form     map[string]string
	Errors   map[string]string
	KeySet   bool
	Derived  string
	Sessions []sessionRow
	PwErrors map[string]string
	Gluetun  *gluetunView
	Saved    bool
	Restart  bool
}

func (d settingsData) Err(k string) string { return d.Errors[k] }

// Invalid lists the fields with errors, in form order, for the summary above the form.
func (d settingsData) Invalid() []struct{ Key, Label string } {
	var out []struct{ Key, Label string }
	for _, f := range settingsFields {
		if d.Errors[f.field] != "" {
			out = append(out, struct{ Key, Label string }{f.field, f.prefix})
		}
	}
	return out
}
func (d settingsData) Val(k string) string { return d.Form[k] }

func settingsForm(s settings.Settings) map[string]string {
	f := map[string]string{
		"base_url":          s.BaseURL,
		"log_level":         s.LogLevel,
		"history_retention": strconv.Itoa(int(s.HistoryRetention / (24 * time.Hour))),
		"cache_size":        settings.FormatSize(s.CacheSize),
		"idle_timeout":      formatDuration(s.IdleTimeout),
		"readahead_mode":    "auto",
		"readahead":         "8 MB",
		"metadata_timeout":  formatDuration(s.MetadataTimeout),
		"upstream_timeout":  formatDuration(s.UpstreamTimeout),
		"seed_ratio":        strconv.FormatFloat(s.SeedRatio, 'f', -1, 64),
		"seed_time":         formatDuration(s.SeedTime),
		"torrent_port":      strconv.Itoa(s.TorrentPort),
		"gluetun_url":       s.GluetunURL,
	}
	if s.UploadLimitMbps > 0 {
		f["upload_limit"] = formatNum(s.UploadLimitMbps)
	}
	if s.Readahead > 0 {
		f["readahead_mode"], f["readahead"] = "fixed", settings.FormatSize(s.Readahead)
	}
	for k, on := range map[string]bool{"passthrough_http": s.PassthroughHTTP, "upload": s.Upload} {
		if on {
			f[k] = "on"
		}
	}
	return f
}

func (w *Web) settingsPage(rw http.ResponseWriter, r *http.Request) {
	w.renderSettings(rw, r, http.StatusOK, settingsData{Form: settingsForm(w.app.Settings())})
}

func (w *Web) renderSettings(rw http.ResponseWriter, r *http.Request, status int, d settingsData) {
	sessions, err := w.app.Store.ListSessions(r.Context())
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	cur := sessionID(r)
	for _, s := range sessions {
		if time.Now().Before(s.ExpiresAt) {
			d.Sessions = append(d.Sessions, sessionRow{S: s, Current: s.ID == cur})
		}
	}
	d.KeySet = w.app.Settings().GluetunAPIKey != ""
	d.Derived = w.derivedBase(r)
	if w.app.Settings().BaseURL != "" {
		// BaseURL(r) returns the setting itself; show what the request alone would give.
		scheme := "http"
		if secureRequest(r) {
			scheme = "https"
		}
		d.Derived = scheme + "://" + r.Host
	}
	w.renderAdmin(rw, r, status, "settings", "Settings", "settings", d)
}

// parseSettings applies the settings form over cur, collecting a message per invalid field.
func parseSettings(f url.Values, cur settings.Settings) (settings.Settings, map[string]string) {
	s := cur
	errs := map[string]string{}
	val := func(k string) string { return strings.TrimSpace(f.Get(k)) }
	s.BaseURL = strings.TrimRight(val("base_url"), "/")
	s.LogLevel = val("log_level")
	if n, err := strconv.Atoi(val("history_retention")); err != nil || n < 1 {
		errs["history_retention"] = "Whole days, at least 1."
	} else {
		s.HistoryRetention = time.Duration(n) * 24 * time.Hour
	}
	size := func(k, label string, dst *int64) {
		n, err := settings.ParseSize(val(k))
		if err != nil {
			errs[k] = "Use a size like 20 GB."
			return
		}
		*dst = n
	}
	dur := func(k, label string, dst *time.Duration) {
		d, err := parseDuration(val(k))
		if err != nil {
			errs[k] = "Use a duration like 30s, 10m, 24h or 7d."
			return
		}
		*dst = d
	}
	size("cache_size", "Cache size", &s.CacheSize)
	dur("idle_timeout", "Idle timeout", &s.IdleTimeout)
	s.Readahead = 0
	if val("readahead_mode") == "fixed" {
		size("readahead", "Readahead", &s.Readahead)
		if s.Readahead == 0 && errs["readahead"] == "" {
			errs["readahead"] = "At least 1 MB, or choose Automatic."
		}
	}
	dur("metadata_timeout", "Metadata timeout", &s.MetadataTimeout)
	dur("upstream_timeout", "Upstream timeout", &s.UpstreamTimeout)
	s.PassthroughHTTP = f.Get("passthrough_http") != ""
	s.Upload = f.Get("upload") != ""
	if v := val("upload_limit"); v == "" {
		s.UploadLimitMbps = 0
	} else if n, err := strconv.ParseFloat(v, 64); err != nil || !(n >= 0) {
		errs["upload_limit"] = "Mbps, or empty for unlimited."
	} else {
		s.UploadLimitMbps = n
	}
	if v, err := strconv.ParseFloat(val("seed_ratio"), 64); err != nil || math.IsNaN(v) {
		errs["seed_ratio"] = "A number like 1.5 (0 = off)."
	} else {
		s.SeedRatio = v
	}
	dur("seed_time", "Seed time", &s.SeedTime)
	if n, err := strconv.Atoi(val("torrent_port")); err != nil {
		errs["torrent_port"] = "Port 0–65535 (0 = random)."
	} else {
		s.TorrentPort = n
	}
	s.GluetunURL = strings.TrimRight(val("gluetun_url"), "/")
	switch {
	case f.Get("gluetun_key_clear") != "":
		s.GluetunAPIKey = ""
	case f.Get("gluetun_key") != "":
		s.GluetunAPIKey = f.Get("gluetun_key")
	}
	for k, v := range settingsErrors(s.Validate()) {
		if errs[k] == "" {
			errs[k] = v
		}
	}
	return s, errs
}

func (w *Web) saveSettings(rw http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	form := formValues(r.PostForm, "base_url", "log_level", "history_retention", "cache_size", "idle_timeout",
		"readahead_mode", "readahead", "metadata_timeout", "upstream_timeout", "passthrough_http", "upload",
		"upload_limit", "seed_ratio", "seed_time", "torrent_port", "gluetun_url")
	if r.PostFormValue("action") == "test-gluetun" {
		key := r.PostFormValue("gluetun_key")
		if key == "" && r.PostFormValue("gluetun_key_clear") == "" {
			key = w.app.Settings().GluetunAPIKey
		}
		gv := testGluetun(r.Context(), form["gluetun_url"], key)
		w.renderSettings(rw, r, http.StatusOK, settingsData{Form: form, Gluetun: &gv})
		return
	}
	s, errs := parseSettings(r.PostForm, w.app.Settings())
	if len(errs) > 0 {
		w.renderSettings(rw, r, http.StatusUnprocessableEntity, settingsData{Form: form, Errors: errs})
		return
	}
	restart, err := w.app.UpdateSettings(r.Context(), s)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	msg := "Settings saved."
	if restart {
		msg = "Settings saved. Restart required."
	}
	done(rw, r, "/admin/settings", msg)
}

func (w *Web) changePassword(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	adm, err := w.app.Store.Admin(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	errs := map[string]string{}
	pw, confirm := r.PostFormValue("new_password"), r.PostFormValue("confirm_password")
	if bcrypt.CompareHashAndPassword(adm.PasswordHash, []byte(r.PostFormValue("current_password"))) != nil {
		errs["current_password"] = "Wrong password."
	}
	switch {
	case len(pw) < minPassword:
		errs["new_password"] = "At least " + strconv.Itoa(minPassword) + " characters."
	case pw != confirm:
		errs["confirm_password"] = "Passwords don’t match."
	}
	if len(errs) > 0 {
		w.renderSettings(rw, r, http.StatusUnprocessableEntity, settingsData{Form: settingsForm(w.app.Settings()), PwErrors: errs})
		return
	}
	hash, err := hashPassword(pw)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	adm.PasswordHash = hash
	if err := w.app.Store.SetAdmin(ctx, adm); err != nil {
		w.serverError(rw, r, err)
		return
	}
	if err := w.app.Store.DeleteSessions(ctx); err != nil {
		w.serverError(rw, r, err)
		return
	}
	// Every session ended with the old password; this browser gets a fresh one.
	if err := w.startSession(ctx, rw, r); err != nil {
		w.serverError(rw, r, err)
		return
	}
	w.log.Info("admin password changed")
	done(rw, r, "/admin/settings#security", "Password changed.")
}

func (w *Web) revokeSession(rw http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == sessionID(r) {
		http.Error(rw, "Use Sign out to end this session.", http.StatusBadRequest)
		return
	}
	if err := w.app.Store.DeleteSession(r.Context(), id); err != nil && !errors.Is(err, store.ErrNotFound) {
		w.serverError(rw, r, err)
		return
	}
	done(rw, r, "/admin/settings#security", "Signed out.")
}

func (w *Web) revokeOtherSessions(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sessions, err := w.app.Store.ListSessions(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	n := 0
	for _, s := range sessions {
		if s.ID != sessionID(r) {
			if err := w.app.Store.DeleteSession(ctx, s.ID); err == nil {
				n++
			}
		}
	}
	done(rw, r, "/admin/settings#security", "Signed out "+plural(n, "session", "sessions")+".")
}
