// Plunder is a self-hosted Stremio addon that turns the torrent streams of other addons into plain
// HTTP streams served from your own machine, so players that can't do BitTorrent (such as Tortuga)
// can play them, and Stremio can too.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"plunder/internal/addon"
	"plunder/internal/config"
	"plunder/internal/engine"
	"plunder/internal/gluetun"
	"plunder/internal/server"
)

// Set at build time with -ldflags "-X main.version=...".
var version = "0.1.0-dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "plunder:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("configuration:\n%w", err)
	}
	log := newLogger(cfg.LogLevel)
	log.Info("starting plunder", "version", version)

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

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           server.New(cfg, eng, ups, log.With("component", "http"), version).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// No write timeout: streams last as long as playback.
		IdleTimeout: 2 * time.Minute,
	}
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.ListenAndServe() }()

	log.Info("listening", "addr", cfg.ListenAddr, "torrent_port", torrentPort, "upstreams", len(cfg.Upstreams))
	log.Info("install the addon in Tortuga or Stremio with this URL (keep it private)",
		"url", cfg.BaseURL+"/"+cfg.Token+"/manifest.json")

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
