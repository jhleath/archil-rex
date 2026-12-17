package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
	"github.com/jhleath/archil-rex/internal/archil"
)

// get returns a backend that holds sessions, by name.
func (m *Manager) get(name string) (*Backend, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.backends[name]
	switch {
	case b == nil:
		return nil, fmt.Errorf("no sandbox named %s", name)
	case b.template:
		return nil, errors.New("that's the template")
	case b.Spare:
		return nil, errors.New("that's a spare")
	case !b.Ready:
		return nil, errors.New("that sandbox is still being made")
	}
	return b, nil
}

// Manager owns the set of backends, persists it, and keeps a pool of spares.
type Manager struct {
	cfg  *Config
	prov *archil.Client
	log  *slog.Logger

	mu       sync.Mutex
	backends map[string]*Backend
	order    []string // backend names in creation order
	index    sync.Map // session/window/block ID -> backend name
	kick     chan struct{}

	// onClosed archives a backend whose last session closed, when OnClose
	// is "archive".
	onClosed func(*Backend)

	// templateOpen is set while someone is in the template, which must not
	// be paused under them.
	templateOpen atomic.Bool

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

func NewManager(cfg *Config, prov *archil.Client, log *slog.Logger) (*Manager, error) {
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

// Learn records that windows and blocks seen in a backend's messages belong
// to it. A backend also hears about the rest of the client (which session it
// is looking at, for one), so its messages can name the lobby's objects or
// another backend's: a message that names only sessions that aren't this
// backend's teaches nothing, and sessions are never learned here, only
// recorded when they are created.
func (m *Manager) Learn(b *Backend, raw []byte) {
	ids := objectIDPattern.FindAll(raw, -1)
	mine, foreign := false, false
	for _, id := range ids {
		if !bytes.HasPrefix(id, sessionPrefix) {
			continue
		}
		if v, ok := m.index.Load(string(id)); ok && v.(string) == b.Name {
			mine = true
		} else {
			foreign = true
		}
	}
	if foreign && !mine {
		return
	}
	for _, id := range ids {
		if !bytes.HasPrefix(id, sessionPrefix) {
			m.index.LoadOrStore(string(id), b.Name)
		}
	}
}

var sessionPrefix = []byte("session:")

// Sessions lists every session across all backends, oldest backend first.
func (m *Manager) Sessions() []api.Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []api.Session{}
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
			out = append(out, api.Session{SessionID: id, Label: b.Sessions[id]})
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
	label := b.Sessions[id]
	delete(b.Sessions, id)
	empty := len(b.Sessions) == 0 && !b.Spare && !b.template
	if empty && label != "" {
		b.LastLabel = label
	}
	archive := empty && m.cfg.OnClose == "archive" && m.onClosed != nil
	retire := empty && !archive
	if retire {
		m.forget(b)
		m.retiring[b.Name] = true
	}
	m.save()
	m.mu.Unlock()
	switch {
	case archive:
		go m.onClosed(b)
	case retire:
		go m.retire(b)
	}
}

// Template returns the backend for the template machine.
func (m *Manager) Template() *Backend {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.template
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

// friendlyName names a new sandbox, like rexd-brave-otter-k2.
func friendlyName(prefix string) string {
	pick := func(words []string) string {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(words))))
		return words[n.Int64()]
	}
	const alphabet = "abcdefghijkmnpqrstuvwxyz23456789"
	tag := make([]byte, 2)
	for i := range tag {
		tag[i] = pick(strings.Split(alphabet, ""))[0]
	}
	return prefix + pick(adjectives) + "-" + pick(animals) + "-" + string(tag)
}

var adjectives = strings.Fields(`amber brave bright brisk calm clever cosmic crisp curious daring
	dapper eager fancy fearless gentle golden happy hearty jolly keen lively lucky
	mellow merry mighty nimble noble plucky polished proud quick quiet rapid
	rosy rustic shiny silver sleek smooth snappy spry steady stellar sunny swift
	tidy trusty vivid warm wild witty zesty`)

var animals = strings.Fields(`otter falcon panda lynx heron badger koala marmot puffin gecko
	ibex lemur narwhal ocelot quokka raven seal tapir walrus wombat yak zebra
	beaver bison crane dingo egret ferret gibbon hare jaguar kiwi llama moose
	newt orca pelican robin salmon tortoise urchin vole weasel wren`)

// newBackend starts provisioning a backend. It returns at once; wait on
// b.provisioned for the result.
func (m *Manager) newBackend(spare bool) *Backend {
	b := m.register(spare)
	go m.provision(b, "", nil)
	return b
}

// register adds a backend that is about to be provisioned.
func (m *Manager) register(spare bool) *Backend {
	b := &Backend{
		Name:        friendlyName(m.cfg.NamePrefix),
		Spare:       spare,
		CreatedAt:   time.Now().UTC(),
		provisioned: make(chan struct{}),
	}
	m.mu.Lock()
	m.adopt(b)
	m.save()
	m.mu.Unlock()
	return b
}

