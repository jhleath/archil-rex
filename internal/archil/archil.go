// Package archil runs the Archil CLI: it forks, wakes, pauses and deletes
// sandboxes, and reports on them.
package archil

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Client manages Archil sandboxes with the archil CLI. Each backend is
// a fork of a template sandbox that runs a Rex server as a service. Sandboxes
// are reached over ssh as <name>.archil, which `archil sandbox ssh-config
// --install` sets up.
type Client struct {
	CLI      string // path to the archil CLI
	Profile  string // optional Archil profile
	Template string // template sandbox to fork

	forkMu sync.Mutex // one fork of the template at a time
}

func (a *Client) Run(ctx context.Context, args ...string) ([]byte, error) {
	if a.Profile != "" {
		args = append([]string{"--profile", a.Profile}, args...)
	}
	cmd := exec.CommandContext(ctx, a.CLI, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("archil %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// Fork copies the template. The template can be running or paused, but not
// in between (pausing, resuming, or mid-fork), so wait that out.
func (a *Client) Fork(ctx context.Context, name string) error {
	return a.ForkFrom(ctx, a.Template, name)
}

// ForkFrom copies the sandbox src as a new sandbox. Archil pauses a running
// src while it copies it, and waits for one that's pausing.
func (a *Client) ForkFrom(ctx context.Context, src, name string) error {
	a.forkMu.Lock()
	defer a.forkMu.Unlock()
	for {
		_, err := a.Run(ctx, "sandbox", "fork", src, name, "-o", "json")
		if err == nil || !strings.Contains(err.Error(), "while it is") {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

func (a *Client) Status(ctx context.Context, name string) (string, error) {
	out, err := a.Run(ctx, "sandbox", "get", name, "-o", "json")
	if err != nil {
		return "", err
	}
	var s struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(out, &s); err != nil {
		return "", fmt.Errorf("archil sandbox get %s: %v", name, err)
	}
	return s.Status, nil
}

func (a *Client) Wake(ctx context.Context, name string) error {
	st, err := a.Status(ctx, name)
	if err != nil {
		return err
	}
	switch st {
	case "running":
		return nil
	case "paused", "pausing":
		_, err = a.Run(ctx, "sandbox", "resume", name, "-o", "json")
	case "stopped", "stopping":
		_, err = a.Run(ctx, "sandbox", "start", name, "--yes", "-o", "json")
	default:
		_, err = a.Run(ctx, "sandbox", "wait", name, "-o", "json")
	}
	return err
}

// Resume resumes a sandbox that is known to be paused, without asking for
// its status first. If it wasn't paused after all, it falls back to Wake.
func (a *Client) Resume(ctx context.Context, name string) error {
	if _, err := a.Run(ctx, "sandbox", "resume", name, "-o", "json"); err != nil {
		if ctx.Err() != nil {
			return err
		}
		return a.Wake(ctx, name)
	}
	return nil
}

func (a *Client) Pause(ctx context.Context, name string) error {
	st, err := a.Status(ctx, name)
	if err == nil && (st == "paused" || st == "pausing" || st == "stopped") {
		return nil
	}
	_, err = a.Run(ctx, "sandbox", "pause", name, "-o", "json")
	return err
}

func (a *Client) Delete(ctx context.Context, name string) error {
	// A running sandbox has to be stopped before it can be deleted.
	if st, err := a.Status(ctx, name); err == nil && st != "stopped" {
		if _, err := a.Run(ctx, "sandbox", "stop", name, "-o", "json"); err != nil {
			return err
		}
	}
	_, err := a.Run(ctx, "sandbox", "delete", name, "-o", "json")
	return err
}

func (a *Client) SSHDestination(name string) string {
	return name + ".archil"
}

func (a *Client) TemplateName() string { return a.Template }

func (a *Client) Statuses(ctx context.Context) (map[string]string, error) {
	out, err := a.Run(ctx, "sandbox", "list", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, err
	}
	st := make(map[string]string, len(list))
	for _, s := range list {
		st[s.Name] = s.Status
	}
	return st, nil
}

// signedIn reports whether the Archil CLI has working credentials.
func (a *Client) SignedIn(ctx context.Context) bool {
	_, err := a.Run(ctx, "whoami")
	return err == nil
}

// exists reports whether a sandbox exists.
func (a *Client) Exists(ctx context.Context, name string) (bool, error) {
	_, err := a.Status(ctx, name)
	if err == nil {
		return true, nil
	}
	if msg := strings.ToLower(err.Error()); strings.Contains(msg, "not found") || strings.Contains(msg, "no sandbox found") {
		return false, nil
	}
	return false, err
}

// runStreaming runs an archil command and logs each line it prints.
func (a *Client) RunStreaming(ctx context.Context, logf func(string, ...any), args ...string) error {
	if a.Profile != "" {
		args = append([]string{"--profile", a.Profile}, args...)
	}
	cmd := exec.CommandContext(ctx, a.CLI, args...)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			if line := strings.TrimSpace(ansiPattern.ReplaceAllString(sc.Text(), "")); line != "" {
				logf("  %s", line)
			}
		}
		close(done)
	}()
	err := cmd.Wait()
	pw.Close()
	<-done
	return err
}

// ansiPattern matches terminal escape sequences, to strip from CLI output.
var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;?<>=]*[a-zA-Z~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[=>()][0-9A-Za-z]?`)

// Command is the CLI to run, with the profile if one was chosen.
func (a *Client) Command() []string {
	if a.Profile != "" {
		return []string{a.CLI, "--profile", a.Profile}
	}
	return []string{a.CLI}
}
