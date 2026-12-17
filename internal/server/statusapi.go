package server

// The status socket: what the dashboard reads and asks for.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
)

// serveBackendAction handles POST /api/backends/{name}/{action} on the
// private status socket, for the sandboxes table.
func (d *Dispatcher) serveBackendAction(w http.ResponseWriter, r *http.Request) {
	name, action := r.PathValue("name"), r.PathValue("action")
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	var err error
	switch action {
	case "archive":
		err = d.Archive(ctx, name)
	case "restore":
		if err = d.Restore(ctx, name); err == nil {
			_ = d.Show(ctx, name)
		}
	case "delete":
		err = d.Delete(ctx, name)
	case "show":
		err = d.Show(ctx, name)
	case "fork":
		var fork string
		if fork, err = d.Fork(name); err == nil {
			writeJSON(w, map[string]any{"name": fork})
			return
		}
	case "summarize":
		var b *Backend
		if b, err = d.mgr.get(name); err == nil {
			if b.Archived {
				err = errors.New("restore it first")
			} else if err = d.mgr.prov.Wake(ctx, name); err == nil {
				err = d.mgr.refreshSummary(ctx, b)
			}
		}
	default:
		err = fmt.Errorf("unknown action %q", action)
	}
	if err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// serveStatus reports everything the dashboard shows.
func (d *Dispatcher) serveStatus(w http.ResponseWriter, r *http.Request) {
	st := api.Status{
		Address:  d.cfg.Address,
		Ready:    d.mgr.Ready(),
		Backends: d.mgr.Snapshot(),
		Setup:    d.onb.view(),
		Options: api.Options{
			Spares: d.mgr.SpareCount(), OnClose: d.cfg.OnClose, KeepAwake: d.cfg.KeepAwake,
			Archil: d.mgr.prov.Command(), StateDir: d.cfg.StateDir,
		},
	}
	st.Template.Name = d.mgr.prov.Template
	st.Template.Status, st.Template.Error = d.templateStatus()
	st.Claude.LoggedIn, st.Claude.LoggedInAt = d.claude.status()
	writeJSON(w, st)
}

// statusHandler serves the status socket. It is readable only by this user,
// so it can also do what the dashboard asks.
func (d *Dispatcher) statusHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+api.StatusPath, d.serveStatus)
	mux.HandleFunc("POST "+api.LogoutPath, d.claude.serveLogout)
	mux.HandleFunc("POST "+api.TemplateOpenPath, d.serveTemplateOpen)
	mux.HandleFunc("POST "+api.TemplateClosedPath, func(w http.ResponseWriter, r *http.Request) {
		go d.templateClosed()
		writeJSON(w, map[string]any{})
	})
	mux.HandleFunc("POST "+api.TemplateRetryPath, d.serveRetryTemplate)
	mux.HandleFunc("POST "+api.BackendPath, d.serveBackendAction)
	mux.HandleFunc("POST "+api.StartPath, d.serveStart)
	mux.HandleFunc("POST "+api.SettingsPath, d.serveSettings)
	mux.HandleFunc("POST "+api.ArchilSignedInPath, d.serveArchilSignedIn)
	return mux
}

// serveStart handles POST /api/start: a new session for what the person typed.
func (d *Dispatcher) serveStart(w http.ResponseWriter, r *http.Request) {
	var req api.Start
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	name, err := d.Start(ctx, req.Prompt)
	if err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"name": name})
}
