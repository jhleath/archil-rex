package main

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The setup page logs Claude Code in once, in the template, so that every
// session starts logged in. It runs `claude setup-token` in the template,
// which makes a long-lived token meant for machines like these, and shows
// its sign-in link as a button. When the browser's sign-in redirect comes
// back to localhost, the page's machine forwards it into the template so that
// sign-in finishes by itself; otherwise the person pastes the code the
// sign-in page shows. The token is then set for every login shell in the
// template, and Claude's first-run questions are answered.

//go:embed setup.html
var setupHTML []byte

const tokenProfilePath = "/etc/profile.d/claude-code-token.sh"

var (
	oauthURLPattern = regexp.MustCompile(`https://claude\.(?:ai|com)/[^\s\x07\x1b"']+`)
	tokenPattern    = regexp.MustCompile(`sk-ant-oat[0-9]{2}-[A-Za-z0-9_\-]{20,}`)
	ansiPattern     = regexp.MustCompile(`\x1b\[[0-9;?<>=]*[a-zA-Z~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[=>()][0-9A-Za-z]?`)
)

type setupState struct {
	Token      string    `json:"token,omitempty"`
	LoggedInAt time.Time `json:"logged_in_at,omitempty"`
}

type Setup struct {
	d   *Dispatcher
	ssh string

	mu     sync.Mutex
	saved  setupState
	login  *loginFlow
	tplSt  string
	tplAt  time.Time
	tplErr string
}

type loginFlow struct {
	State   string `json:"state"` // starting, waiting, finishing, done, error
	URL     string `json:"url,omitempty"`
	Error   string `json:"error,omitempty"`
	Forward bool   `json:"forward"` // the sign-in redirect is forwarded into the template
	// CodeSent is set once a pasted code was typed into Claude; Output then
	// shows what Claude printed, so a rejected code isn't silent.
	CodeSent bool   `json:"code_sent"`
	Output   string `json:"output,omitempty"`

	cancel  context.CancelFunc
	stdin   io.WriteCloser
	started time.Time
}

func newSetup(d *Dispatcher) *Setup {
	s := &Setup{d: d, ssh: d.cfg.SSH}
	if raw, err := os.ReadFile(s.path()); err == nil {
		_ = json.Unmarshal(raw, &s.saved)
	}
	return s
}

func (s *Setup) path() string { return filepath.Join(s.d.cfg.StateDir, "setup.json") }

func (s *Setup) saveLocked() {
	raw, _ := json.MarshalIndent(s.saved, "", "  ")
	_ = os.WriteFile(s.path(), raw, 0o600)
}

func (s *Setup) template() string { return s.d.mgr.prov.TemplateName() }

func (s *Setup) dest() string { return s.d.mgr.prov.SSHDestination(s.template()) }

// sshRun runs a command on a machine over ssh, with optional input.
func (s *Setup) sshRun(ctx context.Context, dest, command string, stdin []byte) ([]byte, error) {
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

func (s *Setup) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(setupHTML)
	})
	mux.HandleFunc("GET /api/status", s.serveStatus)
	mux.HandleFunc("POST /api/login", s.serveLogin)
	mux.HandleFunc("POST /api/login/code", s.serveCode)
	mux.HandleFunc("POST /api/login/cancel", s.serveCancel)
	mux.HandleFunc("POST /api/logout", s.serveLogout)
	return guardLocal(mux)
}

