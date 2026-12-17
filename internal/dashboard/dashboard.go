package dashboard

import (
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
	"golang.org/x/term"
)

const (
	sBold, sDim, sRev  = "\x1b[1m", "\x1b[2m", "\x1b[7m"
	sGreen, sYellow    = "\x1b[32m", "\x1b[33m"
	sRed, sCyan, sOff  = "\x1b[31m", "\x1b[36m", "\x1b[0m"
	clearToEOL, homeTo = "\x1b[K", "\x1b[H"
)

type tui struct {
	client *api.Client
	fd     int

	mu      sync.Mutex
	st      *api.Status
	stErr   error
	busy    map[string]string // backend -> what's happening to it
	message string
	msgAt   time.Time

	selected     string // backend name
	query        string
	showArchived bool
	noMatch      bool   // the search matches nothing (yet), so everything is listed
	view         string // "" for sandboxes, or "settings"
	confirm      string // backend awaiting a yes to delete, or "signout"
	leave        string // set by a key: what to open in this terminal
	reporting    bool   // the search box is taking a problem report
	report       string
	lastFrame    string
	changed      chan struct{}
	away         atomic.Bool // the terminal is lent to the template or a sign-in: draw nothing
}

func runTUI(client *api.Client) int {
	signal.Ignore(os.Interrupt)
	t := &tui{client: client, fd: int(os.Stdin.Fd()), busy: map[string]string{}, changed: make(chan struct{}, 1)}
	go t.fetchLoop()
	for {
		raw, rawErr := term.MakeRaw(t.fd)
		fmt.Print("\x1b[?25l\x1b[2J")
		t.lastFrame = ""
		what := t.loop()
		t.away.Store(true)
		redrawMu.Lock() // let a redraw already under way finish before the terminal is lent out
		redrawMu.Unlock()
		if rawErr == nil {
			_ = term.Restore(t.fd, raw)
		}
		fmt.Print("\x1b[H\x1b[2J\x1b[?25h")
		if what == "archil-login" {
			t.mu.Lock()
			var cmd []string
			if t.st != nil {
				cmd = t.st.Options.Archil
			}
			t.mu.Unlock()
			archilLogin(client, cmd)
		} else {
			openTemplate(client, what)
		}
		t.away.Store(false)
		t.refresh()
	}
}

func (t *tui) refresh() {
	select {
	case t.changed <- struct{}{}:
	default:
	}
}

func (t *tui) fetchLoop() {
	go t.animate()
	tick := time.NewTicker(2 * time.Second)
	for {
		st, err := t.fetch()
		t.mu.Lock()
		if err == nil {
			t.st = st
		}
		t.stErr = err
		t.mu.Unlock()
		t.redraw()
		select {
		case <-tick.C:
		case <-t.changed:
		}
	}
}

func (t *tui) fetch() (*api.Status, error) {
	return t.client.Status()
}

// redrawMu serializes drawing, which happens from the key loop and the
// fetcher.
var redrawMu sync.Mutex

func (t *tui) redraw() {
	redrawMu.Lock()
	defer redrawMu.Unlock()
	if t.away.Load() {
		return
	}
	w, h, err := term.GetSize(t.fd)
	if err != nil || w < 20 || h < 5 {
		w, h = 100, 30
	}
	t.mu.Lock()
	frame := t.frame(w, h)
	t.mu.Unlock()
	if frame == t.lastFrame {
		return
	}
	t.lastFrame = frame
	os.Stdout.WriteString(homeTo + frame + "\x1b[J")
}

// loop handles keys until the person asks to open the template or sign in,
// and says which.
func (t *tui) loop() string {
	t.redraw()
	for {
		keys := readKeys(t.fd, 500*time.Millisecond)
		for _, k := range keys {
			t.handle(k)
			t.mu.Lock()
			what := t.leave
			t.leave = ""
			t.mu.Unlock()
			if what != "" {
				return what
			}
		}
		t.redraw()
	}
}

