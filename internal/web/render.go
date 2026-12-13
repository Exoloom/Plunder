package web

import (
	"bytes"
	"fmt"
	"html/template"
	"io/fs"
	"math"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"plunder/internal/settings"
	"plunder/internal/store"
)

// view is what every page template gets; D holds the page's own data.
type view struct {
	Title   string
	Nav     string // which admin navigation entry is current
	Admin   string // signed-in admin's name
	Flash   *flash
	Restart bool // a restart-only setting changed
	D       any
}

func loadTemplates() map[string]*template.Template {
	base := template.Must(template.New("").Funcs(funcs).ParseFS(assets, "templates/_*.html"))
	pages := map[string]*template.Template{}
	names, err := fs.Glob(assets, "templates/[a-z]*.html")
	if err != nil {
		panic(err)
	}
	for _, name := range names {
		t := template.Must(base.Clone())
		template.Must(t.ParseFS(assets, name))
		pages[strings.TrimSuffix(path.Base(name), ".html")] = t
	}
	return pages
}

// renderAdmin renders page inside the admin frame.
func (w *Web) renderAdmin(rw http.ResponseWriter, r *http.Request, status int, page, title, nav string, d any) {
	v := &view{Title: title, Nav: nav, Admin: adminName(r), Flash: takeFlash(rw, r), Restart: w.app.RestartPending(), D: d}
	w.execute(rw, r, status, page, "admin", v)
}

// renderPublic renders page in the frame for signed-out visitors.
func (w *Web) renderPublic(rw http.ResponseWriter, r *http.Request, status int, page, title string, d any) {
	v := &view{Title: title, Flash: takeFlash(rw, r), D: d}
	w.execute(rw, r, status, page, "public", v)
}

// fragment renders one named template of a page with d, for htmx swaps. Pages call the same
// template with the same data, so both paths render identical markup.
func (w *Web) fragment(rw http.ResponseWriter, r *http.Request, status int, page, name string, d any) {
	w.execute(rw, r, status, page, name, d)
}

func (w *Web) execute(rw http.ResponseWriter, r *http.Request, status int, page, name string, v any) {
	t, ok := w.pages[page]
	if !ok {
		w.serverError(rw, r, fmt.Errorf("no template %q", page))
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, name, v); err != nil {
		w.serverError(rw, r, err)
		return
	}
	h := rw.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Content-Type-Options", "nosniff")
	rw.WriteHeader(status)
	rw.Write(buf.Bytes())
}

var funcs = template.FuncMap{
	"size":     settings.FormatSize,
	"rate":     formatRate,
	"date":     formatDate,
	"datetime": formatDateTime,
	"when":     when,
	"elapsed":  formatElapsed,
	"secs":     formatSeconds,
	"dur":      formatDuration,
	"initial":  initial,
	"tint":     tint,
	"icon":     icon,
	"art":      art,
	"asset":    AssetURL,
	"pct":      pct,
	"meter":    meterClass,
	"plural":   plural,
	"num":      formatNum,
	"deref":    func(p *time.Time) time.Time { return *p },
	"deref64":  func(p *int64) int64 { return *p },
	"since":    func(t time.Time) time.Duration { return time.Since(t) },
	"add":      func(a, b int) int { return a + b },
	"maskhex":  maskTokens,
	"dict": func(kv ...any) map[string]any {
		m := make(map[string]any, len(kv)/2)
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	},
	"period": periodLabel,
	"split": func(s string) []string {
		a, b, _ := strings.Cut(s, " ")
		return []string{a, b}
	},
	"zone": func() string { z, _ := time.Now().Zone(); return z },
	// inviteDays lists how long a new invite link can work.
	"inviteDays": func() any { return inviteChoices },
}

// formatRate shows a transfer rate in the same binary units as sizes ("4.8 MB/s").
func formatRate(bps float64) string {
	if bps < 1 {
		return "0 B/s"
	}
	return settings.FormatSize(int64(bps)) + "/s"
}

func formatDate(t time.Time) string { return t.In(time.Local).Format("2 Jan 2006") }

func formatDateTime(t time.Time) string { return t.In(time.Local).Format("2 Jan 2006, 15:04") }

