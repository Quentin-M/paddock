package agents

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Claude keeps sessions in its config dir: paddock's store under the state dir, ~/.claude for a
// bare `claude`. mirrorSessions hard-links each session one store lacks from the other, so both
// append to one transcript and either claude resumes the other's sessions:
//
//	~/.claude/projects/<slug>/<id>.jsonl  ◀─ one inode ─▶  $HARNESS_STATE/claude/projects/<slug>/<id>.jsonl
//	          <slug>/<id>/  file-history/<id>/              (sidecar dir and file history alike)
//
// Memory stays in each store. A session touched since the last pass gets its sidecar and history
// linked again, for files added while it ran.

// claudeSession is the name of a session transcript.
var claudeSession = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.jsonl$`)

// mirrorStamp is the mtime of the last whole pass, in paddock's store.
const mirrorStamp = ".sessions-mirrored"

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

// mirrorSessions links the sessions of store and bare both ways. A failure on one session does
// not stop the others.
func mirrorSessions(store, bare string) error {
	stamp := filepath.Join(store, mirrorStamp)
	var since time.Time
	if st, err := os.Stat(stamp); err == nil {
		since = st.ModTime()
	}
	start := time.Now()
	var errs []error
	for _, d := range [][2]string{{bare, store}, {store, bare}} {
		errs = append(errs, mirrorInto(d[0], d[1], since)...)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if err := os.WriteFile(stamp, nil, 0o600); err != nil {
		return err
	}
	return os.Chtimes(stamp, start, start)
}

func mirrorInto(src, dst string, since time.Time) []error {
	slugs, err := os.ReadDir(filepath.Join(src, "projects"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return []error{err}
	}
	var errs []error
	for _, slug := range slugs {
		if !slug.IsDir() || strings.HasPrefix(slug.Name(), ".") {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(src, "projects", slug.Name()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, e := range entries {
			if !e.Type().IsRegular() || !claudeSession.MatchString(e.Name()) {
				continue
			}
			to := filepath.Join(dst, "projects", slug.Name(), e.Name())
			_, err := os.Lstat(to)
			missing := errors.Is(err, fs.ErrNotExist)
			if !missing {
				info, err := e.Info()
				if err != nil || !info.ModTime().After(since) {
					continue
				}
			}
			id := strings.TrimSuffix(e.Name(), ".jsonl")
			for _, rel := range []string{
				filepath.Join("projects", slug.Name(), id),
				filepath.Join("file-history", id),
				filepath.Join("projects", slug.Name(), e.Name()), // last: claude lists a session once it is whole
			} {
				if err := linkTree(filepath.Join(src, rel), filepath.Join(dst, rel)); err != nil {
					errs = append(errs, fmt.Errorf("session %s: %w", id, err))
					break
				}
			}
		}
	}
	return errs
}

var link = os.Link

// linkTree hard-links the regular files under src into dst, keeping every name dst already has.
// A missing src is nothing to link. A copy would fork the session, so a failed link is an error.
func linkTree(src, dst string) error {
	if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0o700)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if _, err := os.Lstat(to); err == nil {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return err
		}
		if err := link(path, to); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		return nil
	})
}
