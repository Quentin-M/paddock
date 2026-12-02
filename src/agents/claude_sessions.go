package agents

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// claudeShared are the entries of Claude's config dir that hold sessions, not config. Paddock's
// store links each to bare claude's, so either claude resumes, rewinds, lists and messages the
// other's sessions:
//
//	$HARNESS_STATE/claude/projects ─▶ ~/.claude/projects    transcripts, memory
//	$HARNESS_STATE/claude/sessions ─▶ ~/.claude/sessions    message peers
var claudeShared = []string{"projects", "file-history", "tasks", "paste-cache", "sessions"}

// bareClaude is the config dir a bare `claude` in paddock's shell uses: its CLAUDE_CONFIG_DIR,
// else ~/.claude. "" when that is paddock's own store, or when bare claude never ran here.
func bareClaude(ctx *Ctx) string {
	bare := ctx.Sys.Env.Get("CLAUDE_CONFIG_DIR")
	if bare == "" {
		bare = filepath.Join(ctx.Sys.Home, ".claude")
	}
	if st, err := os.Stat(bare); err != nil || !st.IsDir() {
		return ""
	}
	if same(bare, filepath.Join(ctx.State, "claude")) {
		return ""
	}
	return bare
}

func same(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}

// shareSessions links each shared entry of the store to bare's. One that cannot be shared keeps
// the store's own and does not stop the others.
func shareSessions(store, bare string) error {
	var errs []error
	for _, name := range claudeShared {
		if err := share(filepath.Join(store, name), filepath.Join(bare, name)); err != nil {
			errs = append(errs, fmt.Errorf("%s stays paddock's own: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// share replaces the directory from with a link to to, once to holds every file of from. A file
// both hold with different content stops it before anything moves. The directory goes aside
// before the link and is emptied after it, so what a running session writes in between still
// reaches to.
func share(from, to string) error {
	aside := from + ".unshared"
	st, err := os.Lstat(from)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(to, 0o700); err != nil {
			return err
		}
		return os.Symlink(to, from)
	case err != nil:
		return err
	case st.Mode()&fs.ModeSymlink != 0:
		if now, _ := os.Readlink(from); now != to {
			return fmt.Errorf("%s links to %s", from, now)
		}
		if _, err := os.Lstat(aside); err == nil {
			return emptyAside(aside, to)
		}
		return nil
	case !st.IsDir():
		return fmt.Errorf("%s is not a directory", from)
	case same(from, to):
		return nil
	}
	if err := absorb(from, to, false); err != nil {
		return err
	}
	if err := os.Rename(from, aside); err != nil {
		return err
	}
	if err := os.Symlink(to, from); err != nil {
		return errors.Join(err, os.Rename(aside, from))
	}
	return emptyAside(aside, to)
}

func emptyAside(aside, to string) error {
	if err := absorb(aside, to, true); err != nil {
		return fmt.Errorf("left in %s: %w", aside, err)
	}
	return nil
}

var link = os.Link

// absorb hard-links into to each regular file of from that to lacks, and fails on the files both
// hold with different content. With drop, it removes from once to holds all of it.
func absorb(from, to string, drop bool) error {
	var differ, dirs []string
	err := filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(to, rel)
		if d.IsDir() {
			dirs = append(dirs, path)
			return os.MkdirAll(dst, 0o700)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
			if err := link(path, dst); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		} else if err != nil {
			return err
		}
		switch alike, err := sameContent(path, dst); {
		case err != nil:
			return err
		case !alike:
			differ = append(differ, rel)
		case drop:
			return os.Remove(path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(differ) > 0 {
		return fmt.Errorf("%d files differ from %s: %s", len(differ), to, strings.Join(differ, ", "))
	}
	for i := len(dirs) - 1; drop && i >= 0; i-- {
		if err := os.Remove(dirs[i]); err != nil {
			return err
		}
	}
	return nil
}

func sameContent(a, b string) (bool, error) {
	sa, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	sb, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	if os.SameFile(sa, sb) {
		return true, nil
	}
	if sa.Size() != sb.Size() {
		return false, nil
	}
	ba, err := os.ReadFile(a)
	if err != nil {
		return false, err
	}
	bb, err := os.ReadFile(b)
	if err != nil {
		return false, err
	}
	return bytes.Equal(ba, bb), nil
}