// when renders a relative time with its exact value for assistive tech and hover.
func when(t time.Time) template.HTML {
	if t.IsZero() {
		return "—"
	}
	return template.HTML(fmt.Sprintf(`<time datetime="%s" title="%s">%s</time>`,
		t.UTC().Format(time.RFC3339), template.HTMLEscapeString(formatDateTime(t)), template.HTMLEscapeString(relative(t, time.Now()))))
}

func relative(t, now time.Time) string {
	d := now.Sub(t)
	lt, ln := t.In(time.Local), now.In(time.Local)
	switch {
	case d < 0:
		if -d < 24*time.Hour {
			return "Today, " + lt.Format("15:04")
		}
		return formatDate(t)
	case d < time.Minute:
		return "Just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case lt.YearDay() == ln.YearDay() && lt.Year() == ln.Year():
		return "Today, " + lt.Format("15:04")
	case lt.Year() == ln.Year() && ln.YearDay()-lt.YearDay() == 1, d < 24*time.Hour:
		return "Yesterday, " + lt.Format("15:04")
	case lt.Year() == ln.Year():
		return lt.Format("2 Jan, 15:04")
	default:
		return formatDate(t)
	}
}

func formatElapsed(d time.Duration) string {
	s := int(d.Seconds())
	if s < 0 {
		s = 0
	}
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// formatSeconds shows a short latency; zero means not measured.
func formatSeconds(d time.Duration) string {
	switch {
	case d <= 0:
		return "—"
	case d < time.Second:
		return fmt.Sprintf("%d ms", d.Milliseconds())
	default:
		return trimFloat(d.Seconds(), 1) + " s"
	}
}

// formatDuration writes a duration the way the settings fields accept it ("30m", "24h", "1h30m").
func formatDuration(d time.Duration) string {
	if d == 0 {
		return "0s"
	}
	if d%(24*time.Hour) == 0 && d >= 48*time.Hour {
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	}
	s := d.String() // "30m0s", "24h0m0s", "1h30m0s", "10s"
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func trimFloat(v float64, prec int) string {
	s := fmt.Sprintf("%.*f", prec, v)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

func formatNum(v float64) string { return trimFloat(v, 2) }

// initial is the first letter of a name, as a whole character.
func initial(name string) string {
	r, _ := utf8.DecodeRuneInString(strings.TrimSpace(name))
	if r == utf8.RuneError {
		return "?"
	}
	return string(unicode.ToUpper(r))
}

// tint gives each user a stable avatar color that says nothing about them.
func tint(id int64) string {
	return [...]string{"sea", "amber", "info", "ok"}[((id%4)+4)%4]
}

// pct is used/limit as a whole percentage clamped to 0–100, for meter widths.
func pct(used, limit int64) int {
	if limit <= 0 {
		return 0
	}
	p := math.Round(float64(used) / float64(limit) * 100)
	return int(min(max(p, 0), 100))
}

func meterClass(used, limit int64) string {
	switch p := float64(used) / float64(max(limit, 1)) * 100; {
	case p >= 100:
		return "full"
	case p >= 80:
		return "near"
	}
	return ""
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func periodLabel(p store.Period) string {
	switch p {
	case store.Day:
		return "Day"
	case store.Week:
		return "Week"
	}
	return "Month"
}

// maskTokens shortens user tokens (32 hex characters) in log text, so the Logs page doesn't hand
// out working install links. Info hashes are 40 characters and stay whole.
func maskTokens(s string) string {
	var b strings.Builder
	run := 0
	flush := func(end int) {
		start := end - run
		if run == 32 {
			b.WriteString(s[start : start+4])
			b.WriteString("…")
		} else {
			b.WriteString(s[start:end])
		}
		run = 0
	}
	for i := range len(s) {
		c := s[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			run++
			continue
		}
		flush(i)
		b.WriteByte(c)
	}
	flush(len(s))
	return b.String()
}

// art inlines an illustration so its colors follow the theme's --ill-* variables.
func art(name string) template.HTML {
	b, err := fs.ReadFile(assets, "static/art/"+name+".svg")
	if err != nil {
		return ""
	}
	return template.HTML(b)
}
