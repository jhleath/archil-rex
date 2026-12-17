package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
	"github.com/jhleath/archil-rex/internal/archil"
)

// templateInstall runs in a new template, as root. From the template image
// (images/template) everything is installed already, and it only starts Rex.
const templateInstall = `set -e
export DEBIAN_FRONTEND=noninteractive
if ! command -v rex >/dev/null || [ ! -x /root/.local/bin/claude ]; then
  echo "::step Installing packages"
  apt-get update -qq
  apt-get install -y -qq --no-install-recommends curl ca-certificates git openssh-server sudo python3 >/dev/null
  echo "::step Installing Rex"
  curl -fsSL https://pkgs.superlogical.com/rex/install.sh | sh -s -- --tarball --channel preview
  echo "::step Installing Claude Code"
  curl -fsSL https://claude.ai/install.sh | bash
  for f in /root/.bashrc /root/.profile; do
    grep -q "local/bin" "$f" 2>/dev/null || echo 'export PATH="$HOME/.local/bin:$PATH"' >> "$f"
  done
fi
` + dnsRepair + `
echo "::step Starting Rex"
archil-sandbox services create rex --dir /root \
  --env HOME=/root --env USER=root --env SHELL=/bin/bash --env LANG=C.UTF-8 \
  --env PATH=/root/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  -- /usr/local/bin/rex server run >/dev/null
`

// dnsRepair puts back a plain /etc/resolv.conf when something installed in
// the sandbox (systemd-resolved, usually, pulled in by another package) has
// replaced it with a link to a file that only exists while systemd runs.
// Archil sandboxes don't run systemd, so without this nothing resolves.
const dnsRepair = `if [ -L /etc/resolv.conf ] && [ ! -e /etc/resolv.conf ]; then
  rm -f /etc/resolv.conf
  printf 'nameserver 8.8.8.8\nnameserver 1.1.1.1\n' > /etc/resolv.conf
fi`

type onboarding struct {
	mu       sync.Mutex
	archil   bool   // signed in to Archil
	template string // "", missing, building, ready, failed
	log      []string
	steps    []api.Step
	err      string
}

func (o *onboarding) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if label, ok := strings.CutPrefix(line, "::step "); ok {
		o.step(label)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.log = append(o.log, line)
	if len(o.log) > 200 {
		o.log = o.log[len(o.log)-200:]
	}
}

// step starts a step of the build, finishing the one before.
func (o *onboarding) step(label string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.endStepLocked(false)
	o.steps = append(o.steps, api.Step{Label: label, Started: time.Now()})
	o.log = nil
}

func (o *onboarding) endStepLocked(failed bool) {
	if n := len(o.steps); n > 0 && o.steps[n-1].Took == 0 {
		o.steps[n-1].Took = max(time.Since(o.steps[n-1].Started), time.Millisecond)
		o.steps[n-1].Failed = failed
	}
}

func (o *onboarding) view() api.Setup {
	o.mu.Lock()
	defer o.mu.Unlock()
	tail := o.log
	if len(tail) > 12 {
		tail = tail[len(tail)-12:]
	}
	return api.Setup{Archil: o.archil, Template: o.template, Log: append([]string(nil), tail...), Error: o.err,
		Steps: append([]api.Step(nil), o.steps...)}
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
		o.log, o.steps = nil, nil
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
		o.endStepLocked(true)
		o.template, o.err = "failed", err.Error()
		o.mu.Unlock()
	}
	o.step("Creating the sandbox " + a.Template)
	create := []string{"sandbox", "create", a.Template, "--vcpu-count", "4", "--mem-size-mib", "8192",
		"--idle-ttl-seconds", "1800", "-o", "json"}
	var err error
	if img := d.cfg.TemplateImage; img != "" {
		if _, err = a.Run(ctx, append(create, "--base-image", img)...); err != nil {
			// Installing everything takes minutes longer, but works anywhere.
			d.log.Warn("starting the template from its image; installing instead", "image", img, "err", err)
			_ = a.Delete(ctx, a.Template)
		}
	}
	if d.cfg.TemplateImage == "" || err != nil {
		if _, err := a.Run(ctx, create...); err != nil {
			fail(err)
			return
		}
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
	o.step("Checking that Rex answers")
	t := d.mgr.Template()
	if _, err := t.Acquire(ctx); err != nil {
		discard(fmt.Errorf("reaching Rex in the template: %w", err))
		return
	}
	t.ReleaseRef()
	t.stopForward()
	// Forks of a paused sandbox take seconds; forking a running one makes
	// Archil pause it first, which takes much longer.
	o.step("Pausing it, so copies are quick")
	if err := a.Pause(ctx, a.Template); err != nil {
		d.log.Warn("pausing the template", "err", err)
	}
	o.mu.Lock()
	o.endStepLocked(false)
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
