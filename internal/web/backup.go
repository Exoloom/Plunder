package web

import (
	"encoding/json"
	"io"
	"net/http"

	"plunder/internal/store"
)

const (
	// Larger uploads aren't read. A backup takes a few hundred bytes per user.
	maxBackupUpload = 1 << 20
	backupSection   = "/admin/settings#backup"
)

// downloadBackup sends the settings, presets, users and upstreams as a file.
func (w *Web) downloadBackup(rw http.ResponseWriter, r *http.Request) {
	b, err := w.app.Store.Backup(r.Context())
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	w.log.Info("backup downloaded")
	h := rw.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Disposition", `attachment; filename="plunder-backup-`+b.CreatedAt.Format("2006-01-02")+`.json"`)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	rw.Write(append(data, '\n'))
}

// uploadBackup reads an uploaded backup and asks before restoring it. The confirmation carries the
// file along in a hidden field, so the server keeps nothing between the two steps.
func (w *Web) uploadBackup(rw http.ResponseWriter, r *http.Request) {
	refuse := func(why string) {
		w.confirm(rw, r, confirmation{Title: "Can’t restore this file", Body: why, Back: backupSection})
	}
	r.Body = http.MaxBytesReader(rw, r.Body, maxBackupUpload)
	f, _, err := r.FormFile("backup")
	if err != nil {
		refuse("Choose a Plunder backup file.")
		return
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	b, err := store.ParseBackup(data)
	if err != nil {
		refuse(capitalize(err.Error()) + ".")
		return
	}
	w.confirm(rw, r, confirmation{
		Title: "Restore this backup?",
		Body: "Made " + formatDateTime(b.CreatedAt) + ", with " + plural(len(b.Users), "user", "users") + ", " +
			plural(len(b.Presets), "preset", "presets") + " and " + plural(len(b.Upstreams), "upstream", "upstreams") +
			". It replaces the settings, users, presets and upstreams here. Users it doesn’t have are deleted with their history.",
		Action: "/admin/backup/restore", Button: "Restore backup", Back: backupSection,
		Fields: map[string]string{"backup": string(data)},
	})
}

// restoreBackup applies the backup that uploadBackup's confirmation sends back.
func (w *Web) restoreBackup(rw http.ResponseWriter, r *http.Request) {
	b, err := store.ParseBackup([]byte(r.PostFormValue("backup")))
	if err != nil {
		// uploadBackup only asks about files that parse, so this request isn't from its confirmation.
		http.Error(rw, capitalize(err.Error())+".", http.StatusBadRequest)
		return
	}
	restart, err := w.app.Restore(r.Context(), b)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}
	msg := "Backup restored."
	if restart {
		msg = "Backup restored. Restart required."
	}
	done(rw, r, backupSection, msg)
}
