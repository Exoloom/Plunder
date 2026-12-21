package addon

import (
	"context"
	"maps"
	"time"
)

const (
	// An upstream's list is reused this long. Only lists with torrents are kept: an empty one may
	// just mean the addon is still searching, and direct links can expire.
	lookupTTL = 5 * time.Minute
	// Finished lists kept per upstream.
	maxLookups = 25
	// A list is never cut short with fewer torrents than this.
	enoughTorrents = 10
	// Every upstream gets at least this long to answer.
	minPatience = 3 * time.Second
)

// lookup is one upstream's answer for one title, shared by everyone who asks for that title.
type lookup struct {
	up  *upstream
	due time.Time // past this, the upstream is slower than it usually is
	// Closed once the upstream has answered or failed; streams and torrents are set before that.
	done     chan struct{}
	streams  []SourcedStream
	torrents int
	expires  time.Time // zero until answered; guarded by the upstream's state.mu
}

// lookup returns the upstream's recent or running lookup for a title, or starts one. It runs on
// when ctx is cancelled, so an answer that comes too late for one request is there for the next.
func (u *Upstreams) lookup(ctx context.Context, up *upstream, typ, id string, timeout time.Duration) *lookup {
	st, key, now := up.state, typ+"/"+id, time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	if l := st.lookups[key]; l != nil && (l.expires.IsZero() || now.Before(l.expires)) {
		return l
	}
	l := &lookup{up: up, due: now.Add(st.patience(timeout)), done: make(chan struct{})}
	if st.lookups == nil {
		st.lookups = map[string]*lookup{}
	}
	st.lookups[key] = l
	go func() {
		defer close(l.done)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		l.streams = u.fetchStreams(ctx, up, typ, id)
		for _, s := range l.streams {
			if _, ok := ExtractP2P(s.Stream); ok {
				l.torrents++
			}
		}
		st.finish(key, l, time.Now())
	}()
	return l
}

// finish keeps an answered lookup for reuse if it found torrents, and drops the ones that expired.
func (st *upstreamState) finish(key string, l *lookup, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	kept := 0
	maps.DeleteFunc(st.lookups, func(_ string, old *lookup) bool {
		if old.expires.IsZero() {
			return false // still running
		}
		if !now.Before(old.expires) {
			return true
		}
		kept++
		return false
	})
	if l.torrents == 0 || kept >= maxLookups {
		delete(st.lookups, key)
		return
	}
	l.expires = now.Add(lookupTTL)
}

// patience is how long a request waits for the upstream once it has enough torrents from others:
// well beyond the upstream's slowest recent answer, so that only one that hangs is left out. The
// caller holds st.mu.
func (st *upstreamState) patience(timeout time.Duration) time.Duration {
	if st.requests == 0 {
		return timeout // nothing to go by yet
	}
	return min(max(minPatience, st.slowest*3/2), timeout)
}

// await waits until every lookup has finished, or until there are enough torrents and the lookups
// still running are all past due.
func await(ctx context.Context, lookups []*lookup) {
	finished := make(chan *lookup, len(lookups))
	running := map[*lookup]bool{}
	for _, l := range lookups {
		running[l] = true
		go func() {
			<-l.done
			finished <- l
		}()
	}
	torrents := 0
	for len(running) > 0 {
		var cutOff <-chan time.Time
		if torrents >= enoughTorrents {
			var due time.Time
			for l := range running {
				if l.due.After(due) {
					due = l.due
				}
			}
			cutOff = time.After(time.Until(due))
		}
		select {
		case l := <-finished:
			delete(running, l)
			torrents += l.torrents
		case <-cutOff:
			return
		case <-ctx.Done():
			return
		}
	}
}
