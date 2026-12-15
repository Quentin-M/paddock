package eval

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOverlayEvalDelete(t *testing.T) {
	fixDir := t.TempDir()
	writeFile(t, filepath.Join(fixDir, "keep.go"), "package p\n")
	writeFile(t, filepath.Join(fixDir, "drop.go"), "package p\n")
	writeFile(t, filepath.Join(fixDir, "internal", "sub", "bloat.go"), "package sub\n")

	wt, err := NewWorktree(fixDir)
	if err != nil {
		t.Fatal(err)
	}
	defer wt.Close()

	refDir := t.TempDir()
	writeFile(t, filepath.Join(refDir, "keep.go"), "package p\n// updated\n")
	writeFile(t, filepath.Join(refDir, evalDeleteManifest), "# files to remove\ndrop.go\n\ninternal\n")

	if err := wt.Overlay(refDir); err != nil {
		t.Fatalf("Overlay failed: %v", err)
	}

	if _, err := os.Stat(filepath.Join(wt.Dir, evalDeleteManifest)); !os.IsNotExist(err) {
		t.Fatalf("%s should not be copied into worktree", evalDeleteManifest)
	}
	if _, err := os.Stat(filepath.Join(wt.Dir, "drop.go")); !os.IsNotExist(err) {
		t.Fatalf("drop.go should be deleted")
	}
	if _, err := os.Stat(filepath.Join(wt.Dir, "internal")); !os.IsNotExist(err) {
		t.Fatalf("internal directory should be deleted")
	}
	got, err := os.ReadFile(filepath.Join(wt.Dir, "keep.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "// updated") {
		t.Fatalf("keep.go not overwritten: %q", string(got))
	}

	diff, err := wt.Diff(nil)
	if err != nil {
		t.Fatal(err)
	}
	if diff.FilesChanged != 3 {
		t.Fatalf("FilesChanged = %d, want 3 (keep.go, drop.go, internal/sub/bloat.go)", diff.FilesChanged)
	}
}

func TestOverlayEvalDeleteRejectsBadPaths(t *testing.T) {
	cases := []string{
		"../outside.go",
		"a/../b.go",
		"/etc/passwd",
		".",
		".git",
		".git/config",
		"a//b.go",
		`a\b.go`,
	}
	for _, bad := range cases {
		t.Run(bad, func(t *testing.T) {
			fixDir := t.TempDir()
			writeFile(t, filepath.Join(fixDir, "a.go"), "package p\n")
			wt, err := NewWorktree(fixDir)
			if err != nil {
				t.Fatal(err)
			}
			defer wt.Close()

			refDir := t.TempDir()
			writeFile(t, filepath.Join(refDir, evalDeleteManifest), bad+"\n")
			if err := wt.Overlay(refDir); err == nil {
				t.Fatalf("expected error for bad path %q, got nil", bad)
			}
		})
	}
}
