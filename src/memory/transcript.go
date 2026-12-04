// Transcripts are Claude, Codex and omp session files read line by line into turns: what a person
// said, what the agent answered, the tools it ran and what they returned. Harness-injected context
// is dropped on the way in.
//
// Transcripts run to hundreds of MB with multi-MB lines, so files stream through one reused buffer:
// memory is bounded by the longest line, never by the file.

package memory

import (
	"bufio"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"time"
)

const (
	proseCap = 64 << 10
	toolCap  = 16 << 10
	toolIDs  = 256 // call id → tool name entries kept to label results
)

// Turn is one indexed unit of a session.
type Turn struct {
	Role string // user | peer | assistant | thinking | tool_use | tool_result
	Tool string // the tool a tool_use or tool_result belongs to
	Text string
	At   time.Time
}

// Meta is what a session's lines say about it.
type Meta struct {
	ID, Cwd, Title, Entry string
	// Hidden names why the session is no person's work, decided from its first prompt: a review
	// seat, an advisor's mirror. Hidden sessions keep no turns.
	Hidden string
	First  string // first human prompt, clipped
	Human  int    // human turns so far
	Probe  bool   // the first prompt reads like a smoke test
}

// parser turns one harness's lines into turns.
type parser struct {
	Meta
	harness string
	at      time.Time
	tools   map[string]string
	order   []string
	emit    func(Turn)
}

func newParser(harness string, m Meta, emit func(Turn)) *parser {
	return &parser{Meta: m, harness: harness, tools: map[string]string{}, emit: emit}
}

// read feeds every complete line of r to the parser and returns the bytes consumed: a last line
// without its newline is left for the next read, as a writer may still be appending it.
func (p *parser) read(r io.Reader, buf *lineReader) (int64, error) {
	buf.reset(r)
	var n int64
	for {
		line, err := buf.line()
		if len(line) > 0 && line[len(line)-1] == '\n' {
			n += int64(len(line))
			p.line(line)
		}
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
}

func (p *parser) line(b []byte) {
	switch p.harness {
	case "claude":
		p.claude(b)
	case "codex":
		p.codex(b)
	case "omp":
		p.omp(b)
	}
}

func (p *parser) stamp(t time.Time) {
	if !t.IsZero() {
		p.at = t
	}
}

func (p *parser) setCwd(cwd string) {
	if p.Cwd == "" {
		p.Cwd = cwd
	}
}

func (p *parser) hide(why string) {
	if p.Hidden == "" {
		p.Hidden = why
	}
}

func (p *parser) toolName(id, name string) {
	if id == "" {
		return
	}
	if _, ok := p.tools[id]; !ok {
		p.order = append(p.order, id)
		if len(p.order) > toolIDs {
			delete(p.tools, p.order[0])
			p.order = p.order[1:]
		}
	}
	p.tools[id] = name
}

func (p *parser) add(role, tool, text string) {
	if p.Hidden != "" {
		return
	}
	switch role {
	case "user":
		t, ok := userText(text)
		if !ok {
			return
		}
		if p.First == "" {
			p.First = clip(oneLine(t), 300)
			p.classify(t)
			if p.Hidden != "" {
				return
			}
		}
		if strings.HasPrefix(t, "[OpenRig watchdog scheduler") {
			return
		}
		if peerMsg.MatchString(t) {
			role = "peer"
		} else {
			p.Human++
		}
		text = clip(t, proseCap)
	case "assistant":
		text = strings.TrimSpace(text)
		if noop[text] || strings.HasPrefix(text, "API Error:") {
			return
		}
		text = clip(text, proseCap)
	case "thinking":
		if text = strings.TrimSpace(text); text == "" {
			return
		}
		text = clip(text, proseCap)
	default:
		if text = toolText(text); text == "" {
			return
		}
	}
	p.emit(Turn{Role: role, Tool: tool, Text: text, At: p.at})
}

// classify hides a session from its first human prompt.
func (p *parser) classify(t string) {
	switch {
	case reviewSeat.MatchString(t):
		p.hide("review seat")
	case strings.HasPrefix(t, "### Session update"):
		p.hide("advisor mirror")
	case strings.HasPrefix(t, "<teammate-message"):
		p.hide("teammate seat")
	}
	p.Probe = probe.MatchString(t)
}

// ── claude ──────────────────────────────────────────────────────────────────

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
}

