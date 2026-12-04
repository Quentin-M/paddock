package memory

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var ctx = context.Background()

// tree is a state dir with one session per harness, a claude session's side files, and a memory
// dir that must never be archived.
type tree struct {
	t     *testing.T
	state string
}

func newTree(t *testing.T) *tree {
	t.Helper()
	tr := &tree{t: t, state: t.TempDir()}
	tr.put("claude/projects/-w-gg/s1.jsonl", "{\"a\":1}\n{\"a\":2}\n")
	tr.put("claude/projects/-w-gg/s1/subagents/agent-x.jsonl", "{\"sub\":1}\n")
	tr.put("claude/projects/-w-gg/s1/tool-results/r1.txt", "big output\n")
	tr.put("claude/projects/-w-gg/memory/prefers-go.md", "---\nname: prefers-go\n---\nGo\n")
	tr.put("codex/sessions/2026/11/10/rollout-2026-11-10T12-00-00-0199aaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl", "{\"c\":1}\n")
	tr.put("omp/agent/sessions/--w-gg--/2026-11-03T19-55-00-768Z_01a1a2fa.jsonl", "{\"o\":1}\n")
	tr.put("omp/agent/sessions/--w-gg--/2026-11-03T19-55-00-768Z_01a1a2fa/1.task.jsonl", "{\"o\":2}\n")
	tr.put("omp/agent/sessions/--w-gg--/2026-11-03T19-55-00-768Z_01a1a2fa/.lock", "")
	return tr
}

func (tr *tree) p(rel string) string { return filepath.Join(tr.state, rel) }

func (tr *tree) put(rel, body string) {
	tr.t.Helper()
	must(tr.t, os.MkdirAll(filepath.Dir(tr.p(rel)), 0o755))
	must(tr.t, os.WriteFile(tr.p(rel), []byte(body), 0o644))
}

func (tr *tree) add(rel, body string) {
	tr.t.Helper()
	f, err := os.OpenFile(tr.p(rel), os.O_APPEND|os.O_WRONLY, 0)
	must(tr.t, err)
	_, err = f.WriteString(body)
	must(tr.t, err)
	must(tr.t, f.Close())
}

func (tr *tree) read(rel string) string {
	tr.t.Helper()
	b, err := os.ReadFile(tr.p(rel))
	must(tr.t, err)
	return string(b)
}

// age backdates every session file, so Prune finds them idle.
func (tr *tree) age(d time.Duration) {
	tr.t.Helper()
	old := time.Now().Add(-d)
	for _, r := range roots {
		filepath.Walk(tr.p(r.dir), func(path string, info os.FileInfo, err error) error {
			if err == nil && info.Mode().IsRegular() {
				os.Chtimes(path, old, old)
			}
			return nil
		})
	}
}

