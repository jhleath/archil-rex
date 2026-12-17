// rex-dispatch is a Rex server that gives every session a machine of its own.
//
// Rex clients connect to it like any other Rex host. When a client creates a
// session, rex-dispatch forks a template machine that runs a real Rex server,
// creates the session there, and from then on passes everything about that
// session straight through. Requests about the server as a whole go to a
// "lobby": a local Rex server with no sessions of its own.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Config struct {
	Listen           string
	StateDir         string
	Rex              string
	SSH              string
	RemoteSocket     string
	Spares           int
	OnClose          string
	NamePrefix       string
	IdleTimeout      time.Duration
	ConnectTimeout   time.Duration
	ProvisionTimeout time.Duration
	KeepAwake        bool
	IdlePause        time.Duration
	HTTP             string
	HTTPToken        string
	SessionCommand   string
	Dashboard        bool
}

type Dispatcher struct {
	cfg       *Config
	log       *slog.Logger
	mgr       *Manager
	lobbySock string
	tickets   ticketStore

	setup   *Setup
	onb     *onboarding
	onbKick chan struct{}

	clientsMu sync.Mutex
	clients   map[*ClientConn]bool

	dashMu      sync.Mutex
	dashboardID string // the lobby's "rex-dispatch" dashboard session
}

// sessions lists every session the client sees: the dashboard, then every
// session in a backend.
func (d *Dispatcher) sessions() []sessionSummary {
	out := []sessionSummary{}
	d.dashMu.Lock()
	if d.dashboardID != "" {
		out = append(out, sessionSummary{SessionID: d.dashboardID, Label: dashboardLabel})
	}
	d.dashMu.Unlock()
	return append(out, d.mgr.Sessions()...)
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "status":
			os.Exit(runStatus(os.Args[2:]))
		case "template-session":
			os.Exit(runTemplateSession(os.Args[2:]))
		case "login":
			os.Exit(runLogin(os.Args[2:]))
		}
	}
	home, _ := os.UserHomeDir()
	cfg := &Config{}
	archil := &ArchilProvider{}
	flag.StringVar(&cfg.StateDir, "state-dir", filepath.Join(home, ".local", "state", "rex-dispatch"), "directory for state, sockets and the lobby server")
	flag.StringVar(&cfg.Listen, "listen", "", "Unix socket to serve on (default STATE_DIR/rex.sock)")
	flag.StringVar(&cfg.Rex, "rex", "rex", "rex binary used to run the lobby server")
	flag.StringVar(&cfg.SSH, "ssh", "ssh", "ssh binary used to reach backends")
	flag.StringVar(&cfg.RemoteSocket, "remote-socket", "/root/.local/state/rex/run/server.sock", "path of the Rex server socket on each backend")
	flag.IntVar(&cfg.Spares, "spares", 1, "number of spare backends to keep ready, so new sessions open quickly")
	flag.StringVar(&cfg.OnClose, "on-close", "delete", "what to do with a backend once its session is closed: delete, pause, or keep")
	flag.StringVar(&cfg.NamePrefix, "name-prefix", "rexd-", "prefix for backend names")
	flag.DurationVar(&cfg.IdleTimeout, "idle-timeout", 10*time.Minute, "close the connection to a backend after this long unused, so it can go idle")
	flag.DurationVar(&cfg.ConnectTimeout, "connect-timeout", 2*time.Minute, "how long to wait for a backend's Rex server to answer")
	flag.DurationVar(&cfg.ProvisionTimeout, "provision-timeout", 5*time.Minute, "how long to wait for a new backend")
	flag.BoolVar(&cfg.KeepAwake, "keep-awake", true, "keep a backend awake while a program in it (such as Claude Code) reports that it is working")
	flag.StringVar(&cfg.HTTP, "http", "127.0.0.1:7298", "address for the setup page (empty to turn it off)")
	flag.StringVar(&cfg.HTTPToken, "http-token", "", "token the setup page asks for (default: none on a loopback address, otherwise generated and saved in STATE_DIR/http-token)")
	flag.StringVar(&cfg.SessionCommand, "session-command", "claude", "command a new session starts with, through a login shell (empty for a plain shell)")
	flag.BoolVar(&cfg.Dashboard, "dashboard", true, "show a read-only \"sandboxes\" session listing every sandbox and what it is doing")
	flag.StringVar(&archil.CLI, "archil", "archil", "archil CLI binary")
	flag.StringVar(&archil.Profile, "archil-profile", "", "Archil profile to use (default: the CLI's current profile)")
	flag.StringVar(&archil.Template, "template", "rex-dispatch-template", "Archil sandbox that new backends are forked from")
	flag.DurationVar(&cfg.IdlePause, "idle-pause", 5*time.Minute, "pause a session's sandbox after this long without input while nothing in it is working (0 never does)")
	flag.Parse()
	// Settings changed in the settings tab stick, unless a flag says otherwise.
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if saved := loadSettings(cfg.StateDir); saved.Spares != nil && !set["spares"] {
		cfg.Spares = *saved.Spares
	}

	if cfg.OnClose != "delete" && cfg.OnClose != "pause" && cfg.OnClose != "keep" {
		fmt.Fprintln(os.Stderr, "-on-close must be delete, pause, or keep")
		os.Exit(2)
	}
	if cfg.Listen == "" {
		cfg.Listen = filepath.Join(cfg.StateDir, "rex.sock")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := run(cfg, archil, log); err != nil {
		log.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func run(cfg *Config, prov Provider, log *slog.Logger) error {
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	lobbySock, lobby, err := startLobby(ctx, cfg, log)
	if err != nil {
		return fmt.Errorf("starting lobby: %w", err)
	}
	defer func() {
		_ = lobby.Process.Signal(syscall.SIGTERM)
		_ = lobby.Wait()
	}()

	mgr, err := NewManager(cfg, prov, log)
	if err != nil {
		return err
	}
	defer mgr.Shutdown()
	go mgr.RunPool(ctx)
	go mgr.RunIdle(ctx)

	d := &Dispatcher{cfg: cfg, log: log, mgr: mgr, lobbySock: lobbySock, clients: map[*ClientConn]bool{},
		onb: &onboarding{}, onbKick: make(chan struct{}, 1)}

	// Anything that isn't the control or data socket goes to the lobby.
	lobbyProxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: "rex"})
		},
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var nd net.Dialer
				return nd.DialContext(ctx, "unix", lobbySock)
			},
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc(controlPath, d.serveControl)
	mux.HandleFunc(dataPath, d.serveData)
	mux.Handle("/", lobbyProxy)

	_ = os.MkdirAll(filepath.Dir(cfg.Listen), 0o700)
	_ = os.Remove(cfg.Listen)
	ln, err := net.Listen("unix", cfg.Listen)
	if err != nil {
		return err
	}
	// Whoever can open this socket can run programs on every backend.
	if err := os.Chmod(cfg.Listen, 0o600); err != nil {
		return err
	}
	srv := &http.Server{Handler: mux}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	// The setup page and status API. They are always served on a private
	// socket, which the dashboard reads, and on cfg.HTTP when set.
	setup := newSetup(d)
	d.setup = setup
	statusSock := filepath.Join(cfg.StateDir, "http.sock")
	_ = os.Remove(statusSock)
	sln, err := net.Listen("unix", statusSock)
	if err != nil {
		return fmt.Errorf("status socket: %w", err)
	}
	_ = os.Chmod(statusSock, 0o600)
	// The status socket is private to this user, so it also offers what the
	// dashboard needs to open the template.
	local := http.NewServeMux()
	local.Handle("/", setup.Handler())
	local.HandleFunc("POST /api/template/open", d.serveTemplateOpen(setup))
	local.HandleFunc("POST /api/template/closed", func(w http.ResponseWriter, r *http.Request) {
		go d.templateClosed(setup)
		writeJSON(w, map[string]any{})
	})
	local.HandleFunc("POST /api/backends/{name}/{action}", d.serveBackendAction)
	local.HandleFunc("POST /api/settings", d.serveSettings)
	local.HandleFunc("POST /api/archil/signed-in", d.serveArchilSignedIn)
	local.HandleFunc("POST /api/template/retry", d.serveRetryTemplate)
	ssrv := &http.Server{Handler: local, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = ssrv.Serve(sln) }()
	go func() {
		<-ctx.Done()
		_ = ssrv.Close()
	}()
	if cfg.HTTP != "" {
		token, err := httpToken(cfg)
		if err != nil {
			return err
		}
		hln, err := net.Listen("tcp", cfg.HTTP)
		if err != nil {
			return fmt.Errorf("setup page: %w", err)
		}
		hsrv := &http.Server{Handler: requireToken(token, setup.Handler()), ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = hsrv.Serve(hln) }()
		go func() {
			<-ctx.Done()
			_ = hsrv.Close()
		}()
		u := "http://" + hln.Addr().String() + "/"
		if token != "" {
			u += "?token=" + token
		}
		log.Info("setup page", "url", u)
	}
	if cfg.Dashboard {
		go d.keepDashboard(ctx, statusSock)
	}
	go d.onboard(ctx)
	log.Info("rex-dispatch ready", "listen", cfg.Listen, "spares", cfg.Spares, "on_close", cfg.OnClose)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// startLobby runs a private Rex server that answers for the dispatcher as a