type claudeContent []claudeBlock

func (c *claudeContent) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*c = claudeContent{{Type: "text", Text: s}}
		return nil
	}
	return json.Unmarshal(data, (*[]claudeBlock)(c))
}

type claudeRecord struct {
	Type                      string    `json:"type"`
	SessionID                 string    `json:"sessionId"`
	Cwd                       string    `json:"cwd"`
	Entrypoint                string    `json:"entrypoint"`
	Timestamp                 time.Time `json:"timestamp"`
	IsMeta                    bool      `json:"isMeta"`
	IsSidechain               bool      `json:"isSidechain"`
	IsCompactSummary          bool      `json:"isCompactSummary"`
	IsVisibleInTranscriptOnly bool      `json:"isVisibleInTranscriptOnly"`
	AITitle                   string    `json:"aiTitle"`
	CustomTitle               string    `json:"customTitle"`
	Message                   struct {
		Role    string        `json:"role"`
		Content claudeContent `json:"content"`
	} `json:"message"`
}

var claudeTyped = []byte(`{"type":"`)

var claudeKept = [][]byte{[]byte(`{"type":"user"`), []byte(`{"type":"assistant"`), []byte(`{"type":"ai-title"`),
	[]byte(`{"type":"custom-title"`)}

func (p *parser) claude(b []byte) {
	// Most bytes are progress, snapshots and request blobs, whose lines open with their type:
	// skip them before decoding. Messages open with parentUuid.
	if hasAnyPrefix(b, [][]byte{claudeTyped}) && !hasAnyPrefix(b, claudeKept) {
		return
	}
	var r claudeRecord
	if json.Unmarshal(b, &r) != nil {
		return
	}
	switch r.Type {
	case "ai-title", "custom-title":
		if t := r.CustomTitle; t != "" {
			p.Title = t
		} else if p.Title == "" || r.Type == "ai-title" {
			p.Title = r.AITitle
		}
		return
	case "user", "assistant":
	default:
		return
	}
	p.stamp(r.Timestamp)
	p.setCwd(r.Cwd)
	if p.ID == "" {
		p.ID = r.SessionID
	}
	if p.Entry == "" {
		p.Entry = r.Entrypoint
	}
	if r.Message.Role != r.Type || r.IsMeta || r.IsSidechain || r.IsCompactSummary || r.IsVisibleInTranscriptOnly {
		return
	}
	for _, c := range r.Message.Content {
		switch c.Type {
		case "text":
			p.add(r.Type, "", c.Text)
		case "thinking":
			p.add("thinking", "", c.Thinking)
		case "tool_use":
			p.toolName(c.ID, c.Name)
			p.add("tool_use", c.Name, string(c.Input))
		case "tool_result":
			p.add("tool_result", p.tools[c.ToolUseID], resultText(c.Content))
		}
	}
}

// resultText is a tool result's text: a bare string or the text blocks of a block list.
func resultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		json.Unmarshal(raw, &s)
		return s
	}
	var blocks []struct {
		Type, Text string
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return string(raw)
	}
	var b strings.Builder
	for _, x := range blocks {
		if x.Type == "text" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(x.Text)
		}
	}
	return b.String()
}

// ── codex ───────────────────────────────────────────────────────────────────

type codexRecord struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Payload   struct {
		Type       string          `json:"type"`
		ID         string          `json:"id"`
		Cwd        string          `json:"cwd"`
		Originator string          `json:"originator"`
		Source     json.RawMessage `json:"source"`
		Role       string          `json:"role"`
		Phase      string          `json:"phase"`
		Name       string          `json:"name"`
		CallID     string          `json:"call_id"`
		Arguments  string          `json:"arguments"`
		Input      string          `json:"input"`
		Action     json.RawMessage `json:"action"`
		Output     json.RawMessage `json:"output"`
		Content    []struct {
			Type, Text string
		} `json:"content"`
		Summary []struct {
			Type, Text string
		} `json:"summary"`
	} `json:"payload"`
}

