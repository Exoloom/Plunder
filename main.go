// Plunder is a self-hosted Stremio addon that turns the torrent streams of other addons into plain
// HTTP streams served from your own machine, so players that can't do BitTorrent (such as Tortuga)
// can play them, and Stremio can too. Everything is configured from its web UI.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/bcrypt"

	"plunder/internal/app"
	"plunder/internal/logbuf"
	"plunder/internal/server"
	"plunder/internal/store"
	"plunder/internal/web"
)

// Set at build time with -ldflags "-X main.version=...".
var version = "0.1.0-dev"

const (
	defaultListen = ":8080"
	defaultData   = "/data"
	// Written at startup so `plunder healthcheck` knows where the server listens.
	listenAddrFile = "listen.addr"
	minPassword    = 8
)

func main() {
	args := os.Args[1:]
	cmd := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("plunder", flag.ExitOnError)
	data := fs.String("data", defaultData, "directory for the database and the torrent cache")
	var listen *string
	switch cmd {
	case "":
		listen = fs.String("listen", defaultListen, "address the web UI and addon listen on")
	case "healthcheck", "set-password":
	default:
		fmt.Fprintf(os.Stderr, "plunder: unknown command %q (commands: healthcheck, set-password)\n", cmd)
		os.Exit(2)
	}
	fs.Parse(args)

	var err error
	switch cmd {
	case "healthcheck":
		os.Exit(healthcheck(*data))
	case "set-password":
		err = setPassword(*data, os.Stdin, os.Stderr)
	default:
		err = run(*listen, *data)
		if errors.Is(err, app.ErrRestart) {
			err = app.Exec()
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "plunder:", err)
		os.Exit(1)
	}
}

func run(listen, dataDir string) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	level := new(slog.LevelVar)
	logs := logbuf.New(logbuf.DefaultSize)
	log := slog.New(logs.Handler(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level})))
	log.Info("starting plunder", "version", version)

	st, err := store.Open(filepath.Join(dataDir, "plunder.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	if err := os.WriteFile(filepath.Join(dataDir, listenAddrFile), []byte(listen+"\n"), 0o644); err != nil {
		return err
	}

	a, err := app.New(app.Config{
		Store:   st,
		Version: version,
		Log:     log,
		Logs:    logs,
		Level:   level,
		DataDir: dataDir,
		Listen:  listen,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return a.Run(ctx, route(server.New(a).Handler(), web.New(a).Handler()))
}

// route dispatches on the first path segment: the web UI owns a fixed set of names and every
// other segment is a user token for the addon server. A mux pattern like /{token}/… would
// conflict with the UI's routes.
func route(addon, ui http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seg, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		switch seg {
		case "health":
			if r.URL.Path != "/health" {
				http.NotFound(w, r)
				return
			}
			w.Write([]byte("ok\n"))
		case "", "static", "setup", "login", "logout", "admin", "invite", "u":
			ui.ServeHTTP(w, r)
		default:
			addon.ServeHTTP(w, r)
		}
	})
}

// healthcheck is used by the Docker HEALTHCHECK, since the image has no curl or wget.
func healthcheck(dataDir string) int {
	addr := defaultListen
	if b, err := os.ReadFile(filepath.Join(dataDir, listenAddrFile)); err == nil && strings.TrimSpace(string(b)) != "" {
		addr = strings.TrimSpace(string(b))
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 1
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort(strings.Trim(host, "[]"), port) + "/health")
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// setPassword replaces the admin password, for when it's forgotten:
// docker exec -it plunder /plunder set-password
func setPassword(dataDir string, in io.Reader, out io.Writer) error {
	st, err := store.Open(filepath.Join(dataDir, "plunder.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	admin, err := st.Admin(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return errors.New("there is no admin account yet: open Plunder's web UI to set one up")
	}
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "New password for %s: ", admin.Username)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		return errors.New("no password given")
	}
	pw := strings.TrimRight(line, "\r\n")
	if len(pw) < minPassword {
		return fmt.Errorf("the password must be at least %d characters", minPassword)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	admin.PasswordHash = hash
	if err := st.SetAdmin(ctx, admin); err != nil {
		return err
	}
	// Signed-in browsers keep working on the old password otherwise.
	if err := st.DeleteSessions(ctx); err != nil {
		return err
	}
	fmt.Fprintln(out, "Password changed; all admin sessions were signed out.")
	return nil
}
