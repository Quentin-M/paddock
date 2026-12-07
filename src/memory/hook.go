package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/Quentin-M/paddock/warm"
)

const recentSessions = 8

// HookInput is what claude hooks, and the omp extension, send on stdin.
type HookInput struct {
	Cwd       string `json:"cwd"`
	Prompt    string `json:"prompt"`
	SessionID string `json:"session_id"`
	Event     string `json:"hook_event_name"`
}

// ReadHook decodes a hook payload; its cwd must be absolute.
func ReadHook(stdin io.Reader) (HookInput, error) {
	var in HookInput
	if err := json.NewDecoder(io.LimitReader(stdin, 4<<20)).Decode(&in); err != nil {
		return in, fmt.Errorf("hook payload: %w", err)
	}
	if !filepath.IsAbs(in.Cwd) {
		return in, fmt.Errorf("hook payload cwd %q is not absolute", in.Cwd)
	}
	return in, nil
}

// Project is the memory key of the project cwd sits in.
func Project(cwd string) string { return Key(Root(cwd)) }

// Opening is a session's first context: its memory directory, MEMORY.md unless the harness loads
// it itself, and the project's latest sessions. "" when there is nothing to say.
func Opening(ctx context.Context, state string, in HookInput, withIndex bool) (string, error) {
	dir := Dir(state, in.Cwd)
	idx := ""
	if withIndex {
		var err error
		if idx, err = LoadIndex(dir); err != nil {
			return "", err
		}
	}
	recent := ""
	if x, err := OpenIndex(state); err == nil {
		recent, err = x.Recent(ctx, Project(in.Cwd), in.SessionID, recentSessions)
		x.Close()
		if err != nil {
			return "", err
		}
	}
	if idx == "" && recent == "" {
		return "", nil
	}
	var b strings.Builder
	b.WriteString("<memories>\n")
	if withIndex {
		b.WriteString("Memory directory: " + dir + "\nRead a topic file when its index line is relevant.\n")
		if idx != "" {
			b.WriteString("\n## " + indexFile + "\n\n" + idx + "\n")
		}
	}
	if recent != "" {
		b.WriteString("\n## Latest sessions in this project\n\n" + recent +
			"\nSearch every past session with the memory search tool, and read a hit's turns with memory read.\n")
	}
	b.WriteString("</memories>")
	return b.String(), nil
}

// RecallFor is the recall context for one prompt. None for the cache warmer's own pings: each recall
// injected into one is context paid for on every later turn.
func RecallFor(ctx context.Context, state string, in HookInput) (string, *Index, error) {
	if strings.HasPrefix(in.Prompt, warm.Tag) {
		return "", nil, nil
	}
	x, err := OpenIndex(state)
	if err != nil {
		return "", nil, err
	}
	text, err := x.Recall(ctx, in.Prompt, Project(in.Cwd), in.SessionID, RecallBudget)
	return text, x, err
}

// WriteHook prints text as event's additionalContext, or bare when plain (the omp extension).
// Nothing at all when text is empty.
func WriteHook(out io.Writer, event, text string, plain bool) error {
	if text == "" {
		return nil
	}
	if plain {
		_, err := io.WriteString(out, text)
		return err
	}
	var o struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	o.HookSpecificOutput.HookEventName = event
	o.HookSpecificOutput.AdditionalContext = text
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	return enc.Encode(o)
}
