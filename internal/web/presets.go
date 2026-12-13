package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"plunder/internal/store"
)

type presetRow struct {
	P       store.Preset
	Summary []string
	Users   int
}

type presetsData struct {
	Rows []presetRow
}

type presetData struct {
	P      store.Preset
	New    bool
	Users  int
	Editor *limitsEditor
	Errors map[string]string
}

// presetUse counts the users assigned to each preset.
func (w *Web) presetUse(r *http.Request) (map[int64]int, error) {
	us, err := w.app.Store.ListUsers(r.Context())
	if err != nil {
		return nil, err
	}
	users := map[int64]int{}
	for _, u := range us {
		if u.PresetID != nil {
			users[*u.PresetID]++
		}
	}
	return users, nil
}

func (w *Web) presets(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ps, err := w.app.Store.ListPresets(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	ups, err := w.app.Store.ListUpstreams(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	users, err := w.presetUse(r)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	d := presetsData{}
	for _, p := range ps {
		d.Rows = append(d.Rows, presetRow{P: p, Summary: describeLimits(p.Limits, ups), Users: users[p.ID]})
	}
	w.renderAdmin(rw, r, http.StatusOK, "presets", "Presets", "presets", d)
}

func (w *Web) loadPreset(rw http.ResponseWriter, r *http.Request) (store.Preset, bool) {
	id, ok := pathID(r)
	if !ok {
		w.notFound(rw, r)
		return store.Preset{}, false
	}
	p, err := w.app.Store.Preset(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		w.notFound(rw, r)
		return store.Preset{}, false
	}
	if err != nil {
		w.serverError(rw, r, err)
		return store.Preset{}, false
	}
	return p, true
}

func (w *Web) presetData(r *http.Request, p store.Preset, isNew bool) (presetData, error) {
	ups, err := w.app.Store.ListUpstreams(r.Context())
	if err != nil {
		return presetData{}, err
	}
	d := presetData{P: p, New: isNew, Editor: newLimitsEditor(true, p.Limits, store.Limits{}, "", ups)}
	if !isNew {
		users, err := w.presetUse(r)
		if err != nil {
			return presetData{}, err
		}
		d.Users = users[p.ID]
	}
	return d, nil
}

func (w *Web) presetPage(rw http.ResponseWriter, r *http.Request) {
	p := store.Preset{}
	isNew := r.PathValue("id") == ""
	if !isNew {
		var ok bool
		if p, ok = w.loadPreset(rw, r); !ok {
			return
		}
	}
	d, err := w.presetData(r, p, isNew)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	title := "Add preset"
	if !isNew {
		title = p.Name
	}
	w.renderAdmin(rw, r, http.StatusOK, "preset", title, "presets", d)
}

func (w *Web) savePreset(rw http.ResponseWriter, r *http.Request) {
	isNew := r.PathValue("id") == ""
	p := store.Preset{}
	if !isNew {
		var ok bool
		if p, ok = w.loadPreset(rw, r); !ok {
			return
		}
	}
	r.ParseForm()
	lim, errs := parseLimits(r.PostForm, true)
	p.Name = strings.TrimSpace(r.PostFormValue("name"))
	p.IsDefault = r.PostFormValue("default") != ""
	if p.Name == "" {
		errs["name"] = "Enter a name."
	}
	if len(errs) > 0 {
		d, err := w.presetData(r, p, isNew)
		if err != nil {
			w.serverError(rw, r, err)
			return
		}
		d.Editor.keepForm(r.PostForm, errs)
		d.Errors = errs
		title := "Add preset"
		if !isNew {
			title = p.Name
		}
		w.renderAdmin(rw, r, http.StatusUnprocessableEntity, "preset", title, "presets", d)
		return
	}
	p.Limits = lim
	ctx := r.Context()
	if isNew {
		if _, err := w.app.Store.CreatePreset(ctx, p); err != nil {
			w.serverError(rw, r, err)
			return
		}
		done(rw, r, "/admin/presets", p.Name+" added.")
		return
	}
	if err := w.app.Store.UpdatePreset(ctx, p); err != nil {
		w.serverError(rw, r, err)
		return
	}
	done(rw, r, "/admin/presets", "Preset saved.")
}

func (w *Web) presetDefault(rw http.ResponseWriter, r *http.Request) {
	p, ok := w.loadPreset(rw, r)
	if !ok {
		return
	}
	id, msg := p.ID, p.Name+" is now the default."
	if r.PostFormValue("default") == "clear" {
		id, msg = 0, "No default preset."
	}
	if err := w.app.Store.SetDefaultPreset(r.Context(), id); err != nil {
		w.serverError(rw, r, err)
		return
	}
	done(rw, r, "/admin/presets", msg)
}

func (w *Web) deletePreset(rw http.ResponseWriter, r *http.Request) {
	p, ok := w.loadPreset(rw, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		users, err := w.presetUse(r)
		if err != nil {
			w.serverError(rw, r, err)
			return
		}
		body := "No users use it."
		if n := users[p.ID]; n > 0 {
			body = plural(n, "user keeps", "users keep") + " only their custom limits."
		}
		w.confirm(rw, r, confirmation{
			Title: "Delete preset “" + p.Name + "”?", Body: body,
			Action: r.URL.Path, Button: "Delete preset", Back: "/admin/presets",
		})
		return
	}
	if err := w.app.Store.DeletePreset(r.Context(), p.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		w.serverError(rw, r, err)
		return
	}
	done(rw, r, "/admin/presets", p.Name+" deleted.")
}

func presetURL(id int64) string { return "/admin/presets/" + strconv.FormatInt(id, 10) }
