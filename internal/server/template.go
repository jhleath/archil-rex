package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jhleath/archil-rex/internal/helper"
)

// templateClosed is called when someone leaves the template: pause it, which
// also gives forks a settled copy, and replace the spares.
func (d *Dispatcher) templateClosed() {
	s := d.claude
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s.adoptToken(ctx)
	d.mgr.templateOpen.Store(false)
	if err := d.mgr.prov.Pause(ctx, d.mgr.prov.TemplateName()); err != nil {
		d.log.Warn("pausing the template", "err", err)
	}
	d.log.Info("template changed; refreshing spares")
	d.mgr.RecycleSpares()
}

// templateStatus is the template's state as Archil reports it, asked at
// most every 15 seconds.
func (d *Dispatcher) templateStatus() (status, problem string) {
	c := &d.tplStatus
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) < 15*time.Second {
		return c.status, c.problem
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c.status, c.problem = "unknown", ""
	if got, err := d.mgr.prov.Status(ctx, d.mgr.prov.Template); err != nil {
		c.status, c.problem = "missing", err.Error()
	} else {
		c.status = got
	}
	c.at = time.Now()
	return c.status, c.problem
}

// helperBinary returns the path of a build of this program for the template
// (linux/amd64): one beside this binary, or this binary itself when it
// already is one.
func helperBinary() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		return self, nil
	}
	p := filepath.Join(filepath.Dir(self), "rex-dispatch-linux-amd64")
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("the template needs a Linux build of rex-dispatch at %s (run `make`)", p)
	}
	return p, nil
}

// installHelper copies the helper into the template when it differs.
func (d *Dispatcher) installHelper(ctx context.Context) error {
	s := d.claude
	bin, err := helperBinary()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])
	have, _ := s.sshRun(ctx, s.dest(), "sha256sum "+helper.Path+" 2>/dev/null | cut -d' ' -f1", nil)
	if strings.TrimSpace(string(have)) == want {
		return nil
	}
	d.log.Info("installing rex-dispatch helper in the template")
	_, err = s.sshRun(ctx, s.dest(), fmt.Sprintf("cat > %[1]s.new && chmod 755 %[1]s.new && mv %[1]s.new %[1]s", helper.Path), data)
	return err
}

// sshReady waits until ssh gets into a sandbox. One that was just resumed
// can leave the first try hanging long after it would answer a new one.
func sshReady(ctx context.Context, ssh, dest string) error {
	for {
		tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := exec.CommandContext(tctx, ssh, "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-T", dest, "true").Run()
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("ssh %s: %w", dest, err)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// serveTemplateOpen wakes the template and makes sure the helper is in it,
// then tells the dashboard where to ssh.
func (d *Dispatcher) serveTemplateOpen(w http.ResponseWriter, r *http.Request) {
	// Spares are copies of the template as it was: once it's open they may
	// be out of date, so a session started meanwhile is copied from the
	// template as it is then. Spares come back once it's closed.
	d.mgr.templateOpen.Store(true)
	d.mgr.RecycleSpares()
	ctx, cancel := context.WithTimeout(r.Context(), d.cfg.ConnectTimeout)
	defer cancel()
	start := time.Now()
	// The template is usually paused: resume it without asking first.
	if err := d.mgr.prov.Resume(ctx, d.mgr.prov.TemplateName()); err != nil {
		d.mgr.templateOpen.Store(false)
		d.mgr.refill()
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	woke := time.Since(start)
	if err := sshReady(ctx, d.cfg.SSH, d.mgr.prov.SSHDestination(d.mgr.prov.TemplateName())); err != nil {
		d.mgr.templateOpen.Store(false)
		d.mgr.refill()
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	if err := d.installHelper(ctx); err != nil {
		d.mgr.templateOpen.Store(false)
		d.mgr.refill()
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	d.log.Info("template open", "took", time.Since(start).Round(time.Millisecond),
		"resume", woke.Round(time.Millisecond), "first_ssh", (time.Since(start) - woke).Round(time.Millisecond))
	writeJSON(w, map[string]any{
		"ssh":     d.cfg.SSH,
		"dest":    d.mgr.prov.SSHDestination(d.mgr.prov.TemplateName()),
		"command": helper.Path + map[bool]string{true: " login", false: " template-session"}[r.URL.Query().Get("for") == "login"],
	})
}
