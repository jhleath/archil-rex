package dashboard

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
)

// Run is `rex-dispatch status`: a table of every sandbox, or with -watch,
// the dashboard.
func Run(args []string) int {
	home, _ := os.UserHomeDir()
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	sock := fs.String("socket", filepath.Join(home, ".local", "state", "rex-dispatch", "http.sock"), "rex-dispatch's status socket")
	watch := fs.Bool("watch", false, "run the dashboard")
	_ = fs.Parse(args)

	client := api.NewClient(*sock)
	if *watch {
		return runTUI(client)
	}
	st, err := client.Status()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Can't reach rex-dispatch: %v\n", err)
		return 1
	}
	fmt.Print(table(st))
	return 0
}

// table prints every sandbox and what it is doing.
func table(st *api.Status) string {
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
	fmt.Fprintf(&b, "\n %sPress ⌘N on this host in Rex for a new session in a fresh sandbox.%s\n", dim, reset)
	fmt.Fprintf(&b, " %s%d spare kept ready · closed sessions' sandboxes are %sd%s\n", dim, st.Options.Spares, st.Options.OnClose, reset)
	return b.String()
}
