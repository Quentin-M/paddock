package swarm

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Styles are SGR parameters; the board composes them over a row's background.
const (
	stBold    = "1"
	stItalic  = "3"
	stDim     = "38;5;244"
	stFaint   = "38;5;239"
	stText    = "38;5;252"
	stGreen   = "38;5;114"
	stYellow  = "38;5;222"
	stRed     = "38;5;203"
	stCyan    = "38;5;81"
	stPath    = "38;5;110"
	stSHA     = "38;5;180"
	stNumber  = "38;5;116"
	stCode    = "38;5;223"
	bgSelect  = "48;5;236"
	bgCurrent = "48;5;237"
)

// palette colors members by roster position, so a name reads the same on its card and its posts.
var palette = []string{"38;5;214", "38;5;203", "38;5;114", "38;5;75", "38;5;183", "38;5;81", "38;5;222", "38;5;168"}

type seg struct{ text, style string }

// row is one screen line built from styled segments.
type row []seg

func (r *row) add(text, style string) { *r = append(*r, seg{text, style}) }

func (r row) width() int {
	n := 0
	for _, s := range r {
		n += cells(s.text)
	}
	return n
}

// render cuts r to w cells (ending in … when cut) and pads it to w on bg. Without color it drops
// styles and trailing blanks.
func (r row) render(w int, color bool, bg string) string {
	var b strings.Builder
	left := w
	for _, s := range r {
		if left <= 0 {
			break
		}
		t := s.text
		if n := cells(t); n > left {
			t = cut(t, left-1) + "…"
		}
		left -= cells(t)
		if color {
			b.WriteString("\033[0")
			for _, p := range []string{bg, s.style} {
				if p != "" {
					b.WriteString(";" + p)
				}
			}
			b.WriteString("m")
		}
		b.WriteString(t)
	}
	if !color {
		return strings.TrimRight(b.String(), " ")
	}
	if bg != "" {
		b.WriteString("\033[0;" + bg + "m")
	}
	b.WriteString(strings.Repeat(" ", max(left, 0)))
	b.WriteString("\033[0m")
	return b.String()
}

// cells is the display width of s: wide East Asian and emoji runes take two cells, combining
// marks none.
func cells(s string) int {
	n := 0
	for _, r := range s {
		n += runeCells(r)
	}
	return n
}

func runeCells(r rune) int {
	switch {
	case r == 0 || unicode.Is(unicode.Mn, r) || r == 0x200d || (r >= 0xfe00 && r <= 0xfe0f):
		return 0
	case r >= 0x1100 && (r <= 0x115f || (r >= 0x2e80 && r <= 0xa4cf && r != 0x303f) || (r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) || (r >= 0xfe30 && r <= 0xfe4f) || (r >= 0xff00 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) || (r >= 0x1f300 && r <= 0x1f64f) || (r >= 0x1f900 && r <= 0x1f9ff) ||
		(r >= 0x20000 && r <= 0x3fffd)):
		return 2
	}
	return 1
}

// cut is the longest prefix of s at most w cells wide.
func cut(s string, w int) string {
	n := 0
	for i, r := range s {
		if n+runeCells(r) > w {
			return s[:i]
		}
		n += runeCells(r)
	}
	return s
}

// pad is s padded with spaces to w cells, or cut to w.
func pad(s string, w int) string {
	if n := cells(s); n < w {
		return s + strings.Repeat(" ", w-n)
	}
	return cut(s, w)
}

// wrap breaks s into lines of at most w cells, at spaces where it can.
func wrap(s string, w int) []string {
	w = max(w, 1)
	var out []string
	for _, para := range strings.Split(strings.ReplaceAll(s, "\t", "    "), "\n") {
		para = clean(para)
		for cells(para) > w {
			head := cut(para, w)
			if i := strings.LastIndexByte(head, ' '); i > w/3 {
				head = head[:i]
			}
			out = append(out, head)
			para = strings.TrimLeft(para[len(head):], " ")
		}
		out = append(out, para)
	}
	return out
}

// clean drops control characters, so a post or a log line cannot move the cursor.
func clean(s string) string {
	if !strings.ContainsFunc(s, unicode.IsControl) {
		return s
	}
	s = ansiSeq.ReplaceAllString(s, "")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

var ansiSeq = regexp.MustCompile(`\x1b(\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)|.)`)

// tokens worth a color in a post: @mentions, commit SHAs, paths, numbers, `code`.
var markup = regexp.MustCompile("(@[A-Za-z0-9._-]+)" +
	`|(\b[0-9a-f]{7,40}\b)` +
	`|((?:[A-Za-z0-9_.~-]+/)+[A-Za-z0-9_.-]+(?::\d+)?|\b[A-Za-z0-9_-]+\.(?:go|py|ts|tsx|js|md|rs|zig|nix|ya?ml|json|toml|sh|sql|java|kt|c|h|cpp)(?::\d+)?\b)` +
	`|(\b\d[\d.,]*(?:[kKMGB%x]|ms|µs|s)?(?:/\d[\d.,]*)?\b)` +
	"|(`[^`]+`)")

// highlight splits text into segments colored by markup; mention colors a member's @name.
func highlight(text, base string, mention func(string) string) row {
	var r row
	last := 0
	for _, m := range markup.FindAllStringSubmatchIndex(text, -1) {
		style := ""
		switch {
		case m[2] >= 0:
			style = mention(text[m[2]+1 : m[3]])
		case m[4] >= 0:
			if sha := text[m[4]:m[5]]; strings.ContainsAny(sha, "abcdef") && strings.ContainsAny(sha, "0123456789") {
				style = stSHA
			}
		case m[6] >= 0:
			style = stPath
		case m[8] >= 0:
			style = stNumber
		case m[10] >= 0:
			style = stCode
		}
		if style == "" {
			continue
		}
		if m[0] > last {
			r.add(text[last:m[0]], base)
		}
		r.add(text[m[0]:m[1]], style)
		last = m[1]
	}
	if last < len(text) {
		r.add(text[last:], base)
	}
	return r
}

// short is n as 54.6k, 1.8M.
func short(n int64) string {
	f := float64(n)
	switch {
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case n < 1e6:
		return trimZero(f/1e3) + "k"
	case n < 1e9:
		return trimZero(f/1e6) + "M"
	}
	return trimZero(f/1e9) + "B"
}

func trimZero(f float64) string {
	s := strings.TrimSuffix(strings.TrimRight(strconv.FormatFloat(f, 'f', 1, 64), "0"), ".")
	if f >= 100 {
		s = strconv.FormatFloat(f, 'f', 0, 64)
	}
	return s
}
