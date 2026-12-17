package main

import (
	"context"
	"encoding/json"
	"time"
)

// Idle sandboxes are paused: when nobody has typed into one for a while
// (-idle-pause) and no program in it reports that it's working. Claude Code
// reports working while it runs a turn and while background shells it
// started are still running. The connection to a paused sandbox survives, so
// the session stays in Rex; the next request for it resumes the sandbox
// first, which takes a couple of seconds.

// isInput reports whether a request is someone using the session, as
// opposed to a client looking at it.
func isInput(method string, p msg) bool {
	switch method {
	case "client.key":
		return true
	case "block.event":
		var e struct {
			Name  string `json:"name"`
			Event struct {
				Type string `json:"type"`
			} `json:"event"`
		}
		raw, _ := json.Marshal(p)
		_ = json.Unmarshal(raw, &e)
		n := e.Name
		if n == "" {
			n = e.Event.Type
		}
		return n == "paste" || n == "mouse"
	case "block.method":
		return p.str("method") == "write"
	}
	return false
}

// touch records a request for a backend, and wakes it first if it was put
// to sleep.
func (b *Backend) touch(ctx context.Context, input bool) {
	b.mu.Lock()
	if input {
		b.lastInput = time.Now()
	}
	sleeping := b.sleeping
	b.mu.Unlock()
	if !sleeping {
		return
	}
	b.wakeMu.Lock()
	defer b.wakeMu.Unlock()
	b.mu.Lock()
	sleeping = b.sleeping
	b.mu.Unlock()
	if !sleeping {
		return
	}
	start := time.Now()
	wctx, cancel := context.WithTimeout(ctx, b.m.cfg.ConnectTimeout)
	defer cancel()
	if err := b.m.prov.Wake(wctx, b.Name); err != nil {
		b.m.log.Warn("waking idle backend", "backend", b.Name, "err", err)
		return
	}
	b.mu.Lock()
	b.sleeping = false
	b.lastInput = time.Now() // give it a full idle period again
	b.mu.Unlock()
	b.m.log.Info("woke idle backend", "backend", b.Name, "took", time.Since(start).Round(time.Millisecond))
}

// RunIdle pauses idle backends.
func (m *Manager) RunIdle(ctx context.Context) {
	if m.cfg.IdlePause <= 0 {
		return
	}
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.mu.Lock()
		var idle []*Backend
		for _, name := range m.order {
			b := m.backends[name]
			if b.Spare || b.Archived || !b.Ready || b.template {
				continue
			}
			b.mu.Lock()
			if b.lastInput.IsZero() {
				b.lastInput = time.Now()
			}
			if !b.sleeping && b.program != "working" && time.Since(b.lastInput) >= m.cfg.IdlePause {
				b.sleeping = true
				idle = append(idle, b)
			}
			b.mu.Unlock()
		}
		m.mu.Unlock()
		for _, b := range idle {
			go func(b *Backend) {
				b.wakeMu.Lock() // don't race a wake
				defer b.wakeMu.Unlock()
				pctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
				defer cancel()
				m.log.Info("pausing idle backend", "backend", b.Name, "idle", time.Since(b.lastInput).Round(time.Second))
				if err := m.prov.Pause(pctx, b.Name); err != nil {
					m.log.Warn("pausing idle backend", "backend", b.Name, "err", err)
					b.mu.Lock()
					b.sleeping = false
					b.mu.Unlock()
				}
			}(b)
		}
	}
}
