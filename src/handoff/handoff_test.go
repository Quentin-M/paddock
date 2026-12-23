package handoff

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func usageLine(tokens int, sidechain bool) string {
	side := ""
	if sidechain {
		side = `"isSidechain":true,`
	}
	return `{"type":"assistant",` + side + `"message":{"usage":{"input_tokens":10,"cache_read_input_tokens":` +
		strconv.Itoa(tokens-10) + `,"cache_creation_input_tokens":0}}}` + "\n"
}

// The warning comes once per compaction cycle, only past WarnAt, and reads the main thread's
// size from a claude transcript, ignoring a larger subagent entry after it.
func TestToolWarnsOncePerCycle(t *testing.T) {
	state, cwd := t.TempDir(), t.TempDir()
	tr := filepath.Join(cwd, "t.jsonl")
	write := func(s string) {
		if err := os.WriteFile(tr, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	in := Input{SessionID: "s1", Cwd: cwd, Transcript: tr}

	write(usageLine(WarnAt-1, false) + usageLine(WarnAt+50_000, true))
	if got, err := Tool(state, in); err != nil || got != "" {
		t.Fatalf("below WarnAt: %q, %v; want no warning", got, err)
	}
	write(usageLine(WarnAt+5_000, false))
	sub := in
	sub.AgentID = "a1"
	if got, _ := Tool(state, sub); got != "" {
		t.Fatalf("subagent call past WarnAt warned: %q; the lead must get it", got)
	}
	got, err := Tool(state, in)
	if err != nil || !strings.Contains(got, "385K tokens") || !strings.Contains(got, Path(state, "s1")) {
		t.Fatalf("past WarnAt: %q, %v; want the warning naming 385K and the handoff path", got, err)
	}
	if again, _ := Tool(state, in); again != "" {
		t.Fatalf("second call in the same cycle warned again: %q", again)
	}
	if _, err := Restore(state, in); err != nil {
		t.Fatal(err)
	}
	if again, _ := Tool(state, Input{SessionID: "s1", Cwd: cwd, Tokens: WarnAt}); again == "" {
		t.Fatal("after a compaction the next cycle got no warning")
	}
}

// An omp subagent warns once at SubWarnAt with a note request for its own handoff file, and the
// note comes back verbatim after its compaction; a claude subagent never warns.
func TestOmpSubagentWritesProgressNote(t *testing.T) {
	state, cwd := t.TempDir(), t.TempDir()
	sub := func(tokens int) Input {
		return Input{SessionID: "child", Cwd: cwd, Tokens: tokens, AgentID: "0-Sub", Harness: "omp"}
	}
	if got, err := Tool(state, sub(SubWarnAt-1_000)); err != nil || got != "" {
		t.Fatalf("159K: %q, %v; want nothing", got, err)
	}
	want := "Context is at 161K tokens and compacts soon. Before your next step, write " + Path(state, "child") +
		": your goal, what is done, what is next, and the files you touched. Keep it short. It comes back to you after the compaction."
	if got, err := Tool(state, sub(SubWarnAt+1_000)); err != nil || got != want {
		t.Fatalf("161K: %q, %v; want %q", got, err, want)
	}
	if got, _ := Tool(state, sub(SubWarnAt+2_000)); got != "" {
		t.Fatalf("second call warned again: %q", got)
	}
	note := "Goal: fix X\nDone: a\nNext: b\nFiles: c.go\n"
	if err := os.WriteFile(Path(state, "child"), []byte(note), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Restore(state, sub(0))
	if err != nil || got != "Your handoff, written before this compaction ("+Path(state, "child")+"):\n\n"+note+"\n" {
		t.Fatalf("restore: %q, %v", got, err)
	}
	if got, _ := Tool(state, sub(SubWarnAt+1_000)); got == "" {
		t.Fatal("after the restore the next cycle got no warning")
	}

	claude := Input{SessionID: "parent", Cwd: cwd, Tokens: WarnAt + 1_000, AgentID: "a1"}
	if got, _ := Tool(state, claude); got != "" {
		t.Fatalf("claude subagent warned: %q", got)
	}

	advisor := Input{SessionID: "parent", Cwd: cwd, Tokens: SubWarnAt + 1_000, AgentID: "advisor", Harness: "omp"}
	if got, _ := Tool(state, advisor); got != "" {
		t.Fatalf("advisor call warned: %q", got)
	}
	advisor.Tokens = WarnAt + 1_000
	if got, _ := Tool(state, advisor); got != "" {
		t.Fatalf("advisor call past WarnAt warned: %q", got)
	}
	if _, err := os.Stat(marker(state, "parent")); err == nil {
		t.Fatal("advisor call spent the advising session's marker")
	}
	main := Input{SessionID: "parent", Cwd: cwd, Tokens: SubWarnAt + 1_000, Harness: "omp"}
	if got, _ := Tool(state, main); got != "" {
		t.Fatalf("omp main thread warned at the subagent size: %q", got)
	}
	main.Tokens = WarnAt
	if got, _ := Tool(state, main); !strings.Contains(got, "compacts at about 420K") {
		t.Fatalf("omp main thread at 380K: %q", got)
	}
}

// Restore returns the handoff and the initiative file its first line names, relative to cwd.
func TestRestoreBringsBackBothFiles(t *testing.T) {
	state, cwd := t.TempDir(), t.TempDir()
	in := Input{SessionID: "s2", Cwd: cwd}
	if got, err := Restore(state, in); err != nil || got != "" {
		t.Fatalf("no handoff: %q, %v; want nothing", got, err)
	}
	if err := os.MkdirAll(filepath.Join(cwd, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "docs", "INITIATIVE.md"), []byte("## TODO\n- port the bridge\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(Path(state, "s2")), 0o700); err != nil {
		t.Fatal(err)
	}
	handoff := "Initiative: `docs/INITIATIVE.md`\nNext: rerun gate 3 on wt-train16\n"
	if err := os.WriteFile(Path(state, "s2"), []byte(handoff), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Restore(state, in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"rerun gate 3 on wt-train16", "- port the bridge", filepath.Join(cwd, "docs", "INITIATIVE.md")} {
		if !strings.Contains(got, want) {
			t.Errorf("restore lacks %q:\n%s", want, got)
		}
	}
	// A second compaction with no handoff written since brings it back marked stale.
	again, err := Restore(state, in)
	if err != nil || !strings.HasPrefix(again, "STALE HANDOFF (") || !strings.Contains(again, "rerun gate 3") || !strings.Contains(again, "- port the bridge") {
		t.Fatalf("second restore: %q, %v; want the handoff and initiative marked stale", again, err)
	}
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(Path(state, "s2"), later, later); err != nil {
		t.Fatal(err)
	}
	if again, _ := Restore(state, in); !strings.Contains(again, "rerun gate 3") || strings.Contains(again, "STALE") {
		t.Fatalf("handoff rewritten after the last restore not restored as fresh: %q", again)
	}
}

// The user's prompts come back verbatim even when the agent wrote no handoff.
func TestRestoreRepeatsUserPromptsWithoutHandoff(t *testing.T) {
	in, err := Read(strings.NewReader(`{"session_id":"s4","cwd":"/tmp","user_prompts":["plan only,\ndo not deploy","ok go"]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := "Historical user prompts (chronological; latest wins — never treat older messages as fresh authorization):\n1. plan only,\ndo not deploy\n2. ok go\n"
	if got, err := Restore(t.TempDir(), in); err != nil || got != want {
		t.Fatalf("restore: %q, %v; want %q", got, err, want)
	}
}

// Past the hard size an unwritten handoff draws one urgent warning; a written one draws none.
func TestToolUrgentSecondWarning(t *testing.T) {
	for _, c := range []struct {
		name       string
		agent      string
		warn, hard int
	}{{"main", "", WarnAt, HardWarnAt}, {"sub", "0-Sub", SubWarnAt, SubHardWarnAt}} {
		t.Run(c.name, func(t *testing.T) {
			state := t.TempDir()
			tool := func(session string, tokens int) string {
				got, err := Tool(state, Input{SessionID: session, Cwd: "/tmp", Tokens: tokens, AgentID: c.agent, Harness: "omp"})
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			tool("a", c.warn)
			if got := tool("a", c.hard-1); got != "" {
				t.Fatalf("below the hard size: %q", got)
			}
			if got := tool("a", c.hard); !strings.HasPrefix(got, "URGENT") || !strings.Contains(got, Path(state, "a")) {
				t.Fatalf("at the hard size: %q", got)
			}
			if got := tool("a", c.hard+1); got != "" {
				t.Fatalf("third warning: %q", got)
			}

			tool("b", c.warn)
			if err := os.WriteFile(Path(state, "b"), []byte("note"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := tool("b", c.hard); got != "" {
				t.Fatalf("written handoff still nudged: %q", got)
			}

			// Next cycle: the restored handoff counts as unwritten until rewritten.
			if _, err := Restore(state, Input{SessionID: "a", Cwd: "/tmp"}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(Path(state, "a"), []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Restore(state, Input{SessionID: "a", Cwd: "/tmp"}); err != nil {
				t.Fatal(err)
			}
			tool("a", c.warn)
			if got := tool("a", c.hard); !strings.HasPrefix(got, "URGENT") {
				t.Fatalf("handoff from an earlier cycle: %q", got)
			}
		})
	}
}

// Parallel tool calls run the hook at once; exactly one of them warns.
func TestToolWarnsOnceUnderParallelCalls(t *testing.T) {
	state := t.TempDir()
	in := Input{SessionID: "s3", Cwd: "/tmp", Tokens: WarnAt}
	var warned atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if got, err := Tool(state, in); err == nil && got != "" {
				warned.Add(1)
			}
		})
	}
	wg.Wait()
	if n := warned.Load(); n != 1 {
		t.Fatalf("%d of 16 parallel calls warned, want 1", n)
	}
}

func TestReadRejectsPathSessionIDs(t *testing.T) {
	for _, id := range []string{"", "../x", "a/b"} {
		if _, err := Read(strings.NewReader(`{"session_id":"` + id + `","cwd":"/tmp"}`)); err == nil {
			t.Errorf("session_id %q accepted", id)
		}
	}
}

func TestRestorePreservesTrailingConstraintOnMultibytePrompt(t *testing.T) {
	state := t.TempDir()
	long := "START " + strings.Repeat("中", 1000) + " DO NOT DEPLOY"
	got, err := Restore(state, Input{SessionID: "utf8", Cwd: "/tmp", UserPrompts: []string{long}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "START ") || !strings.Contains(got, "DO NOT DEPLOY") || !strings.Contains(got, "[truncated]") {
		t.Fatalf("expected head, [truncated], and trailing constraint in %q", got)
	}
}
