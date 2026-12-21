package addon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const maxResponseBytes = 16 << 20

// Manifests are refreshed this often, and retried this often while they fail to load.
const (
	refreshInterval = 6 * time.Hour
	retryInterval   = time.Minute
)

// UpstreamConfig is one upstream addon as configured by the admin.
type UpstreamConfig struct {
	ID    int64
	URL   string
	Label string
}

// Upstreams fetches manifests and streams from the configured upstream addons. The list can be
// replaced at any time with Set.
type Upstreams struct {
	http *http.Client
	ua   string
	log  *slog.Logger
	// Signals Run that upstreams without a manifest were added.
	wake chan struct{}

	mu      sync.RWMutex
	list    []*upstream
	timeout time.Duration
}

// upstream is immutable once built; state carries what survives a Set for an unchanged URL.
type upstream struct {
	id          int64
	label       string
	manifestURL *url.URL
	host        string // for logs: full URLs often contain API keys
	state       *upstreamState
}

type upstreamState struct {
	mu          sync.Mutex
	manifest    *streamSupport // nil until loaded
	lastLoad    time.Time
	lastErr     string
	requests    int64
	failures    int64
	latencySum  time.Duration // over successful requests
	lastLatency time.Duration
	slowest     time.Duration      // slowest recent answer; fades with every faster one
	lookups     map[string]*lookup // running and recent stream requests, by type/id
}

// streamSupport is what an upstream's manifest says about its `stream` resource.
type streamSupport struct {
	name       string
	types      []string
	idPrefixes []string // nil: any id
}

func NewUpstreams(userAgent string, log *slog.Logger) *Upstreams {
	return &Upstreams{
		// No client timeout: every request carries the upstream timeout setting in its context.
		http:    &http.Client{},
		ua:      userAgent,
		log:     log,
		wake:    make(chan struct{}, 1),
		timeout: 10 * time.Second,
	}
}

// Set replaces the upstream list and request timeout. Upstreams whose URL is unchanged keep their
// loaded manifest and statistics; new ones are loaded right away by Run.
func (u *Upstreams) Set(list []UpstreamConfig, timeout time.Duration) {
	u.mu.Lock()
	old := map[string]*upstreamState{}
	for _, up := range u.list {
		old[up.manifestURL.String()] = up.state
	}
	next := make([]*upstream, 0, len(list))
	for _, c := range list {
		parsed, err := url.Parse(c.URL)
		if err != nil {
			// Stored URLs went through NormalizeURL, so this is a corrupt row; skip it.
			u.log.Warn("ignoring upstream with an invalid URL", "id", c.ID)
			continue
		}
		st := old[parsed.String()]
		if st == nil {
			st = &upstreamState{}
		}
		next = append(next, &upstream{id: c.ID, label: c.Label, manifestURL: parsed, host: parsed.Host, state: st})
	}
	u.list = next
	u.timeout = timeout
	u.mu.Unlock()

	select {
	case u.wake <- struct{}{}:
	default:
	}
}

func (u *Upstreams) snapshot() ([]*upstream, time.Duration) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.list, u.timeout
}

// Run loads upstream manifests and refreshes them periodically until ctx is cancelled. Manifests
// that failed to load are retried every minute; upstreams added with Set are loaded immediately.
func (u *Upstreams) Run(ctx context.Context) {
	ticker := time.NewTicker(retryInterval)
	defer ticker.Stop()
	for {
		u.loadDue(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-u.wake:
		}
	}
}

func (u *Upstreams) loadDue(ctx context.Context, now time.Time) {
	list, timeout := u.snapshot()
	var wg sync.WaitGroup
	for _, up := range list {
		up.state.mu.Lock()
		due := up.state.manifest == nil || now.Sub(up.state.lastLoad) >= refreshInterval
		up.state.mu.Unlock()
		if due {
			wg.Go(func() { u.loadManifest(ctx, up, timeout) })
		}
	}
	wg.Wait()
}

func (u *Upstreams) loadManifest(ctx context.Context, up *upstream, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	support, err := fetchManifest(ctx, u.http, u.ua, up.manifestURL.String())
	st := up.state
	st.mu.Lock()
	st.lastLoad = time.Now()
	first := false
	if err != nil {
		st.lastErr = err.Error()
	} else {
		first = st.manifest == nil
		st.manifest = support
		st.lastErr = ""
	}
	st.mu.Unlock()
	if err != nil {
		if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			u.log.Warn("loading upstream manifest", "upstream", up.host, "err", err)
		}
		return err
	}
	if first {
		u.log.Info("upstream addon loaded", "upstream", up.host, "name", support.name, "types", support.types)
	}
	return nil
}

