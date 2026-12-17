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
