package web

import "html/template"

// iconPaths are the stroke icons of the design system (24×24, drawn with currentColor).
var iconPaths = map[string]string{
	"dashboard": "M3 3h7v7H3z M14 3h7v4h-7z M3 14h7v7H3z M14 11h7v10h-7z",
	"stats":     "M3 3v18h18 M7 16v-4m5 4V6m5 10V9",
	"users":     "M15 21v-2a5 5 0 0 0-5-5H7a5 5 0 0 0-5 5v2 M12.5 7a4 4 0 1 1-8 0 4 4 0 1 1 8 0 M16 3.5a4 4 0 0 1 0 7.3 M17.5 14.5A5.2 5.2 0 0 1 22 20v1",
	"mail":      "M3 4h18a1 1 0 0 1 1 1v14H2V5a1 1 0 0 1 1-1z M2 6l10 7L22 6",
	"presets":   "M4 5h4m4 0h8M4 12h10m4 0h2M4 19h2m4 0h10 M12 5a2 2 0 1 1-4 0 2 2 0 1 1 4 0 M18 12a2 2 0 1 1-4 0 2 2 0 1 1 4 0 M10 19a2 2 0 1 1-4 0 2 2 0 1 1 4 0",
	"upstreams": "M8 3h8v6H8z M3 15h7v6H3z M14 15h7v6h-7z M12 9v3m-5.5 3v-3h11v3",
	"logs":      "M3 4h18v16H3z M7 9l3 3-3 3m6 0h4",
	"settings":  "M10 2h4l.6 2.8 2.3 1.3 2.7-.9 2 3.5-2.1 2v2.6l2.1 2-2 3.5-2.7-.9-2.3 1.3L14 22h-4l-.6-2.8-2.3-1.3-2.7.9-2-3.5 2.1-2v-2.6l-2.1-2 2-3.5 2.7.9 2.3-1.3z M15.5 12a3.5 3.5 0 1 1-7 0 3.5 3.5 0 1 1 7 0",
	"signout":   "M11 3H4v18h7 M10 12h12l-5-5m0 10 5-5",
	"menu":      "M3 6h18M3 12h18M3 18h18",
	"more":      "M5 11a1 1 0 1 0 0 2 1 1 0 1 0 0-2 M12 11a1 1 0 1 0 0 2 1 1 0 1 0 0-2 M19 11a1 1 0 1 0 0 2 1 1 0 1 0 0-2",
	"play":      "M21 12a9 9 0 1 1-18 0 9 9 0 1 1 18 0 M10 8l6 4-6 4z",
	"layers":    "M2 7l10-5 10 5-10 5z M2 12l10 5 10-5M2 17l10 5 10-5",
	"pulse":     "M2 12h5l3-9 4 18 3-9h5",
	"drive":     "M3 13l3-9h12l3 9v6H3z M3 13h18 M7 16h1 M11 16h.1",
	"clock":     "M21 12a9 9 0 1 1-18 0 9 9 0 1 1 18 0 M12 6v6l4 2",
	"down":      "M12 3v17m-7-7 7 7 7-7",
	"up":        "M12 21V4m-7 7 7-7 7 7",
	"server":    "M3 3h18v7H3z M3 14h18v7H3z M7 6.5h1 M7 17.5h1",
	"shield":    "M12 2l8 3v6q0 7-8 11-8-4-8-11V5z M8.5 11.5l2.5 2.5 4.5-5",
	"search":    "M18 10.5a7.5 7.5 0 1 1-15 0 7.5 7.5 0 1 1 15 0 M16 16l5 5",
	"refresh":   "M20 10a8.5 8.5 0 0 0-14-4L3 9m0-6v6h6 M4 14a8.5 8.5 0 0 0 14 4l3-3m0 6v-6h-6",
	"back":      "M20 12H4m7-7-7 7 7 7",
	"next":      "M4 12h16m-7-7 7 7-7 7",
	"plus":      "M4 12h16M12 4v16",
	"link":      "M9 8l4.3-4.3a5 5 0 0 1 7 7L16 15 M8 9l-4.3 4.3a5 5 0 0 0 7 7L15 16 M8 16l8-8",
	"copy":      "M9 9h12v12H9z M5 15H3V3h12v2",
	"pause":     "M8 5v14M16 5v14",
	"resume":    "M7 4l13 8-13 8z",
	"close":     "M6 6l12 12M18 6 6 18",
	"check":     "M4 12.5l5 5L20 6.5",
	"alert":     "M12 3 2 21h20z M12 10v4 M12 17.5h.01",
	"info":      "M21 12a9 9 0 1 1-18 0 9 9 0 1 1 18 0 M12 11v6 M12 7.5h.01",
	"chevup":    "M6 15l6-6 6 6",
	"chevdown":  "M6 9l6 6 6-6",
	"trash":     "M4 7h16 M10 11v6 M14 11v6 M6 7l1 13h10l1-13 M9 7V4h6v3",
	"stop":      "M6 6h12v12H6z",
	"ticket":    "M3 7a2 2 0 0 0 2-2h14a2 2 0 0 0 2 2v3a2 2 0 0 0 0 4v3a2 2 0 0 0-2 2H5a2 2 0 0 0-2-2v-3a2 2 0 0 0 0-4z M14 5v14",
	"key":       "M14.5 9.5a4.5 4.5 0 1 1-9 0 4.5 4.5 0 1 1 9 0 M13.2 12.7 21 20.5 M17 16.5l2-2 M19 18.5l2-2",
	"external":  "M14 4h6v6 M20 4l-9 9 M18 14v6H4V6h6",
	"user":      "M20 21v-2a5 5 0 0 0-5-5H9a5 5 0 0 0-5 5v2 M16 7a4 4 0 1 1-8 0 4 4 0 1 1 8 0",
}

// icon renders a decorative icon; an icon with a meaning gets its label from the control around it.
func icon(name string, class ...string) template.HTML {
	cls := "icon"
	if len(class) > 0 {
		cls += " " + class[0]
	}
	return template.HTML(`<svg class="` + cls + `" viewBox="0 0 24 24" aria-hidden="true"><path d="` + iconPaths[name] + `"/></svg>`)
}
