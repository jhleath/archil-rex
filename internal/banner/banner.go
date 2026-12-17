// Package banner draws "rex-dispatch" in block letters, for the first thing
// people see in the dashboard and the template.
package banner

import "strings"

// A three-line block font, for the banner.
var bannerFont = map[rune][3]string{
	'a': {"┏━┓", "┣━┫", "╹ ╹"},
	'c': {"┏━╸", "┃  ", "┗━╸"},
	'd': {"╺┳┓", " ┃┃", "╺┻┛"},
	'e': {"┏━╸", "┣╸ ", "┗━╸"},
	'h': {"╻ ╻", "┣━┫", "╹ ╹"},
	'i': {"╻", "┃", "╹"},
	'p': {"┏━┓", "┣━┛", "╹  "},
	'r': {"┏━┓", "┣┳┛", "╹┗╸"},
	's': {"┏━┓", "┗━┓", "┗━┛"},
	't': {"╺┳╸", " ┃ ", " ╹ "},
	'x': {"╻ ╻", "┏╋┛", "╹ ╹"},
	'-': {"   ", "╺━╸", "   "},
}

// banner renders text in the block font, each line indented by indent.
func Lines(text, indent string) []string {
	var rows [3]strings.Builder
	for i, r := range text {
		g, ok := bannerFont[r]
		if !ok {
			g = [3]string{" ", " ", " "}
		}
		for j := range rows {
			if i > 0 {
				rows[j].WriteString(" ")
			}
			rows[j].WriteString(g[j])
		}
	}
	return []string{indent + rows[0].String(), indent + rows[1].String(), indent + rows[2].String()}
}

// bannerText is the banner with a tagline, ready to print.
func Text() string {
	lines := Lines("rex-dispatch", "  ")
	return "\n" + sCyan + strings.Join(lines, "\n") + sOff + "\n" +
		sDim + "  every Rex session in a sandbox of its own" + sOff + "\n\n"
}

const (
	sCyan = "\x1b[36m"
	sDim  = "\x1b[2m"
	sOff  = "\x1b[0m"
)
