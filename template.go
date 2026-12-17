package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// Pressing t in the dashboard opens the template machine itself, in the
// dashboard's terminal. It is how a person customizes what every new session
// starts with: they sign in to Claude if needed, and ask Claude to install
// tools, clone repositories, and so on. When they leave, the template is
// paused and the spares are replaced with fresh forks.
//
// It runs `rex-dispatch template-session` (or `rex-dispatch login`) over ssh,
// from a copy of this program that the dispatcher installs in the template.

const (
	remoteHelper   = "/usr/local/bin/rex-dispatch"
	claudeConfig   = "/root/.claude.json"
	templatePrompt = `You are running inside the rex-dispatch *template* sandbox, an Archil sandbox that every new Rex session is forked from. Anything you install, configure, or clone here (outside /tmp) is copied into every future session's sandbox. The person opened this session to customize that starting point.

Help them set it up. Typical requests:
- Install languages and tools (apt, language installers, CLIs).
- Clone their repositories into ~/code. New sessions start in /root, so mention where repos live.
- Set up git identity and GitHub access. Every future sandbox gets a copy of any credential stored here, so recommend a fine-grained GitHub personal access token limited to the repositories they need, and set it up with ` + "`gh auth login --with-token`" + ` rather than a broad token or an SSH key for their whole account. Never print secrets back, and keep them out of shell history.
- Shell configuration, dotfiles, editor settings.

Keep the template tidy: clean package caches when you're done with a big install, and don't leave large temporary files behind, since every fork carries them. When they're finished, tell them to exit Claude (/exit, or Ctrl-D) to return to the sandboxes table; new sessions include the changes within a few seconds of that.`
)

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
func (d *Dispatcher) installHelper(ctx context.Context, s *Setup) error {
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
	have, _ := s.sshRun(ctx, s.dest(), "sha256sum "+remoteHelper+" 2>/dev/null | cut -d' ' -f1", nil)
	if strings.TrimSpace(string(have)) == want {
		return nil
	}
	d.log.Info("installing rex-dispatch helper in the template")
	_, err = s.sshRun(ctx, s.dest(), fmt.Sprintf("cat > %[1]s.new && chmod 755 %[1]s.new && mv %[1]s.new %[1]s", remoteHelper), data)
	return err
}

// serveTemplateOpen wakes the template and makes sure the helper is in it,
// then tells the dashboard where to ssh.
func (d *Dispatcher) serveTemplateOpen(s *Setup) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), d.cfg.ConnectTimeout)
		defer cancel()
		if err := d.mgr.prov.Wake(ctx, d.mgr.prov.TemplateName()); err != nil {
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		if err := d.installHelper(ctx, s); err != nil {
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{
			"ssh":     d.cfg.SSH,
			"dest":    d.mgr.prov.SSHDestination(d.mgr.prov.TemplateName()),
			"command": remoteHelper + map[bool]string{true: " login", false: " template-session"}[r.URL.Query().Get("for") == "login"],
		})
	}
}

// runTemplateSession is `rex-dispatch template-session`, run inside the
// template: sign in to Claude if needed, then open Claude to customize the
// template.
func runTemplateSession(args []string) int {
	fmt.Print(bannerText())
	fmt.Print("  " + sBold + "The template." + sOff + " Changes you make here are copied into every new session.\n\n")
	if os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		if tok := readInstalledToken(); tok != "" {
			os.Setenv("CLAUDE_CODE_OAUTH_TOKEN", tok)
		}
	}
	for os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		tok, err := templateLogin()
		if errors.Is(err, errStopped) {
			return 1
		}
		if err != nil {
			fmt.Printf("\n\x1b[31m%v\x1b[0m\nLet's try again.\n\n", err)
			time.Sleep(time.Second)
			continue
		}
		if err := installToken(tok); err != nil {
			fmt.Printf("\x1b[31mSaving the token: %v\x1b[0m\n", err)
			return 1
		}
		os.Setenv("CLAUDE_CODE_OAUTH_TOKEN", tok)
		fmt.Print("\x1b[32m✓ Signed in.\x1b[0m New sessions will start signed in too.\n\n")
	}
	if err := answerFirstRunLocal(); err != nil {
		fmt.Printf("Couldn't pre-answer Claude's first-run questions: %v\n", err)
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		claude = "/root/.local/bin/claude"
	}
	argv := []string{"claude", "--append-system-prompt", templatePrompt}
	if err := syscall.Exec(claude, argv, os.Environ()); err != nil {
		fmt.Printf("Starting Claude: %v\n", err)
		return 1
	}
	return 0
}

var errStopped = errors.New("stopped")

// runLogin is `rex-dispatch login`, run inside the template from the settings
// tab: sign in to Claude (again), and save the token for every sandbox.
func runLogin(args []string) int {
	fmt.Print(bannerText())
	if readInstalledToken() != "" {
		fmt.Print("  You're signed in to Claude. Signing in again replaces the token every sandbox uses.\n\n")
	}
	for {
		tok, err := templateLogin()
		if errors.Is(err, errStopped) {
			return 1
		}
		if err != nil {
			fmt.Printf("\n\x1b[31m%v\x1b[0m\nLet's try again.\n\n", err)
			time.Sleep(time.Second)
			continue
		}
		if err := installToken(tok); err != nil {
			fmt.Printf("\x1b[31mSaving the token: %v\x1b[0m\n", err)
			time.Sleep(3 * time.Second)
			return 1
		}
		_ = answerFirstRunLocal()
		fmt.Print("\n  \x1b[32m✓ Signed in.\x1b[0m New sessions start signed in, and open ones get the new token.\n")
		time.Sleep(2 * time.Second)
		return 0
	}
}

