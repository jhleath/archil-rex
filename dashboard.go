package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const dashboardLabel = "sandboxes"

// rexConn is a simple, sequential connection to a Rex server, for the
// dispatcher's own requests.
type rexConn struct {
	ws   *websocket.Conn
	next int
}

func dialRexConn(ctx context.Context, sock string) (*rexConn, error) {
	ws, err := dialRex(ctx, sock, controlPath, controlSubprotocol)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = ws.SetReadDeadline(dl)
	}
	hello := `{"type":"hello","client":{"kind":"cli","platform":"linux","name":"rex-dispatch","version":"0"},"api_revision":24}`
	if err := ws.WriteMessage(websocket.TextMessage, []byte(hello)); err != nil {
		ws.Close()
		return nil, err
	}
	if _, _, err := ws.ReadMessage(); err != nil {
		ws.Close()
		return nil, err
	}
	return &rexConn{ws: ws}, nil
}

func (c *rexConn) Close() { c.ws.Close() }

func (c *rexConn) call(method string, payload any) (msg, error) {
	c.next++
	id := fmt.Sprint(c.next)
	req := msg{}
	req.setStr("type", "request")
	req.setStr("id", id)
	req.setStr("method", method)
	if payload != nil {
		req.setPayload(payload)
	}
	raw, _ := json.Marshal(req)
	if err := c.ws.WriteMessage(websocket.TextMessage, raw); err != nil {
		return nil, err
	}
	for {
		_, raw, err := c.ws.ReadMessage()
		if err != nil {
			return nil, err
		}
		m, err := parseMsg(raw)
		if err != nil || m.str("type") != "response" || m.str("id") != id {
			continue
		}
		if e, failed := m["error"]; failed {
			return nil, fmt.Errorf("%s: %s", method, e)
		}
		return m.payload(), nil
	}
}

// callRex sends one request to a Rex server and returns the response.
func callRex(ctx context.Context, sock, method string, payload any) (msg, error) {
	c, err := dialRexConn(ctx, sock)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.call(method, payload)
}

// keepDashboard keeps a "sandboxes" session in the lobby whose terminal shows
// `rex-dispatch status --watch`. Clients see it beside their sessions.
func (d *Dispatcher) keepDashboard(ctx context.Context, statusSock string) {
	self, err := os.Executable()
	if err != nil {
		d.log.Warn("dashboard: finding own binary", "err", err)
		return
	}
	for {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		list, err := callRex(cctx, d.lobbySock, "session.list", nil)
		cancel()
		if err == nil {
			var l struct {
				Sessions []sessionSummary `json:"sessions"`
			}
			_ = json.Unmarshal(mustJSON(list), &l)
			found := ""
			for _, s := range l.Sessions {
				if s.Label == dashboardLabel {
					found = s.SessionID
				}
			}
			if found == "" {
				cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				created, err := callRex(cctx, d.lobbySock, "session.create", map[string]any{
					"label": dashboardLabel,
					"initial_windows": []any{map[string]any{
						"window_label": "sandboxes",
						"layout": map[string]any{"block": map[string]any{
							"flavor": "com.superlogical.terminal.shell",
							"options": map[string]any{
								"command": []string{self, "status", "-watch", "-socket", statusSock},
							},
						}},
					}},
				})
				cancel()
				if err != nil {
					d.log.Warn("dashboard: creating session", "err", err)
				} else {
					found = created.str("session_id")
				}
			}
			d.dashMu.Lock()
			d.dashboardID = found
			d.dashMu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// runStatus is `rex-dispatch status`: a table of every sandbox, once or
// continuously.
func runStatus(args []string) int {
	home, _ := os.UserHomeDir()
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	sock := fs.String("socket", filepath.Join(home, ".local", "state", "rex-dispatch", "http.sock"), "rex-dispatch's status socket")
	watch := fs.Bool("watch", false, "keep refreshing")
	_ = fs.Parse(args)

	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var nd net.Dialer
			return nd.DialContext(ctx, "unix", *sock)
		}},
	}
	render := func() string {
		resp, err := client.Get("http://rex-dispatch/api/status")
		if err != nil {
			return fmt.Sprintf("Can't reach rex-dispatch: %v\n", err)
		}
		defer resp.Body.Close()
		var st statusView
		if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
			return fmt.Sprintf("Unexpected answer from rex-dispatch: %v\n", err)
		}
		return st.table(*watch)
	}
	if !*watch {
		fmt.Print(render())
		return 0
	}
	return watchStatus(client, render)
}

