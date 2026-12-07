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
	// A second compaction with no handoff written since must not bring back the finished one.
	if again, err := Restore(state, in); err != nil || again != "" {
		t.Fatalf("stale handoff restored again: %q, %v", again, err)
	}
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(Path(state, "s2"), later, later); err != nil {
		t.Fatal(err)
	}
	if again, _ := Restore(state, in); !strings.Contains(again, "rerun gate 3") {
		t.Fatalf("handoff rewritten after the last restore not restored: %q", again)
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
