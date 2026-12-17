package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
)

// serveSettings changes settings from the settings tab, and keeps them for
// next time.
func (d *Dispatcher) serveSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Spares *int `json:"spares"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	if req.Spares != nil {
		n := max(0, min(*req.Spares, 10))
		d.mgr.SetSpares(n)
		saveSettings(d.cfg.StateDir, Settings{Spares: &n})
	}
	writeJSON(w, map[string]any{})
}

type Settings struct {
	Spares *int `json:"spares,omitempty"`
}

func settingsPath(stateDir string) string { return filepath.Join(stateDir, "settings.json") }

func LoadSettings(stateDir string) Settings {
	var s Settings
	if raw, err := os.ReadFile(settingsPath(stateDir)); err == nil {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

func saveSettings(stateDir string, s Settings) {
	raw, _ := json.MarshalIndent(s, "", "  ")
	_ = os.WriteFile(settingsPath(stateDir), raw, 0o600)
}
