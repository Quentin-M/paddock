package warm

import (
	"strings"
	"unicode"
)

// parseBox is the lines of Claude Code's input box on a screen: those between the lowest pair of
// horizontal rules whose first line opens with the prompt marker. The first line loses the marker
// and the space after it; every line loses the padding a terminal adds, and a wrapped line its
// indent. A marker typed into the box stays, so it fails a match. ok is false when no such box is
// on screen (a dialog, a mode that draws another marker, a half-drawn frame).
func parseBox(screen string) (box []string, ok bool) {
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(screen, "\u00a0", " "), "\r", ""), "\n")
	var rules []int
	for i, l := range lines {
		if strings.HasPrefix(l, "─") {
			rules = append(rules, i)
		}
	}
	for k := len(rules) - 2; k >= 0; k-- {
		top, bot := rules[k], rules[k+1]
		if bot <= top+1 || !strings.HasPrefix(lines[top+1], "❯") {
			continue
		}
		for i := top + 1; i < bot; i++ {
			s := lines[i]
			if i == top+1 {
				s = strings.TrimPrefix(strings.TrimPrefix(s, "❯"), " ")
			} else {
				s = strings.TrimLeft(s, " \t")
			}
			box = append(box, strings.TrimRight(s, " \t"))
		}
		return box, true
	}
	return nil, false
}

// hasDraft is whether anything but whitespace sits in the box.
func hasDraft(box []string) bool {
	for _, l := range box {
		if strings.IndexFunc(l, func(r rune) bool { return !unicode.IsSpace(r) }) >= 0 {
			return true
		}
	}
	return false
}
