package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"plunder/internal/store"
)

const dateTimeLocal = "2006-01-02T15:04"

type userStatus struct{ Label, Class string }

// statusOf is the one status shown for a user; the users filter offers the same labels.
func statusOf(u store.User, n time.Time) userStatus {
	switch {
	case u.Disabled:
		return userStatus{"Disabled", ""}
	case u.ExpiresAt != nil && !n.Before(*u.ExpiresAt):
		return userStatus{"Expired", "warning"}
	case u.Joined():
		return userStatus{"Active", "ok"}
	case inviteExpired(u, n):
		return userStatus{"Invite expired", "warning"}
	}
	return userStatus{"Invited", "info"}
}

var statusLabels = []string{"Active", "Invited", "Invite expired", "Disabled", "Expired"}

func inviteExpired(u store.User, n time.Time) bool {
	return u.InviteCode != "" && u.InviteExpiresAt != nil && !n.Before(*u.InviteExpiresAt)
}

// inviteChoices are how long a new invite link works; "never" means it doesn't expire.
var inviteChoices = []struct{ Value, Label string }{{"1", "1 day"}, {"7", "7 days"}, {"30", "30 days"}, {"never", "Never expires"}}

const defaultInviteDays = "7"

// inviteExpiry turns an invite choice into the link's expiry.
func inviteExpiry(choice string, n time.Time) (*time.Time, bool) {
	switch choice {
	case "never":
		return nil, true
	case "1", "7", "30":
		days, _ := strconv.Atoi(choice)
		return new(n.AddDate(0, 0, days)), true
	}
	return nil, false
}

func (w *Web) inviteURL(r *http.Request, u store.User) string {
	if u.InviteCode == "" {
		return ""
	}
	return w.derivedBase(r) + "/invite/" + u.InviteCode
}

type userRow struct {
	U          store.User
	Status     userStatus
	InviteURL  string // set while the invite link can be accepted
	PresetName string
	Used       int64
	Quota      int64 // 0: no quota
	Period     store.Period
	Live       bool
	OverQuota  bool
}

type usersData struct {
	Rows                              []userRow
	Total, Active, Invited, Streaming int
	Q, Status, Preset                 string
	Statuses                          []string
	Presets                           []store.Preset
	Monthly                           bool
	Filtered                          bool
}

func presetNames(ps []store.Preset) map[int64]string {
	m := make(map[int64]string, len(ps))
	for _, p := range ps {
		m[p.ID] = p.Name
	}
	return m
}

