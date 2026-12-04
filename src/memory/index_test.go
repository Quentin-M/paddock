package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)

func at(min int) string { return t0.Add(time.Duration(min) * time.Minute).Format(time.RFC3339Nano) }

type m = map[string]any

func jsonl(t testing.TB, recs ...any) string {
	t.Helper()
	var b strings.Builder
	for _, r := range recs {
		if s, ok := r.(string); ok {
			b.WriteString(s + "\n")
			continue
		}
		line, err := json.Marshal(r)
		must(t, err)
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func cl(typ string, min int, content any, extra m) m {
	r := m{"parentUuid": nil, "type": typ, "sessionId": "c1", "cwd": "/w/gg", "timestamp": at(min),
		"message": m{"role": typ, "content": content}}
	for k, v := range extra {
		r[k] = v
	}
	return r
}

func txt(s string) m { return m{"type": "text", "text": s} }

func claudeFixture(t testing.TB, cwd, first string) string {
	return jsonl(t,
		m{"type": "permission-mode", "permissionMode": "default"},
		cl("user", 0, first, m{"cwd": cwd}),
		cl("user", 1, "<system-reminder>ctx</system-reminder>", m{"cwd": cwd}),
		cl("user", 1, "Caveat: the messages below", m{"isMeta": true, "cwd": cwd}),
		cl("assistant", 2, []m{{"type": "thinking", "thinking": "the lease clock skews"}}, m{"cwd": cwd}),
		cl("assistant", 3, []m{{"type": "tool_use", "id": "tu1", "name": "Bash", "input": m{"command": "go test ./lease"}}}, m{"cwd": cwd}),
		cl("user", 4, []m{{"type": "tool_result", "tool_use_id": "tu1", "content": "FAIL TestLeaseRenew: deadline 5s"}}, m{"cwd": cwd}),
		cl("assistant", 5, []m{txt("subagent prose")}, m{"isSidechain": true, "cwd": cwd}),
		cl("user", 6, "Another Claude session sent a message:\n<teammate-message>", m{"cwd": cwd}),
		cl("user", 6, "<hc from=\"pane-2\">the migration is done</hc>", m{"cwd": cwd}),
		cl("assistant", 8, []m{txt("The race is in Release: renew runs after the deadline.")}, m{"cwd": cwd}),
		m{"type": "ai-title", "aiTitle": "Fix flaky lease test", "sessionId": "c1"},
		cl("assistant", 9, []m{txt("ok")}, m{"cwd": cwd}),
	)
}

func (tr *tree) index() *Index {
	tr.t.Helper()
	x, err := OpenIndex(tr.state)
	must(tr.t, err)
	tr.t.Cleanup(func() { x.Close() })
	return x
}

func syncIndex(t *testing.T, x *Index, a *Archive) IndexStats {
	t.Helper()
	st, err := x.Sync(ctx, a)
	must(t, err)
	if len(st.Failed) > 0 {
		t.Fatalf("index sync failed: %v", st.Failed)
	}
	return st
}

func turns(t *testing.T, x *Index, sid string) []string {
	t.Helper()
	rows, err := x.db.Query(`SELECT t.role, coalesce(t.tool, ''), coalesce(t.prose, t.io, t.thinking) FROM turn t
		JOIN session s ON s.id = t.session WHERE s.sid = ? ORDER BY t.seq`, sid)
	must(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var role, tool, text string
		must(t, rows.Scan(&role, &tool, &text))
		if tool != "" {
			role += "/" + tool
		}
		out = append(out, role+": "+text)
	}
	return out
}

func contextTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}

func emptyTree(t *testing.T) *tree { return &tree{t: t, state: t.TempDir()} }

func TestIndexClaudeKeepsWorkDropsHarnessText(t *testing.T) {
	tr := emptyTree(t)
	tr.put("claude/projects/-w-gg/c1.jsonl", claudeFixture(t, "/w/gg", "fix the flaky lease test"))
	x := tr.index()
	syncIndex(t, x, nil)
	got := turns(t, x, "c1")
	want := []string{
		"user: fix the flaky lease test",
		"thinking: the lease clock skews",
		`tool_use/Bash: {"command":"go test ./lease"}`,
		"tool_result/Bash: FAIL TestLeaseRenew: deadline 5s",
		`peer: <hc from="pane-2">the migration is done</hc>`,
		"assistant: The race is in Release: renew runs after the deadline.",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("turns:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var title string
	var human int
	must(t, x.db.QueryRow(`SELECT title, human FROM session WHERE sid = 'c1'`).Scan(&title, &human))
	if title != "Fix flaky lease test" || human != 1 {
		t.Fatalf("title %q human %d", title, human)
	}
}

func TestIndexCodexAndOmp(t *testing.T) {
	tr := emptyTree(t)
	tr.put("codex/sessions/2026/11/12/rollout-2026-11-12T09-00-00-0199aaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl", jsonl(t,
		m{"type": "session_meta", "timestamp": at(0), "payload": m{"id": "0199aaaa-bbbb-cccc-dddd-eeeeeeeeeeee", "cwd": "/w/gg", "source": "cli", "originator": "codex-tui"}},
		m{"type": "response_item", "timestamp": at(0), "payload": m{"type": "message", "role": "user", "content": []m{{"type": "input_text", "text": "<environment_context>x</environment_context>"}}}},
		m{"type": "response_item", "timestamp": at(1), "payload": m{"type": "message", "role": "user", "content": []m{{"type": "input_text", "text": "bump the gateway timeout"}}}},
		m{"type": "response_item", "timestamp": at(2), "payload": m{"type": "function_call", "name": "shell", "call_id": "k1", "arguments": `{"cmd":"rg timeout"}`}},
		m{"type": "response_item", "timestamp": at(3), "payload": m{"type": "function_call_output", "call_id": "k1", "output": m{"output": "gateway.go:12 timeout = 30s"}}},
		m{"type": "response_item", "timestamp": at(4), "payload": m{"type": "message", "role": "assistant", "phase": "commentary", "content": []m{{"type": "output_text", "text": "looking"}}}},
		m{"type": "response_item", "timestamp": at(5), "payload": m{"type": "message", "role": "assistant", "content": []m{{"type": "output_text", "text": "Raised to 60s."}}}},
	))
	tr.put("omp/agent/sessions/--w-gg--/2026-11-12T09-00-00-000Z_01aa.jsonl", jsonl(t,
		m{"type": "session", "id": "01aa", "cwd": "/w/gg", "timestamp": at(0)},
		m{"type": "title", "title": "Herdr pane", "timestamp": at(0)},
		m{"type": "message", "timestamp": at(1), "message": m{"role": "user", "content": []m{txt("why is the pane title wrong")}}},
		m{"type": "message", "timestamp": at(1), "message": m{"role": "user", "attribution": "agent", "content": []m{txt("advisor note")}}},
		m{"type": "message", "timestamp": at(2), "message": m{"role": "assistant", "content": []m{
			{"type": "thinking", "thinking": "prefix"}, {"type": "toolCall", "id": "o1", "name": "read", "arguments": m{"path": "herdr.go"}}}}},
		m{"type": "message", "timestamp": at(3), "message": m{"role": "toolResult", "toolCallId": "o1", "content": []m{txt("title := \"π > \" + t")}}},
		m{"type": "message", "timestamp": at(4), "message": m{"role": "bashExecution", "command": "ls", "output": "a b"}},
	))
	x := tr.index()
	syncIndex(t, x, nil)
	if got, want := turns(t, x, "0199aaaa-bbbb-cccc-dddd-eeeeeeeeeeee"), []string{
		"user: bump the gateway timeout", `tool_use/shell: {"cmd":"rg timeout"}`, "tool_result/shell: gateway.go:12 timeout = 30s",
		"assistant: Raised to 60s."}; !slices.Equal(got, want) {
		t.Fatalf("codex turns %q", got)
	}
	if got, want := turns(t, x, "01aa"), []string{
		"user: why is the pane title wrong", "thinking: prefix", `tool_use/read: {"path":"herdr.go"}`,
		`tool_result/read: title := "π > " + t`, "tool_result/user_bash: $ ls\na b"}; !slices.Equal(got, want) {
		t.Fatalf("omp turns %q", got)
	}
}

func TestIndexIsIncrementalAndWaitsForWholeLines(t *testing.T) {
	tr := emptyTree(t)
	rel := "claude/projects/-w-gg/c1.jsonl"
	line := func(min int, s string) string { return jsonl(t, cl("user", min, s, nil)) }
	tr.put(rel, line(0, "first prompt")+line(1, "second prompt"))
	partial := line(2, "third prompt")
	tr.add(rel, partial[:20])
	x := tr.index()
	syncIndex(t, x, nil)
	if n := len(turns(t, x, "c1")); n != 2 {
		t.Fatalf("%d turns, want 2: a line still being written waits", n)
	}
	tr.add(rel, partial[20:]+line(3, "fourth prompt"))
	if st := syncIndex(t, x, nil); st.Turns != 2 || st.Reindexed != 0 {
		t.Fatalf("second sync %+v, want 2 new turns", st)
	}
	if got := turns(t, x, "c1"); len(got) != 4 || got[2] != "user: third prompt" {
		t.Fatalf("turns %q", got)
	}
	if st := syncIndex(t, x, nil); st.Sessions != 0 {
		t.Fatalf("idle sync %+v", st)
	}
	tr.put(rel, line(0, "rewritten prompt")+line(1, "second prompt")+line(2, "a third one")+line(3, "and a fourth"))
	if st := syncIndex(t, x, nil); st.Reindexed != 1 {
		t.Fatalf("rewrite %+v, want a reindex", st)
	}
	if got := turns(t, x, "c1"); len(got) != 4 || got[0] != "user: rewritten prompt" {
		t.Fatalf("after rewrite %q", got)
	}
}

func TestIndexHidesWhatNoPersonWrote(t *testing.T) {
	tr := emptyTree(t)
	seat := m{"sessionId": "seat"}
	tr.put("claude/projects/-w-gg/seat.jsonl", jsonl(t, cl("user", 0, "verify-reviewer-2@rig-7 OpenRig review: check the lease fix", seat),
		cl("assistant", 1, []m{txt("lease looks fine")}, seat)))
	tr.put("claude/projects/-w-gg/probe.jsonl", jsonl(t, cl("user", 0, "Reply with lease", m{"sessionId": "probe"})))
	tr.put("claude/projects/-w-gg/real.jsonl", claudeFixture(t, "/w/gg", "fix the lease"))
	x := tr.index()
	syncIndex(t, x, nil)
	hits, err := x.Search(ctx, Query{Text: "lease", Limit: 10})
	must(t, err)
	var got []string
	for _, h := range hits {
		got = append(got, h.Session)
	}
	if !slices.Equal(got, []string{"real"}) {
		t.Fatalf("hits in %v, want only the real session", got)
	}
	if n := len(turns(t, x, "seat")); n != 0 {
		t.Fatalf("a review seat kept %d turns", n)
	}
}

func TestSearchRanksWordsOverToolOutputAndScopes(t *testing.T) {
	tr := emptyTree(t)
	tr.put("claude/projects/-w-gg/a.jsonl", jsonl(t,
		cl("user", 0, "deploy the pump service", m{"sessionId": "a"}),
		cl("assistant", 1, []m{{"type": "tool_use", "id": "t", "name": "Bash", "input": m{"command": "kubectl get pods"}}}, m{"sessionId": "a"}),
		cl("user", 2, []m{{"type": "tool_result", "tool_use_id": "t", "content": strings.Repeat("ratchet ", 30)}}, m{"sessionId": "a"})))
	tr.put("claude/projects/-w-gg/b.jsonl", jsonl(t, cl("user", 0, "we chose the ratchet design for retries", m{"sessionId": "b"})))
	tr.put("claude/projects/-w-other/c.jsonl", jsonl(t, cl("user", 0, "ratchet the budget", m{"sessionId": "c", "cwd": "/w/other"})))
	x := tr.index()
	syncIndex(t, x, nil)
	hits, err := x.Search(ctx, Query{Text: "ratchet", Limit: 5})
	must(t, err)
	if len(hits) != 3 || hits[0].Role != "user" || hits[len(hits)-1].Role != "tool_result" {
		t.Fatalf("hits %+v, want people's words above tool output", hits)
	}
	gg := Key("/w/gg")
	hits, err = x.Search(ctx, Query{Text: "ratchet", Project: gg, Exclude: "b", Limit: 5})
	must(t, err)
	if len(hits) != 1 || hits[0].Session != "a" {
		t.Fatalf("scoped hits %+v, want only a", hits)
	}
	if !strings.Contains(hits[0].Snippet, "[ratchet]") {
		t.Fatalf("snippet %q", hits[0].Snippet)
	}
	out, err := x.Read(ctx, "a", 1, 1, 1, nil, false)
	must(t, err)
	if !strings.Contains(out, "#0 user") || !strings.Contains(out, "#2 tool_result Bash") {
		t.Fatalf("read:\n%s", out)
	}
}

func TestNotesAreSearchedAndFollowTheirFiles(t *testing.T) {
	tr := emptyTree(t)
	dir := "claude/projects/" + Key("/w/gg") + "/memory/"
	tr.put(dir+"MEMORY.md", "- [Lease](lease.md) - lease rules\n")
	tr.put(dir+"lease.md", "---\nname: lease-deadline\ndescription: renew must beat the 5s deadline\nmetadata:\n  type: project\n  originSessionId: c1\n---\n\nThe lease renew races Release.\n")
	x := tr.index()
	syncIndex(t, x, nil)
	hits, err := x.Search(ctx, Query{Text: "deadline", Notes: true, Project: Key("/w/gg")})
	must(t, err)
	if len(hits) != 1 || !hits[0].Note || hits[0].Origin != "c1" || hits[0].Title != "lease-deadline" {
		t.Fatalf("hits %+v", hits)
	}
	must(t, os.Remove(tr.p(dir+"lease.md")))
	syncIndex(t, x, nil)
	if hits, _ := x.Search(ctx, Query{Text: "deadline", Notes: true}); len(hits) != 0 {
		t.Fatalf("a deleted memory file still matches: %+v", hits)
	}
}

func TestIndexOutlivesThePrunedTranscript(t *testing.T) {
	tr := emptyTree(t)
	rel := "claude/projects/-w-gg/c1.jsonl"
	tr.put(rel, claudeFixture(t, "/w/gg", "fix the lease"))
	a := tr.archive()
	syncArchive(t, a)
	tr.age(Idle + time.Hour)
	prune(t, a)
	if exists(tr.p(rel)) {
		t.Fatal("not pruned")
	}
	// A fresh index finds the session in the archive alone.
	must(t, os.RemoveAll(IndexDir(tr.state)))
	x := tr.index()
	syncIndex(t, x, a)
	if n := len(turns(t, x, "c1")); n != 6 {
		t.Fatalf("%d turns from the archive, want 6", n)
	}
	// claude writes to the pruned session again: the old turns stay, the new one joins them.
	tr.put(rel, jsonl(t, cl("user", 20, "and now the retry budget", nil)))
	syncArchive(t, a)
	if st := syncIndex(t, x, a); st.Reindexed != 0 || st.Turns != 1 {
		t.Fatalf("continuation %+v, want one new turn", st)
	}
	if got := turns(t, x, "c1"); len(got) != 7 || got[6] != "user: and now the retry budget" {
		t.Fatalf("turns %q", got)
	}
}

func TestSQLIsReadOnlyAndBounded(t *testing.T) {
	tr := emptyTree(t)
	tr.put("claude/projects/-w-gg/c1.jsonl", claudeFixture(t, "/w/gg", "fix the lease"))
	x := tr.index()
	syncIndex(t, x, nil)
	out, err := x.SQL(ctx, "SELECT sid, turns FROM session", 10, 100)
	must(t, err)
	if out != "sid\tturns\nc1\t6\n" {
		t.Fatalf("sql %q", out)
	}
	for _, q := range []string{"DELETE FROM turn", "SELECT 1; DELETE FROM turn", "ATTACH 'x.db' AS x", "PRAGMA query_only = 0",
		"WITH x AS (SELECT 1) DELETE FROM turn"} {
		if _, err := x.SQL(ctx, q, 10, 100); err == nil {
			t.Errorf("%q ran", q)
		}
	}
	if n := len(turns(t, x, "c1")); n != 6 {
		t.Fatalf("turns changed: %d", n)
	}
	out, err = x.SQL(ctx, "WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c LIMIT 50) SELECT n FROM c", 5, 100)
	must(t, err)
	if !strings.HasSuffix(out, "… stopped at 5 rows\n") {
		t.Fatalf("row cap: %q", out)
	}
	short, cancel := contextTimeout(50 * time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := x.SQL(short, "WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c) SELECT count(*) FROM c", 5, 100); err == nil {
		t.Fatal("an endless query returned")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("the deadline did not stop the query")
	}
}

func TestFTSQuery(t *testing.T) {
	for in, want := range map[string]string{
		"lease deadline":          "lease deadline",
		"src/memory/index.go":     `"src memory index go"`,
		"--resume flag":           `"resume" flag`,
		"gateway -litellm":        "(gateway) NOT litellm",
		`"exact phrase" OR other`: `"exact phrase" OR other`,
		"cleanupPeriod*":          "cleanupPeriod*",
		"io:Bash timeout":         "io:Bash timeout",
		"what's up?":              `"what s" "up"`,
		"AND":                     "",
		"-only":                   "",
		"":                        "",
		"x86_64 a-b":              `x86_64 "a b"`,
	} {
		got := FTSQuery(in)
		if in == "-only" && got == "" {
			continue
		}
		if got != want {
			t.Errorf("FTSQuery(%q) = %q, want %q", in, got, want)
		}
	}
}

func BenchmarkSearch(b *testing.B) {
	tr := &tree{t: &testing.T{}, state: b.TempDir()}
	words := strings.Fields("lease gateway timeout retry budget herdr pane sandbox archive prune index recall memory claude codex omp")
	for s := 0; s < 200; s++ {
		var recs []any
		for i := 0; i < 250; i++ {
			text := fmt.Sprintf("%s %s %s turn %d of %d", words[(s+i)%len(words)], words[(s*7+i)%len(words)], words[i%len(words)], i, s)
			recs = append(recs, cl([]string{"user", "assistant"}[i%2], i, []m{txt(text)}, m{"sessionId": fmt.Sprintf("s%03d", s)}))
		}
		must(b, os.MkdirAll(filepath.Join(tr.state, "claude/projects/-w-gg"), 0o755))
		must(b, os.WriteFile(filepath.Join(tr.state, "claude/projects/-w-gg", fmt.Sprintf("s%03d.jsonl", s)), []byte(jsonl(b, recs...)), 0o644))
	}
	x, err := OpenIndex(tr.state)
	must(b, err)
	defer x.Close()
	if _, err := x.Sync(ctx, nil); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if _, err := x.Search(ctx, Query{Text: words[i%len(words)] + " " + words[(i+3)%len(words)], Project: Key("/w/gg"), Limit: 10}); err != nil {
			b.Fatal(err)
		}
	}
}
