// Command rex-dispatch is a Rex server that opens every session in an Archil
// sandbox of its own. See the README for how it works.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/jhleath/archil-rex/internal/archil"
	"github.com/jhleath/archil-rex/internal/dashboard"
	"github.com/jhleath/archil-rex/internal/helper"
	"github.com/jhleath/archil-rex/internal/report"
	"github.com/jhleath/archil-rex/internal/server"
)

// defaultReportURL is where problem reports go unless -report-url says
// otherwise: the maintainers' reports server, an Archil disk service.
const defaultReportURL = "https://svc-reports-jd3jvjkw.prod-aws-us-west-2-green.archil.app/v1/reports"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "status": // the dashboard, or with no flags, a table
			os.Exit(dashboard.Run(os.Args[2:]))
		case "template-session": // in the template: open Claude there
			os.Exit(helper.RunTemplateSession(os.Args[2:]))
		case "login": // in the template: sign in to Claude
			os.Exit(helper.RunLogin(os.Args[2:]))
		case "report-server": // receives problem reports
			os.Exit(report.RunServer(os.Args[2:]))
		case "version":
			fmt.Println("rex-dispatch", report.Version())
			os.Exit(0)
		}
	}

	home, _ := os.UserHomeDir()
	cfg := &server.Config{}
	a := &archil.Client{}
	flag.StringVar(&cfg.StateDir, "state-dir", filepath.Join(home, ".local", "state", "rex-dispatch"), "directory for state, sockets and the lobby server")
	flag.StringVar(&cfg.Listen, "listen", "", "Unix socket to serve on (default STATE_DIR/rex.sock)")
	flag.StringVar(&cfg.Address, "address", "", "what people enter in Rex's Add Host… to reach this server (default: the -listen socket)")
	flag.StringVar(&cfg.Rex, "rex", "rex", "rex binary used to run the lobby server")
	flag.StringVar(&cfg.SSH, "ssh", "ssh", "ssh binary used to reach sandboxes")
	flag.StringVar(&cfg.RemoteSocket, "remote-socket", "/root/.local/state/rex/run/server.sock", "path of the Rex server socket in each sandbox")
	flag.IntVar(&cfg.Spares, "spares", 1, "spare sandboxes to keep ready, so new sessions open quickly")
	flag.StringVar(&cfg.OnClose, "on-close", "archive", "what to do with a sandbox once its session is closed: archive (pause it, and list it to reopen), delete, pause, or keep")
	flag.StringVar(&cfg.NamePrefix, "name-prefix", "rexd-", "prefix for sandbox names")
	flag.DurationVar(&cfg.IdleTimeout, "idle-timeout", 10*time.Minute, "disconnect from a sandbox after this long unused")
	flag.DurationVar(&cfg.ConnectTimeout, "connect-timeout", 2*time.Minute, "how long to wait for a sandbox's Rex server to answer")
	flag.DurationVar(&cfg.ProvisionTimeout, "provision-timeout", 5*time.Minute, "how long to wait for a new sandbox")
	flag.BoolVar(&cfg.KeepAwake, "keep-awake", true, "keep a sandbox awake while a program in it (such as Claude Code) reports that it is working")
	flag.DurationVar(&cfg.IdlePause, "idle-pause", 5*time.Minute, "pause a session's sandbox after this long without input while nothing in it is working (0: never)")
	flag.StringVar(&cfg.TemplateImage, "template-image", "ghcr.io/jhleath/archil-rex-template:latest", "the image a new template starts from, with Rex and Claude Code installed (empty to install them in a plain sandbox)")
	flag.StringVar(&cfg.SessionCommand, "session-command", "claude", "command a new session starts with, through a login shell (empty for a plain shell)")
	flag.BoolVar(&cfg.Dashboard, "dashboard", true, "list the rex-dispatch dashboard session")
	flag.StringVar(&cfg.ReportURL, "report-url", defaultReportURL, "where the dashboard's ^R sends problem reports (empty turns reports off)")
	flag.StringVar(&a.CLI, "archil", "archil", "Archil CLI")
	flag.StringVar(&a.Profile, "archil-profile", "", "Archil profile to use (default: the CLI's current profile)")
	flag.StringVar(&a.Template, "template", "rex-dispatch-template", "sandbox that new sessions' sandboxes are forked from")
	flag.Parse()

	// Settings changed in the dashboard stick, unless a flag says otherwise.
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if saved := server.LoadSettings(cfg.StateDir); saved.Spares != nil && !set["spares"] {
		cfg.Spares = *saved.Spares
	}
	if cfg.OnClose != "archive" && cfg.OnClose != "delete" && cfg.OnClose != "pause" && cfg.OnClose != "keep" {
		fmt.Fprintln(os.Stderr, "-on-close must be archive, delete, pause, or keep")
		os.Exit(2)
	}
	if cfg.Listen == "" {
		cfg.Listen = filepath.Join(cfg.StateDir, "rex.sock")
	}
	if cfg.Address == "" {
		cfg.Address = cfg.Listen
	}

	// SIGUSR1 turns debug logging on and off.
	level := new(slog.LevelVar)
	if os.Getenv("REX_DISPATCH_DEBUG") != "" {
		level.Set(slog.LevelDebug)
	}
	cfg.LogRing = report.NewRing(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}), 300)
	log := slog.New(cfg.LogRing)
	usr1 := make(chan os.Signal, 1)
	signal.Notify(usr1, syscall.SIGUSR1)
	go func() {
		for range usr1 {
			if level.Level() == slog.LevelDebug {
				level.Set(slog.LevelInfo)
			} else {
				level.Set(slog.LevelDebug)
			}
			log.Info("log level changed", "level", level.Level())
		}
	}()
	recent := filepath.Join(cfg.StateDir, "recent.log")
	cfg.LogRing.Load(recent)
	defer func() { _ = cfg.LogRing.Save(recent) }()
	if err := server.Run(cfg, a, log); err != nil {
		_ = cfg.LogRing.Save(recent)
		log.Error("exiting", "err", err)
		os.Exit(1)
	}
}
