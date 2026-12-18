package server

import (
	"context"
	"encoding/json"
	"os"
	"strings"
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
	command := []string{self, "status", "-watch", "-socket", statusSock}
	first := true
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
			if found != "" && first {
				// The lobby restored the session from before a restart, so
				// that clients keep it, but its terminal came back as a bare
				// shell: start the dashboard in it again.
				d.restartDashboard(ctx, found, command)
			}
			if found == "" {
				cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				created, err := callRex(cctx, d.lobbySock, "session.create", map[string]any{
					"label": dashboardLabel,
					"initial_windows": []any{
						dashboardWindow("dashboard", command),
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
			first = false
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

// restartDashboard runs the dashboard in each terminal of a restored
// session, in place of the shell there.
func (d *Dispatcher) restartDashboard(ctx context.Context, sid string, command []string) {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// Writing to a session's terminals takes a connection attached to it.
	c, err := dialRexConn(cctx, d.lobbySock)
	if err != nil {
		d.log.Warn("dashboard: connecting to the lobby", "err", err)
		return
	}
	defer c.Close()
	if dl, ok := cctx.Deadline(); ok {
		_ = c.ws.SetReadDeadline(dl)
	}
	view, err := c.call("session.attach", map[string]any{"session_id": sid})
	if err != nil {
		d.log.Warn("dashboard: attaching to the restored session", "err", err)
		return
	}
	quoted := make([]string, len(command))
	for i, a := range command {
		quoted[i] = shellQuote(a)
	}
	line := "exec " + strings.Join(quoted, " ") + "\n"
	seen := map[string]bool{}
	for _, id := range objectIDPattern.FindAll(mustJSON(view), -1) {
		bid := string(id)
		if !strings.HasPrefix(bid, "block:") || seen[bid] {
			continue
		}
		seen[bid] = true
		_, err := c.call("block.method", map[string]any{
			"session_id": sid, "block_id": bid, "method": "write", "args": map[string]any{"data": line},
		})
		if err != nil {
			d.log.Warn("dashboard: restarting it in the restored session", "err", err)
		} else {
			d.log.Info("dashboard: restarted it in the restored session", "session", sid)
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
