package agents

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	bareID  = "0b6f2c1e-4d3a-4e8b-9f1a-7c2d5e6f8a90"
	storeID = "6a1d0c3b-2e4f-4a5b-8c6d-9e0f1a2b3c4d"
)

// session writes a Claude session into a config dir: transcript, sidecar dir and file history.
func session(t *testing.T, config, project, id string) {
	t.Helper()
	write(t, filepath.Join(config, "projects", project, id+".jsonl"), `{"type":"user"}`+"\n", 0o600)
	write(t, filepath.Join(config, "projects", project, id, "subagents", "agent-a1.jsonl"), "sub\n", 0o600)
	write(t, filepath.Join(config, "file-history", id, "abc@v1"), "v1\n", 0o600)
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sameFile(t *testing.T, a, b string) bool {
	t.Helper()
	sa, err1 := os.Stat(a)
	sb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(sa, sb)
}

func appendLine(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		t.Fatal(err)
	}
}

func TestSyncMirrorsSessionsBothWays(t *testing.T) {
	ctx := fixture(t, gateway())
	bare, store := filepath.Join(ctx.Sys.Home, ".claude"), filepath.Join(ctx.State, "claude")
	session(t, bare, "-Users-q", bareID)
	session(t, store, "-Users-q-w", storeID)
	if err := (claude{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ id, project string }{{bareID, "-Users-q"}, {storeID, "-Users-q-w"}} {
		for _, rel := range []string{
			"projects/" + c.project + "/" + c.id + ".jsonl",
			"projects/" + c.project + "/" + c.id + "/subagents/agent-a1.jsonl",
			"file-history/" + c.id + "/abc@v1",
		} {
			if !sameFile(t, filepath.Join(bare, rel), filepath.Join(store, rel)) {
				t.Errorf("%s is not one file in both stores", rel)
			}
		}
	}
	// A turn either claude appends is in the other store's transcript.
	appendLine(t, filepath.Join(store, "projects", "-Users-q", bareID+".jsonl"), `{"type":"assistant"}`)
	if got := read(t, filepath.Join(bare, "projects", "-Users-q", bareID+".jsonl")); !strings.Contains(got, "assistant") {
		t.Errorf("bare transcript = %q, want the turn paddock's claude appended", got)
	}
	appendLine(t, filepath.Join(bare, "projects", "-Users-q-w", storeID+".jsonl"), `{"type":"summary"}`)
	if got := read(t, filepath.Join(store, "projects", "-Users-q-w", storeID+".jsonl")); !strings.Contains(got, "summary") {
		t.Errorf("store transcript = %q, want the turn bare claude appended", got)
	}
}

// Nothing is overwritten, and only sessions cross: no memory, no symlink, no other file.
func TestMirrorKeepsWhatEachStoreHas(t *testing.T) {
	tmp := t.TempDir()
	bare, store := filepath.Join(tmp, "bare"), filepath.Join(tmp, "store")
	write(t, filepath.Join(bare, "projects", "-p", bareID+".jsonl"), "bare\n", 0o600)
	write(t, filepath.Join(store, "projects", "-p", bareID+".jsonl"), "store\n", 0o600)
	write(t, filepath.Join(bare, "projects", "-p", "memory", "MEMORY.md"), "bare memory\n", 0o600)
	write(t, filepath.Join(bare, "projects", "-p", "notes.jsonl"), "x\n", 0o600)
	write(t, filepath.Join(tmp, "secret"), "key\n", 0o600)
	must(t, os.Symlink(filepath.Join(tmp, "secret"), filepath.Join(bare, "projects", "-p", storeID+".jsonl")))
	must(t, mirrorSessions(store, bare))
	if got := read(t, filepath.Join(store, "projects", "-p", bareID+".jsonl")); got != "store\n" {
		t.Errorf("store transcript overwritten: %q", got)
	}
	for _, rel := range []string{"memory/MEMORY.md", "notes.jsonl", storeID + ".jsonl"} {
		if _, err := os.Lstat(filepath.Join(store, "projects", "-p", rel)); err == nil {
			t.Errorf("%s crossed into the store", rel)
		}
	}
}

// A session that ran since the last pass gets the sidecar files it added; an older one is not
// walked again.
func TestMirrorRelinksSessionsTouchedSinceLastPass(t *testing.T) {
	tmp := t.TempDir()
	bare, store := filepath.Join(tmp, "bare"), filepath.Join(tmp, "store")
	session(t, bare, "-p", bareID)
	session(t, bare, "-p", storeID)
	must(t, os.MkdirAll(store, 0o700))
	must(t, mirrorSessions(store, bare))
	old := time.Now().Add(-time.Hour)
	must(t, os.Chtimes(filepath.Join(bare, "projects", "-p", storeID+".jsonl"), old, old))
	time.Sleep(10 * time.Millisecond)
	write(t, filepath.Join(bare, "projects", "-p", bareID, "subagents", "agent-a2.jsonl"), "sub2\n", 0o600)
	write(t, filepath.Join(bare, "projects", "-p", storeID, "subagents", "agent-a2.jsonl"), "sub2\n", 0o600)
	appendLine(t, filepath.Join(bare, "projects", "-p", bareID+".jsonl"), `{"type":"assistant"}`)
	must(t, mirrorSessions(store, bare))
	if !sameFile(t, filepath.Join(bare, "projects", "-p", bareID, "subagents", "agent-a2.jsonl"),
		filepath.Join(store, "projects", "-p", bareID, "subagents", "agent-a2.jsonl")) {
		t.Error("the running session's new sidecar file was not linked")
	}
	if _, err := os.Lstat(filepath.Join(store, "projects", "-p", storeID, "subagents", "agent-a2.jsonl")); err == nil {
		t.Error("a session untouched since the last pass was walked again")
	}
}

func TestBareClaudeIsTheShellsConfigDir(t *testing.T) {
	ctx := fixture(t, gateway())
	if got := bareClaude(ctx); got != "" {
		t.Errorf("no ~/.claude: bare = %q", got)
	}
	must(t, os.MkdirAll(filepath.Join(ctx.Sys.Home, ".claude"), 0o700))
	if got := bareClaude(ctx); got != filepath.Join(ctx.Sys.Home, ".claude") {
		t.Errorf("bare = %q", got)
	}
	store := filepath.Join(ctx.State, "claude")
	must(t, os.MkdirAll(store, 0o700))
	ctx.Sys.Env.Set("CLAUDE_CONFIG_DIR", store)
	if got := bareClaude(ctx); got != "" {
		t.Errorf("a shell already on paddock's store: bare = %q", got)
	}
}

// A failed link leaves the session unshared and the pass unstamped, so the next one retries; the
// launch goes on.
func TestMirrorFailureNeverBlocksSync(t *testing.T) {
	ctx := fixture(t, gateway())
	bare := filepath.Join(ctx.Sys.Home, ".claude")
	session(t, bare, "-Users-q", bareID)
	link = func(string, string) error { return &os.LinkError{Op: "link", Err: errors.New("cross-device link")} }
	defer func() { link = os.Link }()
	if err := (claude{}).Sync(ctx); err != nil {
		t.Fatalf("Sync = %v, want the launch to go on", err)
	}
	store := filepath.Join(ctx.State, "claude")
	if _, err := os.Lstat(filepath.Join(store, "projects", "-Users-q", bareID+".jsonl")); err == nil {
		t.Error("a transcript appeared without its sidecar")
	}
	if _, err := os.Stat(filepath.Join(store, mirrorStamp)); err == nil {
		t.Error("a failed pass was stamped")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
