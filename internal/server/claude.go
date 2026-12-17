package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jhleath/archil-rex/internal/helper"
)

// setupState is what STATE_DIR/setup.json holds.
type setupState struct {
	Token      string    `json:"token,omitempty"`
	LoggedInAt time.Time `json:"logged_in_at,omitempty"`
}

// Claude keeps the long-lived Claude token that every sandbox starts with.
// People sign in inside the template (see package helper); the dispatcher
// takes the token from there, keeps a copy, and gives it to sandboxes made
// before the sign-in.
type Claude struct {
	d   *Dispatcher
	ssh string

	mu    sync.Mutex
	saved setupState
}

func newClaude(d *Dispatcher) *Claude {
	s := &Claude{d: d, ssh: d.cfg.SSH}
	if raw, err := os.ReadFile(s.path()); err == nil {
		_ = json.Unmarshal(raw, &s.saved)
	}
	return s
}

func (s *Claude) path() string { return filepath.Join(s.d.cfg.StateDir, "setup.json") }

func (s *Claude) saveLocked() {
	raw, _ := json.MarshalIndent(s.saved, "", "  ")
	_ = os.WriteFile(s.path(), raw, 0o600)
}

func (s *Claude) template() string { return s.d.mgr.prov.TemplateName() }

func (s *Claude) dest() string { return s.d.mgr.prov.SSHDestination(s.template()) }

// sshRun runs a command on a machine over ssh, with optional input.
func (s *Claude) sshRun(ctx context.Context, dest, command string, stdin []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, s.ssh, "-o", "BatchMode=yes", "-T", dest, command)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("ssh %s: %v: %s", dest, err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

func (s *Claude) serveLogout(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	if err := s.d.mgr.prov.Wake(ctx, s.template()); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if _, err := s.sshRun(ctx, s.dest(), "rm -f "+helper.TokenProfilePath, nil); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	s.mu.Lock()
	s.saved = setupState{}
	s.saveLocked()
	s.mu.Unlock()
	s.d.mgr.RecycleSpares()
	writeJSON(w, map[string]any{"ok": true})
}

// answerFirstRun marks Claude's onboarding done and trusts the home folder,
// where sessions start, so that a new session opens straight into Claude.
func (s *Claude) answerFirstRun(ctx context.Context, dest string) error {
	raw, _ := s.sshRun(ctx, dest, "cat ~/.claude.json 2>/dev/null", nil)
	out, err := helper.FirstRun(raw)
	if err != nil {
		return fmt.Errorf("~/.claude.json: %w", err)
	}
	_, err = s.sshRun(ctx, dest, "umask 077 && cat > ~/.claude.json.rex-dispatch && mv ~/.claude.json.rex-dispatch ~/.claude.json", out)
	return err
}

// adoptToken picks up a token saved in the template by `rex-dispatch login`
// or in the template, and gives it to the sandboxes that are open.
func (s *Claude) adoptToken(ctx context.Context) {
	out, _ := s.sshRun(ctx, s.dest(), "cat "+helper.TokenProfilePath+" 2>/dev/null", nil)
	tok := helper.TokenPattern.FindString(string(out))
	s.mu.Lock()
	same := tok == s.saved.Token
	if tok != "" && !same {
		s.saved = setupState{Token: tok, LoggedInAt: time.Now().UTC()}
		s.saveLocked()
	}
	s.mu.Unlock()
	if tok == "" || same {
		return
	}
	s.d.log.Info("claude signed in from the template")
	script := fmt.Sprintf("# Written by rex-dispatch: Claude Code's long-lived token.\nexport CLAUDE_CODE_OAUTH_TOKEN=%s\n", tok)
	s.d.mgr.PushToBackends(func(ctx context.Context, dest string) error {
		_, err := s.sshRun(ctx, dest, "umask 077 && mkdir -p /etc/profile.d && cat > "+helper.TokenProfilePath, []byte(script))
		if err == nil {
			err = s.answerFirstRun(ctx, dest)
		}
		return err
	})
}

func (s *Claude) status() (bool, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saved.Token != "", s.saved.LoggedInAt
}

func (s *Claude) signedIn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saved.Token != ""
}
