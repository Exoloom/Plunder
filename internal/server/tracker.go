package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// errRevoked is the cause given to the streams of someone a reload removed.
var errRevoked = errors.New("access revoked")

// A person seen from this many networks within sharedWindow has probably shared their link. Home,
// mobile data and work alone make three.
const (
	sharedNetworks = 4
	sharedWindow   = 24 * time.Hour
	forgetNetwork  = 7 * 24 * time.Hour
)

// tracker follows who is streaming what, for the dashboard, and lets a reload end the streams of
// people it removed. Everything is in memory and starts empty when Plunder starts.
type tracker struct {
	mu      sync.Mutex
	next    uint64
	streams map[uint64]*liveStream
	people  map[string]*activity // by lowercased name
}

type liveStream struct {
	user, token, ip string
	started         time.Time
	head            bool // a player's probe, not playback
	cancel          context.CancelCauseFunc
	sent            atomic.Int64

	// Set by describe once the file is known; a cold torrent needs its metadata first.
	infoHash, file string
	size, offset   int64
}

type activity struct {
	lastSeen    time.Time
	lastWatched string
	networks    map[string]time.Time // networkOf(client IP): last seen
	streamed    int64                // bytes, from finished streams
}

// seen records a request from name.
func (t *tracker) seen(name, ip string) {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	a := t.activity(name)
	a.lastSeen = now
	a.networks[networkOf(ip)] = now
	for n, at := range a.networks {
		if now.Sub(at) > forgetNetwork {
			delete(a.networks, n)
		}
	}
}

func (t *tracker) activity(name string) *activity {
	if t.people == nil {
		t.people = map[string]*activity{}
	}
	key := strings.ToLower(name)
	a := t.people[key]
	if a == nil {
		a = &activity{networks: map[string]time.Time{}}
		t.people[key] = a
	}
	return a
}

// start registers a play request. The returned request's context is cancelled with errRevoked
// if c's access is revoked. Call done when the request ends.
func (t *tracker) start(w http.ResponseWriter, r *http.Request, c caller) (_ *http.Request, _ *liveStream, done func()) {
	ctx, cancel := context.WithCancelCause(r.Context())
	ls := &liveStream{user: c.name, token: c.token, ip: clientIP(r), started: time.Now(),
		head: r.Method == http.MethodHead, cancel: cancel}
	t.mu.Lock()
	if t.streams == nil {
		t.streams = map[uint64]*liveStream{}
	}
	id := t.next
	t.next++
	t.streams[id] = ls
	t.mu.Unlock()

	// Cancelling stops reads from the torrent, but a paused player leaves the response blocked in
	// Write. A write deadline in the past unblocks that too.
	stop := context.AfterFunc(ctx, func() {
		if errors.Is(context.Cause(ctx), errRevoked) {
			http.NewResponseController(w).SetWriteDeadline(time.Now())
		}
	})
	return r.WithContext(ctx), ls, func() {
		stop()
		t.mu.Lock()
		delete(t.streams, id)
		t.activity(ls.user).streamed += ls.sent.Load()
		t.mu.Unlock()
		cancel(nil)
	}
}

// describe fills in what ls is playing.
func (t *tracker) describe(ls *liveStream, infoHash, file string, size, offset int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ls.infoHash, ls.file, ls.size, ls.offset = infoHash, file, size, offset
	if !ls.head {
		t.activity(ls.user).lastWatched = file
	}
}

// revoke ends every open stream of token and returns how many there were.
func (t *tracker) revoke(token string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, ls := range t.streams {
		if ls.token == token {
			ls.cancel(errRevoked)
			n++
		}
	}
	return n
}

// forget drops the activity of everyone not in keep (lowercased names).
func (t *tracker) forget(keep map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for name := range t.people {
		if !keep[name] {
			delete(t.people, name)
		}
	}
}

// streamInfo and personInfo are point-in-time copies for the dashboard.
type streamInfo struct {
	User, InfoHash, File string
	Size, Position       int64
	Started              time.Time
}

type personInfo struct {
	LastSeen    time.Time
	LastWatched string
	Networks    int // within sharedWindow
	Streamed    int64
}

func (t *tracker) snapshot() ([]streamInfo, map[string]personInfo) {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	var streams []streamInfo
	live := map[string]int64{} // bytes of streams still open, by person
	for _, ls := range t.streams {
		sent := ls.sent.Load()
		live[strings.ToLower(ls.user)] += sent
		if ls.head {
			continue
		}
		// File is empty while a cold torrent is still finding its metadata.
		streams = append(streams, streamInfo{User: ls.user, InfoHash: ls.infoHash, File: ls.file, Size: ls.size,
			Position: ls.offset + sent, Started: ls.started})
	}
	people := map[string]personInfo{}
	for name, a := range t.people {
		p := personInfo{LastSeen: a.lastSeen, LastWatched: a.lastWatched, Streamed: a.streamed + live[name]}
		for _, at := range a.networks {
			if now.Sub(at) <= sharedWindow {
				p.Networks++
			}
		}
		people[name] = p
	}
	return streams, people
}

// clientIP is the address a request came from, as reported by a reverse proxy if there is one.
// It only feeds the dashboard, never access decisions, so a forged header can't let anyone in.
func clientIP(r *http.Request) string {
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		first, _, _ := strings.Cut(fwd, ",")
		return strings.TrimSpace(first)
	}
	if ip := strings.TrimSpace(r.Header.Get("X-Real-Ip")); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// networkOf groups addresses into networks: IPv6 privacy addresses change every day or so within
// a home's /64, and mobile carriers move phones around within a /24, so counting single addresses
// would flag people who never shared anything. Loopback and private addresses are all the server's
// own network: someone on the LAN, or a check run on the server itself.
func networkOf(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() {
		return "local"
	}
	bits := 64
	if addr.Is4() {
		bits = 24
	}
	prefix, _ := addr.Prefix(bits)
	return prefix.String()
}
