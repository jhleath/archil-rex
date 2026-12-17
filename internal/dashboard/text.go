package dashboard

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func visibleLen(s string) int {
	return len([]rune(ansiPattern.ReplaceAllString(s, "")))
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

// ansiPattern matches terminal escape sequences, which take no width.
var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;?<>=]*[a-zA-Z~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[=>()][0-9A-Za-z]?`)
