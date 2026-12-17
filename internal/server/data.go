package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type ticketInfo struct {
	backend  *Backend
	remoteID []byte
	lobbyID  []byte
	expires  time.Time
}

type ticketStore struct {
	mu sync.Mutex
	m  map[string]ticketInfo
}

func (t *ticketStore) remember(resp msg, u *Upstream) {
	type ticket struct {
		Ticket      string `json:"ticket"`
		ExpiresInMS int64  `json:"expires_in_ms"`
	}
	var p struct {
		ticket
		Result *ticket `json:"result"` // as block methods answer
	}
	if json.Unmarshal(resp["payload"], &p) != nil {
		return
	}
	if p.Ticket == "" && p.Result != nil {
		p.ticket = *p.Result
	}
	if p.Ticket == "" {
		return
	}
	ttl := time.Duration(p.ExpiresInMS) * time.Millisecond
	if ttl <= 0 {
		ttl = time.Minute
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]ticketInfo{}
	}
	now := time.Now()
	for k, v := range t.m {
		if now.After(v.expires) {
			delete(t.m, k)
		}
	}
	t.m[p.Ticket] = ticketInfo{backend: u.backend, remoteID: u.remoteID, lobbyID: u.c.lobbyID, expires: now.Add(ttl)}
}

func (t *ticketStore) take(ticket string) (ticketInfo, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	info, ok := t.m[ticket]
	delete(t.m, ticket)
	if ok && time.Now().After(info.expires) {
		return ticketInfo{}, false
	}
	return info, ok
}

func (d *Dispatcher) serveData(w http.ResponseWriter, r *http.Request) {
	up := upgrader
	up.Subprotocols = websocket.Subprotocols(r)
	client, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer client.Close()
	client.SetReadLimit(64 << 20)

	_ = client.SetReadDeadline(time.Now().Add(30 * time.Second))
	typ, first, err := client.ReadMessage()
	_ = client.SetReadDeadline(time.Time{})
	if err != nil {
		return
	}
	if typ != websocket.BinaryMessage || len(first) < 17 {
		d.log.Warn("data connection: unexpected first message", "len", len(first))
		return
	}
	ticket := base64.RawURLEncoding.EncodeToString(first[1:17])
	info, ok := d.tickets.take(ticket)
	if !ok {
		d.log.Warn("data connection: unknown ticket (was rex-dispatch restarted?)")
		_ = client.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "unknown ticket"))
		return
	}

	// A ticket from the lobby (for the dashboard session) leads back to it.
	sock, name := d.lobbySock, "lobby"
	if info.backend != nil {
		name = info.backend.Name
		// A ticket comes from a backend that was awake moments ago, so
		// this wakes it only if it was paused in between.
		ctx, cancel := context.WithTimeout(context.Background(), d.cfg.ConnectTimeout)
		s, err := info.backend.Acquire(ctx)
		cancel()
		if err != nil {
			d.log.Warn("data connection: backend unavailable", "backend", name, "err", err)
			return
		}
		defer info.backend.ReleaseRef()
		sock = s
	}

	sub := client.Subprotocol()
	if sub == "" {
		sub = strings.TrimSpace(r.Header.Get("Sec-WebSocket-Protocol"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	server, err := dialRex(ctx, sock, dataPath, sub)
	cancel()
	if err != nil {
		d.log.Warn("data connection: dialing backend", "backend", name, "err", err)
		return
	}
	defer server.Close()
	if err := server.WriteMessage(websocket.BinaryMessage, first); err != nil {
		return
	}

	done := make(chan struct{}, 2)
	stop := make(chan struct{})
	defer close(stop)
	live := keepalive(client, stop, func() {
		d.log.Debug("data client answers pings", "backend", name)
	})
	// client -> server
	go func() {
		defer func() { done <- struct{}{} }()
		for {
			t, b, err := client.ReadMessage()
			if err == nil {
				live.heard()
			}
			if err != nil {
				_ = server.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
				return
			}
			if info.remoteID != nil {
				b = bytes.ReplaceAll(b, info.lobbyID, info.remoteID)
			}
			if err := server.WriteMessage(t, b); err != nil {
				return
			}
		}
	}()
	// server -> client. The stream names the client that owns the terminal;
	// swap the backend's name for it for the lobby's. Both are the same
	// length, so this is safe inside binary snapshots too.
	go func() {
		defer func() { done <- struct{}{} }()
		for {
			t, b, err := server.ReadMessage()
			if err != nil {
				_ = client.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
				return
			}
			if info.remoteID != nil {
				b = bytes.ReplaceAll(b, info.remoteID, info.lobbyID)
			}
			if err := writeTo(client, t, b); err != nil {
				return
			}
		}
	}()
	<-done
}
