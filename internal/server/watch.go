package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// statePriority orders program states for a one-word summary of a backend:
// something working matters most, then something waiting on the person.
var statePriority = map[string]int{"": 0, "idle": 1, "done": 2, "failed": 3, "blocked": 4, "working": 5}

// watch runs while the backend's ssh forward is up, until stop is closed.
func (b *Backend) watch(sock string, stop chan struct{}) {
	log := b.m.log.With("backend", b.Name)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ws, err := dialRex(ctx, sock, controlPath, controlSubprotocol)
	if err != nil {
		log.Warn("watcher: connecting", "err", err)
		return
	}
	defer ws.Close()
	go func() {
		select {
		case <-stop:
			ws.Close()
		case <-ctx.Done():
		}
	}()

	holding := false
	defer func() {
		if holding {
			b.ReleaseRef()
		}
	}()

	var next int
	send := func(method string, payload any) string {
		next++
		id := fmt.Sprintf("watch-%d", next)
		m := msg{}
		m.setStr("type", "request")
		m.setStr("id", id)
		m.setStr("method", method)
		if payload != nil {
			m.setPayload(payload)
		}
		raw, _ := json.Marshal(m)
		_ = ws.WriteMessage(websocket.TextMessage, raw)
		return id
	}

	hello := `{"type":"hello","client":{"kind":"cli","platform":"linux","name":"rex-dispatch-watch","version":"0"},"api_revision":24}`
	if err := ws.WriteMessage(websocket.TextMessage, []byte(hello)); err != nil {
		return
	}
	_ = ws.SetReadDeadline(time.Now().Add(30 * time.Second))
	if _, _, err := ws.ReadMessage(); err != nil {
		return
	}
	_ = ws.SetReadDeadline(time.Time{})

	b.m.mu.Lock()
	sessions := make([]string, 0, len(b.Sessions))
	for sid := range b.Sessions {
		sessions = append(sessions, sid)
	}
	b.m.mu.Unlock()

	send("session.bootstrap", map[string]any{"attach_session_ids": []string{}, "event_scope": "session"})
	attaches := map[string]string{} // request id -> session id
	for _, sid := range sessions {
		attaches[send("session.attach", map[string]any{"session_id": sid})] = sid
	}

	// states holds each status record's state, keyed by block and record ID.
	states := map[string]string{}
	statusReqs := map[string]string{} // request id -> block id
	viewReqs := map[string]string{}   // request id -> session id
	destroyReqs := map[string]string{}
	// checkEmpty asks whether a session still has any tabs.
	checkEmpty := func(sid string) {
		if sid != "" {
			viewReqs[send("session.view", map[string]any{"session_id": sid})] = sid
		}
	}
	update := func() {
		summary := ""
		for _, st := range states {
			if statePriority[st] > statePriority[summary] {
				summary = st
			}
		}
		b.mu.Lock()
		b.program = summary
		b.mu.Unlock()
		busy := summary == "working"
		if holding && !busy {
			// Claude finished a turn: note what it did.
			b.m.summarizeLater(b)
		}
		switch {
		case busy && !holding:
			b.mu.Lock()
			b.refs++
			if b.idleTimer != nil {
				b.idleTimer.Stop()
				b.idleTimer = nil
			}
			b.mu.Unlock()
			holding = true
			log.Info("a program is working; keeping backend awake")
		case !busy && holding:
			holding = false
			// Count idle time from when Claude finished, not from when the
			// person last typed: they haven't seen the answer yet.
			b.noteInput()
			log.Info("nothing is working; backend may go idle")
			b.ReleaseRef()
		}
	}
	setRecord := func(blockID, recID, state string) {
		key := blockID + "/" + recID
		if state != "" {
			states[key] = state
		} else {
			delete(states, key)
		}
	}
	askStatus := func(sid, blockID string) {
		statusReqs[send("block.method", map[string]any{"session_id": sid, "block_id": blockID, "method": "program_status"})] = blockID
	}

	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		m, err := parseMsg(raw)
		if err != nil {
			continue
		}
		switch m.str("type") {
		case "response":
			id := m.str("id")
			if sid, ok := attaches[id]; ok {
				delete(attaches, id)
				// Ask every block in the session for its current status.
				seen := map[string]bool{}
				for _, bid := range objectIDPattern.FindAll(m["payload"], -1) {
					s := string(bid)
					if len(s) > 6 && s[:6] == "block:" && !seen[s] {
						seen[s] = true
						askStatus(sid, s)
					}
				}
			} else if sid, ok := viewReqs[id]; ok {
				delete(viewReqs, id)
				var v struct {
					Windows []json.RawMessage `json:"windows"`
				}
				if _, failed := m["error"]; !failed && json.Unmarshal(m["payload"], &v) == nil && len(v.Windows) == 0 {
					// Its last tab closed, as when Claude exits: close the
					// session, which retires the sandbox.
					log.Info("session has no tabs left; closing it", "session", sid)
					destroyReqs[send("session.destroy", map[string]any{"session_id": sid})] = sid
				}
			} else if sid, ok := destroyReqs[id]; ok {
				delete(destroyReqs, id)
				go b.m.RemoveSession(sid)
			} else if blockID, ok := statusReqs[id]; ok {
				delete(statusReqs, id)
				var p struct {
					Records []struct {
						ID    string `json:"id"`
						State string `json:"state"`
					} `json:"records"`
				}
				_ = json.Unmarshal(m["payload"], &p)
				// The answer is the block's whole status: it replaces what
				// was known, so a record that ended unseen can't linger.
				for k := range states {
					if strings.HasPrefix(k, blockID+"/") {
						delete(states, k)
					}
				}
				for i, r := range p.Records {
					id := r.ID
					if id == "" {
						id = fmt.Sprint(i)
					}
					setRecord(blockID, id, r.State)
				}
				update()
			}
		case "event":
			var ev struct {
				Type    string `json:"type"`
				Payload struct {
					SessionID string `json:"session_id"`
					Event     struct {
						Type    string `json:"type"`
						Payload struct {
							BlockID string `json:"block_id"`
							Name    string `json:"name"`
							Payload struct {
								ID     string `json:"id"`
								Record *struct {
									State string `json:"state"`
								} `json:"record"`
							} `json:"payload"`
						} `json:"payload"`
					} `json:"event"`
				} `json:"payload"`
			}
			if json.Unmarshal(m["payload"], &ev) != nil || ev.Type != "session_event" {
				continue
			}
			e := ev.Payload.Event
			switch {
			case e.Type == "block_event" && e.Payload.Name == "program_status_changed":
				// Ask for the block's whole status rather than applying the
				// change: records in events and in answers aren't always
				// keyed alike, and a mismatch once kept a finished Claude
				// "working", and its sandbox awake, for seven hours.
				if e.Payload.BlockID != "" {
					askStatus(ev.Payload.SessionID, e.Payload.BlockID)
				}
			case strings.Contains(e.Type, "closed") || strings.Contains(e.Type, "removed"):
				checkEmpty(ev.Payload.SessionID)
				for k := range states {
					if e.Payload.BlockID != "" && strings.HasPrefix(k, e.Payload.BlockID+"/") {
						delete(states, k)
					}
				}
				update()
			case e.Type == "block_created" || e.Type == "block_added":
				if e.Payload.BlockID != "" {
					askStatus(ev.Payload.SessionID, e.Payload.BlockID)
				}
			}
		}
	}
}
