package dashboard

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
)

// rows returns the sessions to show. Without a search: open ones, newest
// first, then (if shown) archived ones, most recently archived first. With
// one: every session that matches, best match first.
func (t *tui) rows() []api.Backend {
	if t.st == nil {
		return nil
	}
	words := queryWords(t.query)
	var active, archived, found []api.Backend
	score := map[string]int{}
	for _, b := range t.st.Backends {
		if b.Template || b.Spare || !b.Ready {
			continue
		}
		if len(words) > 0 {
			if n := matchScore(searchText(b), words); n > 0 {
				score[b.Name] = n
				found = append(found, b)
			}
			continue
		}
		if b.Archived {
			archived = append(archived, b)
		} else {
			active = append(active, b)
		}
	}
	if len(words) > 0 && len(found) == 0 {
		// Nothing yet, perhaps mid-word: keep everything in view.
		t.noMatch = true
		var all []api.Backend
		for _, b := range t.st.Backends {
			if !b.Template && !b.Spare && b.Ready {
				all = append(all, b)
			}
		}
		sort.SliceStable(all, func(i, j int) bool { return lastUsed(all[i]).After(lastUsed(all[j])) })
		return all
	}
	t.noMatch = false
	if len(words) > 0 {
		sort.SliceStable(found, func(i, j int) bool {
			if score[found[i].Name] != score[found[j].Name] {
				return score[found[i].Name] > score[found[j].Name]
			}
			return lastUsed(found[i]).After(lastUsed(found[j]))
		})
		return found
	}
	sort.SliceStable(active, func(i, j int) bool { return active[i].CreatedAt.After(active[j].CreatedAt) })
	if !t.showArchived {
		return active
	}
	sort.SliceStable(archived, func(i, j int) bool {
		return archivedAt(archived[i]).After(archivedAt(archived[j]))
	})
	return append(active, archived...)
}

// stopWords don't help find a session.
var stopWords = map[string]bool{"the": true, "and": true, "was": true, "were": true, "with": true, "that": true,
	"this": true, "for": true, "from": true, "what": true, "where": true, "when": true, "thing": true, "about": true,
	"working": true, "doing": true, "some": true, "into": true, "had": true, "have": true, "you": true, "our": true}

// queryWords are the words of a search worth matching: "the thing where I
// was fixing the auth tests" looks for fixing, auth and tests.
func queryWords(q string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len(w) >= 3 && !stopWords[w] {
			out = append(out, w)
		}
	}
	if len(out) == 0 && strings.TrimSpace(q) != "" {
		out = []string{strings.ToLower(strings.TrimSpace(q))}
	}
	return out
}

// matchScore counts the words found in text, matching word starts, so
// "checkout" finds "checked out" no better than it should, and "auth" finds
// "authentication".
func matchScore(text string, words []string) int {
	text = strings.ToLower(text)
	n := 0
	for _, w := range words {
		stem := w
		if len(stem) > 5 {
			stem = stem[:len(stem)-2] // fixing ~ fixes, tests ~ testing
		}
		if strings.Contains(text, stem) {
			n++
		}
	}
	return n
}

func lastUsed(b api.Backend) time.Time {
	if b.Archived {
		return archivedAt(b)
	}
	return b.CreatedAt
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
	// Not remembered: the selected session may only be out of view for a
	// moment, as while it's being reopened.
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
