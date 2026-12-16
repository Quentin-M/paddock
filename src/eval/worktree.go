package eval

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Worktree is an isolated temporary git repository seeded from a task fixture.
type Worktree struct {
	Dir     string
	baseSHA string
}

// DiffStats is the agent or reference diff against the fixture commit.
type DiffStats struct {
	Patch        []byte
	FilesChanged int
	LOCAdded     int
	LOCRemoved   int
}

// NewWorktree copies fixtureDir into a fresh temporary directory, initializes a git repository
// and records the initial fixture commit.
func NewWorktree(fixtureDir string) (*Worktree, error) {
	dir, err := os.MkdirTemp("", "paddock-eval-*")
	if err != nil {
		return nil, fmt.Errorf("eval worktree: %w", err)
	}
	if err := copyTree(fixtureDir, dir); err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("eval worktree: copy fixture: %w", err)
	}
	w := &Worktree{Dir: dir}
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.name", "eval"},
		{"config", "user.email", "eval@local"},
		{"config", "commit.gpgsign", "false"},
		{"add", "-A"},
		{"commit", "-q", "-m", "fixture", "--allow-empty"},
	} {
		if _, err := w.git(nil, args...); err != nil {
			os.RemoveAll(dir)
			return nil, fmt.Errorf("eval worktree: git %s: %w", strings.Join(args, " "), err)
		}
	}
	sha, err := w.git(nil, "rev-parse", "HEAD")
	if err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("eval worktree: rev-parse: %w", err)
	}
	w.baseSHA = strings.TrimSpace(string(sha))
	return w, nil
}

const evalDeleteManifest = ".eval-delete"

// Overlay copies every file in srcDir into the worktree, overwriting existing files at the same
// paths. If srcDir contains a top-level .eval-delete manifest, each relative clean path listed
// (one per line) is removed from the worktree after copying; the manifest itself is not copied.
func (w *Worktree) Overlay(srcDir string) error {
	if err := copyTree(srcDir, w.Dir); err != nil {
		return fmt.Errorf("eval worktree overlay %s: %w", srcDir, err)
	}
	if err := applyDeletes(srcDir, w.Dir); err != nil {
		return fmt.Errorf("eval worktree overlay %s: %w", srcDir, err)
	}
	return nil
}

func applyDeletes(srcDir, dstDir string) error {
	raw, err := os.ReadFile(filepath.Join(srcDir, evalDeleteManifest))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for i, line := range strings.Split(string(raw), "\n") {
		p := strings.TrimSpace(line)
		if p == "" || strings.HasPrefix(p, "#") {
			continue
		}
		if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || filepath.IsAbs(p) {
			return fmt.Errorf("%s:%d: invalid path %q", evalDeleteManifest, i+1, p)
		}
		clean := filepath.Clean(filepath.FromSlash(p))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) ||
			clean == ".git" || strings.HasPrefix(clean, ".git"+string(filepath.Separator)) ||
			filepath.ToSlash(clean) != p {
			return fmt.Errorf("%s:%d: invalid path %q", evalDeleteManifest, i+1, p)
		}
		if err := os.RemoveAll(filepath.Join(dstDir, clean)); err != nil {
			return fmt.Errorf("%s:%d: remove %q: %w", evalDeleteManifest, i+1, p, err)
		}
	}
	return nil
}

// Diff returns the unified patch and file/line counts against the initial fixture commit,
// including untracked non-ignored files and excluding excludeRelPaths (slash-separated).
func (w *Worktree) Diff(excludeRelPaths []string) (DiffStats, error) {
	idxFile, err := os.CreateTemp("", "paddock-eval-idx-*")
	if err != nil {
		return DiffStats{}, fmt.Errorf("eval diff: %w", err)
	}
	idxPath := idxFile.Name()
	idxFile.Close()
	os.Remove(idxPath)
	defer os.Remove(idxPath)

	env := append(os.Environ(), "GIT_INDEX_FILE="+idxPath)
	if _, err := w.git(env, "read-tree", w.baseSHA); err != nil {
		return DiffStats{}, fmt.Errorf("eval diff: read-tree: %w", err)
	}
	if _, err := w.git(env, "add", "-A"); err != nil {
		return DiffStats{}, fmt.Errorf("eval diff: add: %w", err)
	}

	pathspecs := []string{"--", "."}
	for _, p := range excludeRelPaths {
		p = filepath.ToSlash(strings.TrimPrefix(p, "./"))
		if p != "" {
			pathspecs = append(pathspecs, ":(exclude)"+p)
		}
	}
	patchArgs := append([]string{"diff", "--cached", w.baseSHA}, pathspecs...)
	patch, err := w.git(env, patchArgs...)
	if err != nil {
		return DiffStats{}, fmt.Errorf("eval diff: patch: %w", err)
	}
	statArgs := append([]string{"diff", "--cached", "--numstat", w.baseSHA}, pathspecs...)
	numstat, err := w.git(env, statArgs...)
	if err != nil {
		return DiffStats{}, fmt.Errorf("eval diff: numstat: %w", err)
	}

	ds := DiffStats{Patch: patch}
	for _, line := range strings.Split(string(numstat), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		ds.FilesChanged++
		if n, err := strconv.Atoi(parts[0]); err == nil {
			ds.LOCAdded += n
		}
		if n, err := strconv.Atoi(parts[1]); err == nil {
			ds.LOCRemoved += n
		}
	}
	return ds, nil
}

// Close removes the temporary worktree directory.
func (w *Worktree) Close() error {
	if w == nil || w.Dir == "" {
		return nil
	}
	return os.RemoveAll(w.Dir)
}

func (w *Worktree) git(env []string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = w.Dir
	if env != nil {
		cmd.Env = env
	}
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	return out.Bytes(), nil
}

// ReferenceDiff computes the reference solution's diff against the task fixture, excluding grader files.
func ReferenceDiff(t *Task) (DiffStats, error) {
	wt, err := NewWorktree(t.FixtureDir)
	if err != nil {
		return DiffStats{}, err
	}
	defer wt.Close()
	if err := wt.Overlay(t.ReferenceDir); err != nil {
		return DiffStats{}, err
	}
	exclude, err := RelFiles(t.GradersDir)
	if err != nil {
		return DiffStats{}, err
	}
	return wt.Diff(exclude)
}

// RelFiles returns sorted slash-separated relative paths of regular files beneath dir.
func RelFiles(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(src, path)
			if err != nil || rel == "." {
				return err
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == evalDeleteManifest {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}

// restoreFixtureTests removes candidate test files and restores the fixture's visible tests before hidden graders are overlaid.
func restoreFixtureTests(dir, fixtureDir, lang string) error {
	var isTest func(string) bool
	switch lang {
	case "go":
		isTest = func(name string) bool { return strings.HasSuffix(name, "_test.go") }
	case "zig":
		isTest = func(name string) bool { return strings.HasSuffix(name, "_test.zig") }
	case "java":
		isTest = func(name string) bool {
			return strings.HasSuffix(name, "Test.java") || strings.HasSuffix(name, "Tests.java") || strings.HasSuffix(name, "Bench.java")
		}
	default:
		return nil
	}
	copyTest := func(srcRoot, dstRoot string) error {
		return filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() || !isTest(d.Name()) {
				return nil
			}
			rel, err := filepath.Rel(srcRoot, path)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			dst := filepath.Join(dstRoot, rel)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			return os.WriteFile(dst, data, 0o644)
		})
	}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && isTest(d.Name()) {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if fixtureDir == "" {
		return nil
	}
	return copyTest(fixtureDir, dir)
}