func (p *parser) codex(b []byte) {
	var r codexRecord
	if json.Unmarshal(b, &r) != nil {
		return
	}
	p.stamp(r.Timestamp)
	pl := &r.Payload
	switch r.Type {
	case "session_meta":
		if pl.ID != "" {
			p.ID = pl.ID
		}
		p.setCwd(pl.Cwd)
		p.Entry = pl.Originator
		// A thread codex spawned itself: a subagent, a review, a memory or title job.
		if src := string(pl.Source); src != "" && src != `"cli"` && src != `"vscode"` && src != `"exec"` && src != `"mcp"` {
			p.hide("codex " + strings.Trim(src, `"{}`))
		}
	case "turn_context":
		p.setCwd(pl.Cwd)
	case "response_item":
		switch pl.Type {
		case "message":
			if pl.Role != "user" && pl.Role != "assistant" || pl.Phase == "commentary" {
				return
			}
			for _, c := range pl.Content {
				if c.Type == "input_text" || c.Type == "output_text" || c.Type == "text" {
					p.add(pl.Role, "", c.Text)
				}
			}
		case "reasoning":
			for _, s := range pl.Summary {
				p.add("thinking", "", s.Text)
			}
		case "function_call":
			p.toolName(pl.CallID, pl.Name)
			p.add("tool_use", pl.Name, pl.Arguments)
		case "custom_tool_call":
			p.toolName(pl.CallID, pl.Name)
			p.add("tool_use", pl.Name, pl.Input)
		case "local_shell_call":
			p.toolName(pl.CallID, "local_shell")
			p.add("tool_use", "local_shell", string(pl.Action))
		case "web_search_call":
			p.add("tool_use", "web_search", string(pl.Action))
		case "function_call_output", "custom_tool_call_output", "local_shell_call_output":
			p.add("tool_result", p.tools[pl.CallID], codexOutput(pl.Output))
		}
	}
}

func codexOutput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		json.Unmarshal(raw, &s)
		return s
	}
	var o struct {
		Output string `json:"output"`
		Text   string `json:"text"`
	}
	if json.Unmarshal(raw, &o) == nil && (o.Output != "" || o.Text != "") {
		return o.Output + o.Text
	}
	return string(raw)
}

// ── omp ─────────────────────────────────────────────────────────────────────

type ompRecord struct {
	Type      string    `json:"type"`
	ID        string    `json:"id"`
	Cwd       string    `json:"cwd"`
	Title     string    `json:"title"`
	Timestamp time.Time `json:"timestamp"`
	Message   struct {
		Role        string          `json:"role"`
		Attribution string          `json:"attribution"`
		Content     json.RawMessage `json:"content"`
		ToolName    string          `json:"toolName"`
		ToolCallID  string          `json:"toolCallId"`
		Command     string          `json:"command"`
		Output      string          `json:"output"`
	} `json:"message"`
}

type ompBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (p *parser) omp(b []byte) {
	var r ompRecord
	if json.Unmarshal(b, &r) != nil {
		return
	}
	p.stamp(r.Timestamp)
	switch r.Type {
	case "session":
		p.ID = r.ID
		p.setCwd(r.Cwd)
	case "title", "title_change":
		if r.Title != "" {
			p.Title = r.Title
		}
	case "message":
		m := &r.Message
		switch m.Role {
		case "user":
			if m.Attribution == "agent" {
				return
			}
			for _, x := range ompBlocks(m.Content) {
				if x.Type == "text" {
					p.add("user", "", x.Text)
				}
			}
		case "assistant":
			for _, x := range ompBlocks(m.Content) {
				switch x.Type {
				case "text":
					p.add("assistant", "", x.Text)
				case "thinking":
					p.add("thinking", "", x.Thinking)
				case "toolCall":
					p.toolName(x.ID, x.Name)
					p.add("tool_use", x.Name, string(x.Arguments))
				}
			}
		case "toolResult":
			name := m.ToolName
			if name == "" {
				name = p.tools[m.ToolCallID]
			}
			p.add("tool_result", name, resultText(m.Content))
		case "bashExecution":
			p.add("tool_result", "user_bash", "$ "+m.Command+"\n"+m.Output)
		}
	}
}