// handle acts on one key.
func (t *tui) handle(k string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rows := t.rows()
	i, sel := t.selectedRow(rows)
	move := func(d int) {
		if len(rows) == 0 {
			return
		}
		i = (i + d + len(rows)) % len(rows)
		t.selected = rows[i].Name
	}

	if t.confirm != "" {
		name := t.confirm
		t.confirm = ""
		yes := k == "y" || k == "Y"
		switch {
		case name == "signout" && yes:
			t.post("/api/logout", map[string]any{}, "Signed out. New sandboxes won't be signed in to Claude.")
		case name == "signout":
		case yes:
			t.act(name, "delete", "Deleting")
		default:
			t.say("Kept " + name + ".")
		}
		return
	}
	if t.reporting {
		switch k {
		case "esc":
			t.reporting, t.report = false, ""
		case "enter":
			if strings.TrimSpace(t.report) != "" {
				t.sendReport(strings.TrimSpace(t.report))
				t.reporting, t.report = false, ""
			}
		case "backspace":
			if r := []rune(t.report); len(r) > 0 {
				t.report = string(r[:len(r)-1])
			}
		case "ctrl+u":
			t.report = ""
		default:
			if len([]rune(k)) == 1 && k >= " " {
				t.report += k
			}
		}
		return
	}
	if k == "ctrl+r" && t.setupStep() == 0 && t.st != nil && t.st.Options.Reports {
		t.reporting, t.view = true, ""
		return
	}
	if k == "tab" {
		switch {
		case t.view == "":
			t.view = "settings"
		default:
			t.view = ""
		}
		return
	}
	if t.view == "" && t.setupStep() != 0 {
		switch step := t.setupStep(); {
		case k == "enter" && step == 1:
			t.leave = "archil-login"
		case (k == "enter" || k == "r") && step == 2 && t.st.Setup.Template == "failed":
			t.post("/api/template/retry", map[string]any{}, "Trying again.")
		case k == "enter" && step == 3:
			t.leave = "login"
		}
		return
	}
	if t.view == "settings" {
		spares := 0
		loggedIn := false
		if t.st != nil {
			spares, loggedIn = t.st.Options.Spares, t.st.Claude.LoggedIn
		}
		switch k {
		case "l", "L":
			t.leave = "login"
		case "t", "T":
			t.leave = "template"
		case "o", "O":
			if loggedIn {
				t.confirm = "signout"
			}
		case "+", "=":
			t.post("/api/settings", map[string]any{"spares": spares + 1}, fmt.Sprintf("Keeping %d spares ready.", spares+1))
		case "-", "_":
			n := max(0, spares-1)
			t.post("/api/settings", map[string]any{"spares": n}, fmt.Sprintf("Keeping %d spares ready.", n))
		}
		return
	}
	// The sessions list: whatever you type goes in the search box, and
	// ctrl keys act on the selected session.
	switch k {
	case "up":
		move(-1)
	case "down":
		move(1)
	case "esc", "ctrl+u":
		t.query = ""
	case "backspace":
		if r := []rune(t.query); len(r) > 0 {
			t.query = string(r[:len(r)-1])
		}
	case "ctrl+w":
		q := strings.TrimRight(t.query, " ")
		t.query = q[:strings.LastIndex(q, " ")+1]
	case "enter":
		// Pick up the selected session where it left off.
		switch {
		case t.noMatch || (sel == nil && strings.TrimSpace(t.query) != ""):
			t.start()
		case sel == nil:
		case sel.Archived:
			t.act(sel.Name, "restore", "Reopening")
			t.query, t.selected = "", sel.Name
		default:
			t.act(sel.Name, "show", "Switching to")
		}
	case "ctrl+n":
		t.start()
	case "ctrl+o":
		t.showArchived = !t.showArchived
	case "ctrl+t":
		t.leave = "template"
	case "ctrl+a":
		if sel != nil && !sel.Archived {
			t.act(sel.Name, "archive", "Archiving")
		}
	case "ctrl+f":
		if sel != nil {
			t.act(sel.Name, "fork", "Forking")
		}
	case "ctrl+s":
		if sel != nil && !sel.Archived {
			t.act(sel.Name, "summarize", "Summarizing")
		}
	case "ctrl+x":
		if sel != nil {
			t.confirm = sel.Name
		}
	default:
		if len([]rune(k)) == 1 && k >= " " {
			t.query += k
			t.selected = "" // the best match
		}
	}
}