// provision makes b's sandbox, as a copy of the template or, when from is
// set, of that backend's sandbox, and readies it. Then it runs then, if set,
// with the socket of the sandbox's Rex server.
func (m *Manager) provision(b *Backend, from string, then func(ctx context.Context, sock string) error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.ProvisionTimeout)
	defer cancel()
	m.log.Info("provisioning backend", "backend", b.Name, "spare", b.Spare, "from", from)
	var err error
	if from == "" {
		// Forking a running template would pause it anyway, more slowly.
		if !m.templateOpen.Load() {
			if err := m.prov.Pause(ctx, m.prov.Template); err != nil {
				m.log.Warn("pausing the template", "err", err)
			}
		}
		err = m.prov.Fork(ctx, b.Name)
	} else {
		err = m.prov.ForkFrom(ctx, from, b.Name)
	}
	forked := time.Now()
	var sock string
	if err == nil {
		// Bring up the forward now, so a spare is ready to use at once.
		sock, err = b.connect(ctx)
	}
	if err == nil {
		// A copy carries the sessions that were open in the original. Start
		// clean; a copy of a session gets a new session of its own.
		err = clearSessions(ctx, sock)
	}
	if err == nil {
		// A template that has lost its DNS settings passes that on: fix
		// the copy. And it shouldn't carry Claude's conversations from the
		// template.
		cmd := dnsRepair
		if from == "" {
			cmd += "\nrm -f /root/.claude/projects/*/*.jsonl"
		}
		err = m.sshRun(ctx, b.Name, cmd)
	}
	if err == nil && then != nil {
		err = then(ctx, sock)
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
}

// Claim takes a backend for a new session: a spare when one exists,
// otherwise a new one. It returns at once.
func (m *Manager) Claim() *Backend {
	// Archil pauses a sandbox that sits idle, spares included. Resuming a
	// paused spare takes a few seconds, where forking afresh takes twenty,
	// so a paused spare is still claimed, and woken at once. A running one
	// is better still.
	machines := m.machineStatuses()
	m.mu.Lock()
	var pick *Backend
	var stale []*Backend
	rank := func(b *Backend) int {
		switch st := machines[b.Name]; {
		case !b.Ready:
			return 1 // still being forked
		case st == "" || st == "running":
			return 3
		case st == "paused":
			return 2
		default:
			return 0 // pausing, stopped, or gone
		}
	}
	for _, name := range append([]string(nil), m.order...) {
		b := m.backends[name]
		if !b.Spare {
			continue
		}
		if rank(b) == 0 {
			stale = append(stale, b)
			m.forget(b)
			continue
		}
		if pick == nil || rank(b) > rank(pick) {
			pick = b
		}
	}
	if pick != nil {
		pick.Spare = false
	}
	if pick != nil || len(stale) > 0 {
		m.save()
	}
	m.mu.Unlock()
	for _, b := range stale {
		m.log.Info("spare isn't usable; deleting it", "backend", b.Name, "machine", machines[b.Name])
		go m.retireWith(b, "delete")
	}
	defer m.refill()
	if pick == nil {
		return m.newBackend(false)
	}
	if pick.Ready && machines[pick.Name] == "paused" {
		m.log.Info("claimed spare backend; Archil had paused it, so waking it", "backend", pick.Name)
		pick.mu.Lock()
		pick.setAsleepLocked()
		pick.mu.Unlock()
		pick.wake("claimed for a new session")
		return pick
	}
	m.log.Info("claimed spare backend", "backend", pick.Name)
	return pick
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
	// It never held a session, so there's nothing to keep: delete it,
	// whatever happens to closed sessions.
	go func() {
		<-b.provisioned
		m.retireWith(b, "delete")
	}()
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
		if m.templateOpen.Load() {
			// A spare forked now could miss changes still being made.
			want = 0
		}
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

// Snapshot describes every backend, for the dashboard.
func (m *Manager) Snapshot() []api.Backend {
	m.mu.Lock()
	bs := make([]*Backend, 0, len(m.order))
	out := make([]api.Backend, 0, len(m.order))
	for _, name := range m.order {
		b := m.backends[name]
		bs = append(bs, b)
		info := api.Backend{Name: b.Name, Spare: b.Spare, Ready: b.Ready, CreatedAt: b.CreatedAt, Sessions: []api.Session{},
			Archived: b.Archived, ArchivedAt: b.ArchivedAt, Summary: b.Summary, LastLabel: b.LastLabel}
		for id, label := range b.Sessions {
			info.Sessions = append(info.Sessions, api.Session{SessionID: id, Label: label})
		}
		out = append(out, info)
	}
	m.mu.Unlock()
	bs = append([]*Backend{m.template}, bs...)
	m.mu.Lock()
	tinfo := api.Backend{Name: m.template.Name, Ready: true, Template: true, Sessions: []api.Session{}}
	for id, label := range m.template.Sessions {
		tinfo.Sessions = append(tinfo.Sessions, api.Session{SessionID: id, Label: label})
	}
	m.mu.Unlock()
	out = append([]api.Backend{tinfo}, out...)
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