func ompBlocks(raw json.RawMessage) []ompBlock {
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		json.Unmarshal(raw, &s)
		return []ompBlock{{Type: "text", Text: s}}
	}
	var out []ompBlock
	json.Unmarshal(raw, &out)
	return out
}

// ── text ────────────────────────────────────────────────────────────────────

var (
	sysReminder = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`)
	cmdName     = regexp.MustCompile(`(?s)<command-name>(.*?)</command-name>`)
	cmdArgs     = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)
	ansi        = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	reviewSeat  = regexp.MustCompile(`^(verify-(reviewer|verifier)-\d+|judge|reviewer-\d+)@\S+\s+OpenRig`)
	// Messages another agent sent into the session: searchable, never counted as the person's words.
	peerMsg = regexp.MustCompile(`^(<hc from=|From: \S+@\S+ To: |From: <unknown sender> To: )`)
	probe   = regexp.MustCompile(`^(Reply with|reply with|Test only|say hi|Say hi|hello$|hi\.?$|Use a tool to check|What's 2\+2)`)
	noop    = map[string]bool{"": true, ".": true, "ok": true, "OK": true, "Ok.": true, "ok.": true, "NO_REPLY": true,
		"Waiting.": true, "Waiting": true, "(no content)": true}
)

// userText is the person's words in a user block, false when a harness wrote it. A slash command
// keeps its name and arguments.
func userText(t string) (string, bool) {
	t = strings.TrimSpace(t)
	if t == "" {
		return "", false
	}
	if strings.HasPrefix(t, "<command-name>") || strings.HasPrefix(t, "<command-message>") {
		args := ""
		if m := cmdArgs.FindStringSubmatch(t); m != nil {
			args = strings.TrimSpace(m[1])
		}
		if args == "" {
			return "", false
		}
		name := "/"
		if m := cmdName.FindStringSubmatch(t); m != nil {
			name = strings.TrimSpace(m[1])
		}
		return name + " " + args, true
	}
	if noise(t) {
		return "", false
	}
	t = strings.TrimSpace(sysReminder.ReplaceAllString(t, ""))
	return t, t != ""
}

func toolText(t string) string {
	t = ansi.ReplaceAllString(sysReminder.ReplaceAllString(t, ""), "")
	return clip(strings.TrimSpace(t), toolCap)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func hasAnyPrefix(b []byte, ps [][]byte) bool {
	for _, p := range ps {
		if len(b) >= len(p) && string(b[:len(p)]) == string(p) {
			return true
		}
	}
	return false
}

// lineReader returns lines through one buffer reused across lines and files. A line longer than
// the bufio buffer is assembled in buf, which keeps its capacity.
type lineReader struct {
	br  *bufio.Reader
	buf []byte
}

func (r *lineReader) reset(src io.Reader) {
	if r.br == nil {
		r.br = bufio.NewReaderSize(src, 64<<10)
	} else {
		r.br.Reset(src)
	}
}

// line returns the next line with its newline, valid until the following call.
func (r *lineReader) line() ([]byte, error) {
	chunk, err := r.br.ReadSlice('\n')
	if err != bufio.ErrBufferFull {
		return chunk, err
	}
	r.buf = append(r.buf[:0], chunk...)
	for {
		chunk, err = r.br.ReadSlice('\n')
		r.buf = append(r.buf, chunk...)
		if err != bufio.ErrBufferFull {
			return r.buf, err
		}
	}
}
