package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// First run. Before rex-dispatch can make sandboxes it needs to be signed
// in to Archil, and it needs a template. The dashboard walks the person
// through both, then through signing in to Claude.

// templateInstall runs in a new template, as root.
const templateInstall = `set -e
export DEBIAN_FRONTEND=noninteractive
echo "Installing packages…"
apt-get update -qq
apt-get install -y -qq curl ca-certificates git openssh-server sudo python3 >/dev/null
echo "Installing Rex…"
curl -fsSL https://pkgs.superlogical.com/rex/install.sh | sh -s -- --tarball --channel preview
echo "Installing Claude Code…"
curl -fsSL https://claude.ai/install.sh | bash
for f in /root/.bashrc /root/.profile; do
  grep -q "local/bin" "$f" 2>/dev/null || echo 'export PATH="$HOME/.local/bin:$PATH"' >> "$f"
done
echo "Starting the Rex server as a service…"
archil-sandbox services create rex --dir /root \
  --env HOME=/root --env USER=root --env SHELL=/bin/bash --env LANG=C.UTF-8 \
  --env PATH=/root/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  -- /usr/local/bin/rex server run >/dev/null
echo "Installed."
`

type onboarding struct {
	mu       sync.Mutex
	archil   bool   // signed in to Archil
	template string // "", missing, building, ready, failed
	log      []string
	err      string
}

func (o *onboarding) logf(format string, args ...any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.log = append(o.log, fmt.Sprintf(format, args...))
	if len(o.log) > 200 {
		o.log = o.log[len(o.log)-200:]
	}
}

func (o *onboarding) view() map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	tail := o.log
	if len(tail) > 12 {
		tail = tail[len(tail)-12:]
	}
	return map[string]any{
		"archil":   o.archil,
		"template": o.template,
		"log":      append([]string(nil), tail...),
		"error":    o.err,
	}
}

// signedIn reports whether the Archil CLI has working credentials.
func (a *ArchilProvider) signedIn(ctx context.Context) bool {
	_, err := a.run(ctx, "whoami")
	return err == nil
}

// exists reports whether a sandbox exists.
func (a *ArchilProvider) exists(ctx context.Context, name string) (bool, error) {
	_, err := a.status(ctx, name)
	if err == nil {
		return true, nil
	}
	if msg := strings.ToLower(err.Error()); strings.Contains(msg, "not found") || strings.Contains(msg, "no sandbox found") {
		return false, nil
	}
	return false, err
}

// runStreaming runs an archil command and logs each line it prints.
func (a *ArchilProvider) runStreaming(ctx context.Context, logf func(string, ...any), args ...string) error {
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

// check looks at where setup stands, and starts building the template when
// that's the next step. It reports whether everything is ready.
func (d *Dispatcher) check(ctx context.Context) bool {
	a, ok := d.mgr.prov.(*ArchilProvider)
	if !ok {
		d.mgr.SetReady()
		return true
	}
	o := d.onb
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	signed := a.signedIn(cctx)
	o.mu.Lock()
	o.archil = signed
	building := o.template == "building"
	o.mu.Unlock()
	if !signed || building {
		return false
	}
	have, err := a.exists(cctx, a.Template)
	if err != nil {
		d.log.Warn("checking for the template", "err", err)
		o.mu.Lock()
		o.err = err.Error()
		o.mu.Unlock()
		return false
	}
	if have {
		o.mu.Lock()
		o.template = "ready"
		o.mu.Unlock()
		// A template from an earlier install may already hold a Claude
		// token: use it rather than asking for another.
		if d.setup != nil && !d.setup.signedIn() {
			d.setup.adoptToken(ctx)
		}
		d.mgr.SetReady()
		return true
	}
	o.mu.Lock()
	failed := o.template == "failed"
	if !failed {
		o.template = "building"
		o.err = ""
		o.log = nil
	}
	o.mu.Unlock()
	if !failed {
		go d.buildTemplate(a)
	}
	return false
}

// buildTemplate makes the template sandbox.
func (d *Dispatcher) buildTemplate(a *ArchilProvider) {
	o := d.onb
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	fail := func(err error) {
		d.log.Error("building the template", "err", err)
		o.mu.Lock()
		o.template, o.err = "failed", err.Error()
		o.mu.Unlock()
	}
	start := time.Now()
	o.logf("Creating the sandbox %s…", a.Template)
	if _, err := a.run(ctx, "sandbox", "create", a.Template, "--vcpu-count", "4", "--mem-size-mib", "8192",
		"--idle-ttl-seconds", "1800", "-o", "json"); err != nil {
		fail(err)
		return
	}
	// A half-made template would pass for a finished one next time.
	discard := func(err error) {
		dctx, dcancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer dcancel()
		_ = a.Delete(dctx, a.Template)
		fail(err)
	}
	if err := a.runStreaming(ctx, o.logf, "sandbox", "run", a.Template, "--", "bash", "-lc", templateInstall); err != nil {
		discard(fmt.Errorf("installing in the template: %w", err))
		return
	}
	o.logf("Checking that Rex answers…")
	t := d.mgr.Template()
	if _, err := t.Acquire(ctx); err != nil {
		discard(fmt.Errorf("reaching Rex in the template: %w", err))
		return
	}
	t.ReleaseRef()
	t.stopForward()
	// Leave it running: the first forks are quicker from a template that
	// isn't busy pausing, and Archil pauses it once it's idle.
	o.logf("The template is ready (%s).", time.Since(start).Round(time.Second))
	o.mu.Lock()
	o.template = "ready"
	o.mu.Unlock()
	d.mgr.SetReady()
}

// onboard keeps checking setup until it's done.
func (d *Dispatcher) onboard(ctx context.Context) {
	for !d.check(ctx) {
		select {
		case <-ctx.Done():
			return
		case <-d.onbKick:
		case <-time.After(30 * time.Second):
		}
	}
}

// serveArchilSignedIn is called after `archil login` finishes in the
// dashboard: let ssh reach sandboxes, then go on with setup.
func (d *Dispatcher) serveArchilSignedIn(w http.ResponseWriter, r *http.Request) {
	a, ok := d.mgr.prov.(*ArchilProvider)
	if !ok {
		writeJSON(w, map[string]any{})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	if !a.signedIn(ctx) {
		writeJSON(w, map[string]any{"error": "Archil sign-in didn't finish"})
		return
	}
	if _, err := a.run(ctx, "sandbox", "ssh-config", "--install"); err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	d.onb.mu.Lock()
	if d.onb.template == "failed" {
		d.onb.template = ""
	}
	d.onb.mu.Unlock()
	select {
	case d.onbKick <- struct{}{}:
	default:
	}
	writeJSON(w, map[string]any{})
}

// serveRetryTemplate starts the template build again after a failure.
func (d *Dispatcher) serveRetryTemplate(w http.ResponseWriter, r *http.Request) {
	d.onb.mu.Lock()
	if d.onb.template == "failed" {
		d.onb.template = ""
	}
	d.onb.mu.Unlock()
	select {
	case d.onbKick <- struct{}{}:
	default:
	}
	writeJSON(w, map[string]any{})
}

var errNotReady = errors.New("rex-dispatch isn't set up yet: open the rex-dispatch session on this host to finish setting it up")
