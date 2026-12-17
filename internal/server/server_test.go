package server

import (
	"encoding/json"
	"testing"
)

func mustMsg(t *testing.T, s string) msg {
	t.Helper()
	m, err := parseMsg([]byte(s))
	if err != nil {
		t.Fatalf("parsing %s: %v", s, err)
	}
	return m
}

func TestRoutingID(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"session_id":"session:a","block_id":"block:b"}`, "session:a"},
		{`{"block_id":"block:b","window_id":"window:c"}`, "block:b"},
		{`{"window_id":"window:c"}`, "window:c"},
		{`{}`, ""},
	} {
		if got := routingID(mustMsg(t, tc.in)); got != tc.want {
			t.Errorf("routingID(%s) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestWithStartCommand(t *testing.T) {
	p := mustMsg(t, `{"label":"x","initial_windows":[{"layout":{"block":{"flavor":"com.superlogical.terminal.shell","options":{"size":{"cols":80}}}}}]}`)
	out, ok := withStartCommand(p, "claude")
	if !ok {
		t.Fatal("expected the command to be added")
	}
	var windows []struct {
		Layout struct {
			Block struct {
				Options map[string]any `json:"options"`
			} `json:"block"`
		} `json:"layout"`
	}
	if err := json.Unmarshal(out["initial_windows"], &windows); err != nil {
		t.Fatal(err)
	}
	opts := windows[0].Layout.Block.Options
	if cmd, _ := json.Marshal(opts["command"]); string(cmd) != `["bash","-lc","claude"]` {
		t.Errorf("command = %s", cmd)
	}
	if exit, _ := json.Marshal(opts["exit"]); string(exit) != `{"on_completion":true}` {
		t.Errorf("exit = %s", exit)
	}
	if opts["size"] == nil {
		t.Error("existing options were dropped")
	}

	// A terminal that already has a command keeps it.
	p = mustMsg(t, `{"initial_windows":[{"layout":{"block":{"flavor":"com.superlogical.terminal.shell","options":{"command":["top"]}}}}]}`)
	if _, ok := withStartCommand(p, "claude"); ok {
		t.Error("replaced an existing command")
	}
	// So does a session with no windows, or another kind of block.
	if _, ok := withStartCommand(mustMsg(t, `{"label":"x"}`), "claude"); ok {
		t.Error("changed a session without windows")
	}
	if _, ok := withStartCommand(mustMsg(t, `{"initial_windows":[{"layout":{"block":{"flavor":"other"}}}]}`), "claude"); ok {
		t.Error("changed a block that isn't a shell")
	}
}

func TestIsInput(t *testing.T) {
	for _, tc := range []struct {
		method, payload string
		want            bool
	}{
		{"client.key", `{}`, true},
		{"block.event", `{"name":"paste"}`, true},
		{"block.event", `{"name":"mouse"}`, true},
		{"block.event", `{"name":"focus"}`, false},
		{"block.method", `{"method":"write"}`, true},
		{"block.method", `{"method":"resize"}`, false},
		{"session.view", `{}`, false},
	} {
		if got := isInput(tc.method, mustMsg(t, tc.payload)); got != tc.want {
			t.Errorf("isInput(%s, %s) = %v, want %v", tc.method, tc.payload, got, tc.want)
		}
	}
}

func TestSessionEvent(t *testing.T) {
	raw, _ := json.Marshal(sessionEvent("session_destroyed", map[string]any{"session_id": "session:a"}))
	if string(raw) != `{"payload":{"payload":{"session_id":"session:a"},"type":"session_destroyed"},"type":"event"}` {
		t.Errorf("event = %s", raw)
	}
}
