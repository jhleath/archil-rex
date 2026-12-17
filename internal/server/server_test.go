package server

import (
	"encoding/json"
	"os/exec"
	"regexp"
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

func TestFriendlyName(t *testing.T) {
	re := regexp.MustCompile(`^rexd-[a-z]+-[a-z]+-[a-z2-9]{2}$`)
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		n := friendlyName("rexd-")
		if !re.MatchString(n) {
			t.Fatalf("friendlyName = %q", n)
		}
		seen[n] = true
	}
	if len(seen) < 45 {
		t.Errorf("only %d different names in 50", len(seen))
	}
}

func TestBootLine(t *testing.T) {
	out, err := exec.Command("sh", "-c", bootLine("brave-otter", "it's forked from dark-mode")+"echo done").Output()
	if err != nil {
		t.Fatal(err)
	}
	want := "\n  \x1b[36m✦\x1b[0m \x1b[1mbrave-otter\x1b[0m  \x1b[2m· it's forked from dark-mode\x1b[0m\n\ndone\n"
	if string(out) != want {
		t.Errorf("bootLine printed %q, want %q", out, want)
	}
}

func TestPromptLabel(t *testing.T) {
	for in, want := range map[string]string{
		"Fix the flaky login test, please!": "fix-the-flaky-login",
		"  why is   CI slow? ":              "why-is-ci-slow",
	} {
		if got := promptLabel(in); got != want {
			t.Errorf("promptLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLearnIgnoresOtherSessions(t *testing.T) {
	m := &Manager{}
	a, b := &Backend{Name: "a"}, &Backend{Name: "b"}
	const (
		sa    = "session:00000000-0000-0000-0000-00000000000a"
		lobby = "session:00000000-0000-0000-0000-0000000000ff"
		blkA  = "block:00000000-0000-0000-0000-00000000000a"
		winL  = "window:00000000-0000-0000-0000-0000000000ff"
	)
	m.index.Store(sa, "a")
	// b hears that the client is looking at the lobby's session.
	m.Learn(b, []byte(`{"session_id":"`+lobby+`","window_id":"`+winL+`"}`))
	if _, ok := m.index.Load(lobby); ok {
		t.Fatal("learned the lobby's session")
	}
	if _, ok := m.index.Load(winL); ok {
		t.Fatal("learned the lobby's window")
	}
	// a's own session teaches a its blocks.
	m.Learn(a, []byte(`{"session_id":"`+sa+`","block_id":"`+blkA+`"}`))
	if v, _ := m.index.Load(blkA); v != "a" {
		t.Fatalf("block owner = %v, want a", v)
	}
}
