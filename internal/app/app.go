// Package app is Plunder's runtime: the live settings, the torrent engine's lifecycle, upstream
// addons, the registry of playing streams with per-user limits, usage accounting and metrics. The
// addon server and the web UI both work through it.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"plunder/internal/addon"
	"plunder/internal/engine"
	"plunder/internal/gluetun"
	"plunder/internal/logbuf"
	"plunder/internal/settings"
	"plunder/internal/store"
)

// ErrRestart is returned by Run after Restart was called; the caller then calls Exec.
var ErrRestart = errors.New("restart requested")

// Config is what New needs to build an App.
type Config struct {
	Store   *store.Store
	Version string
	Log     *slog.Logger
	Logs    *logbuf.Buffer
	// The level of Log's handler; set from the log level setting.
	Level   *slog.LevelVar
	DataDir string
	// Address the HTTP server listens on, such as ":8080".
	Listen string
}

type App struct {
	Store   *store.Store
	Version string
	Log     *slog.Logger
	Logs    *logbuf.Buffer
	DataDir string

	listen string
	level  *slog.LevelVar

	// Settings the process started with: restart-only settings keep these values until a restart.
	boot       settings.Settings
	settings   atomic.Pointer[settings.Settings]
	settingsMu sync.Mutex // serializes UpdateSettings

	ups    *addon.Upstreams
	engine atomic.Pointer[engine.Engine]

	stateMu sync.Mutex
	state   EngineState

	restartOnce sync.Once
	restartC    chan struct{}

	streams registry
	usage   usage
	stats   stats
}

func New(cfg Config) (*App, error) {
	s, err := cfg.Store.Settings(context.Background())
	if err != nil {
		return nil, fmt.Errorf("reading settings: %w", err)
	}
	a := &App{
		Store:    cfg.Store,
		Version:  cfg.Version,
		Log:      cfg.Log,
		Logs:     cfg.Logs,
		DataDir:  cfg.DataDir,
		listen:   cfg.Listen,
		level:    cfg.Level,
		boot:     s,
		ups:      addon.NewUpstreams("Plunder/"+cfg.Version, cfg.Log.With("component", "upstream")),
		restartC: make(chan struct{}),
		state:    EngineState{Phase: PhaseStarting, Since: time.Now()},
	}
	a.settings.Store(&s)
	a.level.Set(logLevel(s.LogLevel))
	a.streams.init(a)
	a.usage.init()
	return a, nil
}

func logLevel(s string) slog.Level {
	var l slog.Level
	if err := l.UnmarshalText([]byte(s)); err != nil {
		return slog.LevelInfo
	}
	return l
}

// Settings returns the current settings.
func (a *App) Settings() settings.Settings { return *a.settings.Load() }

// UpdateSettings validates and saves s, then applies everything that can change live. It reports
// whether settings that only apply after a restart now differ from the running ones.
func (a *App) UpdateSettings(ctx context.Context, s settings.Settings) (restartRequired bool, err error) {
	if err := s.Validate(); err != nil {
		return false, err
	}
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	if err := a.Store.SaveSettings(ctx, s); err != nil {
		return false, err
	}
	old := a.Settings()
	a.applySettings(s)
	if s.UpstreamTimeout != old.UpstreamTimeout {
		if err := a.ReloadUpstreams(ctx); err != nil {
			return false, err
		}
	}
	a.Log.Info("settings updated", "component", "app")
	return settings.RestartRequired(a.boot, s), nil
}

// applySettings makes saved settings the current ones, as far as they apply without a restart.
// The caller holds settingsMu.
func (a *App) applySettings(s settings.Settings) {
	a.settings.Store(&s)
	a.level.Set(logLevel(s.LogLevel))
	if eng := a.engine.Load(); eng != nil {
		eng.SetPolicy(policy(s))
	}
}

