package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// dialRex opens a WebSocket to the Rex server listening on a Unix socket.
func dialRex(ctx context.Context, sock, path, subprotocol string) (*websocket.Conn, error) {
	d := websocket.Dialer{
		NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var nd net.Dialer
			return nd.DialContext(ctx, "unix", sock)
		},
		HandshakeTimeout:  15 * time.Second,
		Subprotocols:      []string{subprotocol},
		EnableCompression: true,
	}
	ws, resp, err := d.DialContext(ctx, "ws://rex"+path, http.Header{})
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(64 << 20)
	return ws, nil
}

// probeRex checks that a Rex server answers a hello on the socket.
func probeRex(ctx context.Context, sock string) error {
	ws, err := dialRex(ctx, sock, controlPath, controlSubprotocol)
	if err != nil {
		return err
	}
	defer ws.Close()
	hello := `{"type":"hello","client":{"kind":"cli","platform":"linux","name":"rex-dispatch","version":"0"},"api_revision":1}`
	if err := ws.WriteMessage(websocket.TextMessage, []byte(hello)); err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = ws.SetReadDeadline(dl)
	}
	_, raw, err := ws.ReadMessage()
	if err != nil {
		return err
	}
	m, err := parseMsg(raw)
	if err != nil {
		return err
	}
	if t := m.str("type"); t != "welcome" {
		return fmt.Errorf("expected welcome, got %q", t)
	}
	_ = ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	return nil
}

// Upstream is one client's control connection to one Rex server: the lobby
// or a backend. Requests are queued until the connection is up, and then
// sent in order.
type Upstream struct {
	c       *ClientConn
	backend *Backend // nil for the lobby
	name    string   // backend name, or "lobby"

	// IDs this connection was given by its server. Backends know the client
	// by an ID of their own, which is swapped for the lobby's ID going to the
	// client and back again going to the server.
	remoteID []byte

	ws  *websocket.Conn
	wmu sync.Mutex

	mu       sync.Mutex
	ready    bool
	failed   error
	closed   bool
	queue    []queued
	pending  map[string]string   // request id -> method
	internal map[string]chan msg // internal request id -> reply

	// initAttach is the sessions to attach in the bootstrap sent when the
	// connection opens; the reply goes to initReply.
	initAttach []string
	initReply  chan msg
}

type queued struct {
	id, method string
	raw        []byte
}

var internalSeq atomic.Uint64

func newUpstream(c *ClientConn, b *Backend) *Upstream {
	name := "lobby"
	if b != nil {
		name = b.Name
	}
	return &Upstream{
		c: c, backend: b, name: name,
		pending:   map[string]string{},
		internal:  map[string]chan msg{},
		initReply: make(chan msg, 1),
	}
}

// Send forwards a client request to this server.
func (u *Upstream) Send(id, method string, raw []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.failed != nil {
		u.c.send(errorResponse(id, "backend_unavailable", u.failed.Error(), 503))
		return
	}
	u.pending[id] = method
	if !u.ready {
		u.queue = append(u.queue, queued{id, method, raw})
		return
	}
	if err := u.writeLocked(raw); err != nil {
		delete(u.pending, id)
		u.c.send(errorResponse(id, "backend_unavailable", err.Error(), 503))
	}
}

