package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jhleath/archil-rex/internal/api"
)

// ClientConn is one client's control connection to the dispatcher. It is
// backed by a connection to the lobby, the Rex server that answers for the
// dispatcher as a whole, and by one connection to each backend the client
// uses.
type ClientConn struct {
	d  *Dispatcher
	ws *websocket.Conn

	hello       msg
	lobbyID     []byte
	apiRevision int
	welcome     chan []byte

	wmu sync.Mutex
	seq uint64

	mu        sync.Mutex
	lobby     *Upstream
	upstreams map[string]*Upstream // by backend name
	bootstrap msg                  // the client's bootstrap payload, without attach_session_ids
	replay    map[string]msg       // client.* registrations, by method
	hooks     map[string]func(msg) bool
	calls     map[string]pendingCall // dispatcher call ID -> origin
	nextCall  uint64
	ctx       context.Context
	cancel    context.CancelFunc
}

// replayedMethods are requests in which the client tells the server about
// itself. Every server behind the dispatcher needs to hear them.
var replayedMethods = map[string]bool{
	"client.keymap":    true,
	"client.set_label": true,
}

type pendingCall struct {
	u  *Upstream
	id string // the call ID the server chose
}

var upgrader = websocket.Upgrader{
	CheckOrigin:       func(*http.Request) bool { return true },
	EnableCompression: true,
	ReadBufferSize:    64 << 10,
	WriteBufferSize:   64 << 10,
}

func (d *Dispatcher) serveControl(w http.ResponseWriter, r *http.Request) {
	up := upgrader
	up.Subprotocols = []string{controlSubprotocol}
	ws, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(64 << 20)
	ctx, cancel := context.WithCancel(context.Background())
	c := &ClientConn{
		d: d, ws: ws,
		welcome:   make(chan []byte, 1),
		upstreams: map[string]*Upstream{},
		replay:    map[string]msg{},
		hooks:     map[string]func(msg) bool{},
		calls:     map[string]pendingCall{},
		ctx:       ctx, cancel: cancel,
	}
	defer c.close()
	if err := c.handshake(); err != nil {
		d.log.Warn("client handshake failed", "err", err)
		return
	}
	d.addClient(c)
	defer d.removeClient(c)
	c.readLoop()
}

func (c *ClientConn) handshake() error {
	_ = c.ws.SetReadDeadline(time.Now().Add(30 * time.Second))
	_, raw, err := c.ws.ReadMessage()
	_ = c.ws.SetReadDeadline(time.Time{})
	if err != nil {
		return err
	}
	hello, err := parseMsg(raw)
	if err != nil || hello.str("type") != "hello" {
		return fmt.Errorf("expected hello, got %.200s", raw)
	}
	c.hello = hello

	c.lobby = newUpstream(c, nil)
	if err := c.lobby.connect(c.ctx); err != nil {
		return fmt.Errorf("connecting to lobby: %w", err)
	}
	select {
	case w := <-c.welcome:
		c.wmu.Lock()
		err := c.ws.WriteMessage(websocket.TextMessage, w)
		c.wmu.Unlock()
		return err
	case <-time.After(30 * time.Second):
		return fmt.Errorf("lobby sent no welcome")
	}
}

func (c *ClientConn) onLobbyWelcome(welcome msg, raw []byte) {
	var client struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(welcome["client"], &client)
	c.lobbyID = []byte(client.ID)
	var rev int
	if json.Unmarshal(welcome["api_revision"], &rev) == nil {
		c.apiRevision = rev
	}
	c.welcome <- raw
}

func (c *ClientConn) close() {
	c.cancel()
	c.mu.Lock()
	ups := make([]*Upstream, 0, len(c.upstreams)+1)
	for _, u := range c.upstreams {
		ups = append(ups, u)
	}
	if c.lobby != nil {
		ups = append(ups, c.lobby)
	}
	c.upstreams = map[string]*Upstream{}
	c.mu.Unlock()
	for _, u := range ups {
		u.Close()
	}
	c.ws.Close()
}

// send writes a message to the client. Events are numbered here, and each
// response carries the number of the last event sent before it, so the
// sequence stays consistent across every server behind the dispatcher.
func (c *ClientConn) send(m msg) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	switch m.str("type") {
	case "event":
		c.seq++
		m.setUint("seq", c.seq)
	case "response":
		m.setUint("seq", c.seq)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return
	}
	_ = c.ws.WriteMessage(websocket.TextMessage, raw)
}

