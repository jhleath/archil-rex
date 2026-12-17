package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Backend is one machine running a Rex server. It holds at most one session:
// every session the client creates gets a machine of its own.
type Backend struct {
	Name      string            `json:"name"`
	Spare     bool              `json:"spare,omitempty"`
	Ready     bool              `json:"ready"`
	CreatedAt time.Time         `json:"created_at"`
	Sessions  map[string]string `json:"sessions"` // session ID -> label

	// An archived backend's sandbox is paused and its sessions are hidden
	// from clients until it is restored.
	Archived   bool       `json:"archived,omitempty"`
	ArchivedAt *time.Time `json:"archived_at,omitempty"`
	Summary    *Summary   `json:"summary,omitempty"`

	m *Manager

	provisioned chan struct{} // closed once provisioning ends
	provErr     error

	mu        sync.Mutex
	sock      string    // local end of the ssh forward
	fwd       *exec.Cmd // ssh -L process
	fwdDone   chan struct{}
	refs      int
	idleTimer *time.Timer
	watchStop chan struct{}
	program   string // summary of program states, from the watcher
	sumTimer  *time.Timer
	lastInput time.Time  // when someone last typed into it
	sleeping  bool       // paused for being idle; woken by the next request
	wakeMu    sync.Mutex // one wake or idle pause at a time
	template  bool       // the template machine itself: never spare, never retired
}

// Manager owns the set of backends, persists it, and keeps a pool of spares.
type Manager struct {
	cfg  *Config
	prov Provider
	log  *slog.Logger

	mu       sync.Mutex
	backends map[string]*Backend
	order    []string // backend names in creation order
	index    sync.Map // session/window/block ID -> backend name
	kick     chan struct{}

	statusMu    sync.Mutex
	statusCache map[string]string
	statusAt    time.Time
	statusErr   string

	template  *Backend
	retiring  map[string]bool
	failedAt  time.Time
	failures  int
	readyCh   chan struct{} // closed once setup is done and forks can be made
	readyOnce sync.Once
}

type persisted struct {
	Backends []*Backend `json:"backends"`
	// Retiring names sandboxes whose sessions closed but which haven't been
	// deleted or paused yet, so a restart can finish the job.
	Retiring []string `json:"retiring,omitempty"`
}

func NewManager(cfg *Config, prov Provider, log *slog.Logger) (*Manager, error) {
	m := &Manager{cfg: cfg, prov: prov, log: log, backends: map[string]*Backend{}, retiring: map[string]bool{}, kick: make(chan struct{}, 1), readyCh: make(chan struct{})}
	m.template = &Backend{
		Name: prov.TemplateName(), Ready: true, template: true, m: m,
		Sessions: map[string]string{}, provisioned: make(chan struct{}),
	}
	close(m.template.provisioned)
	// The template is reachable by name like any backend, but isn't saved,
	// listed with the others, counted as a spare, or retired.
	m.backends[m.template.Name] = m.template
	raw, err := os.ReadFile(m.statePath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		var p persisted
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("reading %s: %w", m.statePath(), err)
		}
		for _, name := range p.Retiring {
			m.retiring[name] = true
			go m.retire(&Backend{Name: name, m: m})
		}
		for _, b := range p.Backends {
			if !b.Ready {
				// Provisioning was cut off. Clean up whatever was made.
				name := b.Name
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
					defer cancel()
					if err := prov.Delete(ctx, name); err != nil {
						log.Warn("deleting half-provisioned backend", "backend", name, "err", err)
					}
				}()
				continue
			}
			m.adopt(b)
			b.provisioned = make(chan struct{})
			close(b.provisioned)
		}
	}
	return m, nil
}

func (m *Manager) statePath() string { return filepath.Join(m.cfg.StateDir, "state.json") }

// adopt adds b to the manager. Callers hold m.mu or are single-threaded.
func (m *Manager) adopt(b *Backend) {
	b.m = m
	if b.Sessions == nil {
		b.Sessions = map[string]string{}
	}
	m.backends[b.Name] = b
	m.order = append(m.order, b.Name)
	for sid := range b.Sessions {
		m.index.Store(sid, b.Name)
	}
}