// start opens a new session whose Claude starts on what's in the search
// box. Callers hold t.mu.
func (t *tui) start() {
	prompt := strings.TrimSpace(t.query)
	if prompt == "" || t.busy["(new)"] != "" {
		return
	}
	t.busy["(new)"] = "Starting…"
	t.query, t.selected = "", ""
	t.say("Starting a session for “" + prompt + "”. Rex switches to it in a few seconds.")
	go func() {
		var res struct {
			Name string `json:"name"`
		}
		err := t.client.Post(api.StartPath, api.Start{Prompt: prompt}, &res)
		t.mu.Lock()
		delete(t.busy, "(new)")
		if err != nil {
			t.say(sRed + "Starting a session failed: " + err.Error() + sOff)
		} else {
			t.selected = res.Name
			t.say("Started " + res.Name + ", with Claude on “" + prompt + "”.")
		}
		t.mu.Unlock()
		t.refresh()
	}()
	t.refresh()
}

// sendReport sends a problem report in the background. Callers hold t.mu.
func (t *tui) sendReport(text string) {
	t.say("Sending your report…")
	go func() {
		var res struct {
			ID string `json:"id"`
		}
		err := t.client.Post(api.ReportPath, api.Report{Text: text}, &res)
		t.mu.Lock()
		if err != nil {
			t.say(sRed + "Couldn't send the report: " + err.Error() + sOff)
		} else {
			t.say(sGreen + "Sent, thank you! Your report is " + res.ID + "." + sOff)
		}
		t.mu.Unlock()
		t.refresh()
	}()
	t.refresh()
}

// post sends a settings change in the background. Callers hold t.mu.
func (t *tui) post(path string, body any, done string) {
	go func() {
		err := t.client.Post(path, body, nil)
		t.mu.Lock()
		if err != nil {
			t.say(sRed + err.Error() + sOff)
		} else {
			t.say(done)
		}
		t.mu.Unlock()
		t.refresh()
	}()
}

func (t *tui) say(s string) {
	t.message, t.msgAt = s, time.Now()
}

// act runs an action in the background. Callers hold t.mu.
func (t *tui) act(name, action, doing string) {
	if t.busy[name] != "" {
		return
	}
	t.busy[name] = doing + "…"
	go func() {
		err := t.client.Post(api.BackendActionPath(name, action), nil, nil)
		t.mu.Lock()
		delete(t.busy, name)
		if err != nil {
			t.say(sRed + doing + " " + name + " failed: " + err.Error() + sOff)
		} else {
			t.say(map[string]string{
				"archive":   "Archived " + name + ". It's paused and out of Rex; type what it was about to find it again.",
				"restore":   "Reopened " + name + ". It's back in Rex, with Claude picking up where it left off.",
				"fork":      "Forking " + name + ". The copy appears in Rex in a few seconds, with Claude picking up from the same point.",
				"delete":    "Deleted " + name + ".",
				"summarize": "Updated the summary.",
				"show":      "Switched Rex to " + name + ".",
			}[action])
		}
		t.mu.Unlock()
		t.refresh()
	}()
	t.refresh()
}

