package main

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
)

// The Rex control protocol (rex.control.v1) is JSON over a WebSocket at
// /api/control. The client sends "hello", the server answers "welcome", and
// then the client sends "request" messages that the server answers with
// "response" messages carrying the same id. The server also pushes "event"
// messages. Responses and events carry a per-connection "seq": events count
// up from 1, and a response carries the seq of the last event sent before it.
//
// Messages are handled as raw maps so that fields this program doesn't know
// about pass through untouched.

const (
	controlSubprotocol = "rex.control.v1"
	controlPath        = "/api/control"
	dataPath           = "/api/data"
)

type msg map[string]json.RawMessage

func parseMsg(raw []byte) (msg, error) {
	var m msg
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func (m msg) str(key string) string {
	v, ok := m[key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(v, &s) != nil {
		return ""
	}
	return s
}

func (m msg) setStr(key, val string) {
	b, _ := json.Marshal(val)
	m[key] = b
}

func (m msg) setUint(key string, v uint64) {
	m[key] = json.RawMessage(strconv.FormatUint(v, 10))
}

// payload decodes the message's payload as an object. A missing payload is an
// empty object.
func (m msg) payload() msg {
	p := msg{}
	if raw, ok := m["payload"]; ok && len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		_ = json.Unmarshal(raw, &p)
	}
	return p
}

func (m msg) setPayload(p any) {
	b, _ := json.Marshal(p)
	m["payload"] = b
}

func errorResponse(id, code, message string, status int) msg {
	m := msg{}
	m.setStr("type", "response")
	m.setStr("id", id)
	e, _ := json.Marshal(map[string]any{"code": code, "message": message, "status": status})
	m["error"] = e
	return m
}

func okResponse(id string, payload any) msg {
	m := msg{}
	m.setStr("type", "response")
	m.setStr("id", id)
	m.setPayload(payload)
	return m
}

// Rex IDs are a kind prefix and a UUID. Sessions, windows and blocks are
// created by the server that holds them, so any of these IDs seen in a
// backend's messages belongs to that backend.
var objectIDPattern = regexp.MustCompile(`(?:session|window|block):[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// routingID returns the ID a request is about, in order of preference.
// Rex accepts a block ID wherever a session ID goes, so session_id may hold
// either.
func routingID(p msg) string {
	for _, k := range []string{"session_id", "block_id", "window_id"} {
		if s := p.str(k); s != "" {
			return s
		}
	}
	return ""
}

// mergeInto merges src's keys into dst: arrays are concatenated, objects are
// merged recursively, and anything else in src replaces dst's value.
func mergeInto(dst, src msg, skip map[string]bool) {
	for k, sv := range src {
		if skip[k] {
			continue
		}
		dv, ok := dst[k]
		if !ok {
			dst[k] = sv
			continue
		}
		var da, sa []json.RawMessage
		if json.Unmarshal(dv, &da) == nil && json.Unmarshal(sv, &sa) == nil {
			b, _ := json.Marshal(append(da, sa...))
			dst[k] = b
			continue
		}
		var do, so msg
		if json.Unmarshal(dv, &do) == nil && json.Unmarshal(sv, &so) == nil && do != nil && so != nil {
			mergeInto(do, so, nil)
			b, _ := json.Marshal(do)
			dst[k] = b
			continue
		}
		dst[k] = sv
	}
}
