// Plunder is a self-hosted Stremio addon that turns the torrent streams of other addons into plain
// HTTP streams served from your own machine, so players that can't do BitTorrent (such as Tortuga)
// can play them, and Stremio can too.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"plunder/internal/addon"
	"plunder/internal/config"
	"plunder/internal/engine"
	"plunder/internal/gluetun"
	"plunder/internal/reload"
	"plunder/internal/server"
)

// Set at build time with -ldflags "-X main.version=...".
var version = "0.1.0-dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(healthcheck())
		}
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "plunder:", err)
		os.Exit(1)
	}
}

func run() error {
	// The container's environment, as the compose file set it when the container was created.
	base := config.Environ()
	// People may have changed in the compose file since then. Docker reuses the old environment
	// when a container restarts, so read the file now too, if its folder is mounted.
	fileEnv, file, err := reload.Read(reload.Dir)
	compose := server.ComposeStatus{File: file, NeedsRestart: pendingRestart(base, fileEnv)}
	cfg, cfgErr := config.Parse(overlay(base, fileEnv))
	if cfgErr != nil && fileEnv != nil {
		if _, baseErr := config.Parse(base); baseErr == nil {
			err = cfgErr // the problem is only in the file
		}
	}
	if err != nil {
		// Start with the container's own settings until the file is fixed.
		compose.Error = err.Error()
		cfg, cfgErr = config.Parse(base)
	}
	if cfgErr != nil {
		return fmt.Errorf("configuration:\n%w", cfgErr)
	}
	log := newLogger(cfg.LogLevel)
	log.Info("starting plunder", "version", version)
	switch {
	case compose.Error != "":
		log.Error("not using people from the compose file until it's fixed", "file", file, "err", compose.Error)
	case fileEnv == nil:
		log.Info("the compose folder isn't mounted at " + reload.Dir + ", so changes to people apply after a restart")
	default:
		log.Info("changes to people apply when the compose file is saved", "file", file)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	torrentPort := cfg.TorrentPort
	var gt *gluetun.Client
	if cfg.GluetunControlURL != "" {
		gt = gluetun.New(cfg.GluetunControlURL, cfg.GluetunAPIKey, log.With("component", "gluetun"))
		log.Info("waiting for gluetun forwarded port", "control_url", cfg.GluetunControlURL)
		port, err := gt.WaitForPort(ctx)
		if err != nil {
			return fmt.Errorf("gluetun: %w", err)
		}
		torrentPort = port
		log.Info("using gluetun forwarded port", "port", port)
	}

	eng, err := engine.New(engine.Options{
		DataDir:     cfg.DataDir,
		ListenPort:  torrentPort,
		Upload:      cfg.Upload,
		CacheSize:   cfg.CacheSize,
		IdleTimeout: cfg.IdleTimeout,
		SeedRatio:   cfg.SeedRatio,
		SeedTime:    cfg.SeedTime,
		Logger:      log.With("component", "engine"),
	})
	if err != nil {
		return err
	}
	defer eng.Close()
	go eng.Run(ctx)

	ups, err := addon.NewUpstreams(cfg.Upstreams, cfg.UpstreamTimeout, "Plunder/"+version, log.With("component", "upstream"))
	if err != nil {
		return err
	}
	go ups.Run(ctx)

	if gt != nil {
		go func() {
			if err := gt.Watch(ctx, torrentPort); errors.Is(err, gluetun.ErrPortChanged) {
				cancel(err)
			}
		}()
	}

	app := server.New(server.Options{
		Config:        cfg,
		Engine:        eng,
		Upstreams:     ups,
		Log:           log.With("component", "http"),
		Version:       version,
		TorrentPort:   torrentPort,
		PortForwarded: gt != nil,
	})
	app.SetCompose(compose)
	go reload.Watch(ctx, reload.Dir, 2*time.Second, log.With("component", "reload"), func(next map[string]string, file string, err error) {
		if next == nil && err == nil {
			return // the file or the mount went away: keep what's running
		}
		st := server.ComposeStatus{File: file}
		if err == nil {
			var nc *config.Config
			if nc, err = config.Parse(overlay(base, next)); err == nil {
				res := app.Apply(nc)
				st.NeedsRestart = pendingRestart(base, next)
				if res.Changed() {
					log.Info("applied changes to people", "file", file, "added", res.Added, "removed", res.Removed,
						"new_token", res.NewToken, "admin_token_changed", res.AdminTokenChanged, "streams_ended", res.StreamsEnded)
				}
				if len(st.NeedsRestart) > 0 {
					log.Info("saved settings that apply after `docker compose up -d`", "settings", st.NeedsRestart)
				}
			}
		}
		if err != nil {
			st.Error = err.Error()
			log.Error("not applied: fix the compose file", "file", file, "err", err)
		}
		app.SetCompose(st)
	})

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// No write timeout: streams last as long as playback.
		IdleTimeout: 2 * time.Minute,
	}
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.ListenAndServe() }()

	log.Info("listening", "addr", cfg.ListenAddr, "torrent_port", torrentPort, "upstreams", len(cfg.Upstreams),
		"people", len(cfg.Users))
	for _, u := range cfg.Users {
		log.Info("addon install URL (keep it private)", "person", u.Name, "url", cfg.BaseURL+"/"+u.Token+"/manifest.json")
	}
	if cfg.AdminToken != "" {
		log.Info("dashboard", "url", cfg.BaseURL+"/admin")
	}

	select {
	case err := <-srvErr:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}

	log.Info("shutting down")
	shutdownCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		srv.Close() // Open streams don't finish on their own.
	}
	if cause := context.Cause(ctx); errors.Is(cause, gluetun.ErrPortChanged) {
		return cause // non-zero exit so Docker restarts us on the new port
	}
	return nil
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		l = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}

// healthcheck is used by the Docker HEALTHCHECK, since the image has no curl or wget.
func healthcheck() int {
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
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

// overlay lays the settings that apply live, as found in the compose file, over the container's
// environment. A setting removed from the file is removed.
func overlay(base, file map[string]string) map[string]string {
	env := maps.Clone(base)
	if file != nil {
		for _, k := range config.LiveKeys {
			env[k] = file[k]
		}
	}
	return env
}

// pendingRestart lists settings changed in the compose file that only apply when the container
// is recreated.
func pendingRestart(base, file map[string]string) []string {
	var keys []string
	for _, k := range config.Keys {
		if v, ok := file[k]; ok && !slices.Contains(config.LiveKeys, k) && v != base[k] {
			keys = append(keys, k)
		}
	}
	return keys
}
