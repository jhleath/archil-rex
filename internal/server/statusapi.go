package server

// The status socket: what the dashboard reads and asks for.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
	"github.com/jhleath/archil-rex/internal/report"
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
			Archil: d.mgr.prov.Command(), StateDir: d.cfg.StateDir, Reports: d.cfg.ReportURL != "",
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
	mux.HandleFunc("POST "+api.ReportPath, d.serveReport)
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

// serveReport sends a problem report, with what rex-dispatch knows about its
// own state, to the reports server.
func (d *Dispatcher) serveReport(w http.ResponseWriter, r *http.Request) {
	var in api.Report
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Text == "" {
		writeJSON(w, map[string]any{"error": "say what went wrong"})
		return
	}
	rep := &report.Report{
		ID:       report.NewID(),
		Text:     in.Text,
		Version:  report.Version(),
		Platform: report.Platform(),
		Uptime:   report.Uptime(),
		Settings: map[string]any{
			"spares": d.mgr.SpareCount(), "on_close": d.cfg.OnClose, "keep_awake": d.cfg.KeepAwake,
			"idle_pause": d.cfg.IdlePause.String(), "template_image": d.cfg.TemplateImage,
			"region": os.Getenv("ARCHIL_REGION"), "clients": d.clientCount(),
		},
	}
	rep.Template, _ = d.templateStatus()
	for _, b := range d.mgr.Snapshot() {
		rep.Backends = append(rep.Backends, report.Backend{
			Name: b.Name, Machine: b.Machine, Sessions: len(b.Sessions), Spare: b.Spare, Archived: b.Archived,
		})
	}
	if d.cfg.LogRing != nil {
		rep.Log = d.cfg.LogRing.Lines()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	id, err := report.Send(ctx, d.cfg.ReportURL, rep)
	if err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	d.log.Info("sent a problem report", "id", id)
	writeJSON(w, map[string]any{"id": id})
}

func (d *Dispatcher) clientCount() int {
	d.clientsMu.Lock()
	defer d.clientsMu.Unlock()
	return len(d.clients)
}