// save writes the state file. Callers hold m.mu.
func (m *Manager) save() {
	p := persisted{}
	for _, name := range m.order {
		p.Backends = append(p.Backends, m.backends[name])
	}
	for name := range m.retiring {
		p.Retiring = append(p.Retiring, name)
	}
	sort.Strings(p.Retiring)
	raw, _ := json.MarshalIndent(p, "", "  ")
	tmp := m.statePath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		m.log.Error("saving state", "err", err)
		return
	}
	if err := os.Rename(tmp, m.statePath()); err != nil {
		m.log.Error("saving state", "err", err)
	}
}

// Lookup returns the backend that holds a session, window or block.
func (m *Manager) Lookup(id string) *Backend {
	v, ok := m.index.Load(id)
	if !ok {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.backends[v.(string)]
	if b != nil && b.Archived {
		return nil
	}
	return b
}

// LookupLabel finds a session by its label, or by a unique suffix of its ID
// as `rex ls` prints them.
func (m *Manager) LookupLabel(name string) (string, *Backend) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var found string
	var fb *Backend
	for _, bn := range m.order {
		b := m.backends[bn]
		if b.Archived {
			continue
		}
		for sid, label := range b.Sessions {
			if label == name || (len(name) >= 6 && strings.HasSuffix(sid, name)) {
				if fb != nil && found != sid {
					return "", nil // ambiguous
				}
				found, fb = sid, b
			}
		}
	}
	return found, fb
}

// Learn records that IDs seen in a backend's messages belong to it.
func (m *Manager) Learn(b *Backend, raw []byte) {
	for _, id := range objectIDPattern.FindAll(raw, -1) {
		m.index.LoadOrStore(string(id), b.Name)
	}
}

type sessionSummary struct {
	SessionID string `json:"session_id"`
	Label     string `json:"label"`
}

// Sessions lists every session across all backends, oldest backend first.
func (m *Manager) Sessions() []sessionSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []sessionSummary{}
	for _, name := range m.order {
		b := m.backends[name]
		if b.Archived {
			continue
		}
		ids := make([]string, 0, len(b.Sessions))
		for id := range b.Sessions {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			out = append(out, sessionSummary{SessionID: id, Label: b.Sessions[id]})
		}
	}
	return out
}

func (m *Manager) AddSession(b *Backend, id, label string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.backends[b.Name]; !ok {
		return
	}
	if cur, ok := b.Sessions[id]; ok && (label == "" || cur == label) {
		return
	}
	b.Sessions[id] = label
	b.Spare = false
	m.index.Store(id, b.Name)
	m.save()
	go func() {
		b.mu.Lock()
		b.startWatchLocked()
		b.mu.Unlock()
	}()
}

func (m *Manager) SetLabel(id, label string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.index.Load(id)
	if !ok {
		return
	}
	if b := m.backends[v.(string)]; b != nil {
		if _, ok := b.Sessions[id]; ok && b.Sessions[id] != label {
			b.Sessions[id] = label
			m.save()
		}
	}
}

// RemoveSession forgets a session that its server destroyed. A backend left
// with no sessions is retired.
func (m *Manager) RemoveSession(id string) {
	m.mu.Lock()
	v, ok := m.index.Load(id)
	if !ok {
		m.mu.Unlock()
		return
	}
	b := m.backends[v.(string)]
	if b == nil {
		m.mu.Unlock()
		return
	}
	if _, ok := b.Sessions[id]; !ok {
		m.mu.Unlock()
		return
	}
	delete(b.Sessions, id)
	retire := len(b.Sessions) == 0 && !b.Spare && !b.template
	if retire {
		m.forget(b)
		m.retiring[b.Name] = true
	}
	m.save()
	m.mu.Unlock()
	if retire {
		go m.retire(b)
	}
}

// Template returns the backend for the template machine.
func (m *Manager) Template() *Backend {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.template
}

