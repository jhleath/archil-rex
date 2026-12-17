package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
)

func sessionEvent(kind string, payload any) msg {
	inner, _ := json.Marshal(map[string]any{"type": kind, "payload": payload})
	return msg{"type": json.RawMessage(`"event"`), "payload": inner}
}

// Archive summarizes a backend, hides its sessions from clients, and pauses
// its sandbox.
func (d *Dispatcher) Archive(ctx context.Context, name string) error {
	b, err := d.mgr.get(name)
	if err != nil {
		return err
	}
	if b.Archived {
		return nil
	}
	if err := d.mgr.prov.Wake(ctx, name); err != nil {
		d.log.Warn("waking to summarize before archiving", "backend", name, "err", err)
	} else if err := d.mgr.refreshSummary(ctx, b); err != nil {
		d.log.Warn("summary before archiving", "backend", name, "err", err)
	}
	now := time.Now().UTC()
	d.mgr.mu.Lock()
	b.Archived, b.ArchivedAt = true, &now
	sessions := make([]string, 0, len(b.Sessions))
	for id := range b.Sessions {
		sessions = append(sessions, id)
	}
	d.mgr.save()
	d.mgr.mu.Unlock()
	for _, id := range sessions {
		d.broadcast(sessionEvent("session_destroyed", map[string]any{"session_id": id}))
	}
	d.dropUpstreams(name)
	b.stopForward()
	b.mu.Lock()
	b.refs, b.program = 0, ""
	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}
	b.mu.Unlock()
	// Pausing takes a while; the session is already out of sight.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := d.mgr.prov.Pause(ctx, name); err != nil {
			d.log.Warn("pausing archived backend", "backend", name, "err", err)
			return
		}
		d.log.Info("archived", "backend", name)
	}()
	return nil
}

// Restore wakes an archived backend and shows its sessions to clients again.
func (d *Dispatcher) Restore(ctx context.Context, name string) error {
	b, err := d.mgr.get(name)
	if err != nil {
		return err
	}
	if !b.Archived {
		return nil
	}
	sock, err := b.Acquire(ctx)
	if err != nil {
		return err
	}
	defer b.ReleaseRef()
	d.mgr.mu.Lock()
	closed := len(b.Sessions) == 0
	label := b.LastLabel
	d.mgr.mu.Unlock()
	if closed {
		// Its session was closed, as when Claude exits: start a new one that
		// picks the conversation up again.
		if label == "" {
			label = shortName(b.Name, d.cfg.NamePrefix)
		}
		if _, err := d.openSession(ctx, b, sock, label, d.resumeCommand(b.Name, "picking up where you left off")); err != nil {
			return fmt.Errorf("reopening: %w", err)
		}
	}
	d.mgr.mu.Lock()
	b.Archived, b.ArchivedAt = false, nil
	sessions := make([]api.Session, 0, len(b.Sessions))
	for id, label := range b.Sessions {
		sessions = append(sessions, api.Session{SessionID: id, Label: label})
	}
	d.mgr.save()
	d.mgr.mu.Unlock()
	for _, s := range sessions {
		d.broadcast(sessionEvent("session_created", map[string]any{"session": s}))
	}
	d.log.Info("restored", "backend", name)
	return nil
}

// Delete removes a backend and its sandbox for good.
func (d *Dispatcher) Delete(ctx context.Context, name string) error {
	b, err := d.mgr.get(name)
	if err != nil {
		return err
	}
	d.mgr.mu.Lock()
	sessions := make([]string, 0, len(b.Sessions))
	for id := range b.Sessions {
		sessions = append(sessions, id)
	}
	archived := b.Archived
	d.mgr.forget(b)
	d.mgr.retiring[b.Name] = true
	d.mgr.save()
	d.mgr.mu.Unlock()
	if !archived {
		for _, id := range sessions {
			d.broadcast(sessionEvent("session_destroyed", map[string]any{"session_id": id}))
		}
	}
	d.dropUpstreams(name)
	go d.mgr.retireWith(b, "delete")
	return nil
}

