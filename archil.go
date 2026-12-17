package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Provider creates and manages the machines that back sessions. Each backend
// is a machine running a Rex server that can be reached over ssh.
type Provider interface {
	// Fork creates a new backend called name from the template.
	Fork(ctx context.Context, name string) error
	// Wake makes sure the backend is running, resuming it if it is paused.
	Wake(ctx context.Context, name string) error
	// Pause pauses the backend, keeping its memory and disk.
	Pause(ctx context.Context, name string) error
	// Delete deletes the backend permanently.
	Delete(ctx context.Context, name string) error
	// SSHDestination is the ssh destination that reaches the backend.
	SSHDestination(name string) string
	// TemplateName is the machine new backends are forked from.
	TemplateName() string
	// Statuses reports every machine's status, such as running or paused,
	// by name.
	Statuses(ctx context.Context) (map[string]string, error)
}

// ArchilProvider manages Archil sandboxes with the archil CLI. Each backend is
// a fork of a template sandbox that runs a Rex server as a service. Sandboxes
// are reached over ssh as <name>.archil, which `archil sandbox ssh-config
// --install` sets up.
type ArchilProvider struct {
	CLI      string // path to the archil CLI
	Profile  string // optional Archil profile
	Template string // template sandbox to fork

	forkMu sync.Mutex // one fork of the template at a time
}

func (a *ArchilProvider) run(ctx context.Context, args ...string) ([]byte, error) {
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
func (a *ArchilProvider) Fork(ctx context.Context, name string) error {
	a.forkMu.Lock()
	defer a.forkMu.Unlock()
	for {
		_, err := a.run(ctx, "sandbox", "fork", a.Template, name, "-o", "json")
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

func (a *ArchilProvider) status(ctx context.Context, name string) (string, error) {
	out, err := a.run(ctx, "sandbox", "get", name, "-o", "json")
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

func (a *ArchilProvider) Wake(ctx context.Context, name string) error {
	st, err := a.status(ctx, name)
	if err != nil {
		return err
	}
	switch st {
	case "running":
		return nil
	case "paused", "pausing":
		_, err = a.run(ctx, "sandbox", "resume", name, "-o", "json")
	case "stopped", "stopping":
		_, err = a.run(ctx, "sandbox", "start", name, "--yes", "-o", "json")
	default:
		_, err = a.run(ctx, "sandbox", "wait", name, "-o", "json")
	}
	return err
}

func (a *ArchilProvider) Pause(ctx context.Context, name string) error {
	st, err := a.status(ctx, name)
	if err == nil && (st == "paused" || st == "pausing" || st == "stopped") {
		return nil
	}
	_, err = a.run(ctx, "sandbox", "pause", name, "-o", "json")
	return err
}

func (a *ArchilProvider) Delete(ctx context.Context, name string) error {
	// A running sandbox has to be stopped before it can be deleted.
	if st, err := a.status(ctx, name); err == nil && st != "stopped" {
		if _, err := a.run(ctx, "sandbox", "stop", name, "-o", "json"); err != nil {
			return err
		}
	}
	_, err := a.run(ctx, "sandbox", "delete", name, "-o", "json")
	return err
}

func (a *ArchilProvider) SSHDestination(name string) string {
	return name + ".archil"
}

func (a *ArchilProvider) TemplateName() string { return a.Template }

func (a *ArchilProvider) Statuses(ctx context.Context) (map[string]string, error) {
	out, err := a.run(ctx, "sandbox", "list", "-o", "json")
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
