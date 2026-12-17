package report

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// The reports server: `rex-dispatch report-server`. It files each report as
// a JSON file in a directory, and `rex-dispatch report-server -list` reads
// them back.

const (
	maxReport  = 1 << 20 // bytes
	maxPerHour = 20      // reports from one address
	maxStored  = 20000   // reports kept in all
)

// RunServer is `rex-dispatch report-server`.
func RunServer(args []string) int {
	fs := flag.NewFlagSet("report-server", flag.ExitOnError)
	listen := fs.String("listen", ":8080", "address to serve on")
	dir := fs.String("dir", "/var/lib/rex-dispatch-reports", "directory the reports are kept in")
	list := fs.Int("list", 0, "print the last N reports and exit, instead of serving")
	show := fs.String("show", "", "print the report with this ID and exit")
	_ = fs.Parse(args)
	switch {
	case *show != "":
		return showReport(*dir, *show)
	case *list > 0:
		return listReports(*dir, *list)
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	s := &server{dir: *dir, log: log, seen: map[string][]time.Time{}}
	log.Info("serving reports", "listen", *listen, "dir", *dir)
	srv := &http.Server{Addr: *listen, Handler: httpHandler(s), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute}
	if err := srv.ListenAndServe(); err != nil {
		log.Error("serving", "err", err)
		return 1
	}
	return 0
}

func httpHandler(s *server) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/reports", s.receive)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "rex-dispatch reports. Send one from the rex-dispatch dashboard with ^R.")
	})
	return mux
}

type server struct {
	dir  string
	log  *slog.Logger
	mu   sync.Mutex
	seen map[string][]time.Time // recent reports by client address
}

func (s *server) receive(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	if !s.allow(clientAddr(r)) {
		fail(http.StatusTooManyRequests, "too many reports from here; try again in an hour")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxReport+1))
	if err != nil || len(body) > maxReport {
		fail(http.StatusRequestEntityTooLarge, "the report is too large")
		return
	}
	var rep Report
	if err := json.Unmarshal(body, &rep); err != nil || strings.TrimSpace(rep.Text) == "" {
		fail(http.StatusBadRequest, "a report needs some text")
		return
	}
	if n, _ := countReports(s.dir); n >= maxStored {
		fail(http.StatusInsufficientStorage, "the reports box is full")
		return
	}
	rep.ID = NewID()
	rep.Time = time.Now().UTC()
	rep.Text = Scrub(rep.Text)
	for i, l := range rep.Log {
		rep.Log[i] = Scrub(l)
	}
	out, _ := json.MarshalIndent(rep, "", "  ")
	name := filepath.Join(s.dir, rep.Time.Format("20060102-150405")+"-"+rep.ID+".json")
	if err := os.WriteFile(name, out, 0o600); err != nil {
		s.log.Error("saving a report", "err", err)
		fail(http.StatusInternalServerError, "couldn't save the report")
		return
	}
	s.log.Info("report", "id", rep.ID, "version", rep.Version, "bytes", len(body))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"id": rep.ID})
}

// allow rate-limits reports per address. Addresses are only kept in memory,
// for an hour.
func (s *server) allow(addr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for a, ts := range s.seen {
		keep := ts[:0]
		for _, t := range ts {
			if now.Sub(t) < time.Hour {
				keep = append(keep, t)
			}
		}
		if len(keep) == 0 {
			delete(s.seen, a)
		} else {
			s.seen[a] = keep
		}
	}
	if len(s.seen[addr]) >= maxPerHour {
		return false
	}
	s.seen[addr] = append(s.seen[addr], now)
	return true
}

func clientAddr(r *http.Request) string {
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		return strings.TrimSpace(strings.Split(f, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func reportFiles(dir string) ([]string, error) {
	names, err := filepath.Glob(filepath.Join(dir, "*.json"))
	sort.Strings(names)
	return names, err
}

func countReports(dir string) (int, error) {
	n, err := reportFiles(dir)
	return len(n), err
}

func listReports(dir string, n int) int {
	names, err := reportFiles(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(names) > n {
		names = names[len(names)-n:]
	}
	for _, name := range names {
		var rep Report
		data, err := os.ReadFile(name)
		if err != nil || json.Unmarshal(data, &rep) != nil {
			continue
		}
		text := strings.Join(strings.Fields(rep.Text), " ")
		if len([]rune(text)) > 80 {
			text = string([]rune(text)[:80]) + "…"
		}
		fmt.Printf("%s  %s  %-28s  %s\n", rep.Time.Local().Format("Jan 02 15:04"), rep.ID, rep.Version, text)
	}
	return 0
}

func showReport(dir, id string) int {
	names, _ := filepath.Glob(filepath.Join(dir, "*-"+filepath.Base(id)+".json"))
	if len(names) == 0 {
		fmt.Fprintln(os.Stderr, errors.New("no report "+id))
		return 1
	}
	data, err := os.ReadFile(names[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	os.Stdout.Write(data)
	return 0
}
