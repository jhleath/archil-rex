package main

import (
	"encoding/json"
	"strings"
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

func TestPadAndFit(t *testing.T) {
	colored := sGreen + "working" + sOff
	if got := visibleLen(pad(colored, 10)); got != 10 {
		t.Errorf("padded width = %d, want 10", got)
	}
	cut := pad(colored, 4)
	if visibleLen(cut) != 4 || !strings.HasSuffix(cut, "…") || !strings.HasPrefix(cut, sGreen) {
		t.Errorf("pad(colored, 4) = %q", cut)
	}
	if got := visibleLen(fit("héllo wörld", 5)); got != 5 {
		t.Errorf("fit width = %d, want 5", got)
	}
}

func TestWrap(t *testing.T) {
	lines := wrap("the quick brown fox jumps over the lazy dog", 12)
	for _, l := range lines {
		if len([]rune(l)) > 12 {
			t.Errorf("line %q is longer than 12", l)
		}
	}
	if strings.Join(lines, " ") != "the quick brown fox jumps over the lazy dog" {
		t.Errorf("wrap lost words: %q", lines)
	}
	if got := wrap(strings.Repeat("x", 25), 10); len(got) != 3 {
		t.Errorf("long word: %q", got)
	}
}

func TestBannerLinesAlign(t *testing.T) {
	lines := banner("rex-dispatch", "")
	for _, l := range lines[1:] {
		if len([]rune(l)) != len([]rune(lines[0])) {
			t.Errorf("banner lines differ in width: %q vs %q", l, lines[0])
		}
	}
}

func TestClaudeFirstRun(t *testing.T) {
	out, err := claudeFirstRun([]byte(`{"theme":"light","projects":{"/root":{"x":1}},"other":true}`))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Onboarded bool                      `json:"hasCompletedOnboarding"`
		Theme     string                    `json:"theme"`
		Other     bool                      `json:"other"`
		Projects  map[string]map[string]any `json:"projects"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Onboarded || cfg.Theme != "light" || !cfg.Other {
		t.Errorf("settings not kept: %s", out)
	}
	if cfg.Projects["/root"]["hasTrustDialogAccepted"] != true || cfg.Projects["/root"]["x"] == nil {
		t.Errorf("project not trusted, or its settings lost: %s", out)
	}
	if _, err := claudeFirstRun(nil); err != nil {
		t.Errorf("empty config: %v", err)
	}
}

func TestSessionEvent(t *testing.T) {
	raw, _ := json.Marshal(sessionEvent("session_destroyed", map[string]any{"session_id": "session:a"}))
	if string(raw) != `{"payload":{"payload":{"session_id":"session:a"},"type":"session_destroyed"},"type":"event"}` {
		t.Errorf("event = %s", raw)
	}
}