func (d *Dispatcher) addClient(c *ClientConn) {
	d.clientsMu.Lock()
	d.clients[c] = true
	d.clientsMu.Unlock()
}

func (d *Dispatcher) removeClient(c *ClientConn) {
	d.clientsMu.Lock()
	delete(d.clients, c)
	d.clientsMu.Unlock()
}

// broadcast sends an event to every connected client.
func (d *Dispatcher) broadcast(ev msg) {
	d.clientsMu.Lock()
	cs := make([]*ClientConn, 0, len(d.clients))
	for c := range d.clients {
		cs = append(cs, c)
	}
	d.clientsMu.Unlock()
	for _, c := range cs {
		cp := msg{}
		for k, v := range ev {
			cp[k] = v
		}
		c.send(cp)
	}
}

// dropUpstreams closes every client's connection to a backend.
func (d *Dispatcher) dropUpstreams(name string) {
	d.clientsMu.Lock()
	cs := make([]*ClientConn, 0, len(d.clients))
	for c := range d.clients {
		cs = append(cs, c)
	}
	d.clientsMu.Unlock()
	for _, c := range cs {
		c.mu.Lock()
		u := c.upstreams[name]
		delete(c.upstreams, name)
		c.mu.Unlock()
		if u != nil {
			u.Close()
		}
	}
}

// Fork copies a session's sandbox, conversation and all, and opens the copy
// as a new session, so two Claudes can go on from the same point. It returns
// once the copy has started; the session appears when it's ready.
func (d *Dispatcher) Fork(name string) (string, error) {
	src, err := d.mgr.get(name)
	if err != nil {
		return "", err
	}
	d.mgr.mu.Lock()
	label := src.LastLabel
	for _, l := range src.Sessions {
		label = l
	}
	var summary *api.Summary
	if src.Summary != nil {
		cp := *src.Summary
		summary = &cp
	}
	d.mgr.mu.Unlock()
	if src.template || src.Spare || (label == "" && summary == nil) {
		return "", errors.New("only sessions can be forked")
	}
	if label == "" {
		label = shortName(name, d.cfg.NamePrefix)
	}
	b := d.mgr.register(false)
	d.mgr.mu.Lock()
	b.Summary = summary
	d.mgr.mu.Unlock()
	d.log.Info("forking", "from", name, "to", b.Name)
	from := "forked from " + label
	go d.mgr.provision(b, name, func(ctx context.Context, sock string) error {
		id, err := d.openSession(ctx, b, sock, label+"-fork", d.resumeCommand(b.Name, from))
		if err == nil {
			d.show(ctx, id)
		}
		return err
	})
	return b.Name, nil
}

// openSession starts a session in b's sandbox that runs command, and shows it
// to clients.
func (d *Dispatcher) openSession(ctx context.Context, b *Backend, sock, label, command string) (string, error) {
	created, err := callRex(ctx, sock, "session.create", map[string]any{
		"label": label,
		"initial_windows": []any{map[string]any{
			"layout": map[string]any{"block": map[string]any{
				"flavor": "com.superlogical.terminal.shell",
				"options": map[string]any{
					"command": []string{"bash", "-lc", command},
					"exit":    map[string]any{"on_completion": true},
				},
			}},
		}},
	})
	if err != nil {
		return "", err
	}
	id := created.str("session_id")
	if id == "" {
		return "", errors.New("Rex didn't say which session it made")
	}
	d.mgr.AddSession(b, id, label)
	d.broadcast(sessionEvent("session_created", map[string]any{"session": api.Session{SessionID: id, Label: label}}))
	return id, nil
}

// Start opens a new session in a fresh sandbox, with Claude starting on
// prompt, and shows it in the Rex apps connected here.
func (d *Dispatcher) Start(ctx context.Context, prompt string) (string, error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return "", errors.New("say what the session is for")
	}
	if !d.mgr.Ready() {
		return "", errNotReady
	}
	b := d.mgr.Claim()
	sock, err := b.Acquire(ctx)
	if err != nil {
		d.mgr.Release(b)
		return "", err
	}
	defer b.ReleaseRef()
	cmd := d.cfg.SessionCommand
	if cmd == "claude" {
		cmd = "claude " + shellQuote(prompt)
	}
	cmd = bootLine(shortName(b.Name, d.cfg.NamePrefix), "a fresh sandbox, copied from your template") + cmd
	id, err := d.openSession(ctx, b, sock, promptLabel(prompt), cmd)
	if err != nil {
		d.mgr.Release(b)
		return "", err
	}
	d.show(ctx, id)
	return b.Name, nil
}