// frame draws the whole screen. Callers hold t.mu.
func (t *tui) frame(w, h int) string {
	var lines []string
	add := func(s string) { lines = append(lines, fit(s, w)) }

	st := t.st
	tab := func(name string, on bool) string {
		if on {
			return sRev + sBold + " " + name + " " + sOff
		}
		return sDim + " " + name + " " + sOff
	}
	head := " " + tab("Sandboxes", t.view == "") + " " + tab("Settings", t.view == "settings")
	if st != nil {
		nActive, nArchived, nSpare := 0, 0, 0
		cost := 0.0
		for _, b := range st.Backends {
			if b.Summary != nil && !b.Template {
				cost += b.Summary.CostUSD
			}
			switch {
			case b.Template:
			case b.Spare:
				nSpare++
			case b.Archived:
				nArchived++
			case b.Ready:
				nActive++
			}
		}
		head += fmt.Sprintf(sDim+"  ·  %d open  ·  %d archived  ·  %d spare ready", nActive, nArchived, nSpare)
		if cost > 0 {
			head += fmt.Sprintf("  ·  $%.2f of Claude", cost)
		}
		if !st.Claude.LoggedIn {
			head += "  ·  " + sOff + sYellow + "Claude not signed in (^T)"
		}
		head += sOff
	}
	add(head)
	if t.stErr != nil {
		add(" " + sRed + "Can't reach rex-dispatch: " + t.stErr.Error() + sOff)
	} else {
		add("")
	}

	if t.view == "settings" {
		for _, l := range t.settingsLines(w) {
			add(l)
		}
		for len(lines) < h-1 {
			add("")
		}
		foot := sDim + " tab sandboxes  ·  l sign in  ·  o sign out  ·  t template  ·  + − spares" + sOff
		switch {
		case t.confirm == "signout":
			foot = sYellow + " Sign out? New sandboxes won't be signed in to Claude. Press y to sign out, anything else to stay." + sOff
		case t.reporting:
			foot = sDim + " enter send  esc cancel" + sOff
		case t.message != "" && time.Since(t.msgAt) < 6*time.Second:
			foot = " " + t.message
		}
		add(foot)
		if len(lines) > h {
			lines = lines[:h]
		}
		return strings.Join(lines, clearToEOL+"\r\n")
	}

	if step := t.setupStep(); step != 0 {
		for _, l := range t.setupLines(step, w) {
			add(l)
		}
		for len(lines) < h-1 {
			add("")
		}
		foot := sDim + " tab settings" + sOff
		if t.message != "" && time.Since(t.msgAt) < 6*time.Second {
			foot = " " + t.message
		}
		add(foot)
		if len(lines) > h {
			lines = lines[:h]
		}
		return strings.Join(lines, clearToEOL+"\r\n")
	}

	rows := t.rows()
	si, sel := t.selectedRow(rows)

	// The search box: the first thing you see, and where your typing goes.
	bw := min(w-2, 96)
	add(" " + sDim + "╭" + strings.Repeat("─", bw-2) + "╮" + sOff)
	prompt := sCyan + " ❯ " + sOff
	var text string
	if t.reporting {
		prompt = sYellow + " ! " + sOff
		if t.report == "" {
			text = prompt + sRev + " " + sOff + sDim + " What went wrong? Enter sends it to the rex-dispatch maintainers." + sOff
		} else {
			text = prompt + sBold + t.report + sOff + sRev + " " + sOff + "  " + sDim + "enter sends · esc cancels" + sOff
		}
	} else if t.query == "" {
		text = prompt + sRev + " " + sOff + sDim + " What are you working on? Type to find a session, open or archived." + sOff
	} else {
		hint := "enter picks it up · ^N starts a new session with this"
		if t.noMatch {
			hint = "no match · enter starts a new session with this"
		}
		text = prompt + sBold + t.query + sOff + sRev + " " + sOff + "  " + sDim + hint + sOff
	}
	add(" " + sDim + "│" + sOff + pad(text, bw-2) + sDim + "│" + sOff)
	add(" " + sDim + "╰" + strings.Repeat("─", bw-2) + "╯" + sOff)
	if t.reporting {
		add(sDim + "  Sent with it: rex-dispatch's version and settings, which sandboxes are running or paused," + sOff)
		add(sDim + "  and its recent log. Never session names, prompts, what Claude wrote, or email addresses." + sOff)
	}
	add("")

	// Columns: marker, session, title (flexible), sandbox, machine, claude, when.
	const cSess, cBox, cMach, cClaude, cWhen = 18, 12, 9, 15, 10
	cTitle := w - (2 + cSess + cBox + cMach + cClaude + cWhen + 6)
	if cTitle < 10 {
		cTitle = 10
	}
	row := func(mark, sess, title, box, mach, claude, when string) string {
		return mark + pad(sess, cSess) + " " + pad(title, cTitle) + " " + pad(box, cBox) + " " +
			pad(mach, cMach) + " " + pad(claude, cClaude) + " " + pad(when, cWhen)
	}
	add(sDim + row("  ", "SESSION", "WHAT", "SANDBOX", "MACHINE", "CLAUDE", "") + sOff)

	detailLines := 9
	room := h - len(lines) - detailLines - 2
	if room < 3 {
		room = 3
	}
	// Scroll so the selection is visible.
	start := 0
	if si >= room {
		start = si - room + 1
	}
	shownArchivedHeader := false
	if len(rows) == 0 {
		if t.query != "" {
			add(sDim + "  No sessions yet." + sOff)
		} else if t.hiddenArchived() > 0 {
			add(sDim + "  No open sessions. Press ⌘N on this host for a new one." + sOff)
		} else {
			add(sDim + "  No sessions yet. Press ⌘N on this host for a session in a fresh sandbox." + sOff)
		}
	}

	for i := start; i < len(rows) && i < start+room; i++ {
		b := rows[i]
		if b.Archived && !shownArchivedHeader && t.query == "" {
			shownArchivedHeader = true
			if i > 0 {
				add("")
			}
			add(sDim + "  ARCHIVED" + sOff)
		}
		title := ""
		if b.Summary != nil {
			title = b.Summary.Title
			if title == "" {
				title = b.Summary.FirstPrompt
			}
		}
		title = oneLine(title)
		mach := orDash(b.Machine)
		claude := claudeState(b.Program)
		when := ago(b.CreatedAt)
		if b.Archived {
			claude = sDim + "—" + sOff
			when = ago(archivedAt(b))
		}
		if busy := t.busy[b.Name]; busy != "" {
			claude = sCyan + busy + sOff
		} else if mach == "running" {
			mach = sGreen + mach + sOff
		}
		mark := "  "
		line := row(mark, sessionLabel(b), title, b.Name, mach, claude, when)
		if i == si {
			line = sBold + "▸ " + sOff + sBold + strings.TrimPrefix(line, "  ") + sOff
		} else if b.Archived {
			line = sDim + strings.ReplaceAll(line, sOff, sOff+sDim) + sOff
		}
		add(line)
	}
	if n := t.hiddenArchived(); n > 0 {
		add("")
		add(fmt.Sprintf(sDim+"  + %d archived  ·  type above to find one, or ^O to list them all"+sOff, n))
	}

	// Pad to put the details at the bottom.
	for len(lines) < h-detailLines-1 {
		add("")
	}
	add(sDim + strings.Repeat("─", w) + sOff)
	var detail []string
	if sel != nil {
		detail = t.details(*sel, w)
	}
	for i := 0; i < detailLines-1; i++ {
		if i < len(detail) {
			add(detail[i])
		} else {
			add("")
		}
	}

	// The last line: what you can do, or what's happening.
	var foot string
	switch {
	case t.confirm != "":
		foot = sYellow + " Delete " + t.confirm + " and everything in it? Press y to delete, anything else to keep it." + sOff
	case t.message != "" && time.Since(t.msgAt) < 6*time.Second:
		foot = " " + t.message
	default:
		enter := "switch"
		switch {
		case t.noMatch || sel == nil:
			enter = "new session"
		case sel.Archived:
			enter = "reopen"
		}
		keys := []string{"↑↓", "enter " + enter, "^N new"}
		if sel != nil {
			keys = append(keys, "^F fork")
			if !sel.Archived {
				keys = append(keys, "^A archive", "^S summarize")
			}
			keys = append(keys, "^X delete")
		}
		if t.showArchived {
			keys = append(keys, "^O hide archived")
		} else {
			keys = append(keys, "^O all")
		}
		keys = append(keys, "^T template")
		if t.st != nil && t.st.Options.Reports {
			keys = append(keys, "^R report a problem")
		}
		keys = append(keys, "tab settings")
		keys = fitKeys(keys, w-1)
		foot = sDim + " " + strings.Join(keys, "  ")
		foot += sOff
	}
	add(foot)
	for len(lines) > h {
		lines = lines[:h]
	}
	return strings.Join(lines, clearToEOL+"\r\n")
}

