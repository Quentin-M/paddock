package memory

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// recallTree holds a project with two past sessions and a memory file, and another project.
func recallTree(t *testing.T) (*tree, *Index) {
	tr := emptyTree(t)
	tr.put("claude/projects/-w-gg/old.jsonl", jsonl(t,
		cl("user", 0, "the withdrawal review needs the sanctions double-check before approve", m{"sessionId": "old"}),
		cl("assistant", 1, []m{txt("Added the sanctions double-check to the withdrawal approve path.")}, m{"sessionId": "old"})))
	tr.put("claude/projects/-w-gg/other.jsonl", jsonl(t,
		cl("user", 0, "rename the herdr pane title", m{"sessionId": "other"})))
	tr.put("claude/projects/-w-elsewhere/far.jsonl", jsonl(t,
		cl("user", 0, "sanctions double-check for withdrawal in another repo", m{"sessionId": "far", "cwd": "/w/elsewhere"})))
	tr.put("claude/projects/-w-gg/memory/sanctions.md", "---\nname: sanctions-check\ndescription: withdrawal approve needs a sanctions double-check\nmetadata:\n  originSessionId: old\n---\nbody\n")
	x := tr.index()
	syncIndex(t, x, nil)
	return tr, x
}

func TestRecallFindsThePastSessionAndTheMemoryOnce(t *testing.T) {
	_, x := recallTree(t)
	got, err := x.Recall(ctx, "why does the withdrawal approve wait on sanctions again?", Key("/w/gg"), "now", RecallBudget)
	must(t, err)
	for _, want := range []string{"<memory-recall>", "old#0", "memory sanctions-check", "from session old"} {
		if !strings.Contains(got, want) {
			t.Errorf("recall lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "far#") || strings.Contains(got, "other#") {
		t.Errorf("recall left the project or matched one word:\n%s", got)
	}
	again, err := x.Recall(ctx, "withdrawal approve and sanctions, once more", Key("/w/gg"), "now", RecallBudget)
	must(t, err)
	if again != "" {
		t.Fatalf("the same leads came back on the next prompt:\n%s", again)
	}
}

func TestRecallStaysQuiet(t *testing.T) {
	_, x := recallTree(t)
	for _, p := range []string{"", "ok", "yes please do it", "/compact", "withdrawal"} {
		got, err := x.Recall(ctx, p, Key("/w/gg"), "s", RecallBudget)
		must(t, err)
		if got != "" {
			t.Errorf("recall for %q:\n%s", p, got)
		}
	}
	got, err := x.Recall(ctx, "withdrawal approve sanctions", Key("/w/gg"), "old", RecallBudget)
	must(t, err)
	if strings.Contains(got, "old#") || strings.Contains(got, "sanctions-check") {
		t.Errorf("recall showed the session its own turns and memory:\n%s", got)
	}
}

// A cache-warmer ping is one more turn of context for every later turn: recall adds nothing to it,
// and the same words from a person still find the past session.
func TestRecallSkipsTheCacheWarmersPings(t *testing.T) {
	tr, x := recallTree(t)
	x.Close()
	words := "why does the withdrawal approve wait on sanctions again?"
	in := HookInput{Cwd: "/w/gg", SessionID: "now"}
	in.Prompt = "[cache-warmer] " + words
	text, ix, err := RecallFor(ctx, tr.state, in)
	must(t, err)
	if text != "" || ix != nil {
		t.Errorf("recall for a warmer ping = %q (index %v), want nothing", text, ix)
	}
	in.Prompt = words
	text, ix, err = RecallFor(ctx, tr.state, in)
	must(t, err)
	if ix != nil {
		defer ix.Close()
	}
	if !strings.Contains(text, "old#0") {
		t.Errorf("recall for the same words from a person = %q, want the past session", text)
	}
}

func TestMCPServesTheTools(t *testing.T) {
	_, x := recallTree(t)
	s := &Server{Index: x, Project: Key("/w/gg")}
	var in bytes.Buffer
	for _, r := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search","arguments":{"query":"sanctions double-check"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"read","arguments":{"session":"old","seq":0,"after":1}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"sql","arguments":{"query":"SELECT count(*) AS n FROM session"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"sql","arguments":{"query":"DELETE FROM session"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"search","arguments":{"query":"x","bogus":1}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"nope"}`,
		`not json`,
	} {
		in.WriteString(r + "\n")
	}
	var out bytes.Buffer
	must(t, s.Serve(ctx, &in, &out))
	var res []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var r map[string]any
		must(t, json.Unmarshal([]byte(line), &r))
		res = append(res, r)
	}
	if len(res) != 9 {
		t.Fatalf("%d responses, want 9 (the notification gets none):\n%s", len(res), out.String())
	}
	text := func(i int) (string, bool) {
		r := res[i]["result"].(map[string]any)
		isErr, _ := r["isError"].(bool)
		return r["content"].([]any)[0].(map[string]any)["text"].(string), isErr
	}
	if v := res[0]["result"].(map[string]any)["protocolVersion"]; v != "2025-03-26" {
		t.Errorf("protocol %v", v)
	}
	tools := res[1]["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 3 || tools[0].(map[string]any)["_meta"].(map[string]any)["anthropic/alwaysLoad"] != true {
		t.Errorf("tools %v", tools)
	}
	if s, isErr := text(2); isErr || !strings.Contains(s, "old#0") || !strings.Contains(s, "memory sanctions-check") || strings.Contains(s, "far#") {
		t.Errorf("search:\n%s", s)
	}
	if s, _ := text(3); !strings.Contains(s, "#1 assistant") {
		t.Errorf("read:\n%s", s)
	}
	if s, _ := text(4); s != "n\n3\n" {
		t.Errorf("sql %q", s)
	}
	if _, isErr := text(5); !isErr {
		t.Error("a DELETE ran")
	}
	if s, isErr := text(6); !isErr || !strings.Contains(s, "bogus") {
		t.Errorf("unknown argument: %q", s)
	}
	if res[7]["error"] == nil || res[8]["error"] == nil {
		t.Error("unknown method or bad JSON answered without an error")
	}
}
