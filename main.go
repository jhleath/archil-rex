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
	HTTP             string
}

type Dispatcher struct {
	cfg       *Config
	log       *slog.Logger
	mgr       *Manager
	lobbySock string
	tickets   ticketStore
}

func main() {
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
	flag.StringVar(&archil.CLI, "archil", "archil", "archil CLI binary")
	flag.StringVar(&archil.Profile, "archil-profile", "", "Archil profile to use (default: the CLI's current profile)")
	flag.StringVar(&archil.Template, "template", "rex-claude-template", "Archil sandbox that new backends are forked from")
	flag.Parse()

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

	d := &Dispatcher{cfg: cfg, log: log, mgr: mgr, lobbySock: lobbySock}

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
	if cfg.HTTP != "" {
		setup := newSetup(d)
		hln, err := net.Listen("tcp", cfg.HTTP)
		if err != nil {
			return fmt.Errorf("setup page: %w", err)
		}
		hsrv := &http.Server{Handler: setup.Handler(), ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = hsrv.Serve(hln) }()
		go func() {
			<-ctx.Done()
			_ = hsrv.Close()
		}()
		log.Info("setup page", "url", "http://"+hln.Addr().String())
	}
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
