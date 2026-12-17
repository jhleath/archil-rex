package server

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
)

// Backend is one machine running a Rex server. It holds at most one session:
// every session the client creates gets a machine of its own.
type Backend struct {
	Name      string            `json:"name"`
	Spare     bool              `json:"spare,omitempty"`
	Ready     bool              `json:"ready"`
	CreatedAt time.Time         `json:"created_at"`
	Sessions  map[string]string `json:"sessions"`             // session ID -> label
	LastLabel string            `json:"last_label,omitempty"` // of its last session, once closed

	// An archived backend's sandbox is paused and its sessions are hidden
	// from clients until it is restored.
	Archived   bool         `json:"archived,omitempty"`
	ArchivedAt *time.Time   `json:"archived_at,omitempty"`
	Summary    *api.Summary `json:"summary,omitempty"`

	m *Manager

	provisioned chan struct{} // closed once provisioning ends
	provErr     error

	mu        sync.Mutex
	sock      string    // local end of the ssh forward
	fwd       *exec.Cmd // ssh -L process
	fwdDone   chan struct{}
	refs      int
	idleTimer *time.Timer
	watchStop chan struct{}
	program   string // summary of program states, from the watcher
	sumTimer  *time.Timer
	lastInput time.Time  // when someone last typed into it
	sleeping  bool       // paused for being idle; woken by the next request
	wakeMu    sync.Mutex // one wake or idle pause at a time
	template  bool       // the template machine itself: never spare, never retired
}

// Acquire marks the backend in use and returns the socket of its Rex server,
// waking the machine and starting the ssh forward when needed. Every
// successful Acquire must be followed by a Release.
func (b *Backend) Acquire(ctx context.Context) (string, error) {
	select {
	case <-b.provisioned:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if b.provErr != nil {
		return "", fmt.Errorf("provisioning %s: %w", b.Name, b.provErr)
	}
	b.mu.Lock()
	b.refs++
	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}
	b.mu.Unlock()
	sock, err := b.connect(ctx)
	if err != nil {
		b.ReleaseRef()
		return "", err
	}
	return sock, nil
}

// ReleaseRef undoes Acquire. When nothing uses the backend for the idle
// timeout, its ssh forward is closed so that the machine can go idle.
func (b *Backend) ReleaseRef() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refs--
	if b.refs == 0 {
		b.startIdleLocked()
	}
}

func (b *Backend) startIdle() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refs == 0 {
		b.startIdleLocked()
	}
}

func (b *Backend) startIdleLocked() {
	if b.idleTimer != nil {
		b.idleTimer.Stop()
	}
	b.idleTimer = time.AfterFunc(b.m.cfg.IdleTimeout, func() {
		b.mu.Lock()
		idle := b.refs == 0
		b.mu.Unlock()
		if idle {
			b.m.log.Info("backend idle; closing its connection", "backend", b.Name)
			b.stopForward()
		}
	})
}

func (b *Backend) forwardAlive() bool {
	if b.fwd == nil {
		return false
	}
	select {
	case <-b.fwdDone:
		return false
	default:
		return true
	}
}

// connect makes sure the ssh forward to the backend's Rex server is up and
// the server answers.
func (b *Backend) connect(ctx context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.forwardAlive() {
		return b.sock, nil
	}
	if err := b.m.prov.Wake(ctx, b.Name); err != nil {
		return "", err
	}
	sock := filepath.Join(b.m.cfg.StateDir, "fwd", b.Name+".sock")
	_ = os.MkdirAll(filepath.Dir(sock), 0o700)
	_ = os.Remove(sock)
	args := []string{
		"-N", "-T",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "StreamLocalBindUnlink=yes",
		"-o", "StreamLocalBindMask=0177",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "BatchMode=yes",
		"-L", sock + ":" + b.m.cfg.RemoteSocket,
		"--", b.m.prov.SSHDestination(b.Name),
	}
	cmd := exec.Command(b.m.cfg.SSH, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("starting ssh to %s: %w", b.Name, err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	b.fwd, b.fwdDone, b.sock = cmd, done, sock

	// Wait until the Rex server answers through the forward. A new fork's
	// server may still be starting.
	deadline := time.Now().Add(b.m.cfg.ConnectTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-done:
			b.fwd = nil
			return "", fmt.Errorf("ssh to %s exited: %s", b.Name, strings.TrimSpace(stderr.String()))
		case <-ctx.Done():
			b.killForwardLocked()
			return "", ctx.Err()
		default:
		}
		if _, err := os.Stat(sock); err == nil {
			pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			lastErr = probeRex(pctx, sock)
			cancel()
			if lastErr == nil {
				b.startWatchLocked()
				return sock, nil
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	b.killForwardLocked()
	return "", fmt.Errorf("rex server on %s did not answer: %v", b.Name, lastErr)
}

// startWatchLocked (re)starts the watcher on the current forward, so that it
// sees every session the backend holds. Callers hold b.mu.
func (b *Backend) startWatchLocked() {
	if b.watchStop != nil {
		close(b.watchStop)
		b.watchStop = nil
	}
	if !b.m.cfg.KeepAwake || !b.forwardAlive() {
		return
	}
	stop := make(chan struct{})
	b.watchStop = stop
	go b.watch(b.sock, stop)
}

func (b *Backend) stopForward() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.killForwardLocked()
}

func (b *Backend) killForwardLocked() {
	if b.watchStop != nil {
		close(b.watchStop)
		b.watchStop = nil
	}
	if b.fwd != nil && b.fwd.Process != nil {
		_ = b.fwd.Process.Kill()
		<-b.fwdDone
	}
	b.fwd = nil
	if b.sock != "" {
		_ = os.Remove(b.sock)
	}
}
