package web

import (
	"net/http"
	"strings"
)

// confirmation is the step before a destructive action: it names the object and what stops or
// disappears. Scripts show it as a dialog; without them it is a page of its own.
type confirmation struct {
	Title, Body    string
	Action, Button string
	Back           string            // where Cancel goes
	Fields         map[string]string // extra hidden form fields
	Plain          bool              // the action isn't destructive: use the primary style
}

func (w *Web) confirm(rw http.ResponseWriter, r *http.Request, c confirmation) {
	if isHTMX(r) {
		w.fragment(rw, r, http.StatusOK, "confirm", "dialog", c)
		return
	}
	w.renderAdmin(rw, r, http.StatusOK, "confirm", c.Title, navOf(r.URL.Path), c)
}

// navOf picks the navigation entry an admin path belongs to.
func navOf(path string) string {
	seg, _, _ := strings.Cut(strings.TrimPrefix(path, "/admin/"), "/")
	switch seg {
	case "users", "presets", "upstreams", "settings", "stats", "logs":
		return seg
	case "sessions", "backup":
		return "settings"
	}
	return "dashboard"
}
