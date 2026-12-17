package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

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
	sleeping bool // waiting for the backend to wake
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

// maxHeld is how many requests may wait for a sleeping backend.
const maxHeld = 256

// waiting reports whether the connection is waiting for its backend to wake.
func (u *Upstream) waiting() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.sleeping
}

// Send forwards a client request to this server.
func (u *Upstream) Send(id, method string, raw []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.failed != nil {
		u.c.send(errorResponse(id, "backend_unavailable", u.failed.Error(), 503))
		return
	}
	if !u.ready && u.sleeping && len(u.queue) >= maxHeld {
		// Something keeps asking a sleeping backend, and nobody wakes it.
		u.c.send(errorResponse(id, "backend_unavailable", u.name+" is asleep; type in it to wake it", 503))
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
			if ctx.Err() == nil {
				u.c.d.log.Warn("connecting upstream", "upstream", u.name, "err", err)
			}
			u.fail(err)
		}
	}()
}

func (u *Upstream) connect(ctx context.Context) error {
	sock := u.c.d.lobbySock
	if u.backend != nil {
		if u.backend.asleep() {
			// Requests queue until something wakes the backend: input
			// from this client or another (see idle.go).
			u.c.d.log.Info("holding a client's requests until its backend wakes", "backend", u.name)
			u.mu.Lock()
			u.sleeping = true
			u.mu.Unlock()
			select {
			case <-u.backend.whenAwake():
			case <-u.backend.wakeFailed():
				return fmt.Errorf("waking %s failed", u.name)
			case <-ctx.Done():
				return ctx.Err()
			}
			u.mu.Lock()
			u.sleeping = false
			u.mu.Unlock()
		}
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
	if u.backend == nil {
		raw = u.c.d.asOurs(raw)
	}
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
		// Bring the backend up to date first, and wait until it has
		// attached the client's sessions: a request queued meanwhile,
		// such as the key press that woke the backend, may need them.
		setup, attached := u.replayState()
		go u.readLoop()
		u.mu.Lock()
		for _, q := range setup {
			if err := u.writeLocked(q.raw); err != nil {
				u.mu.Unlock()
				u.closeWith(err)
				u.initReply <- nil
				return nil
			}
		}
		u.mu.Unlock()
		var reply msg
		if attached != nil {
			select {
			case reply = <-attached:
			case <-time.After(30 * time.Second):
			case <-ctx.Done():
			}
		}
		u.initReply <- reply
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

	if u.backend == nil {
		go u.readLoop()
	}
	return nil
}

// replayState returns the requests that bring a new backend connection up to
// date with what the client has already told the lobby: its bootstrap (so
// the backend sends events, and the client's sessions there are attached)
// and its client.* registrations such as its keymap. The bootstrap's reply
// comes on attached, which is nil when there is no bootstrap.
func (u *Upstream) replayState() (first []queued, attached chan msg) {
	bootstrap, replay := u.c.snapshotState()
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
		attached = u.sendInternalFirst(&first, "session.bootstrap", p)
	}
	for method, payload := range replay {
		u.sendInternalFirst(&first, method, payload)
	}
	return first, attached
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
		if u.backend == nil {
			raw = u.c.d.asOurs(raw)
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
