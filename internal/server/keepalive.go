package server

import (
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// A client's connection can go dead without closing: a Mac that goes to sleep
// sends no FIN, and the ssh connection it came in on stays open on this end.
// So clients are pinged, and one that stops answering is closed. A client
// that has never answered a ping is never cut off for not answering: it may
// simply not answer pings.
var (
	pingEvery = 20 * time.Second
	pongWait  = 60 * time.Second // without a pong or a message, the client is gone
	writeWait = 30 * time.Second // to write one message to a client
)

// liveness pings a client's WebSocket and keeps a read deadline on it.
type liveness struct {
	ws       *websocket.Conn
	wait     time.Duration
	answered atomic.Bool // the client has answered a ping
}

// keepalive pings ws now and every pingEvery until stop is closed. Once the
// client has answered a ping, ws gets a read deadline, which heard pushes
// back; whoever reads ws calls heard after each message. answered, if set,
// is called at the first answer.
func keepalive(ws *websocket.Conn, stop <-chan struct{}, answered func()) *liveness {
	l := &liveness{ws: ws, wait: pongWait}
	every, wwait := pingEvery, writeWait
	ws.SetPongHandler(func(string) error {
		if !l.answered.Swap(true) && answered != nil {
			answered()
		}
		l.heard()
		return nil
	})
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			if err := ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(wwait)); err != nil {
				ws.Close()
				return
			}
			select {
			case <-stop:
				return
			case <-t.C:
			}
		}
	}()
	return l
}

// heard pushes back the time by which the client must be heard from again.
func (l *liveness) heard() {
	if l.answered.Load() {
		_ = l.ws.SetReadDeadline(time.Now().Add(l.wait))
	}
}

// writeTo writes one message to a client, giving up after writeWait: a
// client that can't take a message in that time is gone or hopelessly
// behind, and its connection is closed. Callers serialize writes.
func writeTo(ws *websocket.Conn, typ int, data []byte) error {
	_ = ws.SetWriteDeadline(time.Now().Add(writeWait))
	err := ws.WriteMessage(typ, data)
	if err != nil {
		ws.Close()
	}
	return err
}