func (c *ClientConn) snapshotState() (msg, map[string]msg) {
	c.mu.Lock()
	defer c.mu.Unlock()
	replay := make(map[string]msg, len(c.replay))
	for k, v := range c.replay {
		replay[k] = v
	}
	return c.bootstrap, replay
}

// upstreamFor returns the client's connection to a backend, opening it if
// needed. attach lists sessions to attach in the opening bootstrap.
func (c *ClientConn) upstreamFor(b *Backend, attach []string) *Upstream {
	c.mu.Lock()
	defer c.mu.Unlock()
	if u, ok := c.upstreams[b.Name]; ok {
		return u
	}
	u := newUpstream(c, b)
	u.initAttach = attach
	c.upstreams[b.Name] = u
	u.start(c.ctx)
	return u
}

func (c *ClientConn) onUpstreamClosed(u *Upstream, err error) {
	if u.backend == nil {
		c.d.log.Info("lobby connection closed; closing client", "err", err)
		c.ws.Close()
		return
	}
	c.mu.Lock()
	if c.upstreams[u.name] == u {
		delete(c.upstreams, u.name)
	}
	c.mu.Unlock()
}

func (c *ClientConn) hook(id string, f func(msg) bool) {
	c.mu.Lock()
	c.hooks[id] = f
	c.mu.Unlock()
}

func (c *ClientConn) readLoop() {
	for {
		_, raw, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		m, err := parseMsg(raw)
		if err != nil {
			continue
		}
		if m.str("type") != "request" {
			c.lobby.Send("", "", raw)
			continue
		}
		c.handleRequest(m, raw)
	}
}

func (c *ClientConn) handleRequest(m msg, raw []byte) {
	id, method := m.str("id"), m.str("method")
	p := m.payload()
	switch method {
	case "session.list":
		c.send(okResponse(id, map[string]any{"sessions": c.d.sessions()}))
		return
	case "session.attach_all":
		c.hook(id, c.fillSessions(func(payload msg) msg { return payload }))
		c.lobby.Send(id, method, raw)
		return
	case "session.bootstrap":
		c.handleBootstrap(id, m, p)
		return
	case "session.create":
		c.handleCreate(id, method, raw, p)
		return
	}

	if method == "client.reply" {
		// The answer to a server's request that the client perform an
		// action. It goes back to the server that asked, under the call ID
		// that server chose.
		c.mu.Lock()
		call, ok := c.calls[p.str("call_id")]
		delete(c.calls, p.str("call_id"))
		c.mu.Unlock()
		if ok {
			p.setStr("call_id", call.id)
			m.setPayload(p)
			raw, _ = json.Marshal(m)
			call.u.Send(id, method, raw)
			return
		}
		c.lobby.Send(id, method, raw)
		return
	}

	if replayedMethods[method] {
		// A registration about the client, such as its keymap. The lobby
		// answers it, and every backend hears it too.
		c.mu.Lock()
		c.replay[method] = p
		ups := make([]*Upstream, 0, len(c.upstreams))
		for _, u := range c.upstreams {
			ups = append(ups, u)
		}
		c.mu.Unlock()
		for _, u := range ups {
			u.sendInternal(method, p)
		}
		c.lobby.Send(id, method, raw)
		return
	}

	target, b := c.route(p, raw)
	if b == nil {
		// Nothing of ours. The lobby answers, with the usual "not found"
		// error if the request names something.
		c.d.log.Debug("to the lobby", "method", method, "payload", string(truncate(raw, 600)))
		c.lobby.Send(id, method, raw)
		return
	}
	switch method {
	case "session.set_label":
		label := p.str("label")
		c.hook(id, func(r msg) bool {
			if _, failed := r["error"]; !failed {
				c.d.mgr.SetLabel(target, label)
			}
			return true
		})
	case "session.destroy":
		c.hook(id, func(r msg) bool {
			if _, failed := r["error"]; !failed {
				c.d.mgr.RemoveSession(target)
			}
			return true
		})
	}
	b.touch(c.ctx, isInput(method, p))
	c.upstreamFor(b, nil).Send(id, method, raw)
}

