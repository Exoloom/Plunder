package web

import (
	"cmp"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"plunder/internal/addon"
	"plunder/internal/store"
)

type upstreamRow struct {
	U           store.Upstream
	Name, Host  string
	S           *addon.UpstreamStatus
	State       userStatus
	Pos         int
	First, Last bool
	Probe       *probeView
}

type upstreamsData struct {
	Rows            []upstreamRow
	Timeout         string
	PassthroughHTTP bool
}

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return "invalid URL"
}

func (w *Web) upstreamRows(r *http.Request) ([]upstreamRow, error) {
	list, err := w.app.Store.ListUpstreams(r.Context())
	if err != nil {
		return nil, err
	}
	status := map[int64]addon.UpstreamStatus{}
	for _, s := range w.app.Upstreams().Status() {
		status[s.ID] = s
	}
	rows := make([]upstreamRow, 0, len(list))
	for i, u := range list {
		row := upstreamRow{U: u, Host: hostOf(u.URL), Pos: i + 1, First: i == 0, Last: i == len(list)-1}
		if s, ok := status[u.ID]; ok && u.Enabled {
			row.S = &s
		}
		row.Name = u.Label
		if row.Name == "" && row.S != nil && row.S.Name != "" {
			row.Name = row.S.Name
		}
		if row.Name == "" {
			row.Name = row.Host
		}
		switch {
		case !u.Enabled:
			row.State = userStatus{"Disabled", ""}
		case row.S == nil:
			row.State = userStatus{"Starting", "warning"}
		case row.S.Loaded:
			row.State = userStatus{"Loaded", "ok"}
		case row.S.LastErr != "":
			row.State = userStatus{"Failed", "bad"}
		default:
			row.State = userStatus{"Loading", "warning"}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (w *Web) upstreams(rw http.ResponseWriter, r *http.Request) {
	w.renderUpstreams(rw, r, 0, nil)
}

func (w *Web) renderUpstreams(rw http.ResponseWriter, r *http.Request, probed int64, pv *probeView) {
	rows, err := w.upstreamRows(r)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	for i := range rows {
		if rows[i].U.ID == probed {
			rows[i].Probe = pv
		}
	}
	s := w.app.Settings()
	d := upstreamsData{Rows: rows, Timeout: formatDuration(s.UpstreamTimeout), PassthroughHTTP: s.PassthroughHTTP}
	w.renderAdmin(rw, r, http.StatusOK, "upstreams", "Upstreams", "upstreams", d)
}

func (w *Web) loadUpstream(rw http.ResponseWriter, r *http.Request) (store.Upstream, bool) {
	id, ok := pathID(r)
	if ok {
		list, err := w.app.Store.ListUpstreams(r.Context())
		if err != nil {
			w.serverError(rw, r, err)
			return store.Upstream{}, false
		}
		for _, u := range list {
			if u.ID == id {
				return u, true
			}
		}
	}
	w.notFound(rw, r)
	return store.Upstream{}, false
}

type upstreamData struct {
	New    bool
	U      store.Upstream
	Name   string
	Form   map[string]string
	Errors map[string]string
	Probe  *probeView
	// The probe failed; offer to add it anyway.
	Force bool
}

func (w *Web) upstreamPage(rw http.ResponseWriter, r *http.Request) {
	d := upstreamData{New: r.PathValue("id") == "", U: store.Upstream{Enabled: true}}
	if !d.New {
		var ok bool
		if d.U, ok = w.loadUpstream(rw, r); !ok {
			return
		}
	}
	d.Form = map[string]string{"url": d.U.URL, "label": d.U.Label}
	if d.U.Enabled {
		d.Form["enabled"] = "on"
	}
	w.renderUpstream(rw, r, http.StatusOK, d)
}

func (w *Web) renderUpstream(rw http.ResponseWriter, r *http.Request, status int, d upstreamData) {
	d.Name = d.U.Label
	if d.Name == "" {
		d.Name = hostOf(d.U.URL)
	}
	title := "Add upstream"
	if !d.New {
		title = "Edit " + d.Name
	}
	w.renderAdmin(rw, r, status, "upstream", title, "upstreams", d)
}

func (w *Web) saveUpstream(rw http.ResponseWriter, r *http.Request) {
	d := upstreamData{New: r.PathValue("id") == ""}
	if !d.New {
		var ok bool
		if d.U, ok = w.loadUpstream(rw, r); !ok {
			return
		}
	}
	r.ParseForm()
	d.Form = formValues(r.PostForm, "url", "label", "enabled")
	if d.New {
		d.Form["enabled"] = "on"
	}
	action := r.PostFormValue("action")
	u, err := addon.NormalizeURL(d.Form["url"])
	if err != nil {
		d.Errors = map[string]string{"url": capitalize(err.Error()) + "."}
		w.renderUpstream(rw, r, http.StatusUnprocessableEntity, d)
		return
	}
	// A new upstream is tested before it is saved; an edit is tested only on request.
	if action == "test" || (d.New && action != "force") {
		pv := w.probe(r.Context(), u)
		d.Probe = &pv
		if action == "test" || pv.Err != "" {
			d.Force = d.New && pv.Err != ""
			w.renderUpstream(rw, r, http.StatusOK, d)
			return
		}
	}
	ctx := r.Context()
	d.U.URL, d.U.Label, d.U.Enabled = u, strings.TrimSpace(d.Form["label"]), d.Form["enabled"] != ""
	msg := ""
	if d.New {
		created, err := w.app.Store.CreateUpstream(ctx, d.U)
		if err != nil {
			w.serverError(rw, r, err)
			return
		}
		d.U = created
		name := d.U.Label
		if d.Probe != nil {
			name = cmp.Or(name, d.Probe.Name)
		}
		msg = cmp.Or(name, "Upstream") + " added."
	} else {
		if err := w.app.Store.UpdateUpstream(ctx, d.U); err != nil {
			w.serverError(rw, r, err)
			return
		}
		msg = "Upstream saved."
	}
	w.reloadUpstreams(r)
	done(rw, r, "/admin/upstreams#up-"+strconv.FormatInt(d.U.ID, 10), msg)
}

func (w *Web) reloadUpstreams(r *http.Request) {
	if err := w.app.ReloadUpstreams(r.Context()); err != nil {
		w.log.Error("reloading upstreams", "err", err)
	}
}

// upstreamProbe answers the htmx Test button on the add and edit forms.
func (w *Web) upstreamProbe(rw http.ResponseWriter, r *http.Request) {
	w.probeFragment(rw, r, "upstream")
}

func (w *Web) upstreamEnabled(rw http.ResponseWriter, r *http.Request) {
	u, ok := w.loadUpstream(rw, r)
	if !ok {
		return
	}
	u.Enabled = r.PostFormValue("enabled") == "1"
	if err := w.app.Store.UpdateUpstream(r.Context(), u); err != nil {
		w.serverError(rw, r, err)
		return
	}
	w.reloadUpstreams(r)
	name := u.Label
	if name == "" {
		name = hostOf(u.URL)
	}
	msg := name + " disabled."
	if u.Enabled {
		msg = name + " enabled."
	}
	done(rw, r, "/admin/upstreams#up-"+strconv.FormatInt(u.ID, 10), msg)
}

func (w *Web) moveUpstream(rw http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		w.notFound(rw, r)
		return
	}
	ctx := r.Context()
	list, err := w.app.Store.ListUpstreams(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	ids := make([]int64, len(list))
	for i, u := range list {
		ids[i] = u.ID
	}
	i := slices.Index(ids, id)
	if i < 0 {
		w.notFound(rw, r)
		return
	}
	j := i - 1
	if r.PostFormValue("dir") == "down" {
		j = i + 1
	}
	if j >= 0 && j < len(ids) {
		ids[i], ids[j] = ids[j], ids[i]
		if err := w.app.Store.ReorderUpstreams(ctx, ids); err != nil {
			w.serverError(rw, r, err)
			return
		}
		w.reloadUpstreams(r)
		i = j
	}
	name := list[slices.IndexFunc(list, func(u store.Upstream) bool { return u.ID == id })].Label
	if name == "" {
		name = "The upstream"
	}
	done(rw, r, "/admin/upstreams#up-"+strconv.FormatInt(id, 10), "Moved to "+strconv.Itoa(i+1)+".")
}

func (w *Web) testUpstream(rw http.ResponseWriter, r *http.Request) {
	u, ok := w.loadUpstream(rw, r)
	if !ok {
		return
	}
	pv := w.probe(r.Context(), u.URL)
	if isHTMX(r) {
		w.fragment(rw, r, http.StatusOK, "upstreams", "probe", &pv)
		return
	}
	w.renderUpstreams(rw, r, u.ID, &pv)
}

func (w *Web) deleteUpstream(rw http.ResponseWriter, r *http.Request) {
	u, ok := w.loadUpstream(rw, r)
	if !ok {
		return
	}
	name := u.Label
	if name == "" {
		name = hostOf(u.URL)
	}
	if r.Method == http.MethodGet {
		w.confirm(rw, r, confirmation{
			Title:  "Remove " + name + "?",
			Body:   "New streams stop coming from it.",
			Action: r.URL.Path, Button: "Remove upstream", Back: "/admin/upstreams",
		})
		return
	}
	if err := w.app.Store.DeleteUpstream(r.Context(), u.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		w.serverError(rw, r, err)
		return
	}
	w.reloadUpstreams(r)
	done(rw, r, "/admin/upstreams", name+" removed.")
}
