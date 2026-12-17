package report

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRingLeavesOutPrivateDetails(t *testing.T) {
	r := NewRing(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}), 3)
	log := slog.New(r)
	log.Debug("debug is never kept", "backend", "rexd-a")
	log.Info("session created", "backend", "rexd-a", "label", "fix the payroll bug")
	log.Warn("starting", "prompt", "my secret plan", "err", "auth failed for jane@example.com")
	log.Info("one", "n", 1)
	log.Info("two", "n", 2)
	lines := r.Lines()
	if len(lines) != 3 || !strings.Contains(lines[2], "two") {
		t.Fatalf("lines = %q, want the last three", lines)
	}
	all := strings.Join(lines, "\n")
	for _, bad := range []string{"debug is never kept", "payroll", "secret plan", "jane@example.com"} {
		if strings.Contains(all, bad) {
			t.Errorf("report log contains %q:\n%s", bad, all)
		}
	}
	if !strings.Contains(all, "<email>") {
		t.Errorf("email not masked:\n%s", all)
	}
}

func TestServerFilesReports(t *testing.T) {
	dir := t.TempDir()
	s := &server{dir: dir, log: slog.New(slog.NewTextHandler(io.Discard, nil)), seen: map[string][]time.Time{}}
	ts := httptest.NewServer(httpHandler(s))
	defer ts.Close()

	id, err := Send(context.Background(), ts.URL+"/v1/reports", &Report{Text: "template closed at once, from bob@example.com", Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*-"+id+".json"))
	if len(files) != 1 {
		t.Fatalf("report %s not filed", id)
	}
	data, _ := os.ReadFile(files[0])
	if strings.Contains(string(data), "bob@example.com") {
		t.Error("email not masked in the filed report")
	}
	if _, err := Send(context.Background(), ts.URL+"/v1/reports", &Report{}); err == nil {
		t.Error("an empty report was accepted")
	}
	for i := 0; i < maxPerHour; i++ {
		_, err = Send(context.Background(), ts.URL+"/v1/reports", &Report{Text: "again"})
	}
	if err == nil {
		t.Error("no rate limit")
	}
}

func TestRingSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recent.log")
	a := NewRing(slog.NewTextHandler(io.Discard, nil), 10)
	slog.New(a).Warn("before the restart")
	if err := a.Save(path); err != nil {
		t.Fatal(err)
	}
	b := NewRing(slog.NewTextHandler(io.Discard, nil), 10)
	b.Load(path)
	slog.New(b).Info("after")
	all := strings.Join(b.Lines(), "\n")
	if !strings.Contains(all, "before the restart") || !strings.Contains(all, "restarted") || !strings.Contains(all, "after") {
		t.Fatalf("lines = %q", all)
	}
}