// watchStatus redraws the table every two seconds. It's read-only, except
// that t opens the template. It polls the terminal rather than reading it in
// the background, so that ssh gets the terminal to itself.
func watchStatus(client *http.Client, render func() string) int {
	signal.Ignore(os.Interrupt)
	fd := int(os.Stdin.Fd())
	for {
		raw, rawErr := term.MakeRaw(fd)
		fmt.Print("\x1b[?25l")
		for {
			fmt.Print("\x1b[H\x1b[2J" + strings.ReplaceAll(render(), "\n", "\r\n"))
			if waitForT(fd, 2*time.Second) {
				break
			}
		}
		if rawErr == nil {
			_ = term.Restore(fd, raw)
		}
		fmt.Print("\x1b[H\x1b[2J\x1b[?25h")
		openTemplate(client)
	}
}

// waitForT waits up to d for input, and reports whether t was typed.
func waitForT(fd int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, int(left/time.Millisecond)+1)
		if err != nil || n == 0 {
			if err != nil && err != unix.EINTR {
				time.Sleep(left)
			}
			continue
		}
		buf := make([]byte, 64)
		m, err := unix.Read(fd, buf)
		if err != nil || m == 0 {
			time.Sleep(left) // no terminal: just keep drawing
			return false
		}
		if bytes.ContainsAny(buf[:m], "tT") {
			return true
		}
	}
}

// openTemplate connects this terminal to the template sandbox until the
// person leaves it, then asks rex-dispatch to refresh the spares.
func openTemplate(client *http.Client) {
	fmt.Print("Waking the template…\n")
	resp, err := client.Post("http://rex-dispatch/api/template/open", "application/json", nil)
	var r struct {
		SSH, Dest, Command, Error string
	}
	if err == nil {
		_ = json.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		if r.Error != "" {
			err = errors.New(r.Error)
		}
	}
	if err != nil {
		fmt.Printf("Couldn't open the template: %v\n", err)
		time.Sleep(5 * time.Second)
		return
	}
	cmd := exec.Command(r.SSH, "-tt", "--", r.Dest, "bash -lc "+shellQuote(r.Command))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Printf("\r\n%v\r\n", err)
		time.Sleep(2 * time.Second)
	}
	if resp, err := client.Post("http://rex-dispatch/api/template/closed", "application/json", nil); err == nil {
		resp.Body.Close()
	}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

