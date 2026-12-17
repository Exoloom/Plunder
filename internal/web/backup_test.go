package web

import (
	"bytes"
	"html"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"plunder/internal/store"
)

// upload posts data as the chosen file of the restore form.
func (h *harness) upload(data []byte) *httptest.ResponseRecorder {
	h.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	file, err := form.CreateFormFile("backup", "plunder-backup.json")
	if err != nil {
		h.t.Fatal(err)
	}
	file.Write(data)
	form.Close()
	req := httptest.NewRequest(http.MethodPost, "/admin/backup", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Origin", "http://example.com")
	return h.do(req)
}

func TestBackupDownloadAndRestore(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	expectRedirect(t, h.get("/admin/backup"), "/login")
	h.signIn()
	pid, _ := h.app.Store.CreatePreset(ctx, store.Preset{Name: "Friends"})
	mia, _ := h.app.Store.CreateUser(ctx, store.User{Name: "Mia", PresetID: &pid})
	h.app.Store.CreateUpstream(ctx, store.Upstream{URL: "https://up.example/manifest.json", Enabled: true})

	res := h.get("/admin/backup")
	file := res.Body.Bytes()
	if res.Code != http.StatusOK || !strings.HasPrefix(res.Header().Get("Content-Disposition"), `attachment; filename="plunder-backup-`) ||
		!bytes.Contains(file, []byte(mia.Token)) || bytes.Contains(file, []byte(adminUser)) {
		t.Fatalf("download: %d %q %s", res.Code, res.Header().Get("Content-Disposition"), file)
	}

	// Changes since the backup, which restoring it undoes.
	h.app.Store.DeleteUser(ctx, mia.ID)
	h.app.Store.CreateUser(ctx, store.User{Name: "Late"})
	s := h.app.Settings()
	s.LogLevel = "debug"
	if _, err := h.app.UpdateSettings(ctx, s); err != nil {
		t.Fatal(err)
	}

	res = h.upload(file)
	body := res.Body.String()
	field := regexp.MustCompile(`name="backup" value="([^"]*)"`).FindStringSubmatch(body)
	if res.Code != http.StatusOK || !strings.Contains(body, "Restore this backup?") ||
		!strings.Contains(body, "with 1 user, 1 preset and 1 upstream.") || !strings.Contains(body, `action="/admin/backup/restore"`) || field == nil {
		t.Fatalf("confirmation: %d %.600s", res.Code, body)
	}
	if users, _ := h.app.Store.ListUsers(ctx); len(users) != 1 || users[0].Name != "Late" {
		t.Fatalf("asking already changed the users: %+v", users)
	}

	expectRedirect(t, h.post("/admin/backup/restore", url.Values{"backup": {html.UnescapeString(field[1])}}), "/admin/settings#backup")
	users, _ := h.app.Store.ListUsers(ctx)
	if len(users) != 1 || users[0].Token != mia.Token || h.app.Settings().LogLevel != "info" || len(h.app.Upstreams().Status()) != 1 {
		t.Fatalf("after restoring: users %+v, log level %q, %d upstreams loaded",
			users, h.app.Settings().LogLevel, len(h.app.Upstreams().Status()))
	}
	// The admin stays signed in.
	if res := h.get("/admin/settings"); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "Backup restored.") {
		t.Fatalf("settings after restoring: %d", res.Code)
	}
}

func TestBackupRefusesOtherFiles(t *testing.T) {
	h := newHarness(t)
	h.setUp()
	h.signIn()
	h.app.Store.CreateUser(ctx, store.User{Name: "Mia"})
	refusals := map[string]*httptest.ResponseRecorder{
		"Choose a Plunder backup file.":                h.post("/admin/backup", nil),
		"This isn&#39;t a Plunder backup file.":        h.upload([]byte("PK\x03\x04")),
		"This backup was made by a newer Plunder":      h.upload([]byte(`{"version": 99}`)),
		"Its settings are invalid: Log level must be ": h.upload([]byte(`{"version": 1, "settings": {"logLevel": "loud"}}`)),
	}
	for want, res := range refusals {
		body := res.Body.String()
		if res.Code != http.StatusOK || !strings.Contains(body, "Can’t restore this file") || !strings.Contains(body, want) ||
			strings.Contains(body, "/admin/backup/restore") {
			t.Errorf("want a refusal with %q, got %d %.400s", want, res.Code, body)
		}
	}
	if res := h.post("/admin/backup/restore", url.Values{"backup": {`{"users": []}`}}); res.Code != http.StatusBadRequest {
		t.Errorf("restoring something that isn't a backup: %d", res.Code)
	}
	if users, _ := h.app.Store.ListUsers(ctx); len(users) != 1 {
		t.Errorf("refused files changed the users: %+v", users)
	}
}
