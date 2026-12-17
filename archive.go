package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Archiving pauses a session's sandbox and hides the session from clients,
// without losing it: it stays in the sandboxes table, with a summary of what
// happened in it, and can be restored from there.

// Summary describes what Claude did in a sandbox, from its transcript.
type Summary struct {
	Title        string    `json:"title,omitempty"`
	FirstPrompt  string    `json:"first_prompt,omitempty"`
	LastPrompt   string    `json:"last_prompt,omitempty"`
	LastReply    string    `json:"last_reply,omitempty"`
	CostUSD      float64   `json:"cost_usd,omitempty"`
	LinesAdded   int       `json:"lines_added,omitempty"`
	LinesRemoved int       `json:"lines_removed,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// summaryScript runs in the sandbox and reads Claude Code's most recent
// transcript. Claude names the conversation itself (ai-title); its last reply
// usually says what it did.
const summaryScript = `
import glob, json, os
fs = sorted(glob.glob("/root/.claude/projects/*/*.jsonl"), key=os.path.getmtime)
out = {}
def text(content):
    if isinstance(content, str):
        return content.strip()
    if isinstance(content, list):
        return "\n".join(x.get("text", "") for x in content if isinstance(x, dict) and x.get("type") == "text").strip()
    return ""
if fs:
    f = fs[-1]
    cost = {}
    for line in open(f, errors="replace"):
        try:
            d = json.loads(line)
        except Exception:
            continue
        t = d.get("type")
        if d.get("isSidechain") or d.get("isMeta"):
            continue
        if t == "ai-title":
            out["title"] = d.get("aiTitle") or out.get("title")
        elif t == "last-prompt":
            out["last_prompt"] = (d.get("lastPrompt") or "")[:2000]
        elif t == "cost-state":
            cost = d
        elif t == "user":
            s = text(d.get("message", {}).get("content"))
            if s and not s.startswith("<") and "first_prompt" not in out:
                out["first_prompt"] = s[:2000]
        elif t == "assistant":
            s = text(d.get("message", {}).get("content"))
            if s:
                out["last_reply"] = s[-3000:]
    out["cost_usd"] = cost.get("totalCostUSD") or 0
    out["lines_added"] = cost.get("totalLinesAdded") or 0
    out["lines_removed"] = cost.get("totalLinesRemoved") or 0
print(json.dumps(out))
`

// summarize reads a summary from a backend's sandbox, which must be awake.
func (m *Manager) summarize(ctx context.Context, b *Backend) (*Summary, error) {
	cmd := exec.CommandContext(ctx, m.cfg.SSH, "-T", "-o", "BatchMode=yes", "--", m.prov.SSHDestination(b.Name), "python3 -")
	cmd.Stdin = strings.NewReader(summaryScript)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("summarizing %s: %w: %s", b.Name, err, strings.TrimSpace(stderr.String()))
	}
	var s Summary
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, fmt.Errorf("summarizing %s: %w", b.Name, err)
	}
	s.UpdatedAt = time.Now().UTC()
	return &s, nil
}

// refreshSummary reads and saves a backend's summary.
func (m *Manager) refreshSummary(ctx context.Context, b *Backend) error {
	s, err := m.summarize(ctx, b)
	if err != nil {
		return err
	}
	m.mu.Lock()
	b.Summary = s
	m.save()
	m.mu.Unlock()
	return nil
}

// summarizeLater refreshes a backend's summary once Claude has been quiet
// for a little while.
func (m *Manager) summarizeLater(b *Backend) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sumTimer != nil {
		b.sumTimer.Stop()
	}
	b.sumTimer = time.AfterFunc(10*time.Second, func() {
		m.mu.Lock()
		gone := m.backends[b.Name] != b || b.Archived
		m.mu.Unlock()
		if gone {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := m.refreshSummary(ctx, b); err != nil {
			m.log.Warn("summary", "backend", b.Name, "err", err)
		}
	})
}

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
	sessions := make([]sessionSummary, 0, len(b.Sessions))
	for id, label := range b.Sessions {
		sessions = append(sessions, sessionSummary{SessionID: id, Label: label})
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

// serveBackendAction handles POST /api/backends/{name}/{action} on the
// private status socket, for the sandboxes table.
func (d *Dispatcher) serveBackendAction(w http.ResponseWriter, r *http.Request) {
	name, action := r.PathValue("name"), r.PathValue("action")
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	var err error
	switch action {
	case "archive":
		err = d.Archive(ctx, name)
	case "restore":
		err = d.Restore(ctx, name)
	case "delete":
		err = d.Delete(ctx, name)
	case "summarize":
		var b *Backend
		if b, err = d.mgr.get(name); err == nil {
			if b.Archived {
				err = errors.New("restore it first")
			} else if err = d.mgr.prov.Wake(ctx, name); err == nil {
				err = d.mgr.refreshSummary(ctx, b)
			}
		}
	default:
		err = fmt.Errorf("unknown action %q", action)
	}
	if err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{})
}

// templateClosed is called when someone leaves the template: pause it, which
// also gives forks a settled copy, and replace the spares.
func (d *Dispatcher) templateClosed(s *Setup) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s.adoptToken(ctx)
	if err := d.mgr.prov.Pause(ctx, d.mgr.prov.TemplateName()); err != nil {
		d.log.Warn("pausing the template", "err", err)
	}
	d.log.Info("template changed; refreshing spares")
	d.mgr.RecycleSpares()
}

// serveSettings changes settings from the settings tab, and keeps them for
// next time.
func (d *Dispatcher) serveSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Spares *int `json:"spares"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	if req.Spares != nil {
		n := max(0, min(*req.Spares, 10))
		d.mgr.SetSpares(n)
		saveSettings(d.cfg.StateDir, savedSettings{Spares: &n})
	}
	writeJSON(w, map[string]any{})
}

type savedSettings struct {
	Spares *int `json:"spares,omitempty"`
}

func settingsPath(stateDir string) string { return filepath.Join(stateDir, "settings.json") }

func loadSettings(stateDir string) savedSettings {
	var s savedSettings
	if raw, err := os.ReadFile(settingsPath(stateDir)); err == nil {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

func saveSettings(stateDir string, s savedSettings) {
	raw, _ := json.MarshalIndent(s, "", "  ")
	_ = os.WriteFile(settingsPath(stateDir), raw, 0o600)
}
