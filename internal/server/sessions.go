package server

import (
	"context"
	"encoding/json"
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
	if _, err := b.Acquire(ctx); err != nil {
		return err
	}
	b.ReleaseRef()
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