// Restore replaces the settings, presets, users and upstreams with a backup's (see store.Restore)
// and applies them as the admin pages would: settings as UpdateSettings does, upstreams reloaded,
// and streams stopped for users the backup removes, disables or gives another token. It reports
// whether a restart is now required.
func (a *App) Restore(ctx context.Context, b store.Backup) (restartRequired bool, err error) {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	before, err := a.Store.ListUsers(ctx)
	if err != nil {
		return false, err
	}
	if err := a.Store.Restore(ctx, b); err != nil {
		return false, err
	}
	a.applySettings(b.Settings)
	after := make(map[int64]store.User, len(b.Users))
	for _, u := range b.Users {
		after[u.ID] = u
	}
	for _, u := range before {
		if kept, ok := after[u.ID]; !ok || kept.Disabled || kept.Token != u.Token {
			a.KillUserStreams(u.ID)
		}
	}
	a.Log.Info("backup restored", "component", "app",
		"users", len(b.Users), "presets", len(b.Presets), "upstreams", len(b.Upstreams))
	return settings.RestartRequired(a.boot, b.Settings), a.ReloadUpstreams(ctx)
}

// RestartPending reports whether a setting that needs a restart changed since start.
func (a *App) RestartPending() bool { return settings.RestartRequired(a.boot, a.Settings()) }

// Restart makes Run shut down gracefully (HTTP server, streams, engine) and return ErrRestart, so
// the process can re-exec itself with Exec. It returns immediately.
func (a *App) Restart() {
	a.restartOnce.Do(func() { close(a.restartC) })
}

// Exec replaces the process with a fresh copy of itself, with the same arguments.
func Exec() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return syscall.Exec(exe, os.Args, os.Environ())
}

func policy(s settings.Settings) engine.Policy {
	return engine.Policy{CacheSize: s.CacheSize, IdleTimeout: s.IdleTimeout, SeedRatio: s.SeedRatio, SeedTime: s.SeedTime,
		UploadLimit: s.UploadLimitMbps * 1e6 / 8}
}

// Engine phases reported in EngineState.Phase.
const (
	PhaseWaitingForGluetun = "waiting-for-gluetun"
	PhaseStarting          = "starting"
	PhaseRunning           = "running"
	PhaseFailed            = "failed"
)

type EngineState struct {
	Phase       string
	Err         string // why it failed
	TorrentPort int    // listening port once running
	Since       time.Time

	// What gluetun last answered, when it is set up.
	GluetunPort int       // forwarded port (0: none)
	GluetunErr  string    // why gluetun couldn't be asked
	NoPortSince time.Time // since when gluetun has had no forwarded port (zero: it has one)
}

// Forwarding reports whether the engine listens on gluetun's forwarded port.
func (s EngineState) Forwarding() bool {
	return s.Phase == PhaseRunning && s.GluetunPort > 0 && s.GluetunPort == s.TorrentPort
}

func (a *App) EngineState() EngineState {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.state
}

func (a *App) setState(f func(*EngineState)) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	prev := a.state.Phase
	f(&a.state)
	if a.state.Phase != prev {
		a.state.Since = time.Now()
	}
}

// Engine returns the torrent engine, or nil while it isn't running.
func (a *App) Engine() *engine.Engine { return a.engine.Load() }

func (a *App) Upstreams() *addon.Upstreams { return a.ups }

// ReloadUpstreams re-reads the enabled upstreams from the store into Upstreams.
func (a *App) ReloadUpstreams(ctx context.Context) error {
	list, err := a.Store.ListUpstreams(ctx)
	if err != nil {
		return err
	}
	cfgs := make([]addon.UpstreamConfig, 0, len(list))
	for _, u := range list {
		if u.Enabled {
			cfgs = append(cfgs, addon.UpstreamConfig{ID: u.ID, URL: u.URL, Label: u.Label})
		}
	}
	a.ups.Set(cfgs, a.Settings().UpstreamTimeout)
	return nil
}

// AllowedUpstreams turns a user's limits into a filter for Upstreams (nil: all allowed).
func AllowedUpstreams(l store.Limits) func(id int64) bool {
	if l.Upstreams == nil || len(*l.Upstreams) == 0 {
		return nil
	}
	ids := *l.Upstreams
	return func(id int64) bool {
		for _, x := range ids {
			if x == id {
				return true
			}
		}
		return false
	}
}

