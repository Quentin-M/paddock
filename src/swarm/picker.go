package swarm

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Picker is the room picker's state: what was typed and which match is selected.
type Picker struct {
	Query string
	Sel   int
}

// FilterRooms keeps the rooms whose name or title holds every space-separated term's letters in
// order, fzf-style, case-insensitive. A substring beats a scattered match, an earlier and tighter
// one beats a later one; ties keep the newest activity first.
func FilterRooms(rooms []Room, query string) []Room {
	terms := strings.Fields(strings.ToLower(query))
	if len(terms) == 0 {
		return rooms
	}
	type hit struct {
		r     Room
		score int
	}
	var hits []hit
	for _, r := range rooms {
		hay, total, ok := strings.ToLower(r.Name+" "+r.Title), 0, true
		for _, t := range terms {
			sc, found := matchScore(hay, t)
			if !found {
				ok = false
				break
			}
			total += sc
		}
		if ok {
			hits = append(hits, hit{r, total})
		}
	}
	slices.SortStableFunc(hits, func(a, b hit) int { return a.score - b.score })
	out := make([]Room, len(hits))
	for i, h := range hits {
		out[i] = h.r
	}
	return out
}

// matchScore is lower for better matches: a substring scores its offset, a subsequence 1000 plus
// its span.
func matchScore(hay, q string) (int, bool) {
	if i := strings.Index(hay, q); i >= 0 {
		return i, true
	}
	start, pos := -1, 0
	for _, c := range q {
		i := strings.IndexRune(hay[pos:], c)
		if i < 0 {
			return 0, false
		}
		if start < 0 {
			start = pos + i
		}
		pos += i + utf8.RuneLen(c)
	}
	return 1000 + pos - start, true
}

// Apply handles one chunk of input against the live rooms. done with a name opens that room;
// done with "" quits.
func (p *Picker) Apply(b []byte, rooms []Room) (name string, done bool) {
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case c == 3 || (c == 0x1b && i == len(b)-1):
			return "", true
		case c == 0x1b && i+2 < len(b) && b[i+1] == '[':
			switch b[i+2] {
			case 'A':
				p.Sel--
			case 'B':
				p.Sel++
			}
			i += 2
		case c == '\r' || c == '\n':
			shown := FilterRooms(rooms, p.Query)
			if p.Sel = clamp(p.Sel, len(shown)); len(shown) > 0 {
				return shown[p.Sel].Name, true
			}
		case c == 0x10 || c == 0x0b: // Ctrl-P, Ctrl-K
			p.Sel--
		case c == 0x0e: // Ctrl-N
			p.Sel++
		case c == 0x7f || c == 0x08:
			if r := []rune(p.Query); len(r) > 0 {
				p.Query, p.Sel = string(r[:len(r)-1]), 0
			}
		case c == 0x15: // Ctrl-U
			p.Query, p.Sel = "", 0
		default:
			r, n := utf8.DecodeRune(b[i:])
			if unicode.IsPrint(r) {
				p.Query, p.Sel = p.Query+string(r), 0
			}
			i += n - 1
		}
	}
	p.Sel = clamp(p.Sel, len(FilterRooms(rooms, p.Query)))
	return "", false
}

func clamp(i, n int) int { return min(max(i, 0), max(n-1, 0)) }

// RenderPicker draws the picker: the query line, then the live rooms matching it.
func RenderPicker(rooms []Room, p Picker, w, h int, now time.Time, color bool) string {
	w, h = max(w, 40), max(h, 5)
	shown := FilterRooms(rooms, p.Query)
	sel := clamp(p.Sel, len(shown))
	var lines []string
	emit := func(r row, bg string) { lines = append(lines, r.render(w, color, bg)) }
	var t row
	t.add("Swarm rooms", stBold)
	t.add(fmt.Sprintf(" · %d of %d live", len(shown), len(rooms)), stDim)
	emit(t, "")
	var q row
	q.add("› ", stBold+";"+stCyan)
	q.add(p.Query, stText)
	q.add("▏", stCyan)
	emit(q, "")
	emit(row{}, "")
	switch {
	case len(rooms) == 0:
		emit(row{{"  no live rooms: a room shows here while a member is present", stDim}}, "")
	case len(shown) == 0:
		emit(row{{"  no room matches", stDim}}, "")
	}
	nameW := 12
	for _, r := range shown {
		nameW = max(nameW, min(cells(r.Name), 32))
	}
	room := (h - len(lines) - 2) / 2
	first := max(0, sel-room+1)
	for i := first; i < len(shown) && i < first+room; i++ {
		r := shown[i]
		bg, mark := "", "  "
		if i == sel {
			bg, mark = bgSelect, "› "
		}
		var a row
		a.add(mark, stBold+";"+stCyan)
		a.add(pad(r.Name, nameW), stBold+";"+stCyan)
		a.add("  "+or(r.Title, "untitled"), stText)
		emit(a, bg)
		var b row
		b.add("  "+strings.Repeat(" ", nameW)+"  ", "")
		b.add(fmt.Sprintf("● %d/%d present", r.Live, r.Members), stGreen)
		b.add(fmt.Sprintf(" · %d posts · active %s ago", r.Messages, ago(now, r.UpdatedAt)), stDim)
		emit(b, bg)
	}
	for len(lines) < h-1 {
		emit(row{}, "")
	}
	var k row
	for i, kv := range [][2]string{{"type", "filter"}, {"↑ ↓", "select"}, {"enter", "open"}, {"esc", "quit"}} {
		if i > 0 {
			k.add(" · ", stFaint)
		}
		k.add(kv[0], stBold+";"+stText)
		k.add(" "+kv[1], stDim)
	}
	emit(k, "")
	out := strings.Join(lines, "\n")
	if !color {
		out = strings.TrimRight(out, "\n")
	}
	return out
}
