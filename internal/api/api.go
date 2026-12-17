// Package api is what rex-dispatch's status socket speaks: the JSON the
// server reports and the dashboard shows, and a client for it.
//
// The status socket is a Unix socket readable only by the dispatcher's user,
// at STATE_DIR/http.sock. Besides GET /api/status, it takes the POSTs the
// dashboard sends; their paths are below.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Paths on the status socket.
const (
	StatusPath         = "/api/status"
	SettingsPath       = "/api/settings"                 // POST Settings
	LogoutPath         = "/api/logout"                   // sign out of Claude
	ArchilSignedInPath = "/api/archil/signed-in"         // after `archil login`
	TemplateOpenPath   = "/api/template/open"            // ?for=login or template; returns TemplateOpen
	TemplateClosedPath = "/api/template/closed"          // when the person leaves the template
	TemplateRetryPath  = "/api/template/retry"           // build the template again
	BackendPath        = "/api/backends/{name}/{action}" // archive, restore, fork, delete, summarize, show
	StartPath          = "/api/start"                    // POST Start: a new session for a prompt
	ReportPath         = "/api/report"                   // POST Report: send a problem report; returns {id}
)

// BackendActionPath is BackendPath for one backend and action.
func BackendActionPath(name, action string) string {
	return "/api/backends/" + name + "/" + action
}

// Status is everything the dashboard shows.
type Status struct {
	Address  string    `json:"address"` // what to enter in Rex's Add Host…
	Ready    bool      `json:"ready"`   // sessions can be created
	Template Template  `json:"template"`
	Claude   Claude    `json:"claude"`
	Backends []Backend `json:"backends"`
	Options  Options   `json:"options"`
	Setup    Setup     `json:"setup"`
}

type Template struct {
	Name   string `json:"name"`
	Status string `json:"status"` // as Archil reports it, or "missing"
	Error  string `json:"error,omitempty"`
}

type Claude struct {
	LoggedIn   bool      `json:"logged_in"`
	LoggedInAt time.Time `json:"logged_in_at"`
}

type Options struct {
	Spares    int      `json:"spares"`
	OnClose   string   `json:"on_close"`
	KeepAwake bool     `json:"keep_awake"`
	Archil    []string `json:"archil"` // the Archil CLI command, with its profile
	StateDir  string   `json:"state_dir"`
	Reports   bool     `json:"reports"` // ^R can send problem reports
}

// Setup is how far first-run setup has come.
type Setup struct {
	Archil   bool     `json:"archil"`   // signed in to Archil
	Template string   `json:"template"` // "", missing, building, ready, or failed
	Log      []string `json:"log"`      // the end of the template build's output
	Steps    []Step   `json:"steps"`    // the template build's steps so far
	Error    string   `json:"error"`
}

// Backend is one sandbox: a session's, a spare, or the template.
type Backend struct {
	Name       string     `json:"name"`
	Spare      bool       `json:"spare"`
	Ready      bool       `json:"ready"`
	Connected  bool       `json:"connected"`
	Machine    string     `json:"machine"` // running, paused, ... as Archil reports it
	Program    string     `json:"program"` // working, blocked, done, idle, or empty if unknown
	Template   bool       `json:"template,omitempty"`
	Archived   bool       `json:"archived,omitempty"`
	ArchivedAt *time.Time `json:"archived_at,omitempty"`
	Summary    *Summary   `json:"summary,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	Sessions   []Session  `json:"sessions"`
	LastLabel  string     `json:"last_label,omitempty"` // its session's label, once closed
}

// Session is a Rex session.
type Session struct {
	SessionID string `json:"session_id"`
	Label     string `json:"label"`
}

// Summary is what Claude did in a backend, from its conversation log.
type Summary struct {
	Title        string    `json:"title,omitempty"`
	FirstPrompt  string    `json:"first_prompt,omitempty"`
	LastPrompt   string    `json:"last_prompt,omitempty"`
	LastReply    string    `json:"last_reply,omitempty"`
	CostUSD      float64   `json:"cost_usd,omitempty"`
	LinesAdded   int       `json:"lines_added,omitempty"`
	LinesRemoved int       `json:"lines_removed,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Settings are what the dashboard can change.
type Settings struct {
	Spares *int `json:"spares,omitempty"`
}

// TemplateOpen says how to reach the template from the dashboard's terminal.
type TemplateOpen struct {
	SSH     string `json:"ssh"`
	Dest    string `json:"dest"`
	Command string `json:"command"`
}

// Client talks to the status socket.
type Client struct {
	http *http.Client
}

func NewClient(sock string) *Client {
	return &Client{http: &http.Client{
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var nd net.Dialer
			return nd.DialContext(ctx, "unix", sock)
		}},
	}}
}

func (c *Client) Status() (*Status, error) {
	var st Status
	if err := c.do(http.MethodGet, StatusPath, nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// Post sends body (if not nil) and decodes the answer into out (if not nil).
func (c *Client) Post(path string, body, out any) error {
	return c.do(http.MethodPost, path, body, out)
}

func (c *Client) do(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = strings.NewReader(string(raw))
	}
	// Reading status should be quick. Actions can wait on a sandbox
	// resuming, which can take most of a minute, and abandoning one cancels
	// it on the server too, so give them longer; the server bounds each.
	timeout := 30 * time.Second
	if method != http.MethodGet {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://rex-dispatch"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var e struct{ Error string }
	_ = json.Unmarshal(raw, &e)
	if e.Error != "" {
		return errors.New(e.Error)
	}
	if resp.StatusCode >= 300 {
		if msg := strings.TrimSpace(string(raw)); msg != "" {
			return errors.New(msg)
		}
		return fmt.Errorf("%s", resp.Status)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// Step is a step of building the template.
type Step struct {
	Label   string        `json:"label"`
	Started time.Time     `json:"started"`
	Took    time.Duration `json:"took,omitempty"` // 0 until it's done
	Failed  bool          `json:"failed,omitempty"`
}

// Start asks for a new session whose Claude starts on Prompt.
// Report is a problem report, as the person wrote it.
type Report struct {
	Text string `json:"text"`
}

type Start struct {
	Prompt string `json:"prompt"`
}