// promptLabel names a session after the first few words of what it's for.
func promptLabel(prompt string) string {
	var words []string
	for _, w := range strings.Fields(strings.ToLower(prompt)) {
		w = strings.Trim(w, ".,!?;:'\"()[]{}")
		if w == "" {
			continue
		}
		words = append(words, w)
		if len(words) == 4 {
			break
		}
	}
	l := strings.Join(words, "-")
	if r := []rune(l); len(r) > 32 {
		l = string(r[:32])
	}
	return l
}

// Show asks the Rex apps connected here to switch to one of a backend's
// sessions.
func (d *Dispatcher) Show(ctx context.Context, name string) error {
	b, err := d.mgr.get(name)
	if err != nil {
		return err
	}
	d.mgr.mu.Lock()
	var id string
	for s := range b.Sessions {
		id = s
	}
	d.mgr.mu.Unlock()
	if id == "" {
		return errors.New("it has no session open")
	}
	if d.show(ctx, id) == 0 {
		return errors.New("no Rex app is connected")
	}
	return nil
}

// show asks every Rex app connected here to switch to a session, and says
// how many did.
func (d *Dispatcher) show(ctx context.Context, sessionID string) int {
	list, err := callRex(ctx, d.lobbySock, "client.list", map[string]any{})
	if err != nil {
		d.log.Warn("listing Rex apps", "err", err)
		return 0
	}
	var clients struct {
		Clients []struct {
			ClientID string `json:"client_id"`
			Info     struct {
				Kind string `json:"kind"`
			} `json:"info"`
		} `json:"clients"`
	}
	raw, _ := json.Marshal(list)
	_ = json.Unmarshal(raw, &clients)
	shown := 0
	for _, c := range clients.Clients {
		if c.Info.Kind != "app" {
			continue
		}
		_, err := callRex(ctx, d.lobbySock, "client.perform", map[string]any{
			"client_id":  c.ClientID,
			"action":     "session.select",
			"session_id": sessionID,
			"args":       map[string]any{"session_id": sessionID},
			"timeout_ms": 5000,
		})
		if err != nil {
			d.log.Warn("showing a session", "client", c.ClientID, "err", err)
			continue
		}
		shown++
	}
	return shown
}

// resumeCommand runs the session command, continuing Claude's last
// conversation if there is one, after a line saying what this is.
func (d *Dispatcher) resumeCommand(name, what string) string {
	cmd := d.cfg.SessionCommand
	if cmd == "claude" {
		cmd = "if ls /root/.claude/projects/*/*.jsonl >/dev/null 2>&1; then claude --continue; else claude; fi"
	}
	return bootLine(shortName(name, d.cfg.NamePrefix), what) + cmd
}

// bootLine is a shell command printing the first line of a session: which
// sandbox it is, and what it's for.
func bootLine(name, what string) string {
	return fmt.Sprintf(`printf '\n  \033[36m✦\033[0m \033[1m%%s\033[0m  \033[2m· %%s\033[0m\n\n' %s %s; `,
		shellQuote(name), shellQuote(what))
}

// shortName is a sandbox's name without the prefix all of them share.
func shortName(name, prefix string) string {
	return strings.TrimPrefix(name, prefix)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// untouched reports whether a closed session's sandbox holds no conversation
// with Claude, so archiving it would only clutter the list. When in doubt,
// it isn't.
func (d *Dispatcher) untouched(ctx context.Context, b *Backend) bool {
	if err := d.mgr.prov.Wake(ctx, b.Name); err != nil {
		return false
	}
	s, err := d.mgr.summarize(ctx, b)
	if err != nil {
		return false
	}
	return s.FirstPrompt == "" && s.LastPrompt == "" && s.LastReply == ""
}
