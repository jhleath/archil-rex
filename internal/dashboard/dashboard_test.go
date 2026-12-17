package dashboard

import (
	"strings"
	"testing"
)

func TestPadAndFit(t *testing.T) {
	colored := sGreen + "working" + sOff
	if got := visibleLen(pad(colored, 10)); got != 10 {
		t.Errorf("padded width = %d, want 10", got)
	}
	cut := pad(colored, 4)
	if visibleLen(cut) != 4 || !strings.HasSuffix(cut, "…") || !strings.HasPrefix(cut, sGreen) {
		t.Errorf("pad(colored, 4) = %q", cut)
	}
	if got := visibleLen(fit("héllo wörld", 5)); got != 5 {
		t.Errorf("fit width = %d, want 5", got)
	}
}

func TestWrap(t *testing.T) {
	lines := wrap("the quick brown fox jumps over the lazy dog", 12)
	for _, l := range lines {
		if len([]rune(l)) > 12 {
			t.Errorf("line %q is longer than 12", l)
		}
	}
	if strings.Join(lines, " ") != "the quick brown fox jumps over the lazy dog" {
		t.Errorf("wrap lost words: %q", lines)
	}
	if got := wrap(strings.Repeat("x", 25), 10); len(got) != 3 {
		t.Errorf("long word: %q", got)
	}
}

func TestFindBySentence(t *testing.T) {
	sessions := map[string]string{
		"perf":     "General performance slowdown why is everything slow",
		"checkout": "Local code checkout availability can you check out the repo",
		"auth":     "Fix flaky authentication tests",
	}
	for q, want := range map[string]string{
		"the thing where I was fixing the auth tests": "auth",
		"checking out code":                           "checkout",
		"why was it so slow":                          "perf",
	} {
		words := queryWords(q)
		best, bestN := "", 0
		for name, text := range sessions {
			if n := matchScore(text, words); n > bestN {
				best, bestN = name, n
			}
		}
		if best != want {
			t.Errorf("%q found %q (words %v), want %q", q, best, words, want)
		}
	}
}

func TestFitKeys(t *testing.T) {
	keys := []string{"↑↓", "enter switch", "^N new", "^F fork", "^A archive", "^S summarize", "^X delete", "^O all", "^T template", "tab settings"}
	got := strings.Join(fitKeys(append([]string(nil), keys...), 99), "  ")
	if len([]rune(got)) > 99 || strings.Contains(got, "summarize") || !strings.Contains(got, "tab settings") {
		t.Fatalf("fitKeys(99) = %q", got)
	}
	if got := fitKeys(append([]string(nil), keys...), 200); len(got) != len(keys) {
		t.Fatalf("fitKeys dropped keys that fit: %q", got)
	}
}
