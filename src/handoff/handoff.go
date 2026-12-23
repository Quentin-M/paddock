// Package handoff carries a session's working state across a compaction. Near the compaction
// point the agent is told to write its handoff file and update its initiative file while it
// still holds the full context; after the compaction both files come back verbatim. Every harness
// calls the same two entry points from its own hooks: Tool after each tool call, Restore after a
// compaction.
package handoff

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// WarnAt is the context size that triggers the warning: claude compacts near 417K and omp at 420K,
// which leaves the agent about 40K tokens to write both files.
const WarnAt = 380_000

// SubWarnAt is the warning size for an omp subagent, which compacts at its 200K cap: 40K tokens
// of room to write its note.
const SubWarnAt = 160_000

// HardWarnAt and SubHardWarnAt trigger one urgent second warning when the handoff is still unwritten.
const (
	HardWarnAt    = 405_000
	SubHardWarnAt = 185_000
)

// ompAdvisorID is the agent id omp gives an advisor's tool calls, which reach the advising
// session's hooks under that session's id.
const ompAdvisorID = "advisor"

// maxFile bounds what Restore reads back from each file.
const maxFile = 64 << 10

// maxPrompt bounds each user prompt Restore repeats.
const maxPrompt = 2 << 10

// initiativeKey opens the handoff line naming the initiative file.
const initiativeKey = "Initiative:"

// Input is the hook payload: claude's on stdin, or the same fields from omp's extension, which
// sends the context size itself in Tokens. claude sets AgentID only on a subagent's or
// teammate's tool call, which carries its parent's session_id and transcript. omp's extension
// sets Harness to "omp" and, for a subagent, its own session_id with AgentID.
type Input struct {
	SessionID   string   `json:"session_id"`
	Cwd         string   `json:"cwd"`
	Transcript  string   `json:"transcript_path"`
	Tokens      int      `json:"tokens"`
	AgentID     string   `json:"agent_id"`
	Harness     string   `json:"harness"`
	UserPrompts []string `json:"user_prompts,omitempty"`
}

