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

// Upstreams fetches manifests and streams from the configured upstream addons.
type Upstreams struct {
	list    []*upstream
	http    *http.Client
	timeout time.Duration
	ua      string
	log     *slog.Logger
}

type upstream struct {
	manifestURL *url.URL
	host        string // for logs: full URLs often contain API keys

	mu       sync.RWMutex
	manifest *streamSupport // nil until loaded
}

// streamSupport is what an upstream's manifest says about its `stream` resource.
type streamSupport struct {
	name       string
	types      []string
	idPrefixes []string // nil: any id
}

func NewUpstreams(manifestURLs []string, timeout time.Duration, userAgent string, log *slog.Logger) (*Upstreams, error) {
	u := &Upstreams{
		http:    &http.Client{Timeout: 30 * time.Second},
		timeout: timeout,
		ua:      userAgent,
		log:     log,
	}
	for _, raw := range manifestURLs {
		parsed, err := url.Parse(raw)
		if err != nil {
			return nil, err
		}
		u.list = append(u.list, &upstream{manifestURL: parsed, host: parsed.Host})
	}
	return u, nil
}

// Run loads upstream manifests now and refreshes them periodically until ctx is cancelled.
// Upstreams whose manifest failed to load are retried every minute.
func (u *Upstreams) Run(ctx context.Context) {
	for {
		allLoaded := true
		for _, up := range u.list {
			if err := u.loadManifest(ctx, up); err != nil {
				u.log.Warn("loading upstream manifest", "upstream", up.host, "err", err)
				up.mu.RLock()
				allLoaded = allLoaded && up.manifest != nil
				up.mu.RUnlock()
			}
		}
		wait := 6 * time.Hour
		if !allLoaded {
			wait = time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (u *Upstreams) loadManifest(ctx context.Context, up *upstream) error {
	ctx, cancel := context.WithTimeout(ctx, u.timeout)
	defer cancel()
	var m struct {
		Name       string   `json:"name"`
		Types      []string `json:"types"`
		IDPrefixes []string `json:"idPrefixes"`
		Resources  []any    `json:"resources"`
	}
	if err := u.getJSON(ctx, up.manifestURL.String(), &m); err != nil {
		return err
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
		return fmt.Errorf("addon %q has no stream resource", m.Name)
	}
	support.name = m.Name

	up.mu.Lock()
	first := up.manifest == nil
	up.manifest = support
	up.mu.Unlock()
	if first {
		u.log.Info("upstream addon loaded", "upstream", up.host, "name", m.Name, "types", support.types)
	}
	return nil
}

// UpstreamStatus describes one upstream addon for the dashboard.
type UpstreamStatus struct {
	Name   string   `json:"name,omitempty"` // from its manifest, once loaded
	Host   string   `json:"host"`           // never the full URL, which often holds API keys
	Loaded bool     `json:"loaded"`
	Types  []string `json:"types,omitempty"`
}

// Status reports each upstream, in configured order.
func (u *Upstreams) Status() []UpstreamStatus {
	out := make([]UpstreamStatus, 0, len(u.list))
	for _, up := range u.list {
		up.mu.RLock()
		s := UpstreamStatus{Host: up.host}
		if m := up.manifest; m != nil {
			s.Name, s.Loaded, s.Types = m.name, true, m.types
		}
		up.mu.RUnlock()
		out = append(out, s)
	}
	return out
}

// Supported returns the union of stream types and id prefixes across upstreams. idPrefixes is nil
// when any upstream accepts every id (or hasn't loaded yet).
func (u *Upstreams) Supported() (types, idPrefixes []string) {
	anyID := false
	for _, up := range u.list {
		up.mu.RLock()
		m := up.manifest
		up.mu.RUnlock()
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

// Streams asks every upstream that handles (typ, id) for streams, in parallel, and returns them
// concatenated in upstream order. Upstreams that fail or time out are skipped.
func (u *Upstreams) Streams(ctx context.Context, typ, id string) []map[string]any {
	results := make([][]map[string]any, len(u.list))
	var wg sync.WaitGroup
	for i, up := range u.list {
		if !up.handles(typ, id) {
			continue
		}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, u.timeout)
			defer cancel()
			start := time.Now()
			var resp struct {
				Streams []map[string]any `json:"streams"`
			}
			if err := u.getJSON(ctx, up.streamURL(typ, id), &resp); err != nil {
				u.log.Warn("upstream stream request failed", "upstream", up.host, "type", typ, "id", id, "err", err)
				return
			}
			u.log.Debug("upstream streams", "upstream", up.host, "count", len(resp.Streams), "took", time.Since(start))
			results[i] = resp.Streams
		})
	}
	wg.Wait()
	return slices.Concat(results...)
}

func (up *upstream) handles(typ, id string) bool {
	up.mu.RLock()
	m := up.manifest
	up.mu.RUnlock()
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

func (up *upstream) streamURL(typ, id string) string {
	u := *up.manifestURL
	base := strings.TrimSuffix(u.Path, "/manifest.json")
	u.Path = base + "/stream/" + typ + "/" + id + ".json"
	u.RawPath = strings.TrimSuffix(up.manifestURL.EscapedPath(), "/manifest.json") +
		"/stream/" + url.PathEscape(typ) + "/" + url.PathEscape(id) + ".json"
	return u.String()
}

func (u *Upstreams) getJSON(ctx context.Context, target string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", u.ua)
	req.Header.Set("Accept", "application/json")
	resp, err := u.http.Do(req)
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
