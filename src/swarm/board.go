package swarm

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Snapshot is everything the board draws, read in one pass so a frame is consistent.
type Snapshot struct {
	Room     Room             `json:"room"`
	Members  []Member         `json:"members"`
	Unread   map[string]int   `json:"unread"`
	Usage    map[string]Usage `json:"usage,omitempty"`
	Messages []Message        `json:"messages"`
	Spawns   []SpawnRequest   `json:"spawns"`
	Now      time.Time        `json:"now"`
	// Log is the tail of the selected unit's worker log, read only while the board shows it.
	Log     []string `json:"-"`
	LogPath string   `json:"-"`
}

func (s *Store) ListSpawns(ctx context.Context, room string, limit int) ([]SpawnRequest, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, room, agent, role, grp, track, harness, model, workspace, brief, base_ref, launcher_pid, status, worker_pid, log_path, error
		FROM spawn_requests WHERE room = ? ORDER BY id DESC LIMIT ?`, room, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SpawnRequest
	for rows.Next() {
		var r SpawnRequest
		if err := rows.Scan(&r.ID, &r.Room, &r.Agent, &r.Role, &r.Group, &r.Track, &r.Harness, &r.Model,
			&r.Workspace, &r.Brief, &r.BaseRef, &r.LauncherPID, &r.Status, &r.WorkerPID, &r.LogPath, &r.Error); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LoadSnapshot reads room for one frame. meter, when set, reads each member's spend from its
// session transcripts.
func LoadSnapshot(ctx context.Context, s *Store, room string, msgLimit int, meter Meter) (Snapshot, error) {
	snap := Snapshot{Now: s.now(), Unread: map[string]int{}, Usage: map[string]Usage{}}
	var err error
	if snap.Room, err = s.GetRoom(ctx, room); err != nil {
		return snap, err
	}
	if snap.Members, err = s.Roster(ctx, room); err != nil {
		return snap, err
	}
	if snap.Messages, err = s.Tail(ctx, room, msgLimit); err != nil {
		return snap, err
	}
	if snap.Spawns, err = s.ListSpawns(ctx, room, 50); err != nil {
		return snap, err
	}
	for _, m := range snap.Members {
		msgs, err := s.Inbox(ctx, ReadOpts{Room: room, Agent: m.Agent})
		if err != nil {
			return snap, err
		}
		snap.Unread[m.Agent] = len(msgs)
		if meter != nil && m.SessionID != "" {
			if u, ok := meter(m.Harness, m.SessionID); ok {
				snap.Usage[m.Agent] = u
			}
		}
	}
	return snap, nil
}

// Mode is what the board's keys type into.
type Mode int

const (
	ModeNormal  Mode = iota
	ModeFind         // typing a filter over the posts
	ModeCompose      // typing a message to the selected unit, or to all
	ModeHelp
)

// View is the board's interactive state. Its zero value follows the newest post with no unit
// selected and nothing filtered.
type View struct {
	Unit       int   // 1-based roster position; 0 is none
	Post       int64 // selected post id; 0 follows the newest
	UnitFilter bool  // posts to and from the unit only
	Thread     int64 // root id of the thread shown alone; 0 shows all
	Find       string
	Mode       Mode
	Input      string // the compose line
	Scroll     int    // lines the message pane is scrolled down
	Log        bool   // the message pane shows the unit's worker log
	Flash      string // one-frame notice in the status line
}

// Action is what a keypress asks the board loop to do beyond redrawing.
type Action struct {
	Quit, Back bool
	Send       *SendOpts
	Copy       string
}

// From is who the board posts as.
const boardSender = "user"

// Handle applies one chunk of terminal input to v.
func (v *View) Handle(b []byte, snap Snapshot) Action {
	v.Flash = ""
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c == 3 {
			return Action{Quit: true}
		}
		esc, arrow := c == 0x1b, byte(0)
		if esc && i+2 < len(b) && (b[i+1] == '[' || b[i+1] == 'O') {
			arrow, esc = b[i+2], false
			i += 2
			if arrow >= '0' && arrow <= '9' && i+1 < len(b) && b[i+1] == '~' {
				i++
			}
		} else if esc && i+1 < len(b) {
			continue // Alt-<key>: nothing is bound
		}
		switch v.Mode {
		case ModeFind, ModeCompose:
			text := &v.Find
			if v.Mode == ModeCompose {
				text = &v.Input
			}
			switch {
			case esc:
				if v.Mode == ModeFind {
					v.Find = ""
				}
				v.Mode, v.Input = ModeNormal, ""
			case arrow != 0:
			case c == '\r' || c == '\n':
				if v.Mode == ModeCompose {
					body := strings.TrimSpace(v.Input)
					v.Mode, v.Input = ModeNormal, ""
					if body != "" {
						to := "all"
						if m, ok := v.unit(snap); ok {
							to = m.Agent
						}
						return Action{Send: &SendOpts{Room: snap.Room.Name, From: boardSender, To: to, Kind: "msg", Body: body}}
					}
				}
				v.Mode = ModeNormal
			case c == 0x7f || c == 0x08:
				if r := []rune(*text); len(r) > 0 {
					*text = string(r[:len(r)-1])
				}
			case c == 0x15:
				*text = ""
			default:
				r, n := utf8.DecodeRune(b[i:])
				if unicode.IsPrint(r) {
					*text += string(r)
				}
				i += n - 1
			}
			if v.Mode == ModeFind {
				v.Post, v.Scroll = 0, 0
			}
			continue
		case ModeHelp:
			v.Mode = ModeNormal
			continue
		}
		posts := v.posts(snap)
		idx := v.selected(posts)
		switch {
		case esc:
			switch {
			case v.Log:
				v.Log = false
			case v.Find != "" || v.Thread != 0 || v.UnitFilter:
				v.Find, v.Thread, v.UnitFilter, v.Post = "", 0, false, 0
			case v.Unit != 0:
				v.Unit = 0
			default:
				return Action{Back: true}
			}
		case c == 'q':
			return Action{Back: true}
		case arrow == 'A' || c == 'k':
			if idx > 0 {
				v.Post, v.Scroll = posts[idx-1].ID, 0
			}
		case arrow == 'B' || c == 'j':
			if idx >= 0 && idx+1 < len(posts)-1 {
				v.Post, v.Scroll = posts[idx+1].ID, 0
			} else {
				v.Post, v.Scroll = 0, 0
			}
		case c == 'g' || arrow == 'H':
			if len(posts) > 0 {
				v.Post, v.Scroll = posts[0].ID, 0
			}
		case c == 'G' || c == 'F' || arrow == 'F':
			v.Post, v.Scroll = 0, 0
		case c == ' ' || arrow == '6':
			v.Scroll += 10
		case c == 'b' || arrow == '5':
			v.Scroll = max(0, v.Scroll-10)
		case c >= '1' && c <= '9':
			if n := int(c - '0'); n <= len(snap.Members) && n != v.Unit {
				v.Unit = n
			} else {
				v.Unit, v.UnitFilter, v.Log = 0, false, false
			}
		case c == '\t' || arrow == 'Z':
			if n := len(snap.Members); n > 0 {
				step := 1
				if arrow == 'Z' {
					step = n
				}
				v.Unit = (v.Unit+step-1+n)%n + 1
				if v.Unit == 0 {
					v.Unit = 1
				}
			}
		case c == 'f':
			if v.Unit != 0 {
				v.UnitFilter, v.Post = !v.UnitFilter, 0
			} else {
				v.Flash = "pick a unit first: 1-9 or tab"
			}
		case c == 't':
			if v.Thread != 0 {
				v.Thread = 0
			} else if idx >= 0 {
				v.Thread = threadRoot(snap.Messages, posts[idx].ID)
			}
			v.Scroll = 0
		case c == '/':
			v.Mode = ModeFind
		case c == 'm':
			v.Mode, v.Input = ModeCompose, ""
		case c == 'l':
			if v.Unit != 0 {
				v.Log, v.Scroll = !v.Log, 0
			} else {
				v.Flash = "pick a unit first: 1-9 or tab"
			}
		case c == 'c':
			if idx >= 0 {
				v.Flash = fmt.Sprintf("copied post #%d", posts[idx].ID)
				return Action{Copy: posts[idx].Body}
			}
		case c == '?':
			v.Mode = ModeHelp
		}
	}
	return Action{}
}

func (v View) unit(snap Snapshot) (Member, bool) {
	if v.Unit < 1 || v.Unit > len(snap.Members) {
		return Member{}, false
	}
	return snap.Members[v.Unit-1], true
}

// posts are the messages the view shows, oldest first.
func (v View) posts(snap Snapshot) []Message {
	m, unit := v.unit(snap)
	find := strings.ToLower(v.Find)
	var roots map[int64]int64
	if v.Thread != 0 {
		roots = threadRoots(snap.Messages)
	}
	var out []Message
	for _, x := range snap.Messages {
		switch {
		case unit && v.UnitFilter && !involves(x, m.Agent, m.Group):
		case v.Thread != 0 && roots[x.ID] != v.Thread:
		case find != "" && !strings.Contains(strings.ToLower(x.From+" "+x.To+" "+x.Topic+" "+x.Body), find):
		default:
			out = append(out, x)
		}
	}
	return out
}

// selected is the index of the selected post in posts: the followed newest, or the one picked.
func (v View) selected(posts []Message) int {
	if v.Post != 0 {
		if i := slices.IndexFunc(posts, func(m Message) bool { return m.ID == v.Post }); i >= 0 {
			return i
		}
	}
	return len(posts) - 1
}

func involves(m Message, agent, grp string) bool {
	return m.From == agent || matchesTarget(m.To, agent, grp) || matchesTarget(m.CC, agent, grp)
}

// threadRoots maps each message id to the root of its reply chain, as far as the loaded
// messages reach.
func threadRoots(msgs []Message) map[int64]int64 {
	parent := make(map[int64]int64, len(msgs))
	for _, m := range msgs {
		parent[m.ID] = m.ReplyTo
	}
	roots := make(map[int64]int64, len(msgs))
	for _, m := range msgs {
		id := m.ID
		for i := 0; i < 64 && parent[id] != 0; i++ {
			if _, ok := parent[parent[id]]; !ok {
				break
			}
			id = parent[id]
		}
		roots[m.ID] = id
	}
	return roots
}

func threadRoot(msgs []Message, id int64) int64 { return threadRoots(msgs)[id] }

// harness art: three rows of five cells, tinted per harness.
var avatars = map[string]struct {
	art   [3]string
	style string
}{
	"claude": {[3]string{"▗▄▄▄▖", "▐▌█▐▌", "▝▀▀▀▘"}, "38;5;209"},
	"omp":    {[3]string{"╭───╮", "│ ◉ │", "╰───╯"}, "38;5;75"},
	"codex":  {[3]string{" ╱▔╲ ", "▕ ◆ ▏", " ╲▁╱ "}, "38;5;114"},
	"gemini": {[3]string{"▗▖ ▗▖", "▐█▄█▌", "▝▘ ▝▘"}, "38;5;222"},
	"":       {[3]string{"┌───┐", "│ · │", "└───┘"}, stDim},
}

func avatar(harness string) ([3]string, string) {
	a, ok := avatars[harness]
	if !ok {
		a = avatars[""]
	}
	return a.art, a.style
}

func stateMark(state string) (string, string) {
	switch state {
	case "working":
		return "●", stGreen
	case "waiting", "idle":
		return "○", stDim
	case "blocked":
		return "⊘", stRed
	case "retired":
		return "✓", stFaint
	case "gone":
		return "✗", stRed
	}
	return "·", stDim
}

func kindStyle(kind string) string {
	switch kind {
	case "question":
		return stYellow
	case "verdict":
		return stGreen
	case "system", "blocked":
		return stRed
	case "done", "stop":
		return stCyan
	case "fyi", "ack":
		return stFaint
	}
	return "38;5;67"
}

func ago(now time.Time, ms int64) string { return span(now.Sub(time.UnixMilli(ms))) }

// span is d as 45s, 3m, 7m 25s, 2h 5m, 3d.
func span(d time.Duration) string {
	switch d = max(d, 0); {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < 10*time.Minute:
		if s := int(d.Seconds()) % 60; s != 0 {
			return fmt.Sprintf("%dm %ds", int(d.Minutes()), s)
		}
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		if m := int(d.Minutes()) % 60; m != 0 {
			return fmt.Sprintf("%dh %dm", int(d.Hours()), m)
		}
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func money(usd float64) string {
	if usd >= 100 {
		return fmt.Sprintf("$%.0f", usd)
	}
	return fmt.Sprintf("$%.2f", usd)
}

// board is one frame's drawing state.
type board struct {
	snap   Snapshot
	v      View
	w      int
	color  bool
	lines  []string
	colors map[string]string
}

func (b *board) emit(r row, bg string) { b.lines = append(b.lines, r.render(b.w, b.color, bg)) }
func (b *board) blank()                { b.lines = append(b.lines, row{}.render(b.w, b.color, "")) }

func (b *board) memberStyle(agent string) string {
	if s, ok := b.colors[agent]; ok {
		return s
	}
	return stText
}

func (b *board) mention(name string) string {
	if s, ok := b.colors[name]; ok {
		return s
	}
	return stCyan
}

// Render draws one frame of w×h cells. It is pure so tests can diff frames; without color it
// drops styles and trailing blanks, for --once and logs.
func Render(snap Snapshot, v View, w, h int, color bool) string {
	w, h = max(w, 60), max(h, 16)
	b := &board{snap: snap, v: v, w: w, color: color, colors: map[string]string{}}
	for i, m := range snap.Members {
		b.colors[m.Agent] = palette[i%len(palette)]
	}
	posts := v.posts(snap)
	sel := v.selected(posts)

	b.header()
	b.blank()
	roster := b.roster(h)
	var detail []row
	if m, ok := v.unit(snap); ok {
		detail = b.detail(m)
	}
	// Fixed: header, blank, roster, blank before posts, posts title, blank, pane title, 2 footer.
	free := h - 2 - len(roster) - 5 - 2
	if len(detail) > 0 && free-len(detail)-1 >= 8 {
		free -= len(detail) + 1
	} else {
		detail = nil
	}
	postRows := min(len(posts), max(3, free/2))
	if !color {
		postRows = len(posts)
	}
	paneRows := max(free-postRows, 1)
	for _, r := range roster {
		b.lines = append(b.lines, r)
	}
	if detail != nil {
		b.blank()
		for _, r := range detail {
			b.emit(r, "")
		}
	}
	b.blank()
	b.postList(posts, sel, postRows)
	b.blank()
	b.pane(posts, sel, paneRows)
	if color {
		for len(b.lines) < h-2 {
			b.blank()
		}
	}
	b.footer(posts, sel)
	if color && len(b.lines) > h {
		b.lines = append(b.lines[:h-2], b.lines[len(b.lines)-2:]...)
	}
	out := strings.Join(b.lines, "\n")
	if !color {
		out = strings.TrimRight(out, "\n")
	}
	return out
}

func (b *board) header() {
	var tok, cached int64
	var usd float64
	for _, u := range b.snap.Usage {
		tok, cached, usd = tok+u.Tokens(), cached+u.CacheRead, usd+u.USD
	}
	title := b.snap.Room.Title
	if title == "" {
		title = b.snap.Room.Name
	}
	var r row
	r.add("Swarm ", stBold)
	r.add(b.snap.Room.Name, stBold+";"+stCyan)
	r.add(" ", "")
	r.add(`"`+title+`"`, stBold)
	dot := func(s, style string) { r.add(" · ", stFaint); r.add(s, style) }
	dot(fmt.Sprintf("%d posts", b.snap.Room.Messages), stText)
	dot(fmt.Sprintf("%d members", len(b.snap.Members)), stText)
	if len(b.snap.Usage) > 0 {
		dot(short(tok)+" tok", stText)
		dot("+"+short(cached)+" cached", stDim)
		dot(money(usd), stYellow)
	}
	switch b.snap.Room.Status {
	case "finished":
		dot("✓ finished", stGreen)
	case "archived":
		dot("archived", stDim)
	}
	if b.v.Post == 0 {
		r.add("  [follow: on]", stGreen)
	} else {
		r.add("  [follow: off]", stDim)
	}
	b.emit(r, "")
}

// roster draws the members as cards in a grid, or one line each when the screen is short.
func (b *board) roster(h int) []string {
	members := b.snap.Members
	counts := map[string]int{}
	var maxTok int64
	for _, m := range members {
		counts[m.State]++
		maxTok = max(maxTok, b.snap.Usage[m.Agent].Tokens())
	}
	var title row
	title.add("Roster", stDim)
	title.add(fmt.Sprintf(" · %d members", len(members)), stDim)
	for _, st := range []string{"working", "waiting", "idle", "blocked", "gone"} {
		if n := counts[st]; n > 0 {
			_, style := stateMark(st)
			title.add(", ", stDim)
			title.add(fmt.Sprintf("%d %s", n, st), style)
		}
	}
	out := []string{title.render(b.w, b.color, "")}
	if len(members) == 0 {
		var r row
		r.add("  no members yet: spawn workers with paddock swarm spawn", stDim)
		return append(out, r.render(b.w, b.color, ""))
	}
	cols := min(max(b.w/42, 1), 4, len(members))
	cardRows := (len(members) + cols - 1) / cols
	compact := cardRows*5+20 > h
	if compact {
		for i, m := range members {
			out = append(out, b.compactCard(i, m))
		}
	} else {
		cw := b.w / cols
		for start := 0; start < len(members); start += cols {
			if start > 0 {
				out = append(out, row{}.render(b.w, b.color, ""))
			}
			var lines [4]string
			for i := start; i < min(start+cols, len(members)); i++ {
				width := cw
				if i == start+cols-1 {
					width = b.w - cw*(i-start)
				}
				card := b.card(i, members[i], maxTok, width)
				for l := range lines {
					lines[l] += card[l]
				}
			}
			if n := min(start+cols, len(members)) - start; n < cols {
				for l := range lines {
					lines[l] += row{}.render(b.w-cw*n, b.color, "")
				}
			}
			out = append(out, lines[:]...)
		}
	}
	for _, sp := range b.snap.Spawns {
		if sp.Status != "pending" && sp.Status != "failed" {
			continue
		}
		var r row
		style, detail := stYellow, sp.Workspace
		if sp.Status == "failed" {
			style, detail = stRed, sp.Error
		}
		r.add("  spawn #"+fmt.Sprint(sp.ID)+" ", stDim)
		r.add(sp.Agent, stText)
		r.add(" "+sp.Status, style)
		r.add("  "+detail, stDim)
		out = append(out, r.render(b.w, b.color, ""))
	}
	return out
}

func (b *board) stateText(m Member) string {
	text := m.State
	if m.StateSince > 0 {
		text += " " + ago(b.snap.Now, m.StateSince)
	}
	if n := b.snap.Unread[m.Agent]; n > 0 && m.State != "retired" {
		text += fmt.Sprintf(" · %d unread", n)
	}
	return text
}

func (b *board) usageText(m Member) string {
	u, ok := b.snap.Usage[m.Agent]
	if !ok {
		return ""
	}
	return short(u.Tokens()) + " tok · " + money(u.USD)
}

func (b *board) name(i int, m Member) row {
	var r row
	r.add(fmt.Sprintf("%d ", i+1), stDim)
	r.add(m.Agent, stBold+";"+b.memberStyle(m.Agent))
	if m.Role == "coordinator" {
		r.add(" ♛", stYellow)
	} else if strings.HasPrefix(m.Role, "verifier") {
		r.add(" ⚖", stDim)
	}
	if m.Verified {
		r.add(" ✓", stGreen)
	}
	return r
}

// card is one member's four lines, each exactly width cells.
func (b *board) card(i int, m Member, maxTok int64, width int) [4]string {
	art, artStyle := avatar(m.Harness)
	bg := ""
	if b.v.Unit == i+1 {
		bg = bgSelect
	}
	inner := width - 8 // art, gap, trailing gutter
	usage := b.usageText(m)
	name := b.name(i, m)
	mark, markStyle := stateMark(m.State)

	var l [4]row
	l[0].add(" "+art[0]+" ", artStyle)
	l[0] = append(l[0], name...)
	if gap := inner - name.width() - cells(usage); gap > 0 {
		l[0].add(strings.Repeat(" ", gap), "")
		l[0].add(usage, stDim)
	}
	l[1].add(" "+art[1]+" ", artStyle)
	state := mark + " " + b.stateText(m)
	l[1].add(state, markStyle)
	if maxTok > 0 {
		const barW = 8
		filled := int(float64(barW)*float64(b.snap.Usage[m.Agent].Tokens())/float64(maxTok) + 0.5)
		if gap := inner - cells(state) - barW; gap > 0 {
			l[1].add(strings.Repeat(" ", gap), "")
			l[1].add(strings.Repeat("▬", filled), b.memberStyle(m.Agent))
			l[1].add(strings.Repeat("─", barW-filled), stFaint)
		}
	}
	l[2].add(" "+art[2]+" ", artStyle)
	l[2].add(or(m.Harness, "?")+" · "+or(m.Model, "default model"), stDim)
	doing := or(m.Doing, m.Track)
	if doing == "" && m.State == "retired" {
		doing = "retired"
	}
	l[3].add("       ", "")
	l[3].add(or(doing, "-"), stItalic+";"+stText)
	var out [4]string
	for k := range l {
		out[k] = l[k].render(width-1, b.color, bg) + row{{" ", ""}}.render(1, b.color, "")
	}
	return out
}

func (b *board) compactCard(i int, m Member) string {
	bg := ""
	if b.v.Unit == i+1 {
		bg = bgSelect
	}
	art, artStyle := avatar(m.Harness)
	mark, markStyle := stateMark(m.State)
	var r row
	r.add(" "+string([]rune(art[1])[2])+" ", artStyle)
	name := b.name(i, m)
	r = append(r, name...)
	r.add(strings.Repeat(" ", max(1, 22-name.width())), "")
	st := mark + " " + b.stateText(m)
	r.add(pad(st, 24)+" ", markStyle)
	r.add(pad(b.usageText(m), 18)+" ", stDim)
	r.add(pad(or(m.Model, "-"), 22)+" ", stDim)
	r.add(or(m.Doing, m.Track), stItalic+";"+stText)
	return r.render(b.w, b.color, bg)
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func (b *board) detail(m Member) []row {
	field := func(k, v, style string) row {
		var r row
		r.add("  "+pad(k, 14), stDim)
		r.add(v, style)
		return r
	}
	var head row
	mark, markStyle := stateMark(m.State)
	head.add(" "+mark+" ", markStyle)
	head.add(m.Agent, stBold+";"+b.memberStyle(m.Agent))
	if m.Track != "" {
		head.add("  "+m.Track, stDim)
	}
	out := []row{head,
		field("role", m.Role, stText),
		field("harness", or(m.Harness, "-")+" · "+or(m.Model, "default model"), stText),
		field("conversation", or(m.SessionID, "-"), stText),
		field("workspace", or(m.Workspace, "-"), stPath),
	}
	state := m.State
	if m.StateSince > 0 {
		state += " since " + ago(b.snap.Now, m.StateSince) + " ago"
	}
	state += " · seen " + ago(b.snap.Now, m.LastSeen) + " ago"
	if n := b.snap.Unread[m.Agent]; n > 0 {
		state += fmt.Sprintf(" · %d unread", n)
	}
	out = append(out, field("state", state, stText), field("doing", or(m.Doing, "-"), stItalic+";"+stText))
	if u, ok := b.snap.Usage[m.Agent]; ok {
		out = append(out, field("usage", fmt.Sprintf("in %s / out %s · cached %s · %d calls · %s",
			short(u.Input+u.CacheWrite), short(u.Output), short(u.CacheRead), u.Calls, money(u.USD)), stText))
	} else {
		out = append(out, field("usage", "-", stDim))
	}
	last := "-"
	for i := len(b.snap.Messages) - 1; i >= 0; i-- {
		if x := b.snap.Messages[i]; x.From == m.Agent {
			last = fmt.Sprintf("#%d, %s ago", x.ID, ago(b.snap.Now, x.CreatedAt))
			break
		}
	}
	return append(out, field("last post", last, stText))
}

func (b *board) postList(posts []Message, sel, rows int) {
	first := max(0, min(sel-rows/2, len(posts)-rows))
	if sel == len(posts)-1 {
		first = max(0, len(posts)-rows)
	}
	var t row
	t.add("Posts", stBold+";"+stCyan)
	t.add(fmt.Sprintf(" · %d total", len(posts)), stCyan)
	if len(posts) > 0 {
		t.add(fmt.Sprintf(" · rows %d-%d of %d", first+1, min(first+rows, len(posts)), len(posts)), stDim)
	}
	if m, ok := b.v.unit(b.snap); ok && b.v.UnitFilter {
		t.add(" · unit ", stDim)
		t.add(m.Agent, b.memberStyle(m.Agent))
	}
	if b.v.Thread != 0 {
		t.add(fmt.Sprintf(" · thread #%d", b.v.Thread), stYellow)
	}
	if b.v.Find != "" {
		t.add(` · find "`+b.v.Find+`"`, stYellow)
	}
	if b.snap.Room.CreatedAt > 0 {
		t.add(" · "+ago(b.snap.Now, b.snap.Room.CreatedAt), stDim)
	}
	b.emit(t, "")
	if len(posts) == 0 {
		var r row
		r.add("  no posts", stDim)
		b.emit(r, "")
		return
	}
	route := 0
	for _, m := range posts[first:min(first+rows, len(posts))] {
		route = max(route, cells(m.From)+cells(m.To)+4)
	}
	route = min(route, 34)
	for i := first; i < min(first+rows, len(posts)); i++ {
		m := posts[i]
		bg := ""
		var r row
		if i == sel {
			bg = bgCurrent
			r.add("›", stBold+";"+stText)
		} else {
			r.add(" ", "")
		}
		r.add("▎", kindStyle(m.Kind))
		r.add(fmt.Sprintf("#%-4d", m.ID), stDim)
		r.add(time.UnixMilli(m.CreatedAt).Local().Format("15:04")+" ", stFaint)
		var who row
		who.add(m.From, stBold+";"+b.memberStyle(m.From))
		if m.To != "" && m.To != "all" {
			who.add(" → ", stFaint)
			who.add("@"+m.To, b.mention(m.To))
		}
		r = append(r, who...)
		r.add(strings.Repeat(" ", max(1, route-who.width()+1)), "")
		r = append(r, b.summary(m)...)
		b.emit(r, bg)
	}
}

// summary is a post's first line, marked by kind.
func (b *board) summary(m Message) row {
	var r row
	if m.ReplyTo > 0 {
		r.add("↳ ", stDim)
	}
	switch m.Kind {
	case "question":
		r.add("? ", stBold+";"+stYellow)
	case "verdict":
		style := stGreen
		if m.Status != "PASS" {
			style = stRed
		}
		r.add(or(m.Status, "verdict")+" ", stBold+";"+style)
	case "done":
		r.add("■ done ", stBold+";"+stCyan)
	case "system", "blocked":
		r.add(m.Kind+" ", stBold+";"+stRed)
	}
	if m.Topic != "" {
		r.add("["+m.Topic+"] ", stDim)
	}
	first, _, _ := strings.Cut(strings.TrimSpace(m.Body), "\n")
	base := stText
	if m.Kind == "fyi" || m.Kind == "ack" {
		base = stDim
	}
	return append(r, highlight(clean(first), base, b.mention)...)
}

// pane is the selected post in full, the unit's worker log, or the key help.
func (b *board) pane(posts []Message, sel, rows int) {
	var t row
	var body []row
	switch {
	case b.v.Mode == ModeHelp:
		t.add("Keys", stBold)
		for _, k := range [][2]string{
			{"↑ ↓ / j k", "select a post (moving up stops follow)"}, {"g · G / F", "first post · newest, follow on"},
			{"1-9 · tab", "select a unit (again to clear)"}, {"f", "posts to and from the unit only"},
			{"t", "the selected post's thread only"}, {"/", "find in posts (esc clears)"},
			{"space · b", "scroll this pane"}, {"l", "the unit's worker log"},
			{"m", "message the unit, or everyone without one"}, {"c", "copy the post (OSC 52)"},
			{"esc", "clear filters, then the unit, then back to rooms"}, {"q · ^C", "back to rooms · quit"},
		} {
			var r row
			r.add("  "+pad(k[0], 12), stBold+";"+stCyan)
			r.add(k[1], stText)
			body = append(body, r)
		}
	case b.v.Log:
		m, _ := b.v.unit(b.snap)
		t.add("Log", stBold)
		t.add(" · "+m.Agent+" · "+or(b.snap.LogPath, "no worker log"), stDim)
		for _, l := range b.snap.Log {
			for _, w := range wrap(l, b.w-2) {
				var r row
				r.add(" "+w, stText)
				body = append(body, r)
			}
		}
		// A log reads from its end: scrolling moves back from the newest line.
		end := max(len(body)-b.v.Scroll, min(rows, len(body)))
		body = body[max(0, end-rows):end]
		b.paneOut(t, body, 0, len(body))
		return
	case sel < 0:
		t.add("Message", stBold)
	default:
		m := posts[sel]
		t.add("Message", stBold)
		t.add(fmt.Sprintf(" · #%d ", m.ID), stDim)
		t.add(m.From, b.memberStyle(m.From))
		t.add(" · "+time.UnixMilli(m.CreatedAt).Local().Format("15:04:05"), stDim)
		var meta row
		meta.add(" ", "")
		metaItem := func(k, v, style string) {
			if v != "" {
				meta.add(k+" ", stDim)
				meta.add(v+"  ", style)
			}
		}
		metaItem("kind", m.Kind, kindStyle(m.Kind))
		metaItem("to", m.To, b.mention(m.To))
		metaItem("cc", m.CC, stText)
		metaItem("topic", m.Topic, stText)
		if m.ReplyTo > 0 {
			metaItem("reply to", fmt.Sprintf("#%d", m.ReplyTo), stText)
		}
		metaItem("sha", m.SHA, stSHA)
		metaItem("status", m.Status, stText)
		body = append(body, meta)
		for _, l := range wrap(strings.TrimSpace(m.Body), b.w-2) {
			r := row{{" ", ""}}
			body = append(body, append(r, highlight(l, stText, b.mention)...))
		}
	}
	start := min(b.v.Scroll, max(len(body)-rows, 0))
	b.paneOut(t, body, start, min(start+rows, len(body)))
}

func (b *board) paneOut(t row, body []row, start, end int) {
	if !b.color {
		start, end = 0, len(body)
	}
	if len(body) > 0 && b.v.Mode != ModeHelp {
		t.add(fmt.Sprintf(" · lines %d-%d of %d", start+1, end, len(body)), stDim)
	}
	b.emit(t, "")
	for _, r := range body[start:end] {
		b.emit(r, "")
	}
}

func (b *board) footer(posts []Message, sel int) {
	var status row
	switch {
	case b.v.Mode == ModeFind:
		status.add("/", stBold+";"+stYellow)
		status.add(b.v.Find, stText)
		status.add("▏", stYellow)
		status.add("   enter keeps · esc clears", stDim)
	case b.v.Mode == ModeCompose:
		to := "all"
		if m, ok := b.v.unit(b.snap); ok {
			to = m.Agent
		}
		status.add("to @"+to+": ", stBold+";"+b.mention(to))
		status.add(b.v.Input, stText)
		status.add("▏", stCyan)
		status.add("   enter sends as "+boardSender+" · esc cancels", stDim)
	case b.v.Flash != "":
		status.add(b.v.Flash, stYellow)
	case sel >= 0:
		m := posts[sel]
		status.add(fmt.Sprintf("Post %d/%d", sel+1, len(posts)), stText)
		status.add(fmt.Sprintf(" (seq #%d by %s at %s, %s ago)", m.ID, m.From,
			time.UnixMilli(m.CreatedAt).Local().Format("15:04:05"), ago(b.snap.Now, m.CreatedAt)), stDim)
	}
	b.emit(status, "")
	var keys row
	for i, k := range [][2]string{{"esc", "back"}, {"1-9", "unit"}, {"/", "find"}, {"f", "unit posts"}, {"t", "thread"},
		{"l", "log"}, {"m", "msg"}, {"c", "copy"}, {"?", "help"}} {
		if i > 0 {
			keys.add(" · ", stFaint)
		}
		keys.add(k[0], stBold+";"+stText)
		keys.add(" "+k[1], stDim)
	}
	b.emit(keys, "")
}
