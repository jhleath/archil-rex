package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func testBackend() *Backend {
	m := &Manager{cfg: &Config{ConnectTimeout: 5 * time.Second}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return &Backend{Name: "rexd-test", m: m}
}

func TestWakeOnce(t *testing.T) {
	var resumes atomic.Int32
	release := make(chan struct{})
	old := resumeBackend
	defer func() { resumeBackend = old }()
	resumeBackend = func(ctx context.Context, b *Backend) (time.Duration, time.Duration, error) {
		resumes.Add(1)
		<-release
		return 0, 0, nil
	}

	b := testBackend()
	if b.asleep() {
		t.Fatal("a new backend is asleep")
	}
	b.mu.Lock()
	b.setAsleepLocked()
	b.mu.Unlock()
	awake := b.whenAwake()

	// Many wakes at once resume the sandbox once.
	d1, d2 := b.wake("a"), b.wake("b")
	if d1 != d2 {
		t.Error("a second wake started another attempt")
	}
	select {
	case <-awake:
		t.Fatal("awake before the resume finished")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := b.awaken(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
	<-awake
	if b.asleep() {
		t.Error("still asleep after waking")
	}
	if n := resumes.Load(); n != 1 {
		t.Errorf("resumed %d times, want 1", n)
	}
	// Waking an awake backend does nothing.
	<-b.wake("d")
	if n := resumes.Load(); n != 1 {
		t.Errorf("resumed %d times, want 1", n)
	}
}

func TestWakeFailure(t *testing.T) {
	old := resumeBackend
	defer func() { resumeBackend = old }()
	fail := true
	resumeBackend = func(ctx context.Context, b *Backend) (time.Duration, time.Duration, error) {
		if fail {
			return 0, 0, errors.New("no")
		}
		return 0, 0, nil
	}
	b := testBackend()
	b.mu.Lock()
	b.setAsleepLocked()
	b.mu.Unlock()
	failed := b.wakeFailed()
	if err := b.awaken(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "no") {
		t.Fatalf("awaken = %v, want the resume's error", err)
	}
	select {
	case <-failed: // what requests waiting for the backend hear
	default:
		t.Error("a failed wake didn't tell those waiting for it")
	}
	if !b.asleep() {
		t.Fatal("awake after a failed resume")
	}
	// The next try tries again.
	fail = false
	if err := b.awaken(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
}

func TestIsInputKeyEvent(t *testing.T) {
	if !isInput("block.event", mustMsg(t, `{"session_id":"session:a","block_id":"block:b","event":{"type":"key"}}`)) {
		t.Error("a key event isn't input")
	}
	for _, typ := range []string{"focus", "wheel"} {
		if isInput("block.event", mustMsg(t, `{"event":{"type":"`+typ+`"}}`)) {
			t.Errorf("a %s event is input", typ)
		}
	}
}

// keepaliveServer serves one WebSocket with keepalive, and reports when the
// server's read of it ends.
func keepaliveServer(t *testing.T) (url string, ended chan error) {
	ended = make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		stop := make(chan struct{})
		defer close(stop)
		live := keepalive(ws, stop, nil)
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				ended <- err
				return
			}
			live.heard()
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), ended
}

func shortKeepalive(t *testing.T) {
	oldEvery, oldWait := pingEvery, pongWait
	pingEvery, pongWait = 20*time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() { pingEvery, pongWait = oldEvery, oldWait })
}

func TestKeepaliveClosesSilentClient(t *testing.T) {
	shortKeepalive(t)
	url, ended := keepaliveServer(t)
	ws, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	// Answer the first ping, then go quiet, as a Mac does when it sleeps.
	pinged := make(chan struct{})
	ws.SetPingHandler(func(string) error {
		select {
		case <-pinged:
			return nil // ignore later pings
		default:
			close(pinged)
			return ws.WriteControl(websocket.PongMessage, nil, time.Now().Add(time.Second))
		}
	})
	go func() {
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}()
	select {
	case err := <-ended:
		var ne interface{ Timeout() bool }
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Errorf("read ended with %v, want a timeout", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a client that stopped answering wasn't closed")
	}
}

func TestKeepaliveKeepsLiveClient(t *testing.T) {
	shortKeepalive(t)
	url, ended := keepaliveServer(t)
	ws, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	go func() { // the default ping handler answers while reading
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}()
	select {
	case err := <-ended:
		t.Fatalf("a live client was closed: %v", err)
	case <-time.After(600 * time.Millisecond):
	}
}

func TestKeepaliveSparesClientThatNeverAnswers(t *testing.T) {
	shortKeepalive(t)
	url, ended := keepaliveServer(t)
	ws, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetPingHandler(func(string) error { return nil })
	go func() {
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}()
	select {
	case err := <-ended:
		t.Fatalf("a client that doesn't answer pings was closed: %v", err)
	case <-time.After(600 * time.Millisecond):
	}
}
