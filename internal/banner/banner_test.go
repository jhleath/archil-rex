package banner

import "testing"

func TestBannerLinesAlign(t *testing.T) {
	lines := Lines("rex-dispatch", "")
	for _, l := range lines[1:] {
		if len([]rune(l)) != len([]rune(lines[0])) {
			t.Errorf("banner lines differ in width: %q vs %q", l, lines[0])
		}
	}
}