// clearSessions destroys every session on a Rex server. A connection has to
// be attached to a session to destroy it.
func clearSessions(ctx context.Context, sock string) error {
	c, err := dialRexConn(ctx, sock)
	if err != nil {
		return err
	}
	defer c.Close()
	list, err := c.call("session.list", nil)
	if err != nil {
		return err
	}
	var l struct {
		Sessions []sessionSummary `json:"sessions"`
	}
	_ = json.Unmarshal(mustJSON(list), &l)
	for _, s := range l.Sessions {
		if _, err := c.call("session.attach", map[string]any{"session_id": s.SessionID}); err != nil {
			return fmt.Errorf("clearing %s: %w", s.SessionID, err)
		}
		if _, err := c.call("session.destroy", map[string]any{"session_id": s.SessionID}); err != nil {
			return fmt.Errorf("clearing %s: %w", s.SessionID, err)
		}
	}
	return nil
}

// forget removes b from the manager. Callers hold m.mu.
func (m *Manager) forget(b *Backend) {
	delete(m.backends, b.Name)
	for i, n := range m.order {
		if n == b.Name {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
}

func (m *Manager) retire(b *Backend) { m.retireWith(b, m.cfg.OnClose) }

func (m *Manager) retireWith(b *Backend, policy string) {
	b.stopForward()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var err error
	switch policy {
	case "delete":
		err = m.prov.Delete(ctx, b.Name)
	case "pause":
		err = m.prov.Pause(ctx, b.Name)
	}
	if err != nil {
		m.log.Warn("retiring backend", "backend", b.Name, "policy", policy, "err", err)
		return
	}
	m.log.Info("retired backend", "backend", b.Name, "policy", policy)
	m.mu.Lock()
	delete(m.retiring, b.Name)
	m.save()
	m.mu.Unlock()
}

func randomName(prefix string) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	for i := range buf {
		buf[i] = alphabet[int(buf[i])%len(alphabet)]
	}
	return prefix + string(buf)
}

// newBackend starts provisioning a backend. It returns at once; wait on
// b.provisioned for the result.
func (m *Manager) newBackend(spare bool) *Backend {
	b := &Backend{
		Name:        randomName(m.cfg.NamePrefix),
		Spare:       spare,
		CreatedAt:   time.Now().UTC(),
		provisioned: make(chan struct{}),
	}
	m.mu.Lock()
	m.adopt(b)
	m.save()
	m.mu.Unlock()
	go func() {
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), m.cfg.ProvisionTimeout)
		defer cancel()
		m.log.Info("provisioning backend", "backend", b.Name, "spare", spare)
		err := m.prov.Fork(ctx, b.Name)
		forked := time.Now()
		var sock string
		if err == nil {
			// Bring up the forward now, so a spare is ready to use at once.
			sock, err = b.connect(ctx)
		}
		if err == nil {
			// A fork carries whatever sessions the template had open, such as
			// any left by earlier versions of rex-dispatch. Start clean.
			err = clearSessions(ctx, sock)
		}
		if err == nil {
			// Nor should it carry Claude's conversations from the template.
			err = m.sshRun(ctx, b.Name, "rm -f /root/.claude/projects/*/*.jsonl")
		}
		m.mu.Lock()
		if err != nil {
			b.provErr = err
			m.forget(b)
		} else {
			b.Ready = true
		}
		m.save()
		m.mu.Unlock()
		close(b.provisioned)
		if err != nil {
			m.log.Error("provisioning backend failed", "backend", b.Name, "err", err)
			m.mu.Lock()
			m.failedAt = time.Now()
			m.failures++
			m.mu.Unlock()
			dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Minute)
			_ = m.prov.Delete(dctx, b.Name)
			dcancel()
		} else {
			m.log.Info("backend ready", "backend", b.Name, "took", time.Since(start).Round(time.Millisecond),
				"fork", forked.Sub(start).Round(time.Millisecond))
			m.mu.Lock()
			m.failures = 0
			m.mu.Unlock()
			b.startIdle()
		}
		m.refill()
	}()
	return b
}

