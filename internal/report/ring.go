package report

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// private names log attributes that can say what someone worked on. They
// never go into a report.
var private = map[string]bool{
	"label": true, "prompt": true, "payload": true, "query": true, "summary": true,
	"text": true, "first_prompt": true, "last_prompt": true, "reply": true, "title": true,
}

// Ring is a slog handler that keeps the last few hundred log records, at
// Info and above, for reports. It passes every record on to next.
type Ring struct {
	next  slog.Handler
	attrs []slog.Attr
	buf   *ringBuf
}

type ringBuf struct {
	mu    sync.Mutex
	lines []string
	at    int
	full  bool
}

// NewRing keeps the last n records and hands every record to next.
func NewRing(next slog.Handler, n int) *Ring {
	return &Ring{next: next, buf: &ringBuf{lines: make([]string, n)}}
}

func (r *Ring) Enabled(ctx context.Context, l slog.Level) bool { return r.next.Enabled(ctx, l) }

func (r *Ring) Handle(ctx context.Context, rec slog.Record) error {
	if rec.Level >= slog.LevelInfo {
		var b strings.Builder
		b.WriteString(rec.Time.UTC().Format("2006-01-02T15:04:05Z"))
		b.WriteString(" " + rec.Level.String() + " " + rec.Message)
		add := func(a slog.Attr) bool {
			if private[a.Key] {
				return true
			}
			v := a.Value.Resolve().String()
			if len(v) > 200 {
				v = v[:200] + "…"
			}
			fmt.Fprintf(&b, " %s=%q", a.Key, v)
			return true
		}
		for _, a := range r.attrs {
			add(a)
		}
		rec.Attrs(add)
		r.buf.add(Scrub(b.String()))
	}
	return r.next.Handle(ctx, rec)
}

func (r *Ring) WithAttrs(as []slog.Attr) slog.Handler {
	return &Ring{next: r.next.WithAttrs(as), attrs: append(append([]slog.Attr(nil), r.attrs...), as...), buf: r.buf}
}

func (r *Ring) WithGroup(name string) slog.Handler {
	return &Ring{next: r.next.WithGroup(name), attrs: r.attrs, buf: r.buf}
}

// Lines returns the records kept, oldest first.
func (r *Ring) Lines() []string {
	b := r.buf
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	if b.full {
		out = append(out, b.lines[b.at:]...)
	}
	return append(out, b.lines[:b.at]...)
}

func (b *ringBuf) add(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lines[b.at] = s
	b.at++
	if b.at == len(b.lines) {
		b.at, b.full = 0, true
	}
}

// started is when this process began, for a report's uptime.
var started = time.Now()

// Uptime is how long rex-dispatch has been running.
func Uptime() string { return time.Since(started).Round(time.Second).String() }

// Save writes the records kept to path, so that the next run's reports
// include what happened before a restart.
func (r *Ring) Save(path string) error {
	return os.WriteFile(path, []byte(strings.Join(r.Lines(), "\n")), 0o600)
}

// Load adds the records a previous run saved, marking where it ended.
func (r *Ring) Load(path string) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return
	}
	for _, l := range strings.Split(string(data), "\n") {
		if l != "" {
			r.buf.add(l)
		}
	}
	r.buf.add(time.Now().UTC().Format("2006-01-02T15:04:05Z") + " INFO (rex-dispatch restarted)")
}
