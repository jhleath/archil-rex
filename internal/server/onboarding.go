package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
	"github.com/jhleath/archil-rex/internal/archil"
)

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

func (o *onboarding) view() api.Setup {
	o.mu.Lock()
	defer o.mu.Unlock()
	tail := o.log
	if len(tail) > 12 {
		tail = tail[len(tail)-12:]
	}
	return api.Setup{Archil: o.archil, Template: o.template, Log: append([]string(nil), tail...), Error: o.err}
}

// check looks at where setup stands, and starts building the template when
// that's the next step. It reports whether everything is ready.
func (d *Dispatcher) check(ctx context.Context) bool {
	a := d.mgr.prov
	o := d.onb
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	signed := a.SignedIn(cctx)
	o.mu.Lock()
	o.archil = signed
	building := o.template == "building"
	o.mu.Unlock()
	if !signed || building {
		return false
	}
	have, err := a.Exists(cctx, a.Template)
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
		if d.claude != nil && !d.claude.signedIn() {
			d.claude.adoptToken(ctx)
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
func (d *Dispatcher) buildTemplate(a *archil.Client) {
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
	if _, err := a.Run(ctx, "sandbox", "create", a.Template, "--vcpu-count", "4", "--mem-size-mib", "8192",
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
	if err := a.RunStreaming(ctx, o.logf, "sandbox", "run", a.Template, "--", "bash", "-lc", templateInstall); err != nil {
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
	// Forks of a paused sandbox take seconds; forking a running one makes
	// Archil pause it first, which takes much longer.
	o.logf("Pausing the template, so copies of it are quick…")
	if err := a.Pause(ctx, a.Template); err != nil {
		d.log.Warn("pausing the template", "err", err)
	}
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
	a := d.mgr.prov
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	if !a.SignedIn(ctx) {
		writeJSON(w, map[string]any{"error": "Archil sign-in didn't finish"})
		return
	}
	if _, err := a.Run(ctx, "sandbox", "ssh-config", "--install"); err != nil {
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