// route finds the backend a request is about. It looks first at the usual
// fields, then at every ID anywhere in the request (target.resolve, for one,
// puts them in "queries" and "scope"), then at session labels.
func (c *ClientConn) route(p msg, raw []byte) (string, *Backend) {
	if id := routingID(p); id != "" {
		if b := c.d.mgr.Lookup(id); b != nil {
			return id, b
		}
	}
	for _, id := range objectIDPattern.FindAll(raw, -1) {
		if b := c.d.mgr.Lookup(string(id)); b != nil {
			return string(id), b
		}
	}
	var scope struct {
		Session string `json:"session"`
	}
	_ = json.Unmarshal(p["scope"], &scope)
	var queries []string
	_ = json.Unmarshal(p["queries"], &queries)
	for _, name := range append([]string{scope.Session, p.str("session_id")}, queries...) {
		if name == "" {
			continue
		}
		if sid, b := c.d.mgr.LookupLabel(name); b != nil {
			return sid, b
		}
	}
	return "", nil
}

// fillSessions returns a hook that replaces the lobby's session list, found
// by pick in the response payload, with every session behind the dispatcher.
func (c *ClientConn) fillSessions(pick func(payload msg) msg) func(msg) bool {
	return func(r msg) bool {
		if _, failed := r["error"]; failed {
			return true
		}
		payload := r.payload()
		target := pick(payload)
		if target == nil {
			return true
		}
		b, _ := json.Marshal(c.d.sessions())
		target["sessions"] = b
		return true
	}
}

func (c *ClientConn) handleBootstrap(id string, m msg, p msg) {
	var attach []string
	_ = json.Unmarshal(p["attach_session_ids"], &attach)

	// Remember the bootstrap, minus the sessions, so that each backend can be
	// bootstrapped the same way when the client first needs it.
	saved := msg{}
	for k, v := range p {
		saved[k] = v
	}
	saved["attach_session_ids"] = json.RawMessage("[]")
	c.mu.Lock()
	c.bootstrap = saved
	c.mu.Unlock()

	// Group the sessions to attach by backend.
	groups := map[*Backend][]string{}
	for _, sid := range attach {
		if b := c.d.mgr.Lookup(sid); b != nil {
			groups[b] = append(groups[b], sid)
		}
	}
	var replies []chan msg
	for b, ids := range groups {
		b.touch(c.ctx, false)
		u := c.upstreamFor(b, ids)
		replies = append(replies, u.initReply)
	}

	c.hook(id, func(r msg) bool {
		if _, failed := r["error"]; failed {
			return true
		}
		finish := func() {
			payload := r.payload()
			var all msg
			if json.Unmarshal(payload["attach_all"], &all) == nil && all != nil {
				b, _ := json.Marshal(c.d.sessions())
				all["sessions"] = b
				payload["attach_all"], _ = json.Marshal(all)
			}
			for _, ch := range replies {
				var br msg
				select {
				case br = <-ch:
				case <-time.After(c.d.cfg.ConnectTimeout + c.d.cfg.ProvisionTimeout):
				}
				if br == nil {
					continue
				}
				if _, failed := br["error"]; failed {
					continue
				}
				mergeInto(payload, br.payload(), map[string]bool{
					"client_id": true, "server_status": true, "attach_all": true, "selected_session": true,
				})
			}
			r.setPayload(payload)
		}
		if len(replies) == 0 {
			finish()
			return true
		}
		go func() {
			finish()
			c.send(r)
		}()
		return false
	})
	// The lobby attaches nothing: it has no sessions.
	m2 := msg{}
	for k, v := range m {
		m2[k] = v
	}
	p2 := msg{}
	for k, v := range p {
		p2[k] = v
	}
	p2["attach_session_ids"] = json.RawMessage("[]")
	m2.setPayload(p2)
	raw, _ := json.Marshal(m2)
	c.lobby.Send(id, "session.bootstrap", raw)
}

