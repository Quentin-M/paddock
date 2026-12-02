package agents

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	bareID  = "0b6f2c1e-4d3a-4e8b-9f1a-7c2d5e6f8a90"
	storeID = "6a1d0c3b-2e4f-4a5b-8c6d-9e0f1a2b3c4d"
)

// session writes a Claude session into a config dir: transcript, sidecar dir, file history, task
// list, a paste and its messaging record.
func session(t *testing.T, config, project, id string) {
	t.Helper()
	write(t, filepath.Join(config, "projects", project, id+".jsonl"), `{"type":"user"}`+"\n", 0o600)
	write(t, filepath.Join(config, "projects", project, id, "subagents", "agent-a1.jsonl"), "sub\n", 0o600)
	write(t, filepath.Join(config, "projects", project, "memory", "MEMORY.md"), "- "+id+"\n", 0o600)
	write(t, filepath.Join(config, "file-history", id, "abc@v1"), "v1\n", 0o600)
	write(t, filepath.Join(config, "tasks", "session-"+id[:8], "1.json"), "{}\n", 0o600)
	write(t, filepath.Join(config, "paste-cache", id[:8]+".txt"), "paste\n", 0o600)
	write(t, filepath.Join(config, "sessions", id[:4]+".json"), `{"sessionId":"`+id+`"}`+"\n", 0o600)
}

func claudeSessionFiles(project, id string) []string {
	return []string{
		"projects/" + project + "/" + id + ".jsonl",
		"projects/" + project + "/" + id + "/subagents/agent-a1.jsonl",
		"projects/" + project + "/memory/MEMORY.md",
		"file-history/" + id + "/abc@v1",
		"tasks/session-" + id[:8] + "/1.json",
		"paste-cache/" + id[:8] + ".txt",
		"sessions/" + id[:4] + ".json",
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func isLink(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.Mode()&os.ModeSymlink != 0
}

func gone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Errorf("%s is still there", path)
	}
}

func TestSyncSharesSessionsWithBareClaude(t *testing.T) {
	ctx := fixture(t, gateway())
	bare, store := filepath.Join(ctx.Sys.Home, ".claude"), filepath.Join(ctx.State, "claude")
	session(t, bare, "-Users-q", bareID)
	session(t, store, "-Users-q-w", storeID)
	must(t, (claude{}).Sync(ctx))
	for _, name := range claudeShared {
		if now, _ := os.Readlink(filepath.Join(store, name)); now != filepath.Join(bare, name) {
			t.Errorf("store %s links to %q, want bare's", name, now)
		}
		gone(t, filepath.Join(store, name+".unshared"))
	}
	// Each store's sessions, memory and messaging records are bare claude's now, seen from both.
	for _, rel := range append(claudeSessionFiles("-Users-q", bareID), claudeSessionFiles("-Users-q-w", storeID)...) {
		if b, s := read(t, filepath.Join(bare, rel)), read(t, filepath.Join(store, rel)); b == "" || b != s {
			t.Errorf("%s: bare %q, paddock %q", rel, b, s)
		}
	}
	// A session either claude starts next is the other's at once.
	write(t, filepath.Join(store, "projects", "-Users-q", storeID+".jsonl"), `{"type":"assistant"}`+"\n", 0o600)
	if got := read(t, filepath.Join(bare, "projects", "-Users-q", storeID+".jsonl")); !strings.Contains(got, "assistant") {
		t.Errorf("bare claude cannot see paddock's new session: %q", got)
	}
	must(t, (claude{}).Sync(ctx))
	if !isLink(filepath.Join(store, "projects")) {
		t.Error("a second sync undid the share")
	}
}