// guardLocal refuses requests made by other web pages. The page itself is
// served on a local address, but any site the person visits could otherwise
// post to it.
func guardLocal(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			if o := r.Header.Get("Origin"); o != "" && !sameHost(o, r.Host) {
				http.Error(w, "cross-origin request refused", http.StatusForbidden)
				return
			}
			if r.Header.Get("Content-Type") != "application/json" {
				http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

func sameHost(origin, host string) bool {
	u, err := url.Parse(origin)
	return err == nil && u.Host == host
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Setup) templateStatus() (string, string) {
	s.mu.Lock()
	fresh := time.Since(s.tplAt) < 15*time.Second
	st, e := s.tplSt, s.tplErr
	s.mu.Unlock()
	if fresh {
		return st, e
	}
	st, e = "unknown", ""
	if ap, ok := s.d.mgr.prov.(*ArchilProvider); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		got, err := ap.status(ctx, ap.Template)
		cancel()
		if err != nil {
			st, e = "missing", err.Error()
		} else {
			st = got
		}
	}
	s.mu.Lock()
	s.tplSt, s.tplErr, s.tplAt = st, e, time.Now()
	s.mu.Unlock()
	return st, e
}

func (s *Setup) serveStatus(w http.ResponseWriter, r *http.Request) {
	tst, terr := s.templateStatus()
	s.mu.Lock()
	var login *loginFlow
	if s.login != nil {
		cp := *s.login
		login = &cp
	}
	loggedIn := s.saved.Token != ""
	at := s.saved.LoggedInAt
	s.mu.Unlock()
	writeJSON(w, map[string]any{
		"socket":   s.d.cfg.Listen,
		"template": map[string]any{"name": s.template(), "status": tst, "error": terr},
		"claude":   map[string]any{"logged_in": loggedIn, "logged_in_at": at},
		"login":    login,
		"backends": s.d.mgr.Snapshot(),
		"setup":    s.d.onb.view(),
		"ready":    s.d.mgr.Ready(),
		"options":  map[string]any{"archil": s.archilCommand(), "spares": s.d.mgr.SpareCount(), "http": s.d.cfg.HTTP, "state_dir": s.d.cfg.StateDir, "on_close": s.d.cfg.OnClose, "keep_awake": s.d.cfg.KeepAwake},
	})
}

func (s *Setup) serveLogin(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.login != nil && (s.login.State == "starting" || s.login.State == "waiting" || s.login.State == "finishing") {
		s.mu.Unlock()
		writeJSON(w, map[string]any{"ok": true})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	flow := &loginFlow{State: "starting", cancel: cancel, started: time.Now()}
	s.login = flow
	s.mu.Unlock()
	go s.runLogin(ctx, flow)
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Setup) serveCode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil || strings.TrimSpace(body.Code) == "" {
		http.Error(w, "missing code", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	flow := s.login
	s.mu.Unlock()
	if flow == nil || flow.stdin == nil || flow.State != "waiting" {
		http.Error(w, "no sign-in is waiting for a code", http.StatusConflict)
		return
	}
	// Claude treats a burst of input as a paste, which would swallow the
	// Enter key. Type the code, pause, then press Enter.
	if _, err := io.WriteString(flow.stdin, strings.TrimSpace(body.Code)); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := io.WriteString(flow.stdin, "\r"); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.setFlow(flow, func(f *loginFlow) { f.CodeSent = true })
	s.d.log.Info("sign-in code sent to claude")
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Setup) serveCancel(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	flow := s.login
	s.login = nil
	s.mu.Unlock()
	if flow != nil {
		flow.cancel()
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Setup) serveLogout(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	if err := s.d.mgr.prov.Wake(ctx, s.template()); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if _, err := s.sshRun(ctx, s.dest(), "rm -f "+tokenProfilePath, nil); err != nil {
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

func (s *Setup) setFlow(flow *loginFlow, f func(*loginFlow)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(flow)
}

func (s *Setup) runLogin(ctx context.Context, flow *loginFlow) {
	defer flow.cancel()
	fail := func(err error) {
		s.d.log.Warn("claude sign-in failed", "err", err)
		s.setFlow(flow, func(f *loginFlow) { f.State, f.Error = "error", err.Error() })
	}
	if err := s.d.mgr.prov.Wake(ctx, s.template()); err != nil {
		fail(fmt.Errorf("waking the template: %w", err))
		return
	}
	before, _ := s.listeningPorts(ctx)

	// A wide terminal keeps the link and the token on one line each.
	cmd := exec.CommandContext(ctx, s.ssh, "-tt", "-o", "BatchMode=yes", s.dest(),
		"bash -lc 'stty cols 4000 rows 50 2>/dev/null; exec claude setup-token'")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		fail(err)
		return
	}
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		fail(err)
		return
	}
	s.setFlow(flow, func(f *loginFlow) { f.stdin = stdin })
	exited := make(chan error, 1)
	go func() {
		exited <- cmd.Wait()
		pw.Close()
	}()

	var mu sync.Mutex
	var out bytes.Buffer
	found := make(chan string, 1)
	token := make(chan string, 1)
	rejected := make(chan string, 1)
	go func() {
		r := bufio.NewReader(pr)
		buf := make([]byte, 32<<10)
		sentURL := false
		for {
			n, err := r.Read(buf)
			if n > 0 {
				mu.Lock()
				out.Write(buf[:n])
				if out.Len() > 1<<20 {
					out.Next(out.Len() - (1 << 20))
				}
				text := out.String()
				mu.Unlock()
				if !sentURL {
					if u := oauthURLPattern.FindString(text); u != "" {
						sentURL = true
						found <- u
					}
				}
				s.mu.Lock()
				if flow.CodeSent {
					flow.Output = screenTail(text, 300)
				}
				s.mu.Unlock()
				// A rejected code leaves Claude asking to start over with a new
				// link, so end this attempt.
				plain := strings.Join(strings.Fields(ansiPattern.ReplaceAllString(text, " ")), " ")
				if i := strings.LastIndex(plain, "OAuth error:"); i >= 0 {
					msg := plain[i:]
					if j := strings.Index(msg, " Press Enter"); j >= 0 {
						msg = msg[:j]
					}
					select {
					case rejected <- msg:
					default:
					}
				}
				if t := tokenPattern.FindString(ansiPattern.ReplaceAllString(text, "")); t != "" {
					select {
					case token <- t:
					default:
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	var forwards []*exec.Cmd
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, f := range forwards {
			if f.Process != nil {
				_ = f.Process.Kill()
				_ = f.Wait()
			}
		}
	}()

	tail := func() string {
		mu.Lock()
		defer mu.Unlock()
		return screenTail(out.String(), 400)
	}

	for {
		select {
		case u := <-found:
			s.setFlow(flow, func(f *loginFlow) { f.URL, f.State = u, "waiting" })
			// Forward any port Claude started listening on, so the sign-in
			// redirect to localhost reaches it.
			go func() {
				for i := 0; i < 20; i++ {
					after, err := s.listeningPorts(ctx)
					if err == nil {
						var fresh []int
						for p := range after {
							if !before[p] {
								fresh = append(fresh, p)
							}
						}
						if len(fresh) > 0 {
							for _, p := range fresh {
								if f := s.forwardPort(p); f != nil {
									mu.Lock()
									forwards = append(forwards, f)
									mu.Unlock()
									s.setFlow(flow, func(f *loginFlow) { f.Forward = true })
								}
							}
							return
						}
					}
					select {
					case <-ctx.Done():
						return
					case <-time.After(500 * time.Millisecond):
					}
				}
			}()
		case t := <-token:
			s.setFlow(flow, func(f *loginFlow) { f.State = "finishing" })
			_ = cmd.Process.Kill()
			if err := s.applyToken(ctx, t); err != nil {
				fail(err)
				return
			}
			s.setFlow(flow, func(f *loginFlow) { f.State = "done" })
			s.d.log.Info("claude signed in; token installed in the template")
			return
		case m := <-rejected:
			_ = cmd.Process.Kill()
			fail(errors.New(m))
			return
		case err := <-exited:
			// Give the reader a moment to see a token printed just before exit.
			select {
			case t := <-token:
				token <- t
				continue
			case <-time.After(time.Second):
			}
			if err == nil {
				err = errors.New("claude setup-token exited without printing a token")
			}
			fail(fmt.Errorf("%v; last output: %s", err, tail()))
			return
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			s.setFlow(flow, func(f *loginFlow) {
				if f.State != "done" {
					f.State, f.Error = "error", "sign-in timed out or was cancelled"
				}
			})
			return
		}
	}
}

// listeningPorts lists the TCP ports listening on the template.
func (s *Setup) listeningPorts(ctx context.Context) (map[int]bool, error) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := s.sshRun(cctx, s.dest(), "cat /proc/net/tcp /proc/net/tcp6 2>/dev/null", nil)
	if err != nil {
		return nil, err
	}
	ports := map[int]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[3] != "0A" { // 0A is LISTEN
			continue
		}
		i := strings.LastIndex(f[1], ":")
		if i < 0 {
			continue
		}
		p, err := strconv.ParseInt(f[1][i+1:], 16, 32)
		if err == nil {
			ports[int(p)] = true
		}
	}
	return ports, nil
}

// forwardPort forwards a local port to the same port on the template. It
// returns nil if the port is taken here.
func (s *Setup) forwardPort(port int) *exec.Cmd {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil
	}
	ln.Close()
	cmd := exec.Command(s.ssh, "-N", "-T", "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes",
		"-L", fmt.Sprintf("127.0.0.1:%d:localhost:%d", port, port), s.dest())
	if err := cmd.Start(); err != nil {
		return nil
	}
	s.d.log.Info("forwarding sign-in redirect into the template", "port", port)
	return cmd
}

// applyToken installs the token in the template, answers Claude's first-run
// questions there, checks that Claude is signed in, and refreshes the spares
// so that new sessions get it.
func (s *Setup) applyToken(ctx context.Context, token string) error {
	dest := s.dest()
	script := fmt.Sprintf("# Written by rex-dispatch: Claude Code's long-lived token.\nexport CLAUDE_CODE_OAUTH_TOKEN=%s\n", token)
	if _, err := s.sshRun(ctx, dest, "umask 077 && mkdir -p /etc/profile.d && cat > "+tokenProfilePath, []byte(script)); err != nil {
		return fmt.Errorf("installing the token: %w", err)
	}
	if err := s.answerFirstRun(ctx, dest); err != nil {
		return fmt.Errorf("setting up Claude's first run: %w", err)
	}
	out, err := s.sshRun(ctx, dest, "bash -lc 'claude auth status'", nil)
	var st struct {
		LoggedIn bool `json:"loggedIn"`
	}
	if jerr := json.Unmarshal(out, &st); jerr != nil || !st.LoggedIn {
		return fmt.Errorf("claude does not report being signed in: %v %s", err, strings.TrimSpace(string(out)))
	}
	s.mu.Lock()
	s.saved = setupState{Token: token, LoggedInAt: time.Now().UTC()}
	s.saveLocked()
	s.mu.Unlock()
	s.d.mgr.RecycleSpares()
	s.d.mgr.PushToBackends(func(ctx context.Context, dest string) error {
		_, err := s.sshRun(ctx, dest, "umask 077 && mkdir -p /etc/profile.d && cat > "+tokenProfilePath, []byte(script))
		if err == nil {
			err = s.answerFirstRun(ctx, dest)
		}
		return err
	})
	return nil
}

// answerFirstRun marks Claude's onboarding done and trusts the home folder,
// where sessions start, so that a new session opens straight into Claude.
func (s *Setup) answerFirstRun(ctx context.Context, dest string) error {
	raw, _ := s.sshRun(ctx, dest, "cat ~/.claude.json 2>/dev/null", nil)
	out, err := claudeFirstRun(raw)
	if err != nil {
		return fmt.Errorf("~/.claude.json: %w", err)
	}
	_, err = s.sshRun(ctx, dest, "umask 077 && cat > ~/.claude.json.rex-dispatch && mv ~/.claude.json.rex-dispatch ~/.claude.json", out)
	return err
}

// screenTail turns terminal output into the last n characters of plain text.
func screenTail(text string, n int) string {
	t := strings.TrimSpace(ansiPattern.ReplaceAllString(text, " "))
	t = strings.Join(strings.Fields(t), " ")
	if len(t) > n {
		t = "…" + t[len(t)-n:]
	}
	return t
}

// adoptToken picks up a token saved in the template by `rex-dispatch login`
// or in the template, and gives it to the sandboxes that are open.
func (s *Setup) adoptToken(ctx context.Context) {
	out, _ := s.sshRun(ctx, s.dest(), "cat "+tokenProfilePath+" 2>/dev/null", nil)
	tok := tokenPattern.FindString(string(out))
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
		_, err := s.sshRun(ctx, dest, "umask 077 && mkdir -p /etc/profile.d && cat > "+tokenProfilePath, []byte(script))
		if err == nil {
			err = s.answerFirstRun(ctx, dest)
		}
		return err
	})
}

// archilCommand is how to run the Archil CLI as rex-dispatch does.
func (s *Setup) archilCommand() []string {
	if a, ok := s.d.mgr.prov.(*ArchilProvider); ok {
		if a.Profile != "" {
			return []string{a.CLI, "--profile", a.Profile}
		}
		return []string{a.CLI}
	}
	return nil
}

func (s *Setup) signedIn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saved.Token != ""
}
