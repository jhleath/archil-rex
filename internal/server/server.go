package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/jhleath/archil-rex/internal/report"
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

	"github.com/jhleath/archil-rex/internal/api"
	"github.com/jhleath/archil-rex/internal/archil"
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
	Address          string // what people enter in Rex's Add Host… (default: Listen)
	TemplateImage    string // the image new templates start from; "" installs everything instead
	SessionCommand   string
	Dashboard        bool
	ReportURL        string       // where ^R sends problem reports; "" turns them off
	LogRing          *report.Ring // the recent log, for reports
}

type Dispatcher struct {
	cfg       *Config
	log       *slog.Logger
	mgr       *Manager
	lobbySock string
	tickets   ticketStore

	claude  *Claude
	onb     *onboarding
	onbKick chan struct{}

	clientsMu sync.Mutex
	clients   map[*ClientConn]bool

	tplStatus struct {
		mu              sync.Mutex
		status, problem string
		at              time.Time
	}

	dashMu      sync.Mutex
	dashboardID string // the lobby's "rex-dispatch" dashboard session
}

// sessions lists every session the client sees: the dashboard, then every
// session in a backend.
func (d *Dispatcher) sessions() []api.Session {
	out := []api.Session{}
	d.dashMu.Lock()
	if d.dashboardID != "" {
		out = append(out, api.Session{SessionID: d.dashboardID, Label: dashboardLabel})
	}
	d.dashMu.Unlock()
	return append(out, d.mgr.Sessions()...)
}

func Run(cfg *Config, prov *archil.Client, log *slog.Logger) error {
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
	mgr.FindSleeping(ctx)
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
	// The status socket, for the dashboard.
	mgr.onClosed = func(b *Backend) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if d.untouched(ctx, b) {
			// Nothing was asked in it: nothing to come back to.
			d.log.Info("closed session had no conversation; deleting it", "backend", b.Name)
			if err := d.Delete(ctx, b.Name); err != nil {
				d.log.Warn("deleting an empty closed session", "backend", b.Name, "err", err)
			}
			return
		}
		if err := d.Archive(ctx, b.Name); err != nil {
			d.log.Warn("archiving a closed session", "backend", b.Name, "err", err)
		}
	}
	d.claude = newClaude(d)
	statusSock := filepath.Join(cfg.StateDir, "http.sock")
	_ = os.Remove(statusSock)
	sln, err := net.Listen("unix", statusSock)
	if err != nil {
		return fmt.Errorf("status socket: %w", err)
	}
	_ = os.Chmod(statusSock, 0o600)
	ssrv := &http.Server{Handler: d.statusHandler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = ssrv.Serve(sln) }()
	go func() {
		<-ctx.Done()
		_ = ssrv.Close()
	}()
	if cfg.Dashboard {
		go d.keepDashboard(ctx, statusSock)
	}
	go d.onboard(ctx)
	unregister := register(cfg.Listen, lobbyRuntimeDir(cfg), lobbySock, log)
	defer unregister()
	log.Info("rex-dispatch ready", "listen", cfg.Listen, "spares", cfg.Spares, "on_close", cfg.OnClose)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// startLobby runs a private Rex server that answers for the dispatcher as a
// whole: its version, status, keymap and so on. It holds no sessions.
func lobbyRuntimeDir(cfg *Config) string { return filepath.Join(cfg.StateDir, "lobby", "run") }

func startLobby(ctx context.Context, cfg *Config, log *slog.Logger) (string, *exec.Cmd, error) {
	dir := filepath.Join(cfg.StateDir, "lobby")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	// The lobby restores its sessions after a restart (keepDashboard starts
	// the dashboard again), so that clients keep the dashboard session.
	// A new name each time: the Rex app remembers the socket it last used on
	// a host, and must never find the lobby there again (see registry.go).
	old, _ := filepath.Glob(filepath.Join(dir, "*.sock"))
	for _, f := range old {
		_ = os.Remove(f)
	}
	sock := filepath.Join(dir, fmt.Sprintf("lobby-%d.sock", time.Now().UnixNano()%1e6))
	carrySnapshot(filepath.Join(dir, "state", "servers"), unixEndpoint(sock), log)
	conf := filepath.Join(dir, "init.lua")
	if _, err := os.Stat(conf); errors.Is(err, os.ErrNotExist) {
		_ = os.WriteFile(conf, []byte("-- Configuration for rex-dispatch's lobby server.\n"), 0o600)
	}
	cmd := exec.Command(cfg.Rex, "server", "run",
		"--listen", "unix://"+sock,
		"--state-dir", filepath.Join(dir, "state"),
		"--no-fs",
		"--config", conf,
	)
	// Don't let the lobby think it runs inside another Rex server, and keep
	// it out of the machine's registry of Rex servers (see registry.go).
	env := []string{"REX_RUNTIME_DIR=" + lobbyRuntimeDir(cfg)}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "REX_") {
			env = append(env, kv)
		}
	}
	cmd.Env = env
	if err := os.MkdirAll(lobbyRuntimeDir(cfg), 0o700); err != nil {
		return "", nil, err
	}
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

// carrySnapshot moves the lobby's saved sessions to where a server at
// endpoint looks for them. Rex keys them by a hash of the endpoint, and the
// lobby's socket has a new name each time; without this, every restart
// would make a new dashboard session and the Rex app would lose the old one.
func carrySnapshot(servers, endpoint string, log *slog.Logger) {
	entries, err := os.ReadDir(servers)
	if err != nil {
		return
	}
	sum := sha256.Sum256([]byte(endpoint))
	want := hex.EncodeToString(sum[:])
	newest, newestAt := "", time.Time{}
	for _, e := range entries {
		// The last write to any of its files says when it was saved.
		files, err := os.ReadDir(filepath.Join(servers, e.Name(), "snapshot"))
		if err != nil || !e.IsDir() {
			continue
		}
		at := time.Time{}
		for _, f := range files {
			if info, err := f.Info(); err == nil && info.ModTime().After(at) {
				at = info.ModTime()
			}
		}
		if newest == "" || at.After(newestAt) {
			newest, newestAt = e.Name(), at
		}
	}
	for _, e := range entries {
		if e.Name() != newest {
			_ = os.RemoveAll(filepath.Join(servers, e.Name()))
		}
	}
	if newest == "" || newest == want {
		return
	}
	if err := os.Rename(filepath.Join(servers, newest), filepath.Join(servers, want)); err != nil {
		log.Warn("lobby: keeping its saved sessions", "err", err)
	}
}
