package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// The sandboxes session runs this: a table of every session's sandbox,
// active and archived, with search, a summary of the selected one, and keys
// to archive, restore, delete, and open the template.

const (
	sBold, sDim, sRev  = "\x1b[1m", "\x1b[2m", "\x1b[7m"
	sGreen, sYellow    = "\x1b[32m", "\x1b[33m"
	sRed, sCyan, sOff  = "\x1b[31m", "\x1b[36m", "\x1b[0m"
	clearToEOL, homeTo = "\x1b[K", "\x1b[H"
)

type tui struct {
	client *http.Client
	fd     int

	mu      sync.Mutex
	st      *statusView
	stErr   error
	busy    map[string]string // backend -> what's happening to it
	message string
	msgAt   time.Time

	selected  string // backend name
	query     string
	searching bool
	view      string // "" for sandboxes, or "settings"
	confirm   string // backend awaiting a yes to delete, or "signout"
	leave     string // set by a key: what to open in this terminal
	lastFrame string
	changed   chan struct{}
}

func runTUI(client *http.Client) int {
	signal.Ignore(os.Interrupt)
	t := &tui{client: client, fd: int(os.Stdin.Fd()), busy: map[string]string{}, changed: make(chan struct{}, 1)}
	go t.fetchLoop()
	for {
		raw, rawErr := term.MakeRaw(t.fd)
		fmt.Print("\x1b[?25l\x1b[2J")
		t.lastFrame = ""
		what := t.loop()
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

func (t *tui) fetch() (*statusView, error) {
	resp, err := t.client.Get("http://rex-dispatch/api/status")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var st statusView
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return nil, err
	}
	return &st, nil
}

// redrawMu serializes drawing, which happens from the key loop and the
// fetcher.
var redrawMu sync.Mutex

func (t *tui) redraw() {
	redrawMu.Lock()
	defer redrawMu.Unlock()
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

// rows returns the sessions to show, in order: active ones, newest first,
// then archived ones, most recently archived first.
func (t *tui) rows() []backendInfo {
	if t.st == nil {
		return nil
	}
	q := strings.ToLower(strings.TrimSpace(t.query))
	var active, archived []backendInfo
	for _, b := range t.st.Backends {
		if b.Template || b.Spare || !b.Ready {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(searchText(b)), q) {
			continue
		}
		if b.Archived {
			archived = append(archived, b)
		} else {
			active = append(active, b)
		}
	}
	sort.SliceStable(active, func(i, j int) bool { return active[i].CreatedAt.After(active[j].CreatedAt) })
	sort.SliceStable(archived, func(i, j int) bool {
		return archivedAt(archived[i]).After(archivedAt(archived[j]))
	})
	return append(active, archived...)
}

func archivedAt(b backendInfo) time.Time {
	if b.ArchivedAt != nil {
		return *b.ArchivedAt
	}
	return b.CreatedAt
}

func searchText(b backendInfo) string {
	parts := []string{b.Name}
	for _, s := range b.Sessions {
		parts = append(parts, s.Label)
	}
	if s := b.Summary; s != nil {
		parts = append(parts, s.Title, s.FirstPrompt, s.LastPrompt, s.LastReply)
	}
	return strings.Join(parts, "\n")
}

func sessionLabel(b backendInfo) string {
	if len(b.Sessions) == 0 {
		return "—"
	}
	s := b.Sessions[0]
	if s.Label != "" {
		return s.Label
	}
	return s.SessionID[len(s.SessionID)-6:]
}

func (t *tui) selectedRow(rows []backendInfo) (int, *backendInfo) {
	for i := range rows {
		if rows[i].Name == t.selected {
			return i, &rows[i]
		}
	}
	if len(rows) == 0 {
		return -1, nil
	}
	t.selected = rows[0].Name
	return 0, &rows[0]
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
	if k == "tab" || (!t.searching && (k == "1" || k == "2")) {
		switch {
		case k == "1":
			t.view = ""
		case k == "2":
			t.view = "settings"
		case t.view == "":
			t.view = "settings"
		default:
			t.view = ""
		}
		t.searching = false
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
	if t.searching {
		switch k {
		case "esc":
			t.searching, t.query = false, ""
		case "enter":
			t.searching = false
		case "backspace":
			if r := []rune(t.query); len(r) > 0 {
				t.query = string(r[:len(r)-1])
			}
		case "up":
			move(-1)
		case "down":
			move(1)
		default:
			if len([]rune(k)) == 1 && k >= " " {
				t.query += k
			}
		}
		return
	}
	switch k {
	case "up", "k":
		move(-1)
	case "down", "j":
		move(1)
	case "/":
		t.searching = true
	case "esc":
		t.query = ""
	case "t", "T":
		t.leave = "template"
	case "a":
		if sel != nil && !sel.Archived {
			t.act(sel.Name, "archive", "Archiving")
		}
	case "r", "enter":
		if sel != nil && sel.Archived {
			t.act(sel.Name, "restore", "Restoring")
		} else if sel != nil && k == "enter" {
			t.say("That session is open in Rex: switch to " + sessionLabel(*sel) + " there.")
		}
	case "s":
		if sel != nil && !sel.Archived {
			t.act(sel.Name, "summarize", "Summarizing")
		}
	case "x", "d":
		if sel != nil {
			t.confirm = sel.Name
		}
	}
}

// post sends a settings change in the background. Callers hold t.mu.
func (t *tui) post(path string, body any, done string) {
	go func() {
		raw, _ := json.Marshal(body)
		resp, err := t.client.Post("http://rex-dispatch"+path, "application/json", strings.NewReader(string(raw)))
		if err == nil {
			var r struct{ Error string }
			_ = json.NewDecoder(resp.Body).Decode(&r)
			resp.Body.Close()
			if r.Error != "" {
				err = fmt.Errorf("%s", r.Error)
			} else if resp.StatusCode >= 300 {
				err = fmt.Errorf("%s", resp.Status)
			}
		}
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
		var r struct{ Error string }
		resp, err := t.client.Post("http://rex-dispatch/api/backends/"+name+"/"+action, "application/json", nil)
		if err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&r)
			resp.Body.Close()
			if r.Error != "" {
				err = fmt.Errorf("%s", r.Error)
			}
		}
		t.mu.Lock()
		delete(t.busy, name)
		if err != nil {
			t.say(sRed + doing + " " + name + " failed: " + err.Error() + sOff)
		} else {
			t.say(map[string]string{
				"archive":   "Archived " + name + ". It's paused and hidden from Rex; press r to restore it.",
				"restore":   "Restored " + name + ". It's back in Rex.",
				"delete":    "Deleted " + name + ".",
				"summarize": "Updated the summary.",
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
		tmpl := ""
		for _, b := range st.Backends {
			switch {
			case b.Template:
				tmpl = b.Machine
			case b.Spare:
				nSpare++
			case b.Archived:
				nArchived++
			case b.Ready:
				nActive++
			}
		}
		head += fmt.Sprintf(sDim+"  ·  %d open  ·  %d archived  ·  %d spare ready  ·  template %s", nActive, nArchived, nSpare, orDash(tmpl))
		if !st.Claude.LoggedIn {
			head += "  ·  " + sOff + sYellow + "Claude not signed in (press t)"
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
			add(sDim + "  Nothing matches “" + t.query + "”." + sOff)
		} else {
			add(sDim + "  No sessions yet. Press ⌘N on this host for a session in a fresh sandbox." + sOff)
		}
	}
	for i := start; i < len(rows) && i < start+room; i++ {
		b := rows[i]
		if b.Archived && !shownArchivedHeader {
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
	case t.searching:
		foot = " / " + t.query + sRev + " " + sOff + sDim + "   enter to keep · esc to clear" + sOff
	case t.message != "" && time.Since(t.msgAt) < 6*time.Second:
		foot = " " + t.message
	default:
		keys := []string{"tab settings", "↑↓ select", "/ search"}
		if sel != nil && sel.Archived {
			keys = append(keys, "r restore")
		} else if sel != nil {
			keys = append(keys, "a archive", "s summarize")
		}
		if sel != nil {
			keys = append(keys, "x delete")
		}
		keys = append(keys, "t template")
		foot = sDim + " " + strings.Join(keys, "  ·  ")
		if t.query != "" {
			foot += "  ·  filter: “" + t.query + "” (esc clears)"
		}
		foot += sOff
	}
	add(foot)
	for len(lines) > h {
		lines = lines[:h]
	}
	return strings.Join(lines, clearToEOL+"\r\n")
}

func (t *tui) details(b backendInfo, w int) []string {
	var out []string
	s := b.Summary
	title := ""
	if s != nil {
		title = s.Title
	}
	if title == "" {
		title = sessionLabel(b)
	}
	head := " " + sBold + oneLine(title) + sOff + sDim + "  ·  " + b.Name
	if b.Archived {
		head += "  ·  archived " + agoPhrase(archivedAt(b))
	} else {
		head += "  ·  started " + agoPhrase(b.CreatedAt)
	}
	out = append(out, head+sOff)
	if s != nil && s.Title == "" && s.FirstPrompt == "" && s.LastReply == "" {
		out = append(out, sDim+" Nothing asked of Claude here yet."+sOff)
		return out
	}
	if s == nil {
		out = append(out, sDim+" No summary yet. One appears after Claude finishes something, or press s."+sOff)
		return out
	}
	label := func(name, text string, max int) {
		text = oneLine(text)
		if text == "" {
			return
		}
		ls := wrap(text, w-12)
		for i, l := range ls {
			if i == max {
				break
			}
			prefix := "          "
			if i == 0 {
				prefix = " " + sDim + pad(name, 9) + sOff
			}
			if i == max-1 && len(ls) > max {
				l = strings.TrimRight(l, " ") + "…"
			}
			out = append(out, prefix+l)
		}
	}
	label("Asked", s.FirstPrompt, 2)
	if s.LastPrompt != "" && oneLine(s.LastPrompt) != oneLine(s.FirstPrompt) {
		label("Lately", s.LastPrompt, 1)
	}
	label("Claude", s.LastReply, 3)
	stats := fmt.Sprintf(" "+sDim+"$%.2f  ·  +%d −%d lines  ·  summary from %s"+sOff, s.CostUSD, s.LinesAdded, s.LinesRemoved, agoPhrase(s.UpdatedAt))
	out = append(out, stats)
	return out
}

func claudeState(p string) string {
	switch p {
	case "working":
		return sGreen + "working" + sOff
	case "blocked":
		return sYellow + "waiting on you" + sOff
	case "":
		return sDim + "—" + sOff
	}
	return p
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func ago(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func agoPhrase(t time.Time) string {
	if a := ago(t); a != "now" {
		return a + " ago"
	}
	return "just now"
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// pad fits s to exactly n visible columns.
func pad(s string, n int) string {
	if v := visibleLen(s); v > n {
		return cutVisible(s, n-1) + "…"
	} else {
		return s + strings.Repeat(" ", n-v)
	}
}

// fit cuts a line to the screen width.
func fit(s string, w int) string {
	if visibleLen(s) <= w {
		return s
	}
	return cutVisible(s, w-1) + "…" + sOff
}

// cutVisible keeps the first n visible characters of s, and its escape codes.
func cutVisible(s string, n int) string {
	var b strings.Builder
	seen := 0
	for i := 0; i < len(s); {
		if loc := ansiPattern.FindStringIndex(s[i:]); loc != nil && loc[0] == 0 {
			b.WriteString(s[i : i+loc[1]])
			i += loc[1]
			continue
		}
		r := []rune(s[i:])[0]
		if seen >= n {
			i += len(string(r))
			continue
		}
		b.WriteRune(r)
		seen++
		i += len(string(r))
	}
	return b.String()
}

func wrap(s string, w int) []string {
	if w < 10 {
		w = 10
	}
	var out []string
	line := ""
	for _, word := range strings.Fields(s) {
		for len([]rune(word)) > w {
			r := []rune(word)
			if line != "" {
				out = append(out, line)
				line = ""
			}
			out = append(out, string(r[:w]))
			word = string(r[w:])
		}
		if line == "" {
			line = word
		} else if len([]rune(line))+1+len([]rune(word)) <= w {
			line += " " + word
		} else {
			out = append(out, line)
			line = word
		}
	}
	if line != "" {
		out = append(out, line)
	}
	return out
}

// readKeys waits up to d for input and returns the keys typed, with arrows,
// enter, escape and backspace named.
func readKeys(fd int, d time.Duration) []string {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, int(d/time.Millisecond))
	if err != nil || n == 0 {
		return nil
	}
	buf := make([]byte, 256)
	m, err := unix.Read(fd, buf)
	if err != nil || m == 0 {
		time.Sleep(d) // no terminal: just keep drawing
		return nil
	}
	in := buf[:m]
	var keys []string
	for len(in) > 0 {
		switch {
		case len(in) >= 3 && in[0] == 0x1b && (in[1] == '[' || in[1] == 'O'):
			switch in[2] {
			case 'A':
				keys = append(keys, "up")
			case 'B':
				keys = append(keys, "down")
			}
			// Skip the rest of the sequence.
			j := 2
			for j < len(in) && !(in[j] >= 0x40 && in[j] <= 0x7e) {
				j++
			}
			in = in[min(j+1, len(in)):]
		case in[0] == 0x1b:
			keys = append(keys, "esc")
			in = in[1:]
		case in[0] == '\r' || in[0] == '\n':
			keys = append(keys, "enter")
			in = in[1:]
		case in[0] == '\t':
			keys = append(keys, "tab")
			in = in[1:]
		case in[0] == 0x7f || in[0] == 0x08:
			keys = append(keys, "backspace")
			in = in[1:]
		case in[0] < 0x20:
			in = in[1:]
		default:
			r := []rune(string(in))
			keys = append(keys, string(r[0]))
			in = in[len(string(r[0])):]
		}
	}
	return keys
}

// settingsLines draws the settings view. Callers hold t.mu.
func (t *tui) settingsLines(w int) []string {
	var out []string
	add := func(s string) { out = append(out, s) }
	for _, l := range strings.Split(strings.Trim(bannerText(), "\n"), "\n") {
		add(l)
	}
	add("")
	st := t.st
	if st == nil {
		return out
	}
	row := func(name, value, keys string) {
		add(" " + sBold + pad(name, 17) + sOff + pad(value, 34) + "  " + sDim + keys + sOff)
	}
	claude := sYellow + "not signed in" + sOff
	claudeKeys := "l  sign in"
	if st.Claude.LoggedIn {
		claude = sGreen + "✓ signed in" + sOff
		if !st.Claude.LoggedInAt.IsZero() {
			claude += sDim + " since " + st.Claude.LoggedInAt.Local().Format("Jan 2") + sOff
		}
		claudeKeys = "l  sign in again  ·  o  sign out"
	}
	row("Claude", claude, claudeKeys)
	add("")
	row("Template", st.Template.Name+sDim+" · "+orDash(st.Template.Status)+sOff, "t  open it, to change what new sessions start with")
	add("")
	row("Spare sandboxes", fmt.Sprintf("%d kept ready", st.Options.Spares), "+ −  more or fewer, so new sessions open at once")
	add("")
	closed := map[string]string{"delete": "deleted", "pause": "paused", "keep": "kept running"}[st.Options.OnClose]
	row("Closed sessions", "their sandboxes are "+orDash(closed), "set with -on-close")
	add("")
	add(" " + sBold + pad("Rex host", 17) + sOff + "Add Host… in Rex, and paste " + st.Socket)
	if st.Options.HTTP != "" {
		add(" " + sBold + pad("Web page", 17) + sOff + "http://" + st.Options.HTTP)
	}
	add(" " + sBold + pad("State", 17) + sOff + st.Options.StateDir)
	return out
}

// setupStep is the first-run step to do next: 1 sign in to Archil, 2 build
// the template, 3 sign in to Claude, or 0 when there's nothing left. Callers
// hold t.mu.
func (t *tui) setupStep() int {
	st := t.st
	switch {
	case st == nil:
		return 0
	case !st.Setup.Archil && !st.Ready:
		return 1
	case !st.Ready:
		return 2
	case !st.Claude.LoggedIn:
		return 3
	}
	return 0
}

// setupLines draws the first-run steps. Callers hold t.mu.
func (t *tui) setupLines(step, w int) []string {
	var out []string
	add := func(s string) { out = append(out, s) }
	for _, l := range strings.Split(strings.Trim(bannerText(), "\n"), "\n") {
		add(l)
	}
	add("")
	add(" Welcome. Three steps, and every new session on this host gets a sandbox of its own, running Claude.")
	add("")
	item := func(n int, title, detail, action string) {
		mark := sDim + fmt.Sprintf(" %d ", n) + sOff
		switch {
		case n < step:
			mark = sGreen + " ✓ " + sOff
		case n == step:
			mark = sBold + sCyan + fmt.Sprintf(" %d ", n) + sOff
		}
		head := mark + " " + sBold + title + sOff
		if n == step && action != "" {
			head += "   " + sRev + " " + action + " " + sOff
		}
		add(head)
		for _, l := range wrap(detail, max(20, w-8)) {
			add("     " + sDim + l + sOff)
		}
		add("")
	}
	st := t.st
	item(1, "Sign in to Archil", "rex-dispatch makes a sandbox for each session with your Archil account. Signing in opens a link where you approve it; nothing to copy.", "press enter")
	tmplDetail := "A sandbox with Rex and Claude Code installed, which every session is a copy of. Building it takes a few minutes, and starts by itself."
	action := ""
	if step == 2 {
		switch st.Setup.Template {
		case "failed":
			tmplDetail = "Building the template failed: " + st.Setup.Error
			action = "press r to try again"
		default:
			action = "building…"
		}
	}
	item(2, "Build the template", tmplDetail, action)
	if step == 2 && len(st.Setup.Log) > 0 {
		out = out[:len(out)-1]
		for _, l := range st.Setup.Log {
			add("     " + sDim + "│ " + oneLine(l) + sOff)
		}
		add("")
	}
	item(3, "Sign in to Claude", "Makes a long-lived token for your sandboxes, so every session starts signed in.", "press enter")
	add(" " + sDim + "Then press ⌘N on this host for a new session. Press t later to change what's in the template:" + sOff)
	add(" " + sDim + "tools, repositories, credentials." + sOff)
	return out
}