func fetchManifest(ctx context.Context, client *http.Client, ua, manifestURL string) (*streamSupport, error) {
	var m struct {
		Name       string   `json:"name"`
		Types      []string `json:"types"`
		IDPrefixes []string `json:"idPrefixes"`
		Resources  []any    `json:"resources"`
	}
	if err := getJSON(ctx, client, ua, manifestURL, &m); err != nil {
		return nil, err
	}

	var support *streamSupport
	for _, r := range m.Resources {
		switch r := r.(type) {
		case string:
			if r == "stream" {
				support = &streamSupport{types: m.Types, idPrefixes: m.IDPrefixes}
			}
		case map[string]any:
			if r["name"] != "stream" {
				continue
			}
			support = &streamSupport{types: m.Types, idPrefixes: m.IDPrefixes}
			if t, ok := stringList(r["types"]); ok {
				support.types = t
			}
			if p, ok := stringList(r["idPrefixes"]); ok {
				support.idPrefixes = p
			}
		}
	}
	if support == nil {
		return nil, fmt.Errorf("addon %q has no stream resource", m.Name)
	}
	support.name = m.Name
	return support, nil
}

// allowedList keeps the upstreams allowed passes; nil allows all.
func allowedList(list []*upstream, allowed func(id int64) bool) []*upstream {
	if allowed == nil {
		return list
	}
	out := make([]*upstream, 0, len(list))
	for _, up := range list {
		if allowed(up.id) {
			out = append(out, up)
		}
	}
	return out
}

// Supported returns the union of stream types and id prefixes across the allowed upstreams
// (allowed nil: all). idPrefixes is nil when any of them accepts every id (or hasn't loaded yet).
func (u *Upstreams) Supported(allowed func(id int64) bool) (types, idPrefixes []string) {
	list, _ := u.snapshot()
	anyID := false
	for _, up := range allowedList(list, allowed) {
		up.state.mu.Lock()
		m := up.state.manifest
		up.state.mu.Unlock()
		if m == nil {
			anyID = true
			continue
		}
		types = append(types, m.types...)
		if m.idPrefixes == nil {
			anyID = true
		}
		idPrefixes = append(idPrefixes, m.idPrefixes...)
	}
	if len(types) == 0 {
		types = []string{"movie", "series"}
	}
	slices.Sort(types)
	types = slices.Compact(types)
	if anyID {
		return types, nil
	}
	slices.Sort(idPrefixes)
	return types, slices.Compact(idPrefixes)
}

// SourcedStream is an upstream stream object with the upstream it came from.
type SourcedStream struct {
	UpstreamID int64
	Stream     map[string]any
}

// Streams asks every allowed upstream (allowed nil: all) that handles (typ, id) for streams, in
// parallel, and returns them concatenated in upstream order. Upstreams that fail or time out are
// skipped, and so is one that hangs while the others have found plenty.
func (u *Upstreams) Streams(ctx context.Context, typ, id string, allowed func(id int64) bool) []SourcedStream {
	list, timeout := u.snapshot()
	var lookups []*lookup
	for _, up := range allowedList(list, allowed) {
		if up.handles(typ, id) {
			lookups = append(lookups, u.lookup(ctx, up, typ, id, timeout))
		}
	}
	await(ctx, lookups)
	var out []SourcedStream
	for _, l := range lookups {
		select {
		case <-l.done:
			out = append(out, l.streams...)
		default:
			if ctx.Err() == nil {
				u.log.Info("not waiting for a slow upstream", "upstream", l.up.host, "type", typ, "id", id)
			}
		}
	}
	return out
}

// fetchStreams asks one upstream for streams; nil if that fails.
func (u *Upstreams) fetchStreams(ctx context.Context, up *upstream, typ, id string) []SourcedStream {
	start := time.Now()
	var resp struct {
		Streams []map[string]any `json:"streams"`
	}
	err := getJSON(ctx, u.http, u.ua, up.streamURL(typ, id), &resp)
	took := time.Since(start)
	up.state.record(took, err)
	if err != nil {
		u.log.Warn("upstream stream request failed", "upstream", up.host, "type", typ, "id", id, "err", err)
		return nil
	}
	u.log.Debug("upstream streams", "upstream", up.host, "count", len(resp.Streams), "took", took)
	out := make([]SourcedStream, len(resp.Streams))
	for i, s := range resp.Streams {
		out[i] = SourcedStream{UpstreamID: up.id, Stream: s}
	}
	return out
}

func (st *upstreamState) record(took time.Duration, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.requests++
	st.lastLatency = took
	if err != nil {
		st.failures++
		st.lastErr = err.Error()
		return
	}
	st.latencySum += took
	st.slowest = max(took, st.slowest*9/10)
	st.lastErr = ""
}

// UpstreamStatus describes one upstream for the admin UI. Host never includes the URL's path,
// which often holds API keys.
type UpstreamStatus struct {
	ID       int64
	Host     string
	Name     string // the addon's own name from its manifest
	Label    string
	Loaded   bool
	Types    []string
	LastLoad time.Time
	LastErr  string
	// Stream requests since start.
	Requests, Failures      int64
	AvgLatency, LastLatency time.Duration
}