func (tr *tree) archive() *Archive {
	tr.t.Helper()
	a, err := OpenArchive(tr.state, false)
	must(tr.t, err)
	tr.t.Cleanup(func() { a.Close() })
	return a
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func syncArchive(t *testing.T, a *Archive) ArchiveStats {
	t.Helper()
	st, err := a.Sync(ctx)
	must(t, err)
	if len(st.Failed) > 0 {
		t.Fatalf("sync failed: %v", st.Failed)
	}
	return st
}

func prune(t *testing.T, a *Archive) ArchiveStats {
	t.Helper()
	st, err := a.Prune(ctx, Idle, false, nil)
	must(t, err)
	return st
}

func TestArchiveSyncPruneRestore(t *testing.T) {
	tr := newTree(t)
	a := tr.archive()
	st := syncArchive(t, a)
	if st.Files != 6 || st.Sessions != 3 || len(st.Failed) > 0 {
		t.Fatalf("first sync: %+v, want 6 files with bytes in 3 sessions, an empty one, the memory dir left out", st)
	}
	if fi, err := os.Stat(ArchivePath(tr.state)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("archive mode %v %v, want 0600", fi.Mode(), err)
	}
	tr.add("claude/projects/-w-gg/s1.jsonl", "{\"a\":3}\n")
	if st := syncArchive(t, a); st.Files != 1 || st.Bytes != 8 {
		t.Fatalf("append: %+v, want 8 bytes of one file", st)
	}
	if st := syncArchive(t, a); st.Files != 0 {
		t.Fatalf("idle sync archived %+v", st)
	}
	want := tr.read("claude/projects/-w-gg/s1.jsonl")

	tr.age(Idle + time.Hour)
	if st := prune(t, a); st.Sessions != 3 || st.Files != 7 || len(st.Failed) > 0 {
		t.Fatalf("prune: %+v", st)
	}
	for _, rel := range []string{"claude/projects/-w-gg/s1.jsonl", "claude/projects/-w-gg/s1", "codex/sessions/2026",
		"omp/agent/sessions/--w-gg--"} {
		if exists(tr.p(rel)) {
			t.Errorf("%s still on disk", rel)
		}
	}
	if !exists(tr.p("claude/projects/-w-gg/memory/prefers-go.md")) {
		t.Fatal("prune touched the memory dir")
	}

	paths, err := a.Restore(ctx, "claude", "s1")
	must(t, err)
	if len(paths) != 3 {
		t.Fatalf("restored %v, want the transcript and its 2 side files", paths)
	}
	if got := tr.read("claude/projects/-w-gg/s1.jsonl"); got != want {
		t.Fatalf("restored %q, want %q", got, want)
	}
	if got := tr.read("claude/projects/-w-gg/s1/tool-results/r1.txt"); got != "big output\n" {
		t.Fatalf("side file %q", got)
	}
	if st, _ := os.Stat(tr.p("claude/projects/-w-gg/s1.jsonl")); time.Since(st.ModTime()) > time.Minute {
		t.Fatal("a restored file keeps its old mtime, so the next prune takes it from a live session")
	}
	if st := prune(t, a); st.Sessions != 0 {
		t.Fatalf("pruned a session just restored: %+v", st)
	}
}

func TestPruneArchivesFirstAndLeavesLiveSessions(t *testing.T) {
	tr := newTree(t)
	a := tr.archive()
	syncArchive(t, a)
	codex := "codex/sessions/2026/11/10/rollout-2026-11-10T12-00-00-0199aaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl"
	tr.add(codex, "{\"c\":2}\n") // never synced
	tr.age(Idle + time.Hour)
	tr.add("omp/agent/sessions/--w-gg--/2026-11-03T19-55-00-768Z_01a1a2fa/1.task.jsonl", "{\"o\":3}\n") // written now

	st := prune(t, a)
	if st.Sessions != 2 {
		t.Fatalf("prune: %+v, want claude and codex", st)
	}
	if !exists(tr.p("omp/agent/sessions/--w-gg--/2026-11-03T19-55-00-768Z_01a1a2fa.jsonl")) {
		t.Fatal("pruned a session with a file written just now")
	}
	_, err := a.Restore(ctx, "codex", "0199aaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	must(t, err)
	if got := tr.read(codex); got != "{\"c\":1}\n{\"c\":2}\n" {
		t.Fatalf("restored %q: prune deleted bytes it had not archived", got)
	}
}

func TestPruneCatchesARewriteThatKeepsSizeAndMtime(t *testing.T) {
	tr := newTree(t)
	a := tr.archive()
	tr.age(Idle + time.Hour)
	syncArchive(t, a)
	rel := "claude/projects/-w-gg/s1.jsonl"
	st, _ := os.Stat(tr.p(rel))
	tr.put(rel, "{\"b\":1}\n{\"b\":2}\n")
	must(t, os.Chtimes(tr.p(rel), st.ModTime(), st.ModTime()))

	if st := prune(t, a); len(st.Failed) != 1 || !strings.Contains(st.Failed[0], "differs") {
		t.Fatalf("prune: %+v, want the claude session refused", st)
	}
	if !exists(tr.p(rel)) {
		t.Fatal("deleted a file that differs from the archive")
	}
	if st := prune(t, a); st.Sessions != 1 || len(st.Failed) > 0 {
		t.Fatalf("second prune: %+v, want the session archived again and pruned", st)
	}
	_, err := a.Restore(ctx, "claude", "s1")
	must(t, err)
	if got := tr.read(rel); got != "{\"b\":1}\n{\"b\":2}\n" {
		t.Fatalf("restored %q, want the rewrite", got)
	}
	var revs int
	must(t, a.db.QueryRow(`SELECT count(*) FROM file WHERE rel = ?`, rel).Scan(&revs))
	if revs != 2 {
		t.Fatalf("%d revisions, want the original kept beside the rewrite", revs)
	}
}

func TestFileRecreatedAfterPruneContinuesIt(t *testing.T) {
	tr := newTree(t)
	a := tr.archive()
	rel := "claude/projects/-w-gg/s1.jsonl"
	syncArchive(t, a)
	tr.age(Idle + time.Hour)
	prune(t, a)
	tr.put(rel, "{\"a\":9}\n") // a live claude appended to a session whose file had left
	syncArchive(t, a)
	tr.age(Idle + time.Hour)
	if st := prune(t, a); st.Sessions != 1 {
		t.Fatalf("prune: %+v", st)
	}
	_, err := a.Restore(ctx, "claude", "s1")
	must(t, err)
	if got := tr.read(rel); got != "{\"a\":1}\n{\"a\":2}\n{\"a\":9}\n" {
		t.Fatalf("restored %q, want the archived lines then the new one", got)
	}
}

func TestRestoreNeverOverwrites(t *testing.T) {
	tr := newTree(t)
	a := tr.archive()
	rel := "claude/projects/-w-gg/s1.jsonl"
	syncArchive(t, a)
	tr.age(Idle + time.Hour)
	prune(t, a)
	tr.put(rel, "mine\n")
	paths, err := a.Restore(ctx, "claude", "s1")
	must(t, err)
	if tr.read(rel) != "mine\n" {
		t.Fatal("restore replaced a file on disk")
	}
	for _, p := range paths {
		if strings.HasSuffix(p, "s1.jsonl") {
			t.Fatalf("reported %s restored", p)
		}
	}
	if _, err := a.Restore(ctx, "claude", "nope"); !errors.Is(err, ErrNotArchived) {
		t.Fatalf("restore of an unknown session: %v", err)
	}
}

func TestRestoreFromAReadOnlyArchiveIsNotArchivedTwice(t *testing.T) {
	tr := newTree(t)
	a := tr.archive()
	rel := "claude/projects/-w-gg/s1.jsonl"
	syncArchive(t, a)
	tr.age(Idle + time.Hour)
	prune(t, a)
	ro, err := OpenArchive(tr.state, true)
	must(t, err)
	if _, err := ro.Restore(ctx, "claude", "s1"); err != nil {
		t.Fatal(err)
	}
	ro.Close()
	tr.add(rel, "{\"a\":3}\n")
	syncArchive(t, a)
	tr.age(Idle + time.Hour)
	prune(t, a)
	_, err = a.Restore(ctx, "claude", "s1")
	must(t, err)
	if got := tr.read(rel); got != "{\"a\":1}\n{\"a\":2}\n{\"a\":3}\n" {
		t.Fatalf("restored %q: a sandbox restore was taken for new bytes", got)
	}
}

func TestSweepFinishesAnInterruptedPrune(t *testing.T) {
	tr := newTree(t)
	a := tr.archive()
	rel := "claude/projects/-w-gg/s1.jsonl"
	syncArchive(t, a)
	// killed after moving the file aside, before the commit
	must(t, os.Rename(tr.p(rel), tr.p(rel)+pruneMark))
	syncArchive(t, a)
	if !exists(tr.p(rel)) || exists(tr.p(rel)+pruneMark) {
		t.Fatal("an uncommitted prune left the file aside")
	}
	// killed after the commit, before the unlink
	tr.age(Idle + time.Hour)
	body := tr.read(rel)
	prune(t, a)
	tr.put(rel+pruneMark, body)
	syncArchive(t, a)
	if exists(tr.p(rel)+pruneMark) || exists(tr.p(rel)) {
		t.Fatal("a committed prune left its file aside, or put it back")
	}
}

func TestBigFileCompactsAndRoundTrips(t *testing.T) {
	tr := newTree(t)
	rel := "claude/projects/-w-gg/big.jsonl"
	var b bytes.Buffer
	for i := 0; b.Len() < chunkRaw*2+12345; i++ {
		b.WriteString(`{"type":"user","n":` + strings.Repeat("7", i%97) + "}\n")
	}
	tr.put(rel, b.String())
	a := tr.archive()
	syncArchive(t, a)
	var chunks int
	must(t, a.db.QueryRow(`SELECT count(*) FROM chunk c JOIN file f ON f.id = c.file WHERE f.rel = ?`, rel).Scan(&chunks))
	if chunks != 3 {
		t.Fatalf("%d chunks, want 3 of at most %d bytes", chunks, chunkRaw)
	}
	tr.age(Idle + time.Hour)
	prune(t, a)
	must(t, a.db.QueryRow(`SELECT count(*) FROM chunk c JOIN file f ON f.id = c.file WHERE f.rel = ?`, rel).Scan(&chunks))
	if chunks != 1 {
		t.Fatalf("%d chunks after prune, want one segment", chunks)
	}
	_, err := a.Restore(ctx, "claude", "big")
	must(t, err)
	if tr.read(rel) != b.String() {
		t.Fatal("compacted file does not round-trip")
	}
	tot, err := a.Totals(ctx)
	must(t, err)
	if tot.Stored*5 > tot.Raw {
		t.Fatalf("stored %d of %d raw bytes, want at least 5x smaller", tot.Stored, tot.Raw)
	}
	must(t, a.Check(ctx))
}

func TestFailedChunkWriteLeavesNothingHalfArchived(t *testing.T) {
	tr := &tree{t: t, state: t.TempDir()}
	rel := "claude/projects/-w-gg/big.jsonl"
	tr.put(rel, strings.Repeat("{\"x\":1}\n", chunkRaw/4))
	a := tr.archive()
	n := 0
	chunkFault = func() error {
		if n++; n >= 2 {
			return errors.New("disk full")
		}
		return nil
	}
	t.Cleanup(func() { chunkFault = nil })
	st, err := a.Sync(ctx)
	must(t, err)
	if len(st.Failed) != 1 || !strings.Contains(st.Failed[0], "disk full") {
		t.Fatalf("sync: %+v, want the big file failed", st)
	}
	if _, ok, _ := a.current(ctx, a.db, rel); ok {
		t.Fatal("a failed file left a row behind")
	}
	tr.age(Idle + time.Hour)
	if st := prune(t, a); len(st.Failed) != 1 {
		t.Fatalf("prune: %+v, want the big file's session failed", st)
	}
	if !exists(tr.p(rel)) {
		t.Fatal("pruned a file whose archive write failed")
	}
	chunkFault = nil
	syncArchive(t, a)
	tr.age(Idle + time.Hour)
	prune(t, a)
	if exists(tr.p(rel)) {
		t.Fatal("not pruned once archived")
	}
}

func TestFindAndNewest(t *testing.T) {
	tr := newTree(t)
	tr.put("claude/projects/-w-gg/s2.jsonl", "{\"a\":1}\n")
	a := tr.archive()
	syncArchive(t, a)
	if _, err := a.Find(ctx, "claude", "s"); err == nil || !strings.Contains(err.Error(), "matches") {
		t.Fatalf("ambiguous prefix: %v", err)
	}
	if id, err := a.Find(ctx, "omp", "01a1"); err != nil || id != "01a1a2fa" {
		t.Fatalf("find omp: %q %v", id, err)
	}
	tr.age(Idle + time.Hour)
	newer := time.Now().Add(-Idle - time.Minute)
	must(t, os.Chtimes(tr.p("claude/projects/-w-gg/s2.jsonl"), newer, newer))
	syncArchive(t, a)
	prune(t, a)
	id, at, err := a.Newest(ctx, "claude", "claude/projects/-w-gg")
	must(t, err)
	if id != "s2" || at.IsZero() {
		t.Fatalf("newest %q %v, want s2", id, at)
	}
}

func TestOneArchivePerTree(t *testing.T) {
	a := newTree(t)
	b := &tree{t: t, state: t.TempDir()}
	// b's claude tree is a's, as paddock links every state dir's to bare claude's.
	must(t, os.MkdirAll(b.p("claude"), 0o755))
	must(t, os.Symlink(a.p("claude/projects"), b.p("claude/projects")))
	arcA, arcB := a.archive(), b.archive()
	syncArchive(t, arcA)
	syncArchive(t, arcB)
	a.age(Idle + time.Hour)
	rel := "claude/projects/-w-gg/s1.jsonl"
	must(t, os.WriteFile(a.p(rel)+pruneMark, []byte("aside"), 0o644)) // a prune of a's in flight
	st, err := arcB.Prune(ctx, Idle, false, nil)
	must(t, err)
	if st.Sessions != 0 || len(st.Failed) != 1 || !strings.Contains(st.Failed[0], "owned by "+ArchivePath(a.state)) {
		t.Fatalf("b's prune: %+v, want a's tree left alone", st)
	}
	if !exists(a.p(rel)) || !exists(a.p(rel)+pruneMark) {
		t.Fatal("b deleted or swept files in a tree a owns")
	}
	must(t, os.Remove(a.p(rel)+pruneMark))
	if st := prune(t, arcA); st.Sessions != 3 {
		t.Fatalf("a's prune: %+v", st)
	}
	// The owner gone, the next archive to sync takes the tree over.
	arcA.Close()
	must(t, os.RemoveAll(filepath.Join(a.state, "memory")))
	syncArchive(t, arcB)
	if got := Claimant(b.state, "claude"); got != ArchivePath(b.state) {
		t.Fatalf("claimant %q, want b once a's archive is gone", got)
	}
}