// Claim takes a backend for a new session: a spare when one exists,
// otherwise a new one. It returns at once.
func (m *Manager) Claim() *Backend {
	m.mu.Lock()
	var pick *Backend
	for _, name := range m.order {
		b := m.backends[name]
		if !b.Spare {
			continue
		}
		if pick == nil || (b.Ready && !pick.Ready) {
			pick = b
		}
	}
	if pick != nil {
		pick.Spare = false
		m.save()
	}
	m.mu.Unlock()
	defer m.refill()
	if pick != nil {
		m.log.Info("claimed spare backend", "backend", pick.Name)
		return pick
	}
	return m.newBackend(false)
}

// Release gives back a claimed backend whose session never came to be.
func (m *Manager) Release(b *Backend) {
	m.mu.Lock()
	if _, ok := m.backends[b.Name]; !ok || len(b.Sessions) > 0 {
		m.mu.Unlock()
		return
	}
	m.forget(b)
	m.retiring[b.Name] = true
	m.save()
	m.mu.Unlock()
	go m.retire(b)
}

func (m *Manager) refill() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// RunPool keeps cfg.Spares spare backends provisioned.
func (m *Manager) RunPool(ctx context.Context) {
	select {
	case <-m.readyCh:
	case <-ctx.Done():
		return
	}
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		m.mu.Lock()
		spares := 0
		want := m.cfg.Spares
		var extra []*Backend
		for _, name := range m.order {
			if b := m.backends[name]; b.Spare {
				spares++
				if spares > want {
					extra = append(extra, b)
				}
			}
		}
		for _, b := range extra {
			m.forget(b)
			spares--
		}
		if len(extra) > 0 {
			m.save()
		}
		// After failures, wait before trying again, so a broken template
		// doesn't turn into a stream of forks: 5s, 10s, 20s... up to 2m.
		if m.failures > 0 {
			wait := 5 * time.Second << min(m.failures-1, 5)
			if wait > 2*time.Minute {
				wait = 2 * time.Minute
			}
			if left := wait - time.Since(m.failedAt); left > 0 {
				spares = want
				time.AfterFunc(left, m.refill)
			}
		}
		m.mu.Unlock()
		for _, b := range extra {
			go func(b *Backend) {
				<-b.provisioned
				m.retireWith(b, "delete")
			}(b)
		}
		for ; spares < want; spares++ {
			m.newBackend(true)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-m.kick:
		}
	}
}

// Shutdown stops every ssh forward.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	bs := make([]*Backend, 0, len(m.backends))
	for _, b := range m.backends {
		bs = append(bs, b)
	}
	m.mu.Unlock()
	for _, b := range bs {
		b.stopForward()
	}
}

// Acquire marks the backend in use and returns the socket of its Rex server,
// waking the machine and starting the ssh forward when needed. Every
// successful Acquire must be followed by a Release.
func (b *Backend) Acquire(ctx context.Context) (string, error) {
	select {
	case <-b.provisioned:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if b.provErr != nil {
		return "", fmt.Errorf("provisioning %s: %w", b.Name, b.provErr)
	}
	b.mu.Lock()
	b.refs++
	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}
	b.mu.Unlock()
	sock, err := b.connect(ctx)
	if err != nil {
		b.ReleaseRef()
		return "", err
	}
	return sock, nil
}

// ReleaseRef undoes Acquire. When nothing uses the backend for the idle
// timeout, its ssh forward is closed so that the machine can go idle.
func (b *Backend) ReleaseRef() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refs--
	if b.refs == 0 {
		b.startIdleLocked()
	}
}

func (b *Backend) startIdle() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refs == 0 {
		b.startIdleLocked()
	}
}

func (b *Backend) startIdleLocked() {
	if b.idleTimer != nil {
		b.idleTimer.Stop()
	}
	b.idleTimer = time.AfterFunc(b.m.cfg.IdleTimeout, func() {
		b.mu.Lock()
		idle := b.refs == 0
		b.mu.Unlock()
		if idle {
			b.m.log.Info("backend idle; closing its connection", "backend", b.Name)
			b.stopForward()
		}
	})
}

func (b *Backend) forwardAlive() bool {
	if b.fwd == nil {
		return false
	}
	select {
	case <-b.fwdDone:
		return false
	default:
		return true
	}
}