func (w *Web) users(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	users, err := w.app.Store.ListUsers(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	presets, err := w.app.Store.ListPresets(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	names := presetNames(presets)
	live := map[int64]bool{}
	for _, s := range w.app.LiveStreams() {
		live[s.UserID] = true
	}
	q := r.URL.Query()
	d := usersData{Q: strings.TrimSpace(q.Get("q")), Status: q.Get("status"), Preset: q.Get("preset"), Statuses: statusLabels,
		Presets: presets, Total: len(users), Monthly: true}
	d.Filtered = d.Q != "" || d.Status != "" || d.Preset != ""
	n := time.Now()
	for _, u := range users {
		st := statusOf(u, n)
		switch st.Label {
		case "Active":
			d.Active++
		case "Invited":
			d.Invited++
		}
		if live[u.ID] {
			d.Streaming++
		}
		if d.Q != "" && !strings.Contains(strings.ToLower(u.Name), strings.ToLower(d.Q)) {
			continue
		}
		if d.Status != "" && !strings.EqualFold(d.Status, st.Label) {
			continue
		}
		switch d.Preset {
		case "":
		case "none":
			if u.PresetID != nil {
				continue
			}
		default:
			if u.PresetID == nil || strconv.FormatInt(*u.PresetID, 10) != d.Preset {
				continue
			}
		}
		used, lim, _, err := w.app.UserUsage(ctx, u)
		if err != nil {
			w.serverError(rw, r, err)
			return
		}
		row := userRow{U: u, Status: st, Used: used, Period: store.Month, Live: live[u.ID]}
		if u.InviteUsable(n) {
			row.InviteURL = w.inviteURL(r, u)
		}
		if u.PresetID != nil {
			row.PresetName = names[*u.PresetID]
		}
		if lim.QuotaPeriod != nil {
			row.Period = *lim.QuotaPeriod
		}
		if lim.QuotaBytes != nil {
			row.Quota = *lim.QuotaBytes
			row.OverQuota = used >= row.Quota
		}
		if row.Period != store.Month {
			d.Monthly = false
		}
		d.Rows = append(d.Rows, row)
	}
	w.renderAdmin(rw, r, http.StatusOK, "users", "Users", "users", d)
}

type userData struct {
	U          store.User
	Status     userStatus
	Presets    []store.Preset
	PresetID   int64
	Editor     *limitsEditor
	Profile    map[string]string
	ProfileErr map[string]string
	Used       int64
	Limits     store.Limits
	Start, End time.Time
	Streams    int
	Torrents   int
	InstallURL string
	InviteURL  string
	InviteGone bool // the open invite link has expired
	// InviteBlocked says why an unexpired invite link won't open right now.
	InviteBlocked string
	Playbacks     []store.Playback
}

func (d userData) Period() store.Period {
	if d.Limits.QuotaPeriod != nil {
		return *d.Limits.QuotaPeriod
	}
	return store.Month
}

// Quota is the effective data quota in bytes, 0 when there is none.
func (d userData) Quota() int64 {
	if d.Limits.QuotaBytes != nil {
		return *d.Limits.QuotaBytes
	}
	return 0
}

func (d userData) Left() int64 { return max(d.Quota()-d.Used, 0) }

func (d userData) MaxStreams() string  { return capText(d.Limits.MaxStreams) }
func (d userData) MaxTorrents() string { return capText(d.Limits.MaxTorrents) }

func capText(n *int) string {
	if n == nil {
		return "Unlimited"
	}
	return strconv.Itoa(*n)
}

func profileForm(u store.User) map[string]string {
	f := map[string]string{"name": u.Name, "notes": u.Notes}
	if u.ExpiresAt != nil {
		f["expires"] = u.ExpiresAt.In(time.Local).Format(dateTimeLocal)
	}
	return f
}

// editorFor builds the limit editor for a user on a preset (0: none).
func (w *Web) editorFor(ctx context.Context, own store.Limits, presetID int64, presets []store.Preset) (*limitsEditor, error) {
	ups, err := w.app.Store.ListUpstreams(ctx)
	if err != nil {
		return nil, err
	}
	var base store.Limits
	name := ""
	for _, p := range presets {
		if p.ID == presetID {
			base, name = p.Limits, p.Name
		}
	}
	return newLimitsEditor(false, own, base, name, ups), nil
}

type newUserData struct {
	Presets    []store.Preset
	PresetID   int64
	Profile    map[string]string
	ProfileErr map[string]string
	Invite     string // invite choice
	InviteErr  string
}

func (w *Web) newUser(rw http.ResponseWriter, r *http.Request) {
	presets, err := w.app.Store.ListPresets(r.Context())
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	var pid int64
	for _, p := range presets {
		if p.IsDefault {
			pid = p.ID
		}
	}
	d := newUserData{Presets: presets, PresetID: pid, Profile: map[string]string{}, Invite: defaultInviteDays}
	w.renderAdmin(rw, r, http.StatusOK, "user_new", "Add user", "users", d)
}

// parseProfile reads the name, expiry and notes fields shared by Add user and the profile form.
func parseProfile(f url.Values, u *store.User) map[string]string {
	errs := map[string]string{}
	u.Name = strings.TrimSpace(f.Get("name"))
	if u.Name == "" {
		errs["name"] = "Enter a name."
	} else if len(u.Name) > 80 {
		errs["name"] = "At most 80 characters."
	}
	u.Notes = strings.TrimSpace(f.Get("notes"))
	u.ExpiresAt = nil
	if s := strings.TrimSpace(f.Get("expires")); s != "" {
		t, err := time.ParseInLocation(dateTimeLocal, s, time.Local)
		if err != nil {
			errs["expires"] = "Enter a date and time."
		} else {
			u.ExpiresAt = &t
		}
	}
	return errs
}

func formPreset(f url.Values) *int64 {
	id, err := strconv.ParseInt(f.Get("preset"), 10, 64)
	if err != nil || id <= 0 {
		return nil
	}
	return &id
}

func (w *Web) createUser(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	r.ParseForm()
	var u store.User
	perrs := parseProfile(r.PostForm, &u)
	u.PresetID = formPreset(r.PostForm)
	choice := r.PostFormValue("days")
	exp, ok := inviteExpiry(choice, time.Now())
	if len(perrs) > 0 || !ok {
		presets, err := w.app.Store.ListPresets(ctx)
		if err != nil {
			w.serverError(rw, r, err)
			return
		}
		d := newUserData{Presets: presets, PresetID: presetOf(u), Profile: formValues(r.PostForm, "name", "expires", "notes"),
			ProfileErr: perrs, Invite: choice}
		if !ok {
			d.Invite, d.InviteErr = defaultInviteDays, "Choose a duration."
		}
		w.renderAdmin(rw, r, http.StatusUnprocessableEntity, "user_new", "Add user", "users", d)
		return
	}
	u.InviteExpiresAt = exp
	nu, err := w.app.Store.CreateUser(ctx, u)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	w.log.Info("user added", "user", nu.Name)
	done(rw, r, userURL(nu.ID)+"#invite", nu.Name+" added.")
}

func formValues(f url.Values, keys ...string) map[string]string {
	m := make(map[string]string, len(keys))
	for _, k := range keys {
		m[k] = f.Get(k)
	}
	return m
}

// loadUser finds the user in the path, answering 404 itself when there is none.
func (w *Web) loadUser(rw http.ResponseWriter, r *http.Request) (store.User, bool) {
	id, ok := pathID(r)
	if !ok {
		w.notFound(rw, r)
		return store.User{}, false
	}
	u, err := w.app.Store.User(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		w.notFound(rw, r)
		return store.User{}, false
	}
	if err != nil {
		w.serverError(rw, r, err)
		return store.User{}, false
	}
	return u, true
}

func (w *Web) userData(r *http.Request, u store.User, presetID int64) (userData, error) {
	ctx := r.Context()
	presets, err := w.app.Store.ListPresets(ctx)
	if err != nil {
		return userData{}, err
	}
	ed, err := w.editorFor(ctx, u.Limits, presetID, presets)
	if err != nil {
		return userData{}, err
	}
	used, lim, start, err := w.app.UserUsage(ctx, u)
	if err != nil {
		return userData{}, err
	}
	pbs, err := w.app.Store.ListPlaybacks(ctx, store.PlaybackFilter{UserID: &u.ID, Limit: 8})
	if err != nil {
		return userData{}, err
	}
	n := time.Now()
	d := userData{
		U: u, Status: statusOf(u, n), Presets: presets, PresetID: presetID, Editor: ed,
		Profile: profileForm(u), Used: used, Limits: lim, Start: start,
		InstallURL: w.derivedBase(r) + "/u/" + u.Token, InviteURL: w.inviteURL(r, u), InviteGone: inviteExpired(u, n), Playbacks: pbs,
	}
	switch {
	case u.InviteCode == "" || d.InviteGone:
	case u.Disabled:
		d.InviteBlocked = "Won’t open while disabled."
	case !u.InviteUsable(n):
		d.InviteBlocked = "Won’t open: account expired."
	}
	switch d.Period() {
	case store.Day:
		d.End = start.AddDate(0, 0, 1)
	case store.Week:
		d.End = start.AddDate(0, 0, 7)
	default:
		d.End = start.AddDate(0, 1, 0)
	}
	var hashes []string
	for _, s := range w.app.LiveStreams() {
		if s.UserID == u.ID {
			d.Streams++
			if !slices.Contains(hashes, s.InfoHash) {
				hashes = append(hashes, s.InfoHash)
			}
		}
	}
	d.Torrents = len(hashes)
	return d, nil
}

func presetOf(u store.User) int64 {
	if u.PresetID != nil {
		return *u.PresetID
	}
	return 0
}

func (w *Web) userPage(rw http.ResponseWriter, r *http.Request) {
	u, ok := w.loadUser(rw, r)
	if !ok {
		return
	}
	d, err := w.userData(r, u, presetOf(u))
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	w.renderAdmin(rw, r, http.StatusOK, "user", u.Name, "users", d)
}

func userURL(id int64) string { return "/admin/users/" + strconv.FormatInt(id, 10) }

func (w *Web) userProfile(rw http.ResponseWriter, r *http.Request) {
	u, ok := w.loadUser(rw, r)
	if !ok {
		return
	}
	r.ParseForm()
	edited := u
	if errs := parseProfile(r.PostForm, &edited); len(errs) > 0 {
		d, err := w.userData(r, u, presetOf(u))
		if err != nil {
			w.serverError(rw, r, err)
			return
		}
		d.Profile, d.ProfileErr = formValues(r.PostForm, "name", "expires", "notes"), errs
		w.renderAdmin(rw, r, http.StatusUnprocessableEntity, "user", u.Name, "users", d)
		return
	}
	if err := w.app.Store.UpdateUser(r.Context(), edited); err != nil {
		w.serverError(rw, r, err)
		return
	}
	done(rw, r, userURL(u.ID)+"#profile", "Profile saved.")
}

func (w *Web) userLimits(rw http.ResponseWriter, r *http.Request) {
	u, ok := w.loadUser(rw, r)
	if !ok {
		return
	}
	r.ParseForm()
	lim, errs := parseLimits(r.PostForm, false)
	pid := formPreset(r.PostForm)
	preview := r.PostFormValue("action") == "preview"
	if preview || len(errs) > 0 {
		var p int64
		if pid != nil {
			p = *pid
		}
		d, err := w.userData(r, u, p)
		if err != nil {
			w.serverError(rw, r, err)
			return
		}
		status := http.StatusUnprocessableEntity
		if preview {
			status, errs = http.StatusOK, nil
		}
		d.Editor.keepForm(r.PostForm, errs)
		if isHTMX(r) {
			w.fragment(rw, r, http.StatusOK, "user", "limits-card", d)
			return
		}
		w.renderAdmin(rw, r, status, "user", u.Name, "users", d)
		return
	}
	u.Limits, u.PresetID = lim, pid
	if err := w.app.Store.UpdateUser(r.Context(), u); err != nil {
		w.serverError(rw, r, err)
		return
	}
	done(rw, r, userURL(u.ID)+"#limits", "Limits saved.")
}

func (w *Web) userDisable(rw http.ResponseWriter, r *http.Request) {
	u, ok := w.loadUser(rw, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		w.confirm(rw, r, confirmation{
			Title:  "Disable " + u.Name + "?",
			Body:   "Streams stop and the install link stops working.",
			Action: r.URL.Path, Button: "Disable user", Back: userURL(u.ID),
		})
		return
	}
	u.Disabled = true
	if err := w.app.Store.UpdateUser(r.Context(), u); err != nil {
		w.serverError(rw, r, err)
		return
	}
	w.app.KillUserStreams(u.ID)
	done(rw, r, backTo(r, userURL(u.ID)), u.Name+" disabled.")
}

func (w *Web) userEnable(rw http.ResponseWriter, r *http.Request) {
	u, ok := w.loadUser(rw, r)
	if !ok {
		return
	}
	u.Disabled = false
	if err := w.app.Store.UpdateUser(r.Context(), u); err != nil {
		w.serverError(rw, r, err)
		return
	}
	done(rw, r, backTo(r, userURL(u.ID)), u.Name+" enabled.")
}

func (w *Web) userToken(rw http.ResponseWriter, r *http.Request) {
	u, ok := w.loadUser(rw, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		w.confirm(rw, r, confirmation{
			Title:  "New install link for " + u.Name + "?",
			Body:   "The old link stops working; they must reinstall.",
			Action: r.URL.Path, Button: "Make new link", Back: userURL(u.ID) + "#install",
		})
		return
	}
	if _, err := w.app.Store.RegenerateToken(r.Context(), u.ID); err != nil {
		w.serverError(rw, r, err)
		return
	}
	w.app.KillUserStreams(u.ID)
	done(rw, r, userURL(u.ID)+"#install", "New install link made.")
}

// userInvite issues a fresh invite link: for someone who hasn't joined yet, or for a member who
// lost their install link and needs a way back to it.
func (w *Web) userInvite(rw http.ResponseWriter, r *http.Request) {
	u, ok := w.loadUser(rw, r)
	if !ok {
		return
	}
	n := time.Now()
	choice := r.FormValue("days")
	exp, valid := inviteExpiry(choice, n)
	if !valid {
		choice = defaultInviteDays
		exp, _ = inviteExpiry(choice, n)
	}
	if r.Method == http.MethodGet {
		body := "Never expires."
		if exp != nil {
			body = "Expires " + formatDateTime(*exp) + "."
		}
		open := u.InviteUsable(n)
		if open {
			body = "The current invite link stops working. " + body
		}
		w.confirm(rw, r, confirmation{
			Title: "New invite link for " + u.Name + "?", Body: body,
			Action: r.URL.Path, Button: "Make invite link", Back: userURL(u.ID) + "#invite",
			Fields: map[string]string{"days": choice}, Plain: !open,
		})
		return
	}
	if _, err := w.app.Store.NewInvite(r.Context(), u.ID, exp); err != nil {
		w.serverError(rw, r, err)
		return
	}
	done(rw, r, userURL(u.ID)+"#invite", "New invite link made.")
}

func (w *Web) userDelete(rw http.ResponseWriter, r *http.Request) {
	u, ok := w.loadUser(rw, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		w.confirm(rw, r, confirmation{
			Title:  "Delete " + u.Name + "?",
			Body:   "Their account and history are deleted. This can’t be undone.",
			Action: r.URL.Path, Button: "Delete user", Back: userURL(u.ID),
		})
		return
	}
	w.app.KillUserStreams(u.ID)
	if err := w.app.Store.DeleteUser(r.Context(), u.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		w.serverError(rw, r, err)
		return
	}
	w.log.Info("user deleted", "user", u.Name)
	done(rw, r, "/admin/users", u.Name+" deleted.")
}

// backTo honors a same-site return path from the form, for actions offered on several pages.
func backTo(r *http.Request, fallback string) string {
	if b := r.PostFormValue("back"); strings.HasPrefix(b, "/admin/") && !strings.HasPrefix(b, "//") {
		return b
	}
	return fallback
}
