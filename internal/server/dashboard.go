package server

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
)

const dashboardLabel = "rex-dispatch"

// keepDashboard keeps a "rex-dispatch" session in the lobby whose terminal
// runs the dashboard, `rex-dispatch status -watch`. Clients see it beside
// their sessions.
func (d *Dispatcher) keepDashboard(ctx context.Context, statusSock string) {
	self, err := os.Executable()
	if err != nil {
		d.log.Warn("dashboard: finding own binary", "err", err)
		return
	}
	for {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		list, err := callRex(cctx, d.lobbySock, "session.list", nil)
		cancel()
		if err == nil {
			var l struct {
				Sessions []api.Session `json:"sessions"`
			}
			_ = json.Unmarshal(mustJSON(list), &l)
			found := ""
			for _, s := range l.Sessions {
				if s.Label == dashboardLabel {
					found = s.SessionID
				}
			}
			if found == "" {
				cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				created, err := callRex(cctx, d.lobbySock, "session.create", map[string]any{
					"label": dashboardLabel,
					"initial_windows": []any{
						dashboardWindow("dashboard", []string{self, "status", "-watch", "-socket", statusSock}),
					},
				})
				cancel()
				if err != nil {
					d.log.Warn("dashboard: creating session", "err", err)
				} else {
					found = created.str("session_id")
				}
			}
			d.dashMu.Lock()
			d.dashboardID = found
			d.dashMu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func dashboardWindow(label string, command []string) map[string]any {
	return map[string]any{
		"window_label": label,
		"layout": map[string]any{"block": map[string]any{
			"flavor":  "com.superlogical.terminal.shell",
			"options": map[string]any{"command": command},
		}},
	}
}
