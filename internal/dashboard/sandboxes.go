package dashboard

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
)

// rows returns the sessions to show, in order: active ones, newest first,
// then archived ones, most recently archived first.
func (t *tui) rows() []api.Backend {
	if t.st == nil {
		return nil
	}
	q := strings.ToLower(strings.TrimSpace(t.query))
	var active, archived []api.Backend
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

func archivedAt(b api.Backend) time.Time {
	if b.ArchivedAt != nil {
		return *b.ArchivedAt
	}
	return b.CreatedAt
}

func searchText(b api.Backend) string {
	parts := []string{b.Name}
	for _, s := range b.Sessions {
		parts = append(parts, s.Label)
	}
	if s := b.Summary; s != nil {
		parts = append(parts, s.Title, s.FirstPrompt, s.LastPrompt, s.LastReply)
	}
	return strings.Join(parts, "\n")
}

func sessionLabel(b api.Backend) string {
	if len(b.Sessions) == 0 {
		if b.LastLabel != "" {
			return b.LastLabel
		}
		return "—"
	}
	s := b.Sessions[0]
	if s.Label != "" {
		return s.Label
	}
	return s.SessionID[len(s.SessionID)-6:]
}

func (t *tui) selectedRow(rows []api.Backend) (int, *api.Backend) {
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

func (t *tui) details(b api.Backend, w int) []string {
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
