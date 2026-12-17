// Package progress shows a step that takes a while: a spinner and a timer
// while it runs, then a check mark (or a cross) and how long it took. The
// installer, the dashboard and the template all draw steps the same way.
package progress

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"golang.org/x/term"
)

var frames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

const (
	cyan, green, red, dim, off, clearEOL = "\x1b[36m", "\x1b[32m", "\x1b[31m", "\x1b[2m", "\x1b[0m", "\x1b[K"
)

// Frame is the spinner frame for an animation tick.
func Frame(tick int) string { return frames[tick%len(frames)] }

// Elapsed formats a duration like the installer: 7s, or 1m 05s.
func Elapsed(d time.Duration) string {
	s := int(d.Round(time.Second) / time.Second)
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	return fmt.Sprintf("%dm %02ds", s/60, s%60)
}

// Step is one step being shown.
type Step struct {
	w     io.Writer
	label string
	start time.Time
	live  bool
	stop  chan struct{}
	wg    sync.WaitGroup
	once  sync.Once
}

// Start shows label with a spinner on standard output until Done or Fail.
func Start(label string) *Step {
	s := &Step{w: os.Stdout, label: label, start: time.Now(), stop: make(chan struct{}),
		live: term.IsTerminal(int(os.Stdout.Fd()))}
	if !s.live {
		fmt.Fprintf(s.w, "  … %s\n", label)
		return s
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for i := 0; ; i++ {
			fmt.Fprintf(s.w, "\r  %s%s%s %s %s%s%s%s", cyan, Frame(i), off, s.label, dim, Elapsed(time.Since(s.start)), off, clearEOL)
			select {
			case <-s.stop:
				return
			case <-t.C:
			}
		}
	}()
	return s
}

func (s *Step) end(line string) {
	s.once.Do(func() {
		close(s.stop)
		s.wg.Wait()
		fmt.Fprint(s.w, "\r"+line+clearEOL+"\n")
	})
}

// Done marks the step finished.
func (s *Step) Done() {
	s.end(fmt.Sprintf("  %s✓%s %s %s%s%s", green, off, s.label, dim, Elapsed(time.Since(s.start)), off))
}

// Fail marks the step failed, with why.
func (s *Step) Fail(err error) {
	s.end(fmt.Sprintf("  %s✗ %s: %v%s", red, s.label, err, off))
}

// Run shows label while f runs.
func Run(label string, f func() error) error {
	s := Start(label)
	if err := f(); err != nil {
		s.Fail(err)
		return err
	}
	s.Done()
	return nil
}