// whole: its version, status, keymap and so on. It holds no sessions.
func startLobby(ctx context.Context, cfg *Config, log *slog.Logger) (string, *exec.Cmd, error) {
	dir := filepath.Join(cfg.StateDir, "lobby")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	sock := filepath.Join(dir, "rex.sock")
	_ = os.Remove(sock)
	conf := filepath.Join(dir, "init.lua")
	if _, err := os.Stat(conf); errors.Is(err, os.ErrNotExist) {
		_ = os.WriteFile(conf, []byte("-- Configuration for rex-dispatch's lobby server.\n"), 0o600)
	}
	cmd := exec.Command(cfg.Rex, "server", "run",
		"--listen", "unix://"+sock,
		"--state-dir", filepath.Join(dir, "state"),
		"--restore=false",
		"--no-fs",
		"--config", conf,
	)
	// Don't let the lobby think it runs inside another Rex server.
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "REX_") {
			env = append(env, kv)
		}
	}
	cmd.Env = env
	logf, err := os.OpenFile(filepath.Join(dir, "lobby.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", nil, err
	}
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		return "", nil, err
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := probeRex(pctx, sock)
		cancel()
		if err == nil {
			log.Info("lobby ready", "socket", sock)
			return sock, cmd, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	return "", nil, fmt.Errorf("lobby did not start; see %s", filepath.Join(dir, "lobby.log"))
}
