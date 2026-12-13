package web

import (
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"plunder/internal/logbuf"
)

const logLimit = 500

type logRec struct {
	Time       time.Time
	Level      string
	Tone       string
	Component  string
	Msg, Attrs string
}

type logsData struct {
	Records    []logRec
	Components []string
	Level      string
	Component  string
	Q          string
	Filtered   bool
	Capacity   int
	Query      template.URL // the filters, for the Refresh link
}

func (w *Web) logsData(r *http.Request) logsData {
	q := r.URL.Query()
	d := logsData{Level: q.Get("level"), Component: q.Get("component"), Q: strings.TrimSpace(q.Get("q")), Capacity: logbuf.DefaultSize}
	d.Query = template.URL(url.Values{"level": {d.Level}, "component": {d.Component}, "q": {d.Q}}.Encode())
	d.Filtered = d.Level != "" || d.Component != "" || d.Q != ""
	min := slog.LevelDebug
	if d.Level != "" {
		if err := min.UnmarshalText([]byte(d.Level)); err != nil {
			d.Level, min = "", slog.LevelDebug
		}
	}
	d.Components = w.app.Logs.Components()
	needle := strings.ToLower(d.Q)
	limit := logLimit
	if needle != "" {
		limit = 0 // filter by text over everything kept
	}
	for _, rec := range w.app.Logs.Records(min, d.Component, limit) {
		msg, attrs := maskTokens(rec.Msg), maskTokens(rec.Attrs)
		if needle != "" && !strings.Contains(strings.ToLower(msg+" "+attrs+" "+rec.Component), needle) {
			continue
		}
		lr := logRec{Time: rec.Time, Component: rec.Component, Msg: msg, Attrs: attrs}
		switch {
		case rec.Level >= slog.LevelError:
			lr.Level, lr.Tone = "Error", "bad"
		case rec.Level >= slog.LevelWarn:
			lr.Level, lr.Tone = "Warn", "warning"
		case rec.Level >= slog.LevelInfo:
			lr.Level, lr.Tone = "Info", "info"
		default:
			lr.Level = "Debug"
		}
		d.Records = append(d.Records, lr)
		if len(d.Records) == logLimit {
			break
		}
	}
	return d
}

func (w *Web) logs(rw http.ResponseWriter, r *http.Request) {
	w.renderAdmin(rw, r, http.StatusOK, "logs", "Logs", "logs", w.logsData(r))
}

func (w *Web) logList(rw http.ResponseWriter, r *http.Request) {
	w.fragment(rw, r, http.StatusOK, "logs", "records", w.logsData(r))
}