func readInstalledToken() string {
	raw, err := os.ReadFile(tokenProfilePath)
	if err != nil {
		return ""
	}
	return tokenPattern.FindString(string(raw))
}

func installToken(tok string) error {
	script := fmt.Sprintf("# Written by rex-dispatch: Claude Code's long-lived token.\nexport CLAUDE_CODE_OAUTH_TOKEN=%s\n", tok)
	if err := os.MkdirAll(filepath.Dir(tokenProfilePath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(tokenProfilePath, []byte(script), 0o600)
}

// templateLogin runs `claude setup-token` in a wide pseudo-terminal of its
// own, so its link and token come out on one line each, and asks the person
// for the code in plain text.
func templateLogin() (string, error) {
	fmt.Print("First, sign in to Claude. This makes a long-lived token for your sandboxes.\n\n")
	cmd := exec.Command("claude", "setup-token")
	cmd.Env = os.Environ()
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 4000, Rows: 50})
	if err != nil {
		return "", fmt.Errorf("starting claude setup-token: %w", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		f.Close()
	}()

	var outMu sync.Mutex
	var outBuf bytes.Buffer
	text := func() string {
		outMu.Lock()
		defer outMu.Unlock()
		return outBuf.String()
	}
	chunks := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				outMu.Lock()
				outBuf.Write(buf[:n])
				outMu.Unlock()
				select {
				case chunks <- struct{}{}:
				default:
				}
			}
			if err != nil {
				close(done)
				return
			}
		}
	}()
	waitFor := func(match func(string) string, timeout time.Duration) (string, error) {
		deadline := time.After(timeout)
		for {
			if v := match(text()); v != "" {
				return v, nil
			}
			select {
			case <-chunks:
			case <-done:
				if v := match(text()); v != "" {
					return v, nil
				}
				return "", errors.New("claude setup-token exited: " + screenTail(text(), 300))
			case <-deadline:
				return "", errors.New("timed out waiting for claude setup-token")
			}
		}
	}

	link, err := waitFor(func(s string) string { return oauthURLPattern.FindString(s) }, time.Minute)
	if err != nil {
		return "", err
	}
	fmt.Printf("  1. Open this link (⌘-click it) and sign in:\n\n     \x1b[4m%s\x1b[0m\n\n", link)
	fmt.Print("  2. Paste the code it shows you here (or q to stop): ")
	code, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return "", err
	}
	code = strings.TrimSpace(code)
	if code == "q" || code == "Q" {
		return "", errStopped
	}
	if code == "" {
		return "", errors.New("no code entered")
	}
	// Type the code, pause, then press Enter: Claude would take a burst of
	// input as a paste and swallow the Enter.
	_, _ = io.WriteString(f, code)
	time.Sleep(500 * time.Millisecond)
	_, _ = io.WriteString(f, "\r")
	fmt.Print("\n  Checking…\n")

	result, err := waitFor(func(s string) string {
		plain := strings.Join(strings.Fields(ansiPattern.ReplaceAllString(s, " ")), " ")
		if i := strings.LastIndex(plain, "OAuth error:"); i >= 0 {
			msg := plain[i:]
			if j := strings.Index(msg, " Press Enter"); j >= 0 {
				msg = msg[:j]
			}
			return "error:" + msg
		}
		if t := tokenPattern.FindString(ansiPattern.ReplaceAllString(s, "")); t != "" {
			return "token:" + t
		}
		return ""
	}, 2*time.Minute)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(result, "error:") {
		return "", errors.New(strings.TrimPrefix(result, "error:"))
	}
	return strings.TrimPrefix(result, "token:"), nil
}

// claudeFirstRun answers Claude's first-run questions in a ~/.claude.json and
// trusts the folder sessions start in.
func claudeFirstRun(raw []byte) ([]byte, error) {
	cfg := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, err
		}
	}
	cfg["hasCompletedOnboarding"] = true
	if _, ok := cfg["theme"]; !ok {
		cfg["theme"] = "dark"
	}
	projects, _ := cfg["projects"].(map[string]any)
	if projects == nil {
		projects = map[string]any{}
	}
	home, _ := projects["/root"].(map[string]any)
	if home == nil {
		home = map[string]any{}
	}
	home["hasTrustDialogAccepted"] = true
	projects["/root"] = home
	cfg["projects"] = projects
	return json.MarshalIndent(cfg, "", "  ")
}

func answerFirstRunLocal() error {
	raw, err := os.ReadFile(claudeConfig)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	out, err := claudeFirstRun(raw)
	if err != nil {
		return err
	}
	tmp := claudeConfig + ".rex-dispatch"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, claudeConfig)
}