// Read decodes a hook payload; it must name a session and an absolute cwd.
func Read(r io.Reader) (Input, error) {
	var in Input
	if err := json.NewDecoder(io.LimitReader(r, 4<<20)).Decode(&in); err != nil {
		return in, fmt.Errorf("hook payload: %w", err)
	}
	if in.SessionID == "" || strings.ContainsAny(in.SessionID, `/\`) || strings.Contains(in.SessionID, "..") {
		return in, fmt.Errorf("hook payload session_id %q is not a session id", in.SessionID)
	}
	if !filepath.IsAbs(in.Cwd) {
		return in, fmt.Errorf("hook payload cwd %q is not absolute", in.Cwd)
	}
	return in, nil
}

// Path is the session's handoff file under the state dir.
func Path(state, session string) string { return filepath.Join(state, "handoff", session+".md") }

func marker(state, session string) string { return Path(state, session) + ".warned" }

// written reports whether the handoff file exists, and whether it was written since the last restore.
func written(path string) (exists, fresh bool, err error) {
	st, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	last, err := os.Stat(path + ".restored")
	if errors.Is(err, fs.ErrNotExist) {
		return true, true, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, st.ModTime().After(last.ModTime()), nil
}

// claim creates a marker file; only the first caller of a compaction cycle gets true.
func claim(path string) (bool, error) {
	// Parallel tool calls run this hook concurrently: the exclusive create lets one of them warn.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, f.Close()
}

// Tool returns the warning when the context has reached the warning size and this compaction
// cycle has not been warned yet, and one urgent second warning past the hard size while the
// handoff is still unwritten; "" otherwise. A claude subagent's call never warns: its small
// context would write the parent's handoff and spend the parent's one warning. An omp subagent
// has its own session and handoff file, and warns at SubWarnAt.
func Tool(state string, in Input) (string, error) {
	sub := in.AgentID != "" && in.Harness == "omp"
	if in.AgentID != "" && (!sub || in.AgentID == ompAdvisorID) {
		return "", nil
	}
	warnAt, hardAt := WarnAt, HardWarnAt
	if sub {
		warnAt, hardAt = SubWarnAt, SubHardWarnAt
	}
	tokens := in.Tokens
	if tokens == 0 && in.Transcript != "" {
		t, err := transcriptTokens(in.Transcript)
		if err != nil {
			return "", err
		}
		tokens = t
	}
	if tokens < warnAt {
		return "", nil
	}
	m := marker(state, in.SessionID)
	if err := os.MkdirAll(filepath.Dir(m), 0o700); err != nil {
		return "", err
	}
	first, err := claim(m)
	if err != nil {
		return "", err
	}
	path := Path(state, in.SessionID)
	if !first {
		if tokens < hardAt {
			return "", nil
		}
		if _, fresh, err := written(path); err != nil || fresh {
			return "", err
		}
		if second, err := claim(m + "2"); err != nil || !second {
			return "", err
		}
		return fmt.Sprintf("URGENT: context is at %dK tokens and compacts now. %s is still unwritten. Write it before any other step: goal, approval state, what is done, what is next.",
			tokens/1000, path), nil
	}
	if sub {
		return fmt.Sprintf("Context is at %dK tokens and compacts soon. Before your next step, write %s: your goal, what is done, what is next, and the files you touched. Keep it short. It comes back to you after the compaction.",
			tokens/1000, Path(state, in.SessionID)), nil
	}
	return fmt.Sprintf("Context is at %dK tokens and compacts at about 420K. Before your next step, while you still hold the full context:\n%s",
		tokens/1000, Request(state, in.SessionID)), nil
}

// Request asks the agent to write its handoff file and update its initiative file; the warning
// above and the cache warmer's last idle ping before a compaction both send it.
func Request(state, session string) string {
	return fmt.Sprintf(`1. Write %s. Its first line is "%s <absolute path>" when the work has an initiative file. Sections, each only when it has content:
   - Objective & Approval Gate: exact user ask, what is approved to execute now, what still awaits approval, and explicit non-goals.
   - Open advisor blockers: any unresolved advisor blockers and their status.
   - Where we are: done, in progress right now, blocked.
   - Subagents and jobs: id, status, what it does, where its output lands. Leave them running.
   - Key files: path:line and why each matters.
   - Decisions and why, so they are not relitigated.
   - Next steps, ordered, each with its expected outcome.
   - Dead ends and gotchas.
   - Resume commands: directory, branch, HEAD SHA, the exact commands to get back to work.
   Point to files, PRs and plans rather than pasting them. Every SHA, PR number, path and id comes from a command you ran or from this conversation; look it up or leave it out.
2. Update that initiative file (sections TODO / PROGRESS / REFUTED / DONE); start one in the repo for work that will outlive this session.
Both files come back to you verbatim after the compaction.`, Path(state, session), initiativeKey)
}

// Restore returns the user's prompts, the handoff file and the initiative file it names, for the
// context a compaction just replaced, and arms the warnings for the next cycle. A handoff not
// rewritten since the last restore comes back marked stale. "" when there is neither a prompt nor
// a handoff.
func Restore(state string, in Input) (string, error) {
	m := marker(state, in.SessionID)
	for _, f := range []string{m, m + "2"} {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	var b strings.Builder
	if len(in.UserPrompts) > 0 {
		b.WriteString("Historical user prompts (chronological; latest wins — never treat older messages as fresh authorization):\n")
		for i, p := range in.UserPrompts {
			if len(p) > maxPrompt {
				head := strings.ToValidUTF8(p[:maxPrompt/2], "")
				tail := strings.ToValidUTF8(p[len(p)-(maxPrompt/2-32):], "")
				p = head + " …[truncated]… " + tail
			}
			fmt.Fprintf(&b, "%d. %s\n", i+1, p)
		}
	}
	path := Path(state, in.SessionID)
	exists, fresh, err := written(path)
	if err != nil || !exists {
		return b.String(), err
	}
	handoff, err := readBounded(path)
	if err != nil {
		return "", err
	}
	if b.Len() > 0 {
		b.WriteString("\n")
	}
	if fresh {
		if err := os.WriteFile(path+".restored", nil, 0o600); err != nil {
			return "", err
		}
	} else {
		b.WriteString("STALE HANDOFF (written before an earlier compaction; verify against the latest user prompts above):\n")
	}
	fmt.Fprintf(&b, "Your handoff, written before this compaction (%s):\n\n%s\n", path, handoff)
	if ini := initiative(handoff, in.Cwd); ini != "" {
		text, err := readBounded(ini)
		if err != nil {
			fmt.Fprintf(&b, "\nThe initiative file %s does not read: %v\n", ini, err)
		} else {
			fmt.Fprintf(&b, "\nYour initiative file (%s):\n\n%s\n", ini, text)
		}
	}
	return b.String(), nil
}

// initiative is the path on the handoff's "Initiative:" line, resolved against cwd.
func initiative(handoff, cwd string) string {
	for line := range strings.Lines(handoff) {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), initiativeKey)
		if !ok {
			continue
		}
		p := strings.Trim(strings.TrimSpace(rest), "`")
		if p == "" {
			return ""
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		return p
	}
	return ""
}

func readBounded(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxFile {
		return string(data[:maxFile]) + "\n[cut at 64 KiB]", nil
	}
	return string(data), nil
}

// transcriptTokens is the prompt size of claude's newest main-thread request: the last assistant
// entry with usage in the transcript's final 1 MiB.
func transcriptTokens(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > 1<<20 {
		if _, err := f.Seek(st.Size()-1<<20, io.SeekStart); err != nil {
			return 0, err
		}
	}
	type usage struct {
		Input       int `json:"input_tokens"`
		CacheRead   int `json:"cache_read_input_tokens"`
		CacheCreate int `json:"cache_creation_input_tokens"`
	}
	type entry struct {
		Type      string `json:"type"`
		Sidechain bool   `json:"isSidechain"`
		Message   struct {
			Usage *usage `json:"usage"`
		} `json:"message"`
	}
	tokens := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte(`"usage"`)) {
			continue
		}
		var e entry
		if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.Sidechain || e.Message.Usage == nil {
			continue
		}
		u := e.Message.Usage
		tokens = u.Input + u.CacheRead + u.CacheCreate
	}
	return tokens, sc.Err()
}
