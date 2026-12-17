package server

import (
	"context"
	"encoding/json"
	"time"
)

// A backend nobody types in for IdlePause is paused ("asleep"), unless a
// program in it is working. What wakes it is someone using it: input, such
// as a key press. A client that only looks at it, as the Rex app does when it
// reconnects from a sleeping Mac, doesn't wake it: its requests wait until
// the backend is woken (see Upstream.connect). A client that typed anything
// in the last wakeOnViewWithin is someone at the keyboard, so its looking
// at a sleeping backend wakes it at once, ahead of the first key press.
var wakeOnViewWithin = 2 * time.Minute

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
		return n == "key" || n == "paste" || n == "mouse"
	case "block.method":
		return p.str("method") == "write"
	}
	return false
}

// noteInput records that someone typed in the backend.
func (b *Backend) noteInput() {
	b.mu.Lock()
	b.lastInput = time.Now()
	b.mu.Unlock()
}

// asleep reports whether the backend was paused for being idle, or is being
// paused, and hasn't been woken since.
func (b *Backend) asleep() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sleeping
}

var closedChan = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// whenAwake returns a channel that is closed once the backend is awake.
func (b *Backend) whenAwake() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.sleeping {
		return closedChan
	}
	return b.awake
}

// setAsleepLocked and setAwakeLocked change whether the backend is asleep.
// Callers hold b.mu.
func (b *Backend) setAsleepLocked() {
	b.sleeping = true
	if b.awake == nil {
		b.awake = make(chan struct{})
	}
}

func (b *Backend) setAwakeLocked() {
	b.sleeping = false
	if b.awake != nil {
		close(b.awake)
		b.awake = nil
	}
}

// wakeFailed returns a channel that is closed when the next wake fails.
func (b *Backend) wakeFailed() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.wakeFail == nil {
		b.wakeFail = make(chan struct{})
	}
	return b.wakeFail
}

// wake starts waking a sleeping backend in the background, unless it's
// already being woken, and returns a channel that is closed when that
// attempt ends. why says what woke it, for the log.
func (b *Backend) wake(why string) <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.sleeping {
		return closedChan
	}
	if b.wakeDone == nil {
		b.wakeDone = make(chan struct{})
		go b.runWake(b.wakeDone, why)
	}
	return b.wakeDone
}

// awaken wakes the backend if it's asleep and waits until it's awake.
func (b *Backend) awaken(ctx context.Context, why string) error {
	if !b.asleep() {
		return nil
	}
	select {
	case <-b.wake(why):
	case <-ctx.Done():
		return ctx.Err()
	}
	b.mu.Lock()
	err := b.wakeErr
	asleep := b.sleeping
	b.mu.Unlock()
	if asleep {
		if err == nil {
			err = context.DeadlineExceeded
		}
		return err
	}
	return nil
}

// runWake resumes the sandbox and brings its ssh forward back up, so the
// requests waiting for it can go at once.
func (b *Backend) runWake(done chan struct{}, why string) {
	start := time.Now()
	// Resuming and connecting each get ConnectTimeout.
	ctx, cancel := context.WithTimeout(context.Background(), 2*b.m.cfg.ConnectTimeout)
	defer cancel()
	b.wakeMu.Lock() // a pause may be under way: let it finish
	waited := time.Since(start)
	resumed, connected, err := resumeBackend(ctx, b)
	b.wakeMu.Unlock()
	b.mu.Lock()
	b.wakeErr = err
	if err == nil {
		b.lastInput = time.Now() // a full idle period again
		b.setAwakeLocked()
	} else if b.wakeFail != nil {
		close(b.wakeFail)
		b.wakeFail = nil
	}
	b.wakeDone = nil
	b.mu.Unlock()
	close(done)
	if err != nil {
		b.m.log.Warn("waking idle backend", "backend", b.Name, "why", why, "err", err)
		return
	}
	b.m.log.Info("woke idle backend", "backend", b.Name, "why", why,
		"took", time.Since(start).Round(time.Millisecond),
		"waited_for_pause", waited.Round(time.Millisecond),
		"resume", resumed.Round(time.Millisecond),
		"rex_answered", connected.Round(time.Millisecond))
}

// resumeBackend resumes a paused sandbox, then brings up its ssh forward and
// waits for its Rex server to answer. Callers hold b.wakeMu.
var resumeBackend = func(ctx context.Context, b *Backend) (resumed, connected time.Duration, err error) {
	t := time.Now()
	err = b.m.prov.Resume(ctx, b.Name)
	resumed = time.Since(t)
	if err != nil {
		return
	}
	b.m.log.Debug("resumed", "backend", b.Name, "took", resumed.Round(time.Millisecond))
	t = time.Now()
	_, err = b.forward(ctx, false)
	return resumed, time.Since(t), err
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
			if !b.sleeping && b.wakeDone == nil && b.program != "working" && time.Since(b.lastInput) >= m.cfg.IdlePause {
				b.setAsleepLocked()
				idle = append(idle, b)
			}
			b.mu.Unlock()
		}
		m.mu.Unlock()
		for _, b := range idle {
			go m.pause(ctx, b)
		}
	}
}

// pause puts an idle backend to sleep. Its ssh forward goes first, and with
// it every client's connection to it: nothing can reach a paused sandbox.
// Requests that come meanwhile wait for it to wake.
func (m *Manager) pause(ctx context.Context, b *Backend) {
	b.wakeMu.Lock() // don't race a wake
	defer b.wakeMu.Unlock()
	if !b.asleep() {
		return // woken before it could be paused
	}
	b.stopForward()
	pctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	start := time.Now()
	m.log.Info("pausing idle backend", "backend", b.Name, "idle", time.Since(b.lastInputTime()).Round(time.Second))
	if err := m.prov.Pause(pctx, b.Name); err != nil {
		m.log.Warn("pausing idle backend", "backend", b.Name, "err", err)
		b.mu.Lock()
		b.setAwakeLocked()
		b.mu.Unlock()
		return
	}
	m.log.Info("paused idle backend", "backend", b.Name, "took", time.Since(start).Round(time.Millisecond))
}

func (b *Backend) lastInputTime() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastInput
}

// FindSleeping marks backends whose sandboxes are paused as asleep, as after
// a restart, so that looking at them doesn't wake them either. It runs
// before clients can connect.
func (m *Manager) FindSleeping(ctx context.Context) {
	if m.cfg.IdlePause <= 0 {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	st, err := m.prov.Statuses(sctx)
	if err != nil {
		m.log.Warn("finding paused backends", "err", err)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, name := range m.order {
		b := m.backends[name]
		if b.Spare || b.Archived || !b.Ready || b.template {
			continue
		}
		if s := st[name]; s == "paused" || s == "pausing" {
			b.mu.Lock()
			b.setAsleepLocked()
			b.mu.Unlock()
			m.log.Info("backend is paused; it wakes when used", "backend", name)
		}
	}
}