// hiddenArchived counts the archived sessions the list leaves out. Callers
// hold t.mu.
func (t *tui) hiddenArchived() int {
	if t.showArchived || t.query != "" || t.st == nil {
		return 0
	}
	n := 0
	for _, b := range t.st.Backends {
		if b.Archived && b.Ready && !b.Template && !b.Spare {
			n++
		}
	}
	return n
}

// animate redraws often while a setup step is running, so its spinner and
// timer move between fetches.
func (t *tui) animate() {
	for range time.Tick(100 * time.Millisecond) {
		t.mu.Lock()
		running := false
		if t.st != nil {
			for _, s := range t.st.Setup.Steps {
				running = running || (s.Took == 0 && !s.Failed)
			}
			running = running && t.st.Setup.Template == "building"
		}
		t.mu.Unlock()
		if running {
			t.redraw()
		}
	}
}

// fitKeys drops key hints, least needed first, until they fit in w columns.
func fitKeys(keys []string, w int) []string {
	optional := []string{"^S summarize", "^R report a problem", "^T template", "^O all", "^O hide archived", "^N new"}
	width := func() int { return len([]rune(strings.Join(keys, "  "))) }
	for width() > w && len(keys) > 2 {
		dropped := false
		for _, o := range optional {
			for i, k := range keys {
				if k == o {
					keys = append(keys[:i:i], keys[i+1:]...)
					dropped = true
					break
				}
			}
			if dropped {
				break
			}
		}
		if !dropped {
			keys = keys[:len(keys)-1]
		}
	}
	return keys
}