// BaseURL is the URL players reach Plunder on: the base URL setting, or else the address this
// request came in on (as forwarded by a reverse proxy, if any).
func (a *App) BaseURL(r *http.Request) string {
	if b := a.Settings().BaseURL; b != "" {
		return b
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := strings.ToLower(firstValue(r.Header.Get("X-Forwarded-Proto"))); p == "http" || p == "https" {
		scheme = p
	}
	host := r.Host
	if h := firstValue(r.Header.Get("X-Forwarded-Host")); h != "" {
		host = h
	}
	return scheme + "://" + host
}

// ClientIP is the request's client address, as forwarded by a reverse proxy if any. It is for
// display only: the headers can be forged.
func ClientIP(r *http.Request) string {
	if ip := firstValue(r.Header.Get("X-Forwarded-For")); ip != "" {
		return ip
	}
	if ip := strings.TrimSpace(r.Header.Get("X-Real-Ip")); ip != "" {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func firstValue(h string) string {
	h, _, _ = strings.Cut(h, ",")
	return strings.TrimSpace(h)
}

// Run serves handler on the listen address, then starts the engine, upstreams and the sampler in
// the background, so the UI is reachable even while the engine waits for gluetun. It returns when
// ctx ends (nil), the HTTP server fails, or Restart is called (ErrRestart), after shutting down.
func (a *App) Run(ctx context.Context, handler http.Handler) error {
	ln, err := net.Listen("tcp", a.listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// No write timeout: streams last as long as playback.
		IdleTimeout: 2 * time.Minute,
	}
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.Serve(ln) }()
	a.Log.Info("listening", "component", "app", "addr", ln.Addr().String(), "version", a.Version)
	a.logAdminURL(ctx)

	bg, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := a.ReloadUpstreams(bg); err != nil {
		a.Log.Error("loading upstreams", "component", "app", "err", err)
	}
	var wg sync.WaitGroup
	wg.Go(func() { a.ups.Run(bg) })
	wg.Go(func() { a.runEngine(bg) })
	wg.Go(func() { a.runSampler(bg) })

	var runErr error
	select {
	case err := <-srvErr:
		runErr = fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	case <-a.restartC:
		runErr = ErrRestart
	}

	a.Log.Info("shutting down", "component", "app")
	// Streams don't end on their own: stop them so the server can shut down cleanly.
	a.streams.shutdown()
	shutdownCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		srv.Close()
	}
	cancel()
	wg.Wait()
	a.streams.wait(5 * time.Second)
	a.streams.endAll()
	a.usage.flush(context.Background(), a.Store, a.Log)
	if eng := a.engine.Swap(nil); eng != nil {
		eng.Close()
	}
	return runErr
}

// logAdminURL tells the admin where the UI is, or where to finish setup.
func (a *App) logAdminURL(ctx context.Context) {
	base := a.Settings().BaseURL
	if base == "" {
		host, port, err := net.SplitHostPort(a.listen)
		if err != nil {
			host, port = "localhost", "8080"
		}
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "localhost"
		}
		base = "http://" + net.JoinHostPort(host, port)
	}
	if _, err := a.Store.Admin(ctx); errors.Is(err, store.ErrNotFound) {
		a.Log.Info("open the admin UI to finish setting up Plunder", "component", "app", "url", base+"/setup")
		return
	}
	a.Log.Info("admin UI", "component", "app", "url", base+"/admin")
}

const (
	// How long startup waits for gluetun's forwarded port before starting without it. A port that
	// is ready saves a restart; one that isn't must not hold streaming up.
	gluetunGrace = 15 * time.Second
	// How often gluetun is asked for its forwarded port while the engine runs.
	gluetunPoll = 15 * time.Second
)

