package dashboard

import (
	"fmt"
	"strings"

	"github.com/jhleath/archil-rex/internal/banner"
)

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
	for _, l := range strings.Split(strings.Trim(banner.Text(), "\n"), "\n") {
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
