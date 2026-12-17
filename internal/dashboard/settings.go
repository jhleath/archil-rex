package dashboard

import (
	"fmt"
	"strings"

	"github.com/jhleath/archil-rex/internal/banner"
)

// settingsLines draws the settings view. Callers hold t.mu.
func (t *tui) settingsLines(w int) []string {
	var out []string
	add := func(s string) { out = append(out, s) }
	for _, l := range strings.Split(strings.Trim(banner.Text(), "\n"), "\n") {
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
	add(" " + sBold + pad("Rex host", 17) + sOff + "Add Host… in Rex, and enter " + st.Address)
	add(" " + sBold + pad("State", 17) + sOff + st.Options.StateDir)
	return out
}
