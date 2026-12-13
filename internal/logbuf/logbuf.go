// Package logbuf keeps the most recent log records in memory for the admin UI's Logs page.
package logbuf

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// DefaultSize is how many records a Buffer keeps.
const DefaultSize = 2000

// Record is one formatted log record. Attrs holds every attribute except "component", formatted
// as key=value pairs the way slog's text handler writes them.
type Record struct {
	Time      time.Time
	Level     slog.Level
	Component string
	Msg       string
	Attrs     string
}

// Buffer is a fixed-size ring of the most recent records. It is safe for concurrent use.
type Buffer struct {
	mu         sync.Mutex
	ring       []Record
	next       int // index the next record is written to
	full       bool
	components map[string]struct{}
}

func New(size int) *Buffer {
	return &Buffer{ring: make([]Record, size), components: map[string]struct{}{}}
}

// Handler returns a handler that records into b and then passes every record on to next. next
// decides which levels are enabled, so the buffer holds exactly what the log output shows.
func (b *Buffer) Handler(next slog.Handler) slog.Handler {
	return &handler{buf: b, next: next}
}

func (b *Buffer) add(r Record) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ring[b.next] = r
	b.next++
	if b.next == len(b.ring) {
		b.next = 0
		b.full = true
	}
	if r.Component != "" {
		b.components[r.Component] = struct{}{}
	}
}

// Records returns up to limit records (all when limit <= 0) at minLevel or above, newest first.
// A non-empty component keeps only that component's records.
func (b *Buffer) Records(minLevel slog.Level, component string, limit int) []Record {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := b.next
	if b.full {
		n = len(b.ring)
	}
	var out []Record
	for i := range n {
		r := b.ring[(b.next-1-i+len(b.ring))%len(b.ring)]
		if r.Level < minLevel || (component != "" && r.Component != component) {
			continue
		}
		out = append(out, r)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out
}

// Components lists every component seen since start, sorted.
func (b *Buffer) Components() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.components))
	for c := range b.components {
		out = append(out, c)
	}
	slices.Sort(out)
	return out
}

type handler struct {
	buf       *Buffer
	next      slog.Handler
	component string
	prefix    string // open groups, "a.b."
	attrs     string // preformatted attrs from WithAttrs
}

func (h *handler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	rec := Record{Time: r.Time, Level: r.Level, Msg: r.Message, Component: h.component}
	var sb strings.Builder
	sb.WriteString(h.attrs)
	r.Attrs(func(a slog.Attr) bool {
		if h.prefix == "" && a.Key == "component" {
			rec.Component = a.Value.String()
			return true
		}
		appendAttr(&sb, h.prefix, a)
		return true
	})
	rec.Attrs = sb.String()
	h.buf.add(rec)
	return h.next.Handle(ctx, r)
}

func (h *handler) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.next = h.next.WithAttrs(as)
	var sb strings.Builder
	sb.WriteString(h.attrs)
	for _, a := range as {
		if h.prefix == "" && a.Key == "component" {
			c.component = a.Value.String()
			continue
		}
		appendAttr(&sb, h.prefix, a)
	}
	c.attrs = sb.String()
	return &c
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	c.next = h.next.WithGroup(name)
	c.prefix = h.prefix + name + "."
	return &c
}

func appendAttr(sb *strings.Builder, prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		if a.Key != "" {
			prefix += a.Key + "."
		}
		for _, g := range a.Value.Group() {
			appendAttr(sb, prefix, g)
		}
		return
	}
	if sb.Len() > 0 {
		sb.WriteByte(' ')
	}
	sb.WriteString(quoteIfNeeded(prefix + a.Key))
	sb.WriteByte('=')
	var v string
	switch a.Value.Kind() {
	case slog.KindTime:
		v = a.Value.Time().Format(time.RFC3339Nano)
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok {
			v = err.Error()
		} else {
			v = fmt.Sprint(a.Value.Any())
		}
	default:
		v = a.Value.String()
	}
	sb.WriteString(quoteIfNeeded(v))
}

func quoteIfNeeded(s string) string {
	if s == "" {
		return `""`
	}
	for _, r := range s {
		if unicode.IsSpace(r) || r == '"' || r == '=' || !unicode.IsPrint(r) {
			return strconv.Quote(s)
		}
	}
	return s
}
