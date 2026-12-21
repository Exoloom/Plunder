package addon

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// slowAddons answers stream requests after a delay per host, with that many torrents per host.
type slowAddons struct {
	delay    map[string]time.Duration
	torrents map[string]int
	mu       sync.Mutex
	requests map[string]int
}

func (a *slowAddons) RoundTrip(r *http.Request) (*http.Response, error) {
	host := r.URL.Host
	a.mu.Lock()
	a.requests[host]++
	a.mu.Unlock()
	select {
	case <-time.After(a.delay[host]):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	streams := make([]string, a.torrents[host])
	for i := range streams {
		streams[i] = fmt.Sprintf(`{"infoHash":"%040x"}`, i)
	}
	body := `{"streams":[` + strings.Join(streams, ",") + `]}`
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// newSlowAddons sets up upstreams "a" (id 1) and "b" (id 2) with a 10 second timeout, both used
// to answering in half a second.
func newSlowAddons(torrentsA, torrentsB int) (*Upstreams, *slowAddons) {
	addons := &slowAddons{
		delay:    map[string]time.Duration{"a": time.Second / 2, "b": time.Second / 2},
		torrents: map[string]int{"a": torrentsA, "b": torrentsB},
		requests: map[string]int{},
	}
	ups := NewUpstreams("test", discardLog())
	ups.http.Transport = addons
	ups.Set([]UpstreamConfig{{ID: 1, URL: "http://a/manifest.json"}, {ID: 2, URL: "http://b/manifest.json"}}, 10*time.Second)
	ups.Streams(context.Background(), "movie", "warm-up", nil)
	return ups, addons
}

// timed asks for a title and checks how many streams come back, and when.
func timed(t *testing.T, ups *Upstreams, id string, wantStreams int, wantTook time.Duration) {
	t.Helper()
	start := time.Now()
	got := len(ups.Streams(context.Background(), "movie", id, nil))
	if took := time.Since(start); got != wantStreams || took != wantTook {
		t.Errorf("%s: %d streams after %v, want %d after %v", id, got, took, wantStreams, wantTook)
	}
}

func TestStreamsLeavesOutAHangingUpstream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ups, addons := newSlowAddons(20, 5)
		addons.delay["b"] = 8 * time.Second
		timed(t, ups, "tt1", 20, minPatience)

		// Its answer still arrives, for whoever opens the title next.
		time.Sleep(6 * time.Second)
		timed(t, ups, "tt1", 25, 0)
		// And having seen that it can be this slow, the next title waits for it.
		timed(t, ups, "tt2", 25, 8*time.Second)
	})
}

func TestStreamsWaitsWithTooFewTorrents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ups, addons := newSlowAddons(enoughTorrents-1, 5)
		addons.delay["b"] = 8 * time.Second
		timed(t, ups, "tt1", enoughTorrents+4, 8*time.Second)
	})
}

func TestStreamsWaitsForAnUnknownUpstream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ups, addons := newSlowAddons(20, 5)
		addons.delay["c"], addons.torrents["c"] = 9*time.Second, 3
		ups.Set([]UpstreamConfig{{ID: 1, URL: "http://a/manifest.json"}, {ID: 3, URL: "http://c/manifest.json"}}, 10*time.Second)
		timed(t, ups, "tt1", 23, 9*time.Second)
	})
}

func TestStreamsReusesRecentLists(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ups, addons := newSlowAddons(20, 0)
		clear(addons.requests)
		timed(t, ups, "tt1", 20, time.Second/2)
		// b found nothing, so it is asked again; a's list is reused until it expires.
		timed(t, ups, "tt1", 20, time.Second/2)
		if addons.requests["a"] != 1 || addons.requests["b"] != 2 {
			t.Errorf("requests = %v, want a once and b twice", addons.requests)
		}
		time.Sleep(lookupTTL)
		timed(t, ups, "tt1", 20, time.Second/2)
		if addons.requests["a"] != 2 {
			t.Errorf("a was asked %d times, want again after its list expired", addons.requests["a"])
		}
	})
}

func TestStreamsSharesRunningRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ups, addons := newSlowAddons(20, 5)
		clear(addons.requests)
		// The first viewer leaves right away; the second still gets the answer to their request.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ups.Streams(ctx, "movie", "tt1", nil)
		timed(t, ups, "tt1", 25, time.Second/2)
		if addons.requests["a"] != 1 || addons.requests["b"] != 1 {
			t.Errorf("requests = %v, want one each", addons.requests)
		}
	})
}

func TestLookupsAreBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ups, _ := newSlowAddons(20, 5)
		for i := range maxLookups + 20 {
			ups.Streams(context.Background(), "movie", fmt.Sprint("tt", i), nil)
		}
		list, _ := ups.snapshot()
		if n := len(list[0].state.lookups); n > maxLookups {
			t.Errorf("%d lists kept, want at most %d", n, maxLookups)
		}
	})
}
