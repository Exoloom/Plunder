package reload

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const mapCompose = `
services:
  gluetun:
    image: qmcgaw/gluetun
    environment:
      VPN_TYPE: wireguard
  plunder:
    image: ghcr.io/exoloom/plunder:latest
    environment:
      BASE_URL: http://192.168.1.10:8080
      USERS: |
        Alex: aaaaaaaaaaaaaaaa
        Sam: bbbbbbbbbbbbbbbb
      SEED_RATIO: 1.50
      UPLOAD: true
      TORRENT_PORT: 42069
      LOG_LEVEL:
`

func TestRead(t *testing.T) {
	dir := t.TempDir()
	if env, _, err := Read(dir); env != nil || err != nil {
		t.Fatalf("empty folder (not mounted): %v, %v", env, err)
	}

	write(t, dir, "docker-compose.yml", mapCompose)
	env, file, err := Read(dir)
	if err != nil || file != "docker-compose.yml" {
		t.Fatalf("Read = %v, %q, %v", env, file, err)
	}
	want := map[string]string{"BASE_URL": "http://192.168.1.10:8080", "USERS": "Alex: aaaaaaaaaaaaaaaa\nSam: bbbbbbbbbbbbbbbb\n",
		"SEED_RATIO": "1.50", "UPLOAD": "true", "TORRENT_PORT": "42069", "LOG_LEVEL": ""}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}
	if _, ok := env["VPN_TYPE"]; ok {
		t.Error("read another service's environment")
	}
}

func TestReadListSyntaxAndImageMatch(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "docker-compose.gluetun.yml", `
services:
  streaming:
    image: ghcr.io/exoloom/plunder:latest
    environment:
      - ADMIN_TOKEN=cccccccccccccccc
      - USERS=Alex:aaaaaaaaaaaaaaaa, Sam:bbbbbbbbbbbbbbbb
`)
	write(t, dir, "other.yml", "not: [valid") // other YAML in the folder doesn't matter
	env, file, err := Read(dir)
	if err != nil || file != "docker-compose.gluetun.yml" || env["ADMIN_TOKEN"] != "cccccccccccccccc" ||
		env["USERS"] != "Alex:aaaaaaaaaaaaaaaa, Sam:bbbbbbbbbbbbbbbb" {
		t.Errorf("Read = %v, %q, %v", env, file, err)
	}
}

func TestReadErrors(t *testing.T) {
	cases := map[string]map[string]string{
		"broken YAML": {"docker-compose.yml": "services:\n  plunder: [\n    USERS: me: aaaaaaaaaaaaaaaa"},
		"no plunder":  {"docker-compose.yml": "services:\n  web:\n    image: nginx\n"},
		"two files":   {"a.yml": mapCompose, "b.yml": mapCompose},
	}
	for what, files := range cases {
		dir := t.TempDir()
		for name, content := range files {
			write(t, dir, name, content)
		}
		env, _, err := Read(dir)
		if err == nil || env != nil {
			t.Errorf("%s: %v, %v", what, env, err)
		} else if strings.Contains(err.Error(), "aaaaaaaaaaaaaaaa") {
			t.Errorf("%s: error reveals a token: %v", what, err)
		}
	}
	// A standard name wins over other files.
	dir := t.TempDir()
	write(t, dir, "docker-compose.yml", mapCompose)
	write(t, dir, "backup.yml", mapCompose)
	if _, file, err := Read(dir); err != nil || file != "docker-compose.yml" {
		t.Errorf("standard name: %q, %v", file, err)
	}
}

func TestWatch(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "docker-compose.yml", mapCompose)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan map[string]string, 10)
	go Watch(ctx, dir, 20*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)),
		func(env map[string]string, _ string, _ error) { got <- env })

	select {
	case env := <-got:
		t.Fatalf("called without a change: %v", env)
	case <-time.After(100 * time.Millisecond):
	}
	write(t, dir, "docker-compose.yml", strings.Replace(mapCompose, "Sam:", "Mo:", 1))
	select {
	case env := <-got:
		if !strings.Contains(env["USERS"], "Mo:") {
			t.Errorf("USERS = %q", env["USERS"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("change not noticed")
	}
}