// A file both stores hold with different content keeps that entry the store's own, with nothing
// overwritten or dropped, until the two agree.
func TestShareWaitsForStoresToAgree(t *testing.T) {
	ctx := fixture(t, gateway())
	bare, store := filepath.Join(ctx.Sys.Home, ".claude"), filepath.Join(ctx.State, "claude")
	write(t, filepath.Join(bare, "projects", "-p", "memory", "MEMORY.md"), "bare memory\n", 0o600)
	write(t, filepath.Join(store, "projects", "-p", "memory", "MEMORY.md"), "paddock memory\n", 0o600)
	write(t, filepath.Join(store, "projects", "-p", storeID+".jsonl"), "store\n", 0o600)
	err := shareSessions(store, bare)
	if err == nil || !strings.Contains(err.Error(), "projects stays paddock's own") ||
		!strings.Contains(err.Error(), filepath.Join("-p", "memory", "MEMORY.md")) {
		t.Errorf("shareSessions = %v, want the differing file named", err)
	}
	must(t, (claude{}).Sync(ctx)) // reported, never fatal
	if isLink(filepath.Join(store, "projects")) {
		t.Fatal("projects shared over a conflict")
	}
	for path, want := range map[string]string{
		filepath.Join(bare, "projects", "-p", "memory", "MEMORY.md"):  "bare memory\n",
		filepath.Join(store, "projects", "-p", "memory", "MEMORY.md"): "paddock memory\n",
		filepath.Join(store, "projects", "-p", storeID+".jsonl"):      "store\n",
	} {
		if got := read(t, path); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	if !isLink(filepath.Join(store, "file-history")) {
		t.Error("one conflict kept the other entries unshared")
	}
	// Merged by hand: the next launch shares.
	write(t, filepath.Join(bare, "projects", "-p", "memory", "MEMORY.md"), "merged\n", 0o600)
	write(t, filepath.Join(store, "projects", "-p", "memory", "MEMORY.md"), "merged\n", 0o600)
	must(t, shareSessions(store, bare))
	if got := read(t, filepath.Join(store, "projects", "-p", storeID+".jsonl")); !isLink(filepath.Join(store, "projects")) || got != "store\n" {
		t.Errorf("after the merge: shared %v, session %q", isLink(filepath.Join(store, "projects")), got)
	}
	gone(t, filepath.Join(store, "projects.unshared"))
}

// A file a running session writes while the store moves aside still reaches bare claude.
func TestShareKeepsWhatArrivesMidway(t *testing.T) {
	tmp := t.TempDir()
	bare, store := filepath.Join(tmp, "bare"), filepath.Join(tmp, "store")
	session(t, store, "-p", storeID)
	late := filepath.Join(store, "projects", "-p", bareID+".jsonl")
	fired := false
	link = func(a, b string) error {
		if !fired && strings.Contains(a, "projects") {
			fired = true
			write(t, late, "late\n", 0o600)
		}
		return os.Link(a, b)
	}
	defer func() { link = os.Link }()
	must(t, shareSessions(store, bare))
	if got := read(t, filepath.Join(bare, "projects", "-p", bareID+".jsonl")); got != "late\n" {
		t.Errorf("the late session = %q", got)
	}
	gone(t, filepath.Join(store, "projects.unshared"))
}

// What a later launch finds aside, it moves on: a session left there by a failure reaches bare.
func TestShareEmptiesWhatWasLeftAside(t *testing.T) {
	tmp := t.TempDir()
	bare, store := filepath.Join(tmp, "bare"), filepath.Join(tmp, "store")
	must(t, os.MkdirAll(store, 0o700))
	must(t, shareSessions(store, bare))
	write(t, filepath.Join(store, "projects.unshared", "-p", storeID+".jsonl"), "aside\n", 0o600)
	must(t, shareSessions(store, bare))
	if got := read(t, filepath.Join(store, "projects", "-p", storeID+".jsonl")); got != "aside\n" {
		t.Errorf("the session left aside = %q", got)
	}
	gone(t, filepath.Join(store, "projects.unshared"))
}

func TestBareClaudeIsTheShellsConfigDir(t *testing.T) {
	ctx := fixture(t, gateway())
	if got := bareClaude(ctx); got != "" {
		t.Errorf("no ~/.claude: bare = %q", got)
	}
	must(t, (claude{}).Sync(ctx))
	if isLink(filepath.Join(ctx.State, "claude", "projects")) {
		t.Error("shared with a bare claude that never ran")
	}
	must(t, os.MkdirAll(filepath.Join(ctx.Sys.Home, ".claude"), 0o700))
	if got := bareClaude(ctx); got != filepath.Join(ctx.Sys.Home, ".claude") {
		t.Errorf("bare = %q", got)
	}
	store := filepath.Join(ctx.State, "claude")
	ctx.Sys.Env.Set("CLAUDE_CONFIG_DIR", store)
	if got := bareClaude(ctx); got != "" {
		t.Errorf("a shell already on paddock's store: bare = %q", got)
	}
}

// A link that fails keeps the store's own entry whole; the launch goes on.
func TestShareFailureNeverBlocksSync(t *testing.T) {
	ctx := fixture(t, gateway())
	bare, store := filepath.Join(ctx.Sys.Home, ".claude"), filepath.Join(ctx.State, "claude")
	must(t, os.MkdirAll(bare, 0o700))
	session(t, store, "-Users-q", storeID)
	link = func(string, string) error { return &os.LinkError{Op: "link", Err: errors.New("cross-device link")} }
	defer func() { link = os.Link }()
	if err := (claude{}).Sync(ctx); err != nil {
		t.Fatalf("Sync = %v, want the launch to go on", err)
	}
	for _, rel := range claudeSessionFiles("-Users-q", storeID) {
		if isLink(filepath.Join(store, strings.SplitN(rel, "/", 2)[0])) || read(t, filepath.Join(store, rel)) == "" {
			t.Errorf("%s left paddock's store", rel)
		}
	}
}

// Inside a sandbox, claude writes where the shared entries lead.
func TestSandboxWritesBareClaudesSessions(t *testing.T) {
	ctx := fixture(t, gateway())
	bare := filepath.Join(ctx.Sys.Home, ".claude")
	must(t, os.MkdirAll(bare, 0o700))
	must(t, (claude{}).Sync(ctx))
	w := Grants(ctx).Write
	for _, name := range claudeShared {
		real, err := filepath.EvalSymlinks(filepath.Join(bare, name))
		if err != nil || !slices.Contains(w, real) {
			t.Errorf("%s (%v) is not writable in the sandbox: %v", name, err, w)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