func (c *ClientConn) handleCreate(id, method string, raw []byte, p msg) {
	if !c.d.mgr.Ready() {
		c.send(errorResponse(id, "unavailable", errNotReady.Error(), http.StatusServiceUnavailable))
		return
	}
	b := c.d.mgr.Claim()
	if cmd := c.d.cfg.SessionCommand; cmd != "" {
		cmd = bootLine(shortName(b.Name, c.d.cfg.NamePrefix), "a fresh sandbox, copied from your template") + cmd
		if changed, ok := withStartCommand(p, cmd); ok {
			m, _ := parseMsg(raw)
			m.setPayload(changed)
			raw, _ = json.Marshal(m)
		}
	}
	label := p.str("label")
	c.hook(id, func(r msg) bool {
		if _, failed := r["error"]; failed {
			c.d.mgr.Release(b)
			return true
		}
		var created struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(r["payload"], &created)
		if created.SessionID != "" {
			c.d.mgr.AddSession(b, created.SessionID, label)
			c.d.log.Info("session created", "session", created.SessionID, "backend", b.Name)
		}
		return true
	})
	c.upstreamFor(b, nil).Send(id, method, raw)
}

func (c *ClientConn) onUpstreamResponse(u *Upstream, method, id string, m msg) {
	c.mu.Lock()
	h := c.hooks[id]
	delete(c.hooks, id)
	c.mu.Unlock()
	if method == "data.connect" {
		c.d.tickets.remember(m, u)
	}
	if h != nil && !h(m) {
		return
	}
	c.send(m)
}

// onUpstreamEvent keeps the session list in step with what servers report,
// then passes the event on.
func (c *ClientConn) onUpstreamEvent(u *Upstream, m msg) {
	ev := m.payload()
	if ev.str("type") == "client_perform_requested" {
		// A server asks the client to perform an action, such as opening a
		// URL. Call IDs are only unique per server, so give the call one of
		// ours and remember where to send the reply.
		inner := msg{}
		_ = json.Unmarshal(ev["payload"], &inner)
		if orig := inner.str("call_id"); orig != "" {
			c.mu.Lock()
			c.nextCall++
			ours := fmt.Sprintf("rex-dispatch-%d", c.nextCall)
			c.calls[ours] = pendingCall{u: u, id: orig}
			c.mu.Unlock()
			inner.setStr("call_id", ours)
			ev["payload"], _ = json.Marshal(inner)
			m.setPayload(ev)
		}
	}
	if u.backend != nil {
		switch ev.str("type") {
		case "session_created":
			var p struct {
				Session api.Session `json:"session"`
			}
			_ = json.Unmarshal(ev["payload"], &p)
			if p.Session.SessionID != "" {
				c.d.mgr.AddSession(u.backend, p.Session.SessionID, p.Session.Label)
			}
		case "session_destroyed":
			var p struct {
				SessionID string `json:"session_id"`
			}
			_ = json.Unmarshal(ev["payload"], &p)
			if p.SessionID != "" {
				c.d.mgr.RemoveSession(p.SessionID)
			}
		}
	}
	c.send(m)
}

// withStartCommand makes the first terminal of a new session run command,
// through a login shell, and close when it exits. A terminal that already
// has a command keeps it.
func withStartCommand(p msg, command string) (msg, bool) {
	var windows []map[string]any
	if json.Unmarshal(p["initial_windows"], &windows) != nil || len(windows) == 0 {
		return nil, false
	}
	var first func(node map[string]any) map[string]any
	first = func(node map[string]any) map[string]any {
		if blk, ok := node["block"].(map[string]any); ok {
			return blk
		}
		if split, ok := node["split"].(map[string]any); ok {
			if before, ok := split["before"].(map[string]any); ok {
				return first(before)
			}
		}
		return nil
	}
	layout, _ := windows[0]["layout"].(map[string]any)
	if layout == nil {
		return nil, false
	}
	blk := first(layout)
	if blk == nil || blk["flavor"] != "com.superlogical.terminal.shell" {
		return nil, false
	}
	opts, _ := blk["options"].(map[string]any)
	if opts == nil {
		opts = map[string]any{}
	}
	if _, has := opts["command"]; has {
		return nil, false
	}
	opts["command"] = []string{"bash", "-lc", command}
	// When it exits, close the tab. A session left without tabs is closed
	// by the watcher, which retires its sandbox.
	opts["exit"] = map[string]any{"on_completion": true}
	blk["options"] = opts
	out := msg{}
	for k, v := range p {
		out[k] = v
	}
	out["initial_windows"], _ = json.Marshal(windows)
	return out, true
}

func truncate(b []byte, n int) []byte {
	if len(b) > n {
		return b[:n]
	}
	return b
}