type statusView struct {
	Template struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"template"`
	Claude struct {
		LoggedIn bool `json:"logged_in"`
	} `json:"claude"`
	Backends []backendInfo `json:"backends"`
	Options  struct {
		Spares  int    `json:"spares"`
		OnClose string `json:"on_close"`
	} `json:"options"`
}

func (st statusView) table(interactive bool) string {
	const bold, dim, green, yellow, reset = "\x1b[1m", "\x1b[2m", "\x1b[32m", "\x1b[33m", "\x1b[0m"
	var b strings.Builder
	signed := yellow + "Claude not signed in" + reset
	if st.Claude.LoggedIn {
		signed = "Claude signed in"
	}
	fmt.Fprintf(&b, "\n %srex-dispatch%s  ·  template %s (%s)  ·  %s  ·  %s\n\n",
		bold, reset, st.Template.Name, st.Template.Status, signed, time.Now().Format("15:04:05"))
	// Cells may hold color codes, so widths are measured on what shows.
	type cell = string
	rows := [][]cell{{"SESSION", "SANDBOX", "MACHINE", "CLAUDE", "REX"}}
	dimRow := []bool{true}
	for _, be := range st.Backends {
		label := dim + "—" + reset
		if len(be.Sessions) > 0 {
			label = be.Sessions[0].Label
			if label == "" {
				label = be.Sessions[0].SessionID[len(be.Sessions[0].SessionID)-6:]
			}
			label = trunc(label, 28)
		}
		program := map[string]string{
			"working": green + "working" + reset, "blocked": yellow + "waiting on you" + reset,
			"done": "done", "idle": "idle", "failed": "failed",
		}[be.Program]
		if program == "" {
			program = dim + "—" + reset
		}
		rex := "idle"
		switch {
		case be.Template:
			rex = "template"
		case !be.Ready:
			rex = "creating"
		case be.Spare:
			rex = "spare"
		case be.Connected:
			rex = "connected"
		}
		if be.Template && be.Connected {
			rex += ", connected"
		}
		machine := be.Machine
		if machine == "" {
			machine = "?"
		}
		rows = append(rows, []cell{label, be.Name, machine, program, rex})
		dimRow = append(dimRow, be.Spare)
	}
	widths := make([]int, len(rows[0]))
	for _, r := range rows {
		for i, c := range r {
			if w := visibleLen(c); w > widths[i] {
				widths[i] = w
			}
		}
	}
	for ri, r := range rows {
		var line strings.Builder
		line.WriteString(" ")
		for i, c := range r {
			if dimRow[ri] {
				c = dim + strings.ReplaceAll(c, reset, reset+dim) + reset
			}
			line.WriteString(c)
			if i < len(r)-1 {
				line.WriteString(strings.Repeat(" ", widths[i]-visibleLen(c)+3))
			}
		}
		b.WriteString(line.String() + "\n")
	}
	if len(st.Backends) == 0 {
		fmt.Fprintf(&b, " %sNo sandboxes yet.%s\n", dim, reset)
	}
	fmt.Fprintf(&b, "\n %sRead-only. Press ⌘N on this host for a new session in a fresh sandbox.%s\n", dim, reset)
	if interactive {
		fmt.Fprintf(&b, " Press %st%s to open the template and change what new sessions start with.\n", bold, reset)
	}
	fmt.Fprintf(&b, " %s%d spare kept ready · closed sessions' sandboxes are %sd%s\n", dim, st.Options.Spares, st.Options.OnClose, reset)
	return b.String()
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func visibleLen(s string) int {
	return len([]rune(ansiPattern.ReplaceAllString(s, "")))
}

// httpToken returns the token the setup page asks for: none on a loopback
// address, otherwise -http-token or one generated and kept in the state dir.
func httpToken(cfg *Config) (string, error) {
	if cfg.HTTPToken != "" {
		return cfg.HTTPToken, nil
	}
	host, _, err := net.SplitHostPort(cfg.HTTP)
	if err != nil {
		return "", fmt.Errorf("-http: %w", err)
	}
	if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
		return "", nil
	}
	path := filepath.Join(cfg.StateDir, "http-token")
	if raw, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		return strings.TrimSpace(string(raw)), nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	buf := make([]byte, 24)
	_, _ = rand.Read(buf)
	tok := base64.RawURLEncoding.EncodeToString(buf)
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", err
	}
	return tok, nil
}

const tokenCookie = "rex_dispatch_token"

// requireToken lets a request through if it carries the token, in a cookie
// or once in the address (which then sets the cookie).
func requireToken(token string, h http.Handler) http.Handler {
	if token == "" {
		return h
	}
	ok := func(s string) bool { return subtle.ConstantTimeCompare([]byte(s), []byte(token)) == 1 }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query().Get("token"); q != "" && ok(q) {
			http.SetCookie(w, &http.Cookie{
				Name: tokenCookie, Value: token, Path: "/", HttpOnly: true,
				SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
				MaxAge: 30 * 24 * 3600,
			})
			u := *r.URL
			q := u.Query()
			q.Del("token")
			u.RawQuery = q.Encode()
			http.Redirect(w, r, u.String(), http.StatusSeeOther)
			return
		}
		if c, err := r.Cookie(tokenCookie); err == nil && ok(c.Value) {
			h.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "Open the link rex-dispatch printed when it started (it ends in ?token=...).\n")
	})
}