// runEngine starts the torrent engine. With gluetun it listens on the forwarded port when gluetun
// has one, and otherwise starts on the torrent port setting and switches over once a port arrives.
// The engine can't change its listen port at runtime, so switching restarts Plunder, which waits
// until no stream is playing.
func (a *App) runEngine(ctx context.Context) {
	s := a.boot
	log := a.Log.With("component", "engine")
	port := s.TorrentPort
	var gt *gluetun.Client
	if s.GluetunURL != "" {
		gt = gluetun.New(strings.TrimRight(s.GluetunURL, "/"), s.GluetunAPIKey)
		a.setState(func(st *EngineState) { st.Phase = PhaseWaitingForGluetun })
		if p := a.awaitGluetunPort(ctx, gt); p > 0 {
			port = p
			log.Info("using gluetun forwarded port", "port", p)
		} else if ctx.Err() != nil {
			return
		} else {
			log.Warn("gluetun has no forwarded port yet; starting without one and switching once it arrives")
		}
	}

	a.setState(func(st *EngineState) { st.Phase = PhaseStarting })
	eng, err := engine.New(engine.Options{
		DataDir:    a.DataDir,
		ListenPort: port,
		Upload:     s.Upload,
		Policy:     policy(a.Settings()),
		Logger:     log,
	})
	if err != nil {
		log.Error("starting torrent engine", "err", err)
		a.setState(func(st *EngineState) { st.Phase, st.Err = PhaseFailed, err.Error() })
		return
	}
	a.engine.Store(eng)
	// A settings change between reading the policy above and publishing the engine would be lost.
	eng.SetPolicy(policy(a.Settings()))
	a.setState(func(st *EngineState) { st.Phase, st.Err, st.TorrentPort = PhaseRunning, "", eng.ListenPort() })
	log.Info("torrent engine running", "port", eng.ListenPort())

	var wg sync.WaitGroup
	wg.Go(func() { eng.Run(ctx) })
	if gt != nil {
		wg.Go(func() { a.watchGluetun(ctx, gt, eng.ListenPort()) })
	}
	wg.Wait()
}

// awaitGluetunPort asks gluetun for its forwarded port until it has one or gluetunGrace passes.
func (a *App) awaitGluetunPort(ctx context.Context, gt *gluetun.Client) int {
	ctx, cancel := context.WithTimeout(ctx, gluetunGrace)
	defer cancel()
	for {
		if p := a.checkGluetun(ctx, gt); p > 0 {
			return p
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(2 * time.Second):
		}
	}
}

// watchGluetun keeps the gluetun state current and restarts Plunder onto a new forwarded port once
// no stream is playing, so switching ports never cuts a stream off.
func (a *App) watchGluetun(ctx context.Context, gt *gluetun.Client, listening int) {
	log := a.Log.With("component", "gluetun")
	ticker := time.NewTicker(gluetunPoll)
	defer ticker.Stop()
	waiting := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		p := a.checkGluetun(ctx, gt)
		if p == 0 || p == listening {
			continue
		}
		if n := len(a.LiveStreams()); n > 0 {
			if !waiting {
				log.Info("gluetun forwarded a new port; switching once no stream is playing", "port", p, "streams", n)
				waiting = true
			}
			continue
		}
		log.Info("switching to gluetun forwarded port; restarting", "old", listening, "new", p)
		a.Restart()
		return
	}
}

// checkGluetun asks gluetun for its forwarded port, records the answer in the engine state and
// returns the port (0: none). Failures are logged when they change, not on every attempt.
func (a *App) checkGluetun(ctx context.Context, gt *gluetun.Client) int {
	p, err := gt.ForwardedPort(ctx)
	if ctx.Err() != nil {
		return 0
	}
	msg := ""
	if err != nil {
		p, msg = 0, err.Error()
	}
	var prev EngineState
	a.setState(func(st *EngineState) {
		prev = *st
		st.GluetunPort, st.GluetunErr = p, msg
		switch {
		case p > 0:
			st.NoPortSince = time.Time{}
		case st.NoPortSince.IsZero():
			st.NoPortSince = time.Now()
		}
	})
	log := a.Log.With("component", "gluetun")
	switch {
	case msg != "" && msg != prev.GluetunErr:
		log.Warn("can't ask gluetun for its forwarded port", "err", msg)
	case p > 0 && p != prev.GluetunPort:
		log.Info("gluetun forwarded port", "port", p)
	case p == 0 && msg == "" && (prev.GluetunPort > 0 || prev.GluetunErr != "" || prev.NoPortSince.IsZero()):
		log.Info("gluetun has no forwarded port yet; your VPN provider hasn't handed one out")
	}
	return p
}