// connect makes sure the ssh forward to the backend's Rex server is up and
// the server answers.
func (b *Backend) connect(ctx context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.forwardAlive() {
		return b.sock, nil
	}
	if err := b.m.prov.Wake(ctx, b.Name); err != nil {
		return "", err
	}
	sock := filepath.Join(b.m.cfg.StateDir, "fwd", b.Name+".sock")
	_ = os.MkdirAll(filepath.Dir(sock), 0o700)
	_ = os.Remove(sock)
	args := []string{
		"-N", "-T",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "StreamLocalBindUnlink=yes",
		"-o", "StreamLocalBindMask=0177",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "BatchMode=yes",
		"-L", sock + ":" + b.m.cfg.RemoteSocket,
		"--", b.m.prov.SSHDestination(b.Name),
	}
	cmd := exec.Command(b.m.cfg.SSH, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("starting ssh to %s: %w", b.Name, err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	b.fwd, b.fwdDone, b.sock = cmd, done, sock

	// Wait until the Rex server answers through the forward. A new fork's
	// server may still be starting.
	deadline := time.Now().Add(b.m.cfg.ConnectTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-done:
			b.fwd = nil
			return "", fmt.Errorf("ssh to %s exited: %s", b.Name, strings.TrimSpace(stderr.String()))
		case <-ctx.Done():
			b.killForwardLocked()
			return "", ctx.Err()
		default:
		}
		if _, err := os.Stat(sock); err == nil {
			pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			lastErr = probeRex(pctx, sock)
			cancel()
			if lastErr == nil {
				b.startWatchLocked()
				return sock, nil
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	b.killForwardLocked()
	return "", fmt.Errorf("rex server on %s did not answer: %v", b.Name, lastErr)
}

// startWatchLocked (re)starts the watcher on the current forward, so that it
// sees every session the backend holds. Callers hold b.mu.
func (b *Backend) startWatchLocked() {
	if b.watchStop != nil {
		close(b.watchStop)
		b.watchStop = nil
	}
	if !b.m.cfg.KeepAwake || !b.forwardAlive() {
		return
	}
	stop := make(chan struct{})
	b.watchStop = stop
	go b.watch(b.sock, stop)
}

func (b *Backend) stopForward() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.killForwardLocked()
}

func (b *Backend) killForwardLocked() {
	if b.watchStop != nil {
		close(b.watchStop)
		b.watchStop = nil
	}
	if b.fwd != nil && b.fwd.Process != nil {
		_ = b.fwd.Process.Kill()
		<-b.fwdDone
	}
	b.fwd = nil
	if b.sock != "" {
		_ = os.Remove(b.sock)
	}
}

type backendInfo struct {
	Name       string           `json:"name"`
	Spare      bool             `json:"spare"`
	Ready      bool             `json:"ready"`
	Connected  bool             `json:"connected"`
	Machine    string           `json:"machine"` // running, paused, ... as the provider reports it
	Program    string           `json:"program"` // working, blocked, done, idle, or empty if unknown
	Template   bool             `json:"template,omitempty"`
	Archived   bool             `json:"archived,omitempty"`
	ArchivedAt *time.Time       `json:"archived_at,omitempty"`
	Summary    *Summary         `json:"summary,omitempty"`
	CreatedAt  time.Time        `json:"created_at"`
	Sessions   []sessionSummary `json:"sessions"`
}

// Snapshot describes every backend, for the setup page.
func (m *Manager) Snapshot() []backendInfo {
	m.mu.Lock()
	bs := make([]*Backend, 0, len(m.order))
	out := make([]backendInfo, 0, len(m.order))
	for _, name := range m.order {
		b := m.backends[name]
		bs = append(bs, b)
		info := backendInfo{Name: b.Name, Spare: b.Spare, Ready: b.Ready, CreatedAt: b.CreatedAt, Sessions: []sessionSummary{},
			Archived: b.Archived, ArchivedAt: b.ArchivedAt, Summary: b.Summary}
		for id, label := range b.Sessions {
			info.Sessions = append(info.Sessions, sessionSummary{SessionID: id, Label: label})
		}
		out = append(out, info)
	}
	m.mu.Unlock()
	bs = append([]*Backend{m.template}, bs...)
	m.mu.Lock()
	tinfo := backendInfo{Name: m.template.Name, Ready: true, Template: true, Sessions: []sessionSummary{}}
	for id, label := range m.template.Sessions {
		tinfo.Sessions = append(tinfo.Sessions, sessionSummary{SessionID: id, Label: label})
	}
	m.mu.Unlock()
	out = append([]backendInfo{tinfo}, out...)
	machines := m.machineStatuses()
	for i, b := range bs {
		b.mu.Lock()
		out[i].Connected = b.forwardAlive()
		out[i].Program = b.program
		b.mu.Unlock()
		out[i].Machine = machines[b.Name]
		if out[i].Machine == "" && !b.Ready {
			out[i].Machine = "creating"
		}
	}
	return out
}

// machineStatuses asks the provider for every machine's status, at most
// every ten seconds.
func (m *Manager) machineStatuses() map[string]string {
	m.statusMu.Lock()
	defer m.statusMu.Unlock()
	if time.Since(m.statusAt) < 10*time.Second && m.statusCache != nil {
		return m.statusCache
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := m.prov.Statuses(ctx)
	if err != nil {
		// Try again in a while, and say so once rather than every time.
		m.statusAt = time.Now()
		if msg := err.Error(); msg != m.statusErr {
			m.statusErr = msg
			m.log.Warn("listing machine statuses", "err", err)
		}
		if m.statusCache != nil {
			return m.statusCache
		}
		return map[string]string{}
	}
	m.statusErr = ""
	m.statusCache, m.statusAt = st, time.Now()
	return st
}

// RecycleSpares retires every spare, so that the pool refills with fresh
// forks of the template. Call it after changing the template.
func (m *Manager) RecycleSpares() {
	m.mu.Lock()
	var spares []*Backend
	for _, name := range append([]string(nil), m.order...) {
		if b := m.backends[name]; b.Spare {
			spares = append(spares, b)
			m.forget(b)
		}
	}
	m.save()
	m.mu.Unlock()
	for _, b := range spares {
		go func(b *Backend) {
			<-b.provisioned
			m.retireWith(b, "delete") // an old spare is never wanted again
		}(b)
	}
	m.refill()
}

// PushToBackends runs f against every backend that holds sessions, so that a
// change to the template reaches machines forked before it. Backends that
// can't be reached are skipped.
func (m *Manager) PushToBackends(f func(ctx context.Context, dest string) error) {
	m.mu.Lock()
	var names []string
	for _, name := range m.order {
		if b := m.backends[name]; !b.Spare && b.Ready {
			names = append(names, name)
		}
	}
	m.mu.Unlock()
	for _, name := range names {
		go func(name string) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			err := m.prov.Wake(ctx, name)
			if err == nil {
				err = f(ctx, m.prov.SSHDestination(name))
			}
			if err != nil {
				m.log.Warn("updating backend", "backend", name, "err", err)
			}
		}(name)
	}
}

// sshRun runs a shell command in a backend's sandbox.
func (m *Manager) sshRun(ctx context.Context, name, command string) error {
	cmd := exec.CommandContext(ctx, m.cfg.SSH, "-T", "-o", "BatchMode=yes", "--", m.prov.SSHDestination(name), command)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ssh %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// SetSpares changes how many spares to keep ready.
func (m *Manager) SetSpares(n int) {
	m.mu.Lock()
	m.cfg.Spares = n
	m.mu.Unlock()
	m.refill()
}

// SpareCount is how many spares are kept ready.
func (m *Manager) SpareCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg.Spares
}

// SetReady notes that setup is done: the template exists and sandboxes can
// be made.
func (m *Manager) SetReady() { m.readyOnce.Do(func() { close(m.readyCh) }) }

// Ready reports whether setup is done.
func (m *Manager) Ready() bool {
	select {
	case <-m.readyCh:
		return true
	default:
		return false
	}
}
