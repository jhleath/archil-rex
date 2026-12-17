package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jhleath/archil-rex/internal/api"
)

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
		Sessions []api.Session `json:"sessions"`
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

// rexConn is a simple, sequential connection to a Rex server, for the
// dispatcher's own requests.
type rexConn struct {
	ws   *websocket.Conn
	next int
}

func dialRexConn(ctx context.Context, sock string) (*rexConn, error) {
	ws, err := dialRex(ctx, sock, controlPath, controlSubprotocol)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = ws.SetReadDeadline(dl)
	}
	hello := `{"type":"hello","client":{"kind":"cli","platform":"linux","name":"rex-dispatch","version":"0"},"api_revision":24}`
	if err := ws.WriteMessage(websocket.TextMessage, []byte(hello)); err != nil {
		ws.Close()
		return nil, err
	}
	if _, _, err := ws.ReadMessage(); err != nil {
		ws.Close()
		return nil, err
	}
	return &rexConn{ws: ws}, nil
}

func (c *rexConn) Close() { c.ws.Close() }

func (c *rexConn) call(method string, payload any) (msg, error) {
	c.next++
	id := fmt.Sprint(c.next)
	req := msg{}
	req.setStr("type", "request")
	req.setStr("id", id)
	req.setStr("method", method)
	if payload != nil {
		req.setPayload(payload)
	}
	raw, _ := json.Marshal(req)
	if err := c.ws.WriteMessage(websocket.TextMessage, raw); err != nil {
		return nil, err
	}
	for {
		_, raw, err := c.ws.ReadMessage()
		if err != nil {
			return nil, err
		}
		m, err := parseMsg(raw)
		if err != nil || m.str("type") != "response" || m.str("id") != id {
			continue
		}
		if e, failed := m["error"]; failed {
			return nil, fmt.Errorf("%s: %s", method, e)
		}
		return m.payload(), nil
	}
}

// callRex sends one request to a Rex server and returns the response.
func callRex(ctx context.Context, sock, method string, payload any) (msg, error) {
	c, err := dialRexConn(ctx, sock)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.call(method, payload)
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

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