// Call sends a request of the dispatcher's own and waits for the reply.
func (u *Upstream) Call(ctx context.Context, method string, payload any) (msg, error) {
	ch := u.sendInternal(method, payload)
	select {
	case m := <-ch:
		if m == nil {
			return nil, fmt.Errorf("%s: connection closed", u.name)
		}
		return m, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// sendInternal sends a request of the dispatcher's own. The reply is
// delivered on the returned channel and never reaches the client.
func (u *Upstream) sendInternal(method string, payload any) chan msg {
	id := fmt.Sprintf("rex-dispatch-%d", internalSeq.Add(1))
	m := msg{}
	m.setStr("type", "request")
	m.setStr("id", id)
	m.setStr("method", method)
	if payload != nil {
		m.setPayload(payload)
	}
	raw, _ := json.Marshal(m)
	ch := make(chan msg, 1)
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.failed != nil || u.closed {
		ch <- nil
		return ch
	}
	u.internal[id] = ch
	if !u.ready {
		u.queue = append(u.queue, queued{id: id, raw: raw})
		return ch
	}
	if err := u.writeLocked(raw); err != nil {
		delete(u.internal, id)
		ch <- nil
	}
	return ch
}

func (u *Upstream) writeLocked(raw []byte) error {
	if u.remoteID != nil {
		raw = bytes.ReplaceAll(raw, u.c.lobbyID, u.remoteID)
	}
	u.wmu.Lock()
	defer u.wmu.Unlock()
	return u.ws.WriteMessage(websocket.TextMessage, raw)
}

// start connects in the background.
func (u *Upstream) start(ctx context.Context) {
	go func() {
		if err := u.connect(ctx); err != nil {
			u.c.d.log.Warn("connecting upstream", "upstream", u.name, "err", err)
			u.fail(err)
		}
	}()
}

func (u *Upstream) connect(ctx context.Context) error {
	sock := u.c.d.lobbySock
	if u.backend != nil {
		s, err := u.backend.Acquire(ctx)
		if err != nil {
			return err
		}
		sock = s
	}
	ws, err := dialRex(ctx, sock, controlPath, controlSubprotocol)
	if err != nil {
		if u.backend != nil {
			u.backend.ReleaseRef()
		}
		return err
	}

	// Introduce ourselves the way the client did, at the revision the lobby
	// agreed with it, so that every server speaks the same dialect.
	hello := msg{}
	for k, v := range u.c.hello {
		hello[k] = v
	}
	if u.backend != nil && u.c.apiRevision > 0 {
		hello["api_revision"] = json.RawMessage(fmt.Sprint(u.c.apiRevision))
	}
	delete(hello, "reconnect_token")
	raw, _ := json.Marshal(hello)
	if err := ws.WriteMessage(websocket.TextMessage, raw); err != nil {
		ws.Close()
		if u.backend != nil {
			u.backend.ReleaseRef()
		}
		return err
	}
	_ = ws.SetReadDeadline(time.Now().Add(30 * time.Second))
	_, raw, err = ws.ReadMessage()
	_ = ws.SetReadDeadline(time.Time{})
	if err != nil {
		ws.Close()
		if u.backend != nil {
			u.backend.ReleaseRef()
		}
		return err
	}
	welcome, err := parseMsg(raw)
	if err != nil || welcome.str("type") != "welcome" {
		ws.Close()
		if u.backend != nil {
			u.backend.ReleaseRef()
		}
		return fmt.Errorf("%s: unexpected first message: %.200s", u.name, raw)
	}

	u.mu.Lock()
	u.ws = ws
	if u.backend != nil {
		var client struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(welcome["client"], &client)
		if client.ID != "" && len(client.ID) == len(u.c.lobbyID) {
			u.remoteID = []byte(client.ID)
		}
	}
	u.mu.Unlock()

	if u.backend == nil {
		// The lobby's welcome is the one the client sees.
		u.c.onLobbyWelcome(welcome, raw)
	} else {
		u.replayState()
	}

	u.mu.Lock()
	for _, q := range u.queue {
		if err := u.writeLocked(q.raw); err != nil {
			u.mu.Unlock()
			u.closeWith(err)
			return nil
		}
	}
	u.queue = nil
	u.ready = true
	u.mu.Unlock()

	go u.readLoop()
	return nil
}

// replayState brings a new backend connection up to date with what the
// client has already told the lobby: its bootstrap (so the backend sends
// events) and its client.* registrations such as its keymap.
func (u *Upstream) replayState() {
	bootstrap, replay := u.c.snapshotState()
	var first []queued
	if bootstrap != nil {
		p := msg{}
		for k, v := range bootstrap {
			p[k] = v
		}
		ids := u.initAttach
		if ids == nil {
			ids = []string{}
		}
		b, _ := json.Marshal(ids)
		p["attach_session_ids"] = b
		ch := u.sendInternalFirst(&first, "session.bootstrap", p)
		go func() { u.initReply <- <-ch }()
	} else {
		u.initReply <- nil
	}
	for method, payload := range replay {
		u.sendInternalFirst(&first, method, payload)
	}
	u.mu.Lock()
	u.queue = append(first, u.queue...)
	u.mu.Unlock()
}

func (u *Upstream) sendInternalFirst(first *[]queued, method string, payload any) chan msg {
	id := fmt.Sprintf("rex-dispatch-%d", internalSeq.Add(1))
	m := msg{}
	m.setStr("type", "request")
	m.setStr("id", id)
	m.setStr("method", method)
	if payload != nil {
		m.setPayload(payload)
	}
	raw, _ := json.Marshal(m)
	ch := make(chan msg, 1)
	u.mu.Lock()
	u.internal[id] = ch
	u.mu.Unlock()
	*first = append(*first, queued{id: id, raw: raw})
	return ch
}

func (u *Upstream) readLoop() {
	for {
		_, raw, err := u.ws.ReadMessage()
		if err != nil {
			u.closeWith(err)
			return
		}
		if u.remoteID != nil {
			raw = bytes.ReplaceAll(raw, u.remoteID, u.c.lobbyID)
		}
		if u.backend != nil {
			u.c.d.mgr.Learn(u.backend, raw)
		}
		m, err := parseMsg(raw)
		if err != nil {
			u.c.d.log.Warn("bad message from upstream", "upstream", u.name, "err", err)
			continue
		}
		switch m.str("type") {
		case "response":
			id := m.str("id")
			u.mu.Lock()
			ch, internal := u.internal[id]
			delete(u.internal, id)
			method := u.pending[id]
			delete(u.pending, id)
			u.mu.Unlock()
			if internal {
				ch <- m
				continue
			}
			u.c.onUpstreamResponse(u, method, id, m)
		case "event":
			u.c.onUpstreamEvent(u, m)
		default:
			u.c.send(m)
		}
	}
}

func (u *Upstream) fail(err error) {
	u.mu.Lock()
	u.failed = err
	q := u.queue
	u.queue = nil
	internal := u.internal
	u.internal = map[string]chan msg{}
	u.pending = map[string]string{}
	u.mu.Unlock()
	for _, item := range q {
		if item.method != "" || !strings.HasPrefix(item.id, "rex-dispatch-") {
			u.c.send(errorResponse(item.id, "backend_unavailable", err.Error(), 503))
		}
	}
	for _, ch := range internal {
		ch <- nil
	}
	select {
	case u.initReply <- nil:
	default:
	}
	u.c.onUpstreamClosed(u, err)
}

func (u *Upstream) closeWith(err error) {
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		return
	}
	u.closed = true
	pending := u.pending
	u.pending = map[string]string{}
	internal := u.internal
	u.internal = map[string]chan msg{}
	u.failed = fmt.Errorf("%s: connection closed: %v", u.name, err)
	ws := u.ws
	u.mu.Unlock()
	if ws != nil {
		ws.Close()
	}
	if u.backend != nil {
		u.backend.ReleaseRef()
	}
	for id := range pending {
		u.c.send(errorResponse(id, "backend_unavailable", u.failed.Error(), 503))
	}
	for _, ch := range internal {
		ch <- nil
	}
	u.c.onUpstreamClosed(u, err)
}

// Close shuts the connection down without reporting errors to the client.
func (u *Upstream) Close() {
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		return
	}
	u.closed = true
	u.failed = fmt.Errorf("closed")
	ws := u.ws
	u.mu.Unlock()
	if ws != nil {
		u.wmu.Lock()
		_ = ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		u.wmu.Unlock()
		ws.Close()
		if u.backend != nil {
			u.backend.ReleaseRef()
		}
	}
}
