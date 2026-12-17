// Package report sends problem reports from rex-dispatch to its maintainers,
// and is the small server that receives them.
//
// A report holds what the person wrote, rex-dispatch's version and settings,
// the state of its sandboxes, and its recent log. Nothing that says what the
// person worked on goes in: session labels, prompts, summaries and request
// payloads are left out of the log, and email addresses are masked.
package report

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"runtime"
	"runtime/debug"
	"time"
)

// Report is one problem report.
type Report struct {
	ID       string         `json:"id"`
	Time     time.Time      `json:"time"`
	Text     string         `json:"text"` // what the person wrote
	Version  string         `json:"version"`
	Platform string         `json:"platform"`
	Uptime   string         `json:"uptime"`
	Settings map[string]any `json:"settings,omitempty"`
	Template string         `json:"template,omitempty"` // the template's state
	Backends []Backend      `json:"backends,omitempty"`
	Log      []string       `json:"log,omitempty"`
}

// Backend is one sandbox, without anything about what was done in it.
type Backend struct {
	Name     string `json:"name"`
	Machine  string `json:"machine,omitempty"`
	Sessions int    `json:"sessions"`
	Spare    bool   `json:"spare,omitempty"`
	Archived bool   `json:"archived,omitempty"`
	Asleep   bool   `json:"asleep,omitempty"`
}

// Version is rex-dispatch's version, from the VCS stamp of its build.
func Version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	v := info.Main.Version
	var rev, dirty string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			if s.Value == "true" {
				dirty = "+dirty"
			}
		}
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if rev != "" {
		return fmt.Sprintf("%s (%s%s)", v, rev, dirty)
	}
	return v
}

// Platform is where rex-dispatch runs.
func Platform() string { return runtime.GOOS + "/" + runtime.GOARCH }

// NewID makes a short report ID, for the person to quote.
func NewID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "r-" + hex.EncodeToString(b[:])
}

// Send posts a report and returns the ID the server filed it under.
func Send(ctx context.Context, url string, r *Report) (string, error) {
	if url == "" {
		return "", errors.New("reports are turned off (-report-url is empty)")
	}
	body, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("sending the report: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out)
	if resp.StatusCode != http.StatusOK {
		if out.Error == "" {
			out.Error = resp.Status
		}
		return "", fmt.Errorf("sending the report: %s", out.Error)
	}
	if out.ID == "" {
		out.ID = r.ID
	}
	return out.ID, nil
}

var emailPattern = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)

// Scrub masks email addresses.
func Scrub(s string) string { return emailPattern.ReplaceAllString(s, "<email>") }
