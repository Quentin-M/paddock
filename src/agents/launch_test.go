package agents

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSyncStampCachesAndInvalidates(t *testing.T) {
	ctx := fixture(t, gateway())
	ds := []Driver{claude{}, omp{}}
	md := filepath.Join(ctx.Sys.Home, ".claude", "CLAUDE.md")
	must(t, Sync(ctx, ds...))
	if _, err := os.Stat(filepath.Join(ctx.State, "sync.stamp")); err != nil {
		t.Fatal("no stamp written:", err)
	}
	// A second Sync with nothing changed must not rewrite.
	must(t, os.WriteFile(md, []byte("TOUCHED"), 0o644))
	must(t, Sync(ctx, ds...))
	if b, _ := os.ReadFile(md); string(b) != "TOUCHED" {
		t.Errorf("cached Sync rewrote CLAUDE.md: %q", b)
	}
	// A missing output re-renders despite the stamp.
	must(t, os.Remove(md))
	must(t, Sync(ctx, ds...))
	if _, err := os.Stat(md); err != nil {
		t.Errorf("missing output not re-rendered: %v", err)
	}
	// Editing a layer file invalidates the stamp.
	must(t, os.WriteFile(md, []byte("TOUCHED"), 0o644))
	base := filepath.Join(ctx.Root, "AGENTS.md")
	must(t, os.WriteFile(base, []byte("# BASE CHANGED\n"), 0o644))
	later := time.Now().Add(time.Minute)
	must(t, os.Chtimes(base, later, later))
	must(t, Sync(ctx, ds...))
	if b, _ := os.ReadFile(md); string(b) == "TOUCHED" {
		t.Error("layer edit did not invalidate the stamp")
	}
	// Unrelated trees under Root (like vendors/omp) must not invalidate or be walked.
	must(t, os.WriteFile(md, []byte("TOUCHED"), 0o644))
	must(t, os.MkdirAll(filepath.Join(ctx.Root, "vendors", "omp"), 0o755))
	must(t, os.WriteFile(filepath.Join(ctx.Root, "vendors", "omp", "x.ts"), []byte("x"), 0o644))
	must(t, Sync(ctx, ds...))
	if b, _ := os.ReadFile(md); string(b) != "TOUCHED" {
		t.Errorf("unrelated vendors/ write invalidated stamp: %q", b)
	}
	// In-place edit to a managed-settings.d/*.json file invalidates the stamp.
	mdir := t.TempDir()
	mfile := filepath.Join(mdir, "bitmex.json")
	must(t, os.WriteFile(mfile, []byte(`{"apiKeyHelper":"old"}`), 0o644))
	ctx.Sys.Env.Set("HARNESS_MANAGED_SETTINGS", mdir)
	must(t, Sync(ctx, ds...))
	must(t, os.WriteFile(md, []byte("TOUCHED"), 0o644))
	must(t, os.WriteFile(mfile, []byte(`{"apiKeyHelper":"new"}`), 0o644))
	later2 := later.Add(time.Minute)
	must(t, os.Chtimes(mfile, later2, later2))
	must(t, Sync(ctx, ds...))
	if b, _ := os.ReadFile(md); string(b) == "TOUCHED" {
		t.Error("in-place managed-settings json edit did not invalidate stamp")
	}
	// SyncForce renders regardless.
	must(t, os.WriteFile(md, []byte("TOUCHED"), 0o644))
	must(t, SyncForce(ctx, ds...))
	if b, _ := os.ReadFile(md); string(b) == "TOUCHED" {
		t.Error("SyncForce skipped")
	}
}
