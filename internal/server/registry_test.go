package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRegisterReplacesLobby(t *testing.T) {
	shared, lobbyRun := t.TempDir(), t.TempDir()
	t.Setenv("REX_RUNTIME_DIR", shared)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	lobbySock := "/state/lobby/rex.sock"
	write := func(path string, r registration) {
		b, _ := json.Marshal(r)
		_ = os.MkdirAll(filepath.Dir(path), 0o700)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lobby := registration{Endpoint: unixEndpoint(lobbySock), PID: 42, InstanceID: "inst", StartID: "start"}
	write(registryEntry(lobbyRun, lobby.Endpoint), lobby)
	// What an older rex-dispatch left behind: the lobby in the shared registry.
	write(registryEntry(shared, lobby.Endpoint), lobby)

	listen := filepath.Join(shared, "server.sock")
	unregister := register(listen, lobbyRun, lobbySock, log)
	if _, err := os.Stat(registryEntry(shared, lobby.Endpoint)); !os.IsNotExist(err) {
		t.Errorf("the lobby is still registered: %v", err)
	}
	b, err := os.ReadFile(registryEntry(shared, unixEndpoint(listen)))
	if err != nil {
		t.Fatal(err)
	}
	var got registration
	_ = json.Unmarshal(b, &got)
	want := registration{Endpoint: unixEndpoint(listen), PID: 42, InstanceID: "inst", StartID: "start"}
	if got != want {
		t.Errorf("registered %+v, want %+v", got, want)
	}
	unregister()
	if _, err := os.Stat(registryEntry(shared, unixEndpoint(listen))); !os.IsNotExist(err) {
		t.Errorf("still registered after unregister: %v", err)
	}

	// Listening anywhere else, rex-dispatch stays out of the registry.
	register(filepath.Join(t.TempDir(), "x.sock"), lobbyRun, lobbySock, log)()
	entries, _ := os.ReadDir(filepath.Join(shared, "servers"))
	if len(entries) != 0 {
		t.Errorf("registered %d servers for a socket of its own", len(entries))
	}
}

func TestUnixEndpointEscapes(t *testing.T) {
	if got, want := unixEndpoint("/Users/a/Library/Application Support/rex/server.sock"), "unix:///Users/a/Library/Application%20Support/rex/server.sock"; got != want {
		t.Errorf("unixEndpoint = %q, want %q", got, want)
	}
}

func TestAsOurs(t *testing.T) {
	d := &Dispatcher{lobbySock: "/s/lobby/lobby.sock", cfg: &Config{Listen: "/run/server.sock"}}
	in := `{"listeners":[{"endpoint":"unix:///s/lobby/lobby.sock","addresses":["/s/lobby/lobby.sock"]}]}`
	want := `{"listeners":[{"endpoint":"unix:///run/server.sock","addresses":["/run/server.sock"]}]}`
	if got := string(d.asOurs([]byte(in))); got != want {
		t.Errorf("asOurs = %s", got)
	}
}

func TestCarrySnapshot(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"old", "older"} {
		if err := os.MkdirAll(filepath.Join(dir, name, "snapshot"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "snapshot", "snapshot.db"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(dir, "older", "snapshot", "snapshot.db"), past, past)
	carrySnapshot(dir, "unix:///x/new.sock", slog.New(slog.DiscardHandler))
	entries, _ := os.ReadDir(dir)
	want := filepath.Base(filepath.Dir(registryEntry(dir, "unix:///x/new.sock")))
	if len(entries) != 1 || entries[0].Name() != want {
		t.Fatalf("got %v, want only %s", entries, want)
	}
	if _, err := os.Stat(filepath.Join(dir, want, "snapshot", "snapshot.db")); err != nil {
		t.Fatalf("the newest snapshot didn't move: %v", err)
	}
}
