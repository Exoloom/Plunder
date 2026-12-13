package web

import (
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	"rsc.io/qr"

	"plunder/internal/store"
)

type inviteData struct {
	Code    string
	Name    string // set while the invite can be accepted
	Expires *time.Time
}

// invitePage greets the invited person. Accepting takes a POST, so link previews in chat apps
// don't use the invite up.
func (w *Web) invitePage(rw http.ResponseWriter, r *http.Request) {
	u, err := w.app.Store.UserByInviteCode(r.Context(), r.PathValue("code"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		w.renderPublic(rw, r, http.StatusNotFound, "invite", "Your invitation", inviteData{})
	case err != nil:
		w.serverError(rw, r, err)
	case !u.InviteUsable(time.Now()):
		w.renderPublic(rw, r, http.StatusGone, "invite", "Your invitation", inviteData{})
	default:
		w.renderPublic(rw, r, http.StatusOK, "invite", "Your invitation", inviteData{Code: u.InviteCode, Name: u.Name, Expires: u.InviteExpiresAt})
	}
}

func (w *Web) invitePost(rw http.ResponseWriter, r *http.Request) {
	u, err := w.app.Store.AcceptInvite(r.Context(), r.PathValue("code"), time.Now())
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrInviteUnusable):
		w.renderPublic(rw, r, http.StatusGone, "invite", "Your invitation", inviteData{})
		return
	case err != nil:
		w.serverError(rw, r, err)
		return
	}
	w.log.Info("invite accepted", "user", u.Name)
	http.Redirect(rw, r, "/u/"+u.Token, http.StatusSeeOther)
}

type installData struct {
	Name        string
	ManifestURL string
	StremioURL  template.URL
	QR          template.HTML
	Denied      string
	Expires     *time.Time
	Quota       int64
	Used        int64
	Period      store.Period
	Resets      time.Time
}

func (w *Web) installPage(rw http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	u, err := w.app.Store.UserByToken(r.Context(), tok)
	if errors.Is(err, store.ErrNotFound) || (err == nil && tok != u.Token) {
		w.notFound(rw, r)
		return
	}
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	acc, err := w.app.Access(r.Context(), u)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	manifest := w.derivedBase(r) + "/" + u.Token + "/manifest.json"
	d := installData{Name: u.Name, ManifestURL: manifest, Denied: acc.Denied, Expires: u.ExpiresAt, Used: acc.Used, Period: store.Month}
	if _, rest, ok := strings.Cut(manifest, "://"); ok {
		d.StremioURL = template.URL("stremio://" + rest)
	}
	if acc.Limits.QuotaBytes != nil {
		d.Quota = *acc.Limits.QuotaBytes
	}
	if acc.Limits.QuotaPeriod != nil {
		d.Period = *acc.Limits.QuotaPeriod
	}
	switch d.Period {
	case store.Day:
		d.Resets = acc.PeriodStart.AddDate(0, 0, 1)
	case store.Week:
		d.Resets = acc.PeriodStart.AddDate(0, 0, 7)
	default:
		d.Resets = acc.PeriodStart.AddDate(0, 1, 0)
	}
	d.QR, err = qrSVG(manifest)
	if err != nil {
		w.log.Warn("making install QR code", "err", err)
	}
	// The page holds the user's secret link: keep it out of caches and other sites' Referer.
	rw.Header().Set("Referrer-Policy", "no-referrer")
	w.renderPublic(rw, r, http.StatusOK, "install", "Install Plunder", d)
}

// qrSVG draws text as a black-on-white QR code with the standard four-module quiet zone.
func qrSVG(text string) (template.HTML, error) {
	c, err := qr.Encode(text, qr.M)
	if err != nil {
		return "", err
	}
	const quiet = 4
	n := c.Size + 2*quiet
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ` + strconv.Itoa(n) + ` ` + strconv.Itoa(n) +
		`" role="img" aria-label="QR code of the install link"><rect width="100%" height="100%" fill="#fff"/><path fill="#000" d="`)
	for y := range c.Size {
		for x := 0; x < c.Size; {
			if !c.Black(x, y) {
				x++
				continue
			}
			run := 1
			for x+run < c.Size && c.Black(x+run, y) {
				run++
			}
			b.WriteString("M" + strconv.Itoa(x+quiet) + " " + strconv.Itoa(y+quiet) + "h" + strconv.Itoa(run) + "v1h-" + strconv.Itoa(run) + "z")
			x += run
		}
	}
	b.WriteString(`"/></svg>`)
	return template.HTML(b.String()), nil
}