// Status reports every configured upstream, in order.
func (u *Upstreams) Status() []UpstreamStatus {
	list, _ := u.snapshot()
	out := make([]UpstreamStatus, len(list))
	for i, up := range list {
		st := up.state
		st.mu.Lock()
		s := UpstreamStatus{
			ID:          up.id,
			Host:        up.host,
			Label:       up.label,
			Loaded:      st.manifest != nil,
			LastLoad:    st.lastLoad,
			LastErr:     st.lastErr,
			Requests:    st.requests,
			Failures:    st.failures,
			LastLatency: st.lastLatency,
		}
		if st.manifest != nil {
			s.Name = st.manifest.name
			s.Types = slices.Clone(st.manifest.types)
		}
		if ok := st.requests - st.failures; ok > 0 {
			s.AvgLatency = st.latencySum / time.Duration(ok)
		}
		st.mu.Unlock()
		out[i] = s
	}
	return out
}

func (up *upstream) handles(typ, id string) bool {
	up.state.mu.Lock()
	m := up.state.manifest
	up.state.mu.Unlock()
	return m.handles(typ, id)
}

func (m *streamSupport) handles(typ, id string) bool {
	if m == nil {
		return true // unknown yet: just ask
	}
	if !slices.Contains(m.types, typ) {
		return false
	}
	if m.idPrefixes == nil {
		return true
	}
	return slices.ContainsFunc(m.idPrefixes, func(p string) bool { return strings.HasPrefix(id, p) })
}

func (up *upstream) streamURL(typ, id string) string { return streamURL(up.manifestURL, typ, id) }

func streamURL(manifestURL *url.URL, typ, id string) string {
	u := *manifestURL
	base := strings.TrimSuffix(u.Path, "/manifest.json")
	u.Path = base + "/stream/" + typ + "/" + id + ".json"
	u.RawPath = strings.TrimSuffix(manifestURL.EscapedPath(), "/manifest.json") +
		"/stream/" + url.PathEscape(typ) + "/" + url.PathEscape(id) + ".json"
	return u.String()
}

// ProbeResult is what Probe learned about an addon.
type ProbeResult struct {
	Name    string
	Types   []string
	Streams int // streams returned for the probe title
	P2P     int // how many of them Plunder can serve
	Latency time.Duration
}

// probeType and probeID are a title every torrent addon has streams for (The Shawshank
// Redemption), used to check an addon end to end before it is saved.
const (
	probeType = "movie"
	probeID   = "tt0111161"
)

// Probe loads an addon's manifest and asks it for streams of a well-known movie, so the admin can
// see whether it works before saving it. Errors never contain the URL.
func Probe(ctx context.Context, manifestURL, userAgent string, timeout time.Duration) (ProbeResult, error) {
	parsed, err := url.Parse(manifestURL)
	if err != nil {
		return ProbeResult{}, errors.New("invalid URL")
	}
	client := &http.Client{} // ctx carries the timeout
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	support, err := fetchManifest(ctx, client, userAgent, parsed.String())
	if err != nil {
		return ProbeResult{}, fmt.Errorf("loading manifest: %w", err)
	}
	res := ProbeResult{Name: support.name, Types: support.types}
	if !support.handles(probeType, probeID) {
		return res, nil
	}
	start := time.Now()
	var resp struct {
		Streams []map[string]any `json:"streams"`
	}
	if err := getJSON(ctx, client, userAgent, streamURL(parsed, probeType, probeID), &resp); err != nil {
		return res, fmt.Errorf("requesting streams: %w", err)
	}
	res.Latency = time.Since(start)
	res.Streams = len(resp.Streams)
	for _, s := range resp.Streams {
		if _, ok := ExtractP2P(s); ok {
			res.P2P++
		}
	}
	return res, nil
}

// NormalizeURL cleans up an addon install URL as pasted by the admin: stremio:// links become
// https://, and the URL must be an http(s) manifest URL.
func NormalizeURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if rest, ok := cutPrefixFold(s, "stremio://"); ok {
		s = "https://" + rest
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("enter the addon's install URL, starting with https:// or stremio://")
	}
	if !strings.HasSuffix(u.Path, "/manifest.json") {
		return "", errors.New("the URL must end in /manifest.json (copy the addon's install link)")
	}
	u.Fragment = ""
	return u.String(), nil
}

func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):], true
	}
	return s, false
}

func getJSON(ctx context.Context, client *http.Client, ua, target string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return errors.New("invalid URL")
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		// The error text contains the URL, which may hold API keys.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return uerr.Err
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(v)
}

func stringList(v any) ([]string, bool) {
	list, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out, true
}
