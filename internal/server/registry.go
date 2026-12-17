package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// Rex clients find a machine's server through a registry: every running
// server writes runtime.json under <runtime dir>/servers/<sha256 of its
// endpoint>/. The Rex app connects over ssh to whichever server is
// registered there. So the lobby, which only hosts the dashboard, stays out
// of the registry (it gets a runtime dir of its own), and rex-dispatch puts
// itself in.

// rexRuntimeDir is where Rex keeps a machine's sockets and registry.
func rexRuntimeDir() string {
	if d := os.Getenv("REX_RUNTIME_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "rex")
	}
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "rex", "run")
}

// unixEndpoint is a socket's address, as Rex writes it.
func unixEndpoint(path string) string {
	return (&url.URL{Scheme: "unix", Path: path}).String()
}

func registryEntry(dir, endpoint string) string {
	sum := sha256.Sum256([]byte(endpoint))
	return filepath.Join(dir, "servers", hex.EncodeToString(sum[:]), "runtime.json")
}

type registration struct {
	Endpoint   string `json:"endpoint"`
	PID        int    `json:"pid"`
	InstanceID string `json:"instance_id"`
	StartID    string `json:"start_id"`
}

// register puts rex-dispatch in the machine's registry in place of the
// lobby, when it listens where the machine's own Rex server would. The
// entry carries the lobby's process and instance: rex-dispatch answers
// server.status with the lobby's, and lives exactly as long as it does.
// It returns a function that takes the entry out again.
func register(listen, lobbyRuntime, lobbySock string, log *slog.Logger) func() {
	shared := rexRuntimeDir()
	forgetLobby(shared, lobbySock, log)
	if filepath.Clean(listen) != filepath.Join(shared, "server.sock") {
		return func() {}
	}
	var lobby registration
	src := registryEntry(lobbyRuntime, unixEndpoint(lobbySock))
	for deadline := time.Now().Add(10 * time.Second); ; {
		b, err := os.ReadFile(src)
		if err == nil && json.Unmarshal(b, &lobby) == nil && lobby.PID != 0 {
			break
		}
		if time.Now().After(deadline) {
			log.Warn("the lobby didn't register; Rex may not find rex-dispatch", "err", err)
			return func() {}
		}
		time.Sleep(200 * time.Millisecond)
	}
	ours := lobby
	ours.Endpoint = unixEndpoint(listen)
	path := registryEntry(shared, ours.Endpoint)
	b, _ := json.Marshal(ours)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
		err = os.WriteFile(path, b, 0o600)
		if err != nil {
			log.Warn("registering with Rex", "err", err)
		}
	}
	return func() { _ = os.RemoveAll(filepath.Dir(path)) }
}

// forgetLobby takes out a lobby entry an older rex-dispatch left in the
// shared registry, which would send the Rex app to the lobby.
func forgetLobby(shared, lobbySock string, log *slog.Logger) {
	path := registryEntry(shared, unixEndpoint(lobbySock))
	if _, err := os.Stat(path); err == nil {
		log.Info("removing the lobby from Rex's registry", "path", path)
		_ = os.RemoveAll(filepath.Dir(path))
	}
}

// asOurs rewrites the lobby's address to rex-dispatch's in what the lobby
// tells a client. The lobby's server.status names its own socket as where
// it listens, and the Rex app remembers that socket and goes straight there
// next time, past rex-dispatch.
func (d *Dispatcher) asOurs(raw []byte) []byte {
	return bytes.ReplaceAll(raw, []byte(d.lobbySock), []byte(d.cfg.Listen))
}
