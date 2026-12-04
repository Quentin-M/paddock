package memory

// The archive keeps the exact bytes of every session file, zstd-compressed in SQLite, so a
// transcript can leave the disk once its session sits idle and come back byte for byte on resume.
//
//	claude/projects/**       ─┐                          ┌─ Restore ─▶ the same paths
//	codex/sessions/**        ─┼─ Sync ─▶ archive.db ─────┤
//	omp/agent/sessions/**    ─┘   appends new bytes      └─ Prune: idle, verified, deleted
//
// A file row maps the disk file onto archive offsets: disk byte 0 is archive byte base, so a file
// a harness recreates after a prune continues the archived one instead of replacing it. A file
// rewritten in place gets a new revision; no archived byte is ever dropped.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	// Idle is how long a session's files sit unwritten before Prune may delete them.
	Idle = 72 * time.Hour

	chunkRaw   = 4 << 20  // raw bytes per chunk while a file is live
	segmentRaw = 32 << 20 // raw bytes per segment once compacted
	tailLen    = 4096     // bytes kept to detect a file rewritten under the same name
	pruneMark  = ".paddock-prune"
	// claimName, at the top of a session tree, names the one archive that may delete from it.
	// Claude's tree is shared with bare claude and with any other paddock state dir linked to it.
	claimName = ".paddock-archive"
)

// chunkFault, set by tests, fails a chunk write the way a full disk does.
var chunkFault func() error

// ErrNotArchived means the archive holds no session matching the id.
var ErrNotArchived = errors.New("not in the archive")

// root is one harness's session tree, relative to the state dir.
type root struct {
	harness, dir string
	// session names the session a file belongs to, from its path below dir; "" skips the file.
	session func(parts []string) (id string, main bool)
}

var roots = []root{
	{"claude", "claude/projects", claudeSession},
	{"codex", "codex/sessions", codexSession},
	{"omp", "omp/agent/sessions", ompSessionOf},
}

// claudeSession: <project>/<id>.jsonl is the transcript, <project>/<id>/** its subagents, spilled
// tool results and workflows. <project>/memory/ is the memory directory, never archived.
func claudeSession(p []string) (string, bool) {
	switch {
	case len(p) == 2 && strings.HasSuffix(p[1], ".jsonl"):
		return strings.TrimSuffix(p[1], ".jsonl"), true
	case len(p) > 2 && p[1] != "memory":
		return p[1], false
	}
	return "", false
}

// codexSession: YYYY/MM/DD/rollout-<timestamp>-<uuid>.jsonl.
func codexSession(p []string) (string, bool) {
	if len(p) != 4 || !strings.HasPrefix(p[3], "rollout-") || !strings.HasSuffix(p[3], ".jsonl") {
		return "", false
	}
	name := strings.TrimSuffix(p[3], ".jsonl")
	if len(name) < 36 {
		return "", false
	}
	return name[len(name)-36:], true
}

// ompSessionOf: <cwd>/<timestamp>_<id>.jsonl is the session, <cwd>/<timestamp>_<id>/** its
// subagents and tool logs.
func ompSessionOf(p []string) (string, bool) {
	if len(p) < 2 {
		return "", false
	}
	name, main := p[1], len(p) == 2
	if main {
		if !strings.HasSuffix(name, ".jsonl") {
			return "", false
		}
		name = strings.TrimSuffix(name, ".jsonl")
	}
	_, id, ok := strings.Cut(name, "_")
	if !ok || id == "" {
		return "", false
	}
	return id, main
}

// Archive is archive.db under the state dir. A read-only one serves restores and reads inside a
// sandbox, where the file cannot be written.
type Archive struct {
	db       *sql.DB
	state    string
	readOnly bool
	enc      *zstd.Encoder
	dense    *zstd.Encoder
	dec      *zstd.Decoder
	now      func() time.Time
}

// ArchivePath is the archive database.
func ArchivePath(state string) string { return filepath.Join(state, "memory", "archive.db") }

func archiveLock(state string) string { return filepath.Join(state, "memory", "archive.lock") }

const archiveSchema = `
CREATE TABLE IF NOT EXISTS file(
  id INTEGER PRIMARY KEY,
  harness TEXT NOT NULL,
  session TEXT NOT NULL,
  rel TEXT NOT NULL,          -- path below the state dir
  rev INTEGER NOT NULL,       -- a rewrite in place starts the next revision
  main INTEGER NOT NULL,      -- the session's transcript, not a side file
  size INTEGER NOT NULL,      -- archived bytes
  base INTEGER NOT NULL,      -- archive offset of disk byte 0
  mtime INTEGER NOT NULL,     -- disk mtime (ns) at the last sync
  ino INTEGER NOT NULL,
  tail BLOB NOT NULL,         -- last archived bytes, to catch a rewrite
  sha256 BLOB,                -- of archive bytes [base, size) as verified against the disk
  pruned INTEGER,             -- ns when the disk copy left: pruned, or deleted by someone else
  UNIQUE(rel, rev)
);
CREATE INDEX IF NOT EXISTS file_session ON file(harness, session);
CREATE TABLE IF NOT EXISTS chunk(
  file INTEGER NOT NULL,
  off INTEGER NOT NULL,       -- archive offset of the first raw byte
  len INTEGER NOT NULL,       -- raw bytes
  data BLOB NOT NULL,         -- one zstd frame
  PRIMARY KEY(file, off)
) WITHOUT ROWID;
`

// OpenArchive opens the archive, creating it unless readOnly. Rollback journaling, not WAL, so a
// reader needs nothing but read access to the file.
func OpenArchive(state string, readOnly bool) (*Archive, error) {
	path := ArchivePath(state)
	dsn := "file:" + path + "?_pragma=busy_timeout(30000)&_pragma=synchronous(FULL)&_pragma=journal_mode(DELETE)&_txlock=immediate"
	if readOnly {
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("archive: %w", err)
		}
		dsn = "file:" + path + "?mode=ro&_pragma=busy_timeout(30000)&_pragma=query_only(1)"
	} else if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("archive: %w", err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("archive: %w", err)
	}
	db.SetMaxOpenConns(1)
	if !readOnly {
		if _, err := db.Exec(archiveSchema); err != nil {
			db.Close()
			return nil, fmt.Errorf("archive schema: %w", err)
		}
		// Every transcript lives here: only its owner reads it.
		if err := os.Chmod(path, 0o600); err != nil {
			db.Close()
			return nil, fmt.Errorf("archive: %w", err)
		}
	}
	enc, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	dense, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBetterCompression),
		zstd.WithWindowSize(segmentRaw), zstd.WithEncoderConcurrency(1))
	dec, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(segmentRaw*4))
	return &Archive{db: db, state: state, readOnly: readOnly, enc: enc, dense: dense, dec: dec, now: time.Now}, nil
}

func (a *Archive) Close() error {
	a.enc.Close()
	a.dense.Close()
	a.dec.Close()
	return a.db.Close()
}

// claims returns, per root dir, whether this archive owns it, writing a claim where none stands or
// where the claiming archive is gone. Only the owner sweeps and prunes a tree: one that two
// archives prune would lose what only the other holds.
func (a *Archive) claims() (map[string]bool, error) {
	own := map[string]bool{}
	me, err := filepath.Abs(ArchivePath(a.state))
	if err != nil {
		return nil, err
	}
	for _, r := range roots {
		dir, err := filepath.EvalSymlinks(filepath.Join(a.state, r.dir))
		if err != nil {
			continue
		}
		path := filepath.Join(dir, claimName)
		b, err := os.ReadFile(path)
		holder := strings.TrimSpace(string(b))
		if _, serr := os.Stat(holder); err != nil || holder == "" || serr != nil {
			if a.readOnly {
				continue
			}
			if err := os.WriteFile(path, []byte(me+"\n"), 0o600); err != nil {
				return nil, fmt.Errorf("claim %s: %w", dir, err)
			}
			holder = me
		}
		own[r.dir] = holder == me
	}
	return own, nil
}

// Claimant is the archive that owns harness's session tree, "" when none has claimed it.
func Claimant(state, harness string) string {
	for _, r := range roots {
		if r.harness != harness {
			continue
		}
		dir, err := filepath.EvalSymlinks(filepath.Join(state, r.dir))
		if err != nil {
			return ""
		}
		b, _ := os.ReadFile(filepath.Join(dir, claimName))
		return strings.TrimSpace(string(b))
	}
	return ""
}

// lock serializes writers across processes for one step; the kernel drops it if the holder dies.
func (a *Archive) lock() (func(), error) {
	f, err := lockFile(archiveLock(a.state), syscall.LOCK_EX)
	if err != nil {
		return nil, fmt.Errorf("archive lock: %w", err)
	}
	return func() { f.Close() }, nil
}

// fileRow is the current revision of one archived file.
type fileRow struct {
	id                    int64
	harness, session, rel string
	rev                   int
	main                  bool
	size, base, mtime     int64
	ino                   uint64
	tail, sha             []byte
	pruned                sql.NullInt64
}

const fileCols = `id, harness, session, rel, rev, main, size, base, mtime, ino, tail, sha256, pruned`

func scanFile(sc interface{ Scan(...any) error }) (fileRow, error) {
	var r fileRow
	var ino int64
	err := sc.Scan(&r.id, &r.harness, &r.session, &r.rel, &r.rev, &r.main, &r.size, &r.base, &r.mtime, &ino,
		&r.tail, &r.sha, &r.pruned)
	r.ino = uint64(ino)
	return r, err
}

func (a *Archive) current(ctx context.Context, q queryer, rel string) (fileRow, bool, error) {
	r, err := scanFile(q.QueryRowContext(ctx, `SELECT `+fileCols+` FROM file WHERE rel = ? ORDER BY rev DESC LIMIT 1`, rel))
	if errors.Is(err, sql.ErrNoRows) {
		return fileRow{}, false, nil
	}
	return r, err == nil, err
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// ArchiveStats counts one Sync or Prune.
type ArchiveStats struct {
	Files, Sessions int
	Bytes           int64 // raw bytes added, or freed from disk
	Rewrites, Gone  int
	Failed          []string
}

// diskFile is one session file found on disk.
type diskFile struct {
	harness, session, rel, path string
	main                        bool
	size, mtime                 int64
	ino                         uint64
}

// walk lists every session file on disk.
func (a *Archive) walk() ([]diskFile, error) { return sessionFiles(a.state, false) }

// sessionFiles lists the session files on disk under the roots, or only each session's transcript,
// resolving each root's symlink (claude's projects dir links to bare claude's).
func sessionFiles(state string, mainOnly bool) ([]diskFile, error) {
	var out []diskFile
	for _, r := range roots {
		dir, err := filepath.EvalSymlinks(filepath.Join(state, r.dir))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("sessions %s: %w", r.harness, err)
		}
		err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if !d.Type().IsRegular() || strings.HasSuffix(d.Name(), pruneMark) {
				return nil
			}
			below, _ := filepath.Rel(dir, path)
			id, main := r.session(strings.Split(filepath.ToSlash(below), "/"))
			if id == "" || mainOnly && !main {
				return nil
			}
			st, err := os.Stat(path)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			out = append(out, diskFile{harness: r.harness, session: id, main: main,
				rel: r.dir + "/" + filepath.ToSlash(below), path: path,
				size: st.Size(), mtime: st.ModTime().UnixNano(), ino: inode(st)})
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("sessions %s: %w", r.harness, err)
		}
	}
	return out, nil
}

func inode(st fs.FileInfo) uint64 {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return uint64(s.Ino)
	}
	return 0
}

// Sync archives every byte on disk the archive lacks. Each file commits on its own under the
// writer lock, so a restore waits for one file at most and a crash loses no committed file.
func (a *Archive) Sync(ctx context.Context) (ArchiveStats, error) {
	var st ArchiveStats
	if a.readOnly {
		return st, errors.New("archive: read-only")
	}
	own, err := a.claims()
	if err != nil {
		return st, err
	}
	if err := a.sweep(ctx, own); err != nil {
		return st, err
	}
	files, err := a.walk()
	if err != nil {
		return st, err
	}
	seen := map[string]bool{}
	sessions := map[string]bool{}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		seen[f.rel] = true
		n, rewrite, err := a.syncFile(ctx, f)
		if err != nil {
			st.Failed = append(st.Failed, fmt.Sprintf("%s: %v", f.rel, err))
			continue
		}
		if n > 0 || rewrite {
			st.Files++
			st.Bytes += n
			sessions[f.harness+"/"+f.session] = true
		}
		if rewrite {
			st.Rewrites++
		}
	}
	st.Sessions = len(sessions)
	gone, err := a.markGone(ctx, seen)
	st.Gone = gone
	return st, err
}

// syncFile appends the new bytes of f, or archives it whole as a new revision when it changed.
func (a *Archive) syncFile(ctx context.Context, f diskFile) (int64, bool, error) {
	cur, ok, err := a.current(ctx, a.db, f.rel)
	if err != nil {
		return 0, false, err
	}
	if ok && !cur.pruned.Valid && cur.ino == f.ino && cur.mtime == f.mtime && cur.size-cur.base == f.size {
		return 0, false, nil
	}
	unlock, err := a.lock()
	if err != nil {
		return 0, false, err
	}
	defer unlock()
	return a.archiveFile(ctx, f, false)
}

// archiveFile does syncFile's work under the writer lock. whole archives the disk file as a new
// revision whatever it looks like.
func (a *Archive) archiveFile(ctx context.Context, f diskFile, whole bool) (int64, bool, error) {
	cur, ok, err := a.current(ctx, a.db, f.rel)
	if err != nil {
		return 0, false, err
	}
	fh, err := os.Open(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	} else if err != nil {
		return 0, false, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return 0, false, err
	}
	f.size, f.mtime, f.ino = st.Size(), st.ModTime().UnixNano(), inode(st)

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()

	var row fileRow
	var from int64 // disk offset to read from
	rewrite := false
	switch {
	case !ok:
		row = fileRow{harness: f.harness, session: f.session, rel: f.rel, rev: 1, main: f.main}
	case whole:
		row = fileRow{harness: f.harness, session: f.session, rel: f.rel, rev: cur.rev + 1, main: f.main}
		rewrite = true
	case cur.pruned.Valid && f.size >= cur.size && sameTail(fh, fileRow{size: cur.size, tail: cur.tail}):
		// A restore that could not record itself (a read-only archive in a sandbox): the disk holds
		// the whole archived file, maybe more.
		row, from = cur, cur.size
		row.base, row.pruned = 0, sql.NullInt64{}
	case cur.pruned.Valid:
		// Back on disk after it left: a harness wrote to the pruned session, so the disk holds only
		// what came after.
		row = cur
		row.base, row.pruned = cur.size, sql.NullInt64{}
	case f.size >= cur.size-cur.base && sameTail(fh, cur):
		row, from = cur, cur.size-cur.base
	default:
		row = fileRow{harness: f.harness, session: f.session, rel: f.rel, rev: cur.rev + 1, main: f.main}
		rewrite = true
	}
	if row.id == 0 {
		res, err := tx.ExecContext(ctx, `INSERT INTO file(harness, session, rel, rev, main, size, base, mtime, ino, tail)
			VALUES(?,?,?,?,?,0,0,0,0,x'')`, row.harness, row.session, row.rel, row.rev, row.main)
		if err != nil {
			return 0, false, err
		}
		row.id, _ = res.LastInsertId()
	}
	if _, err := fh.Seek(from, io.SeekStart); err != nil {
		return 0, false, err
	}
	n, tail, err := a.appendChunks(ctx, tx, row.id, row.size, io.LimitReader(fh, f.size-from), row.tail)
	if err != nil {
		return 0, false, err
	}
	row.size += n
	if tail == nil {
		tail = []byte{}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE file SET size=?, base=?, mtime=?, ino=?, tail=?, sha256=NULL, pruned=NULL WHERE id=?`,
		row.size, row.base, f.mtime, int64(f.ino), tail, row.id); err != nil {
		return 0, false, err
	}
	return n, rewrite, tx.Commit()
}

// sameTail reports whether the disk still holds the archived file's last bytes where they were.
func sameTail(fh *os.File, cur fileRow) bool {
	disk := cur.size - cur.base
	k := min(int64(len(cur.tail)), disk)
	if k == 0 {
		return true
	}
	got := make([]byte, k)
	if _, err := fh.ReadAt(got, disk-k); err != nil {
		return false
	}
	return bytes.Equal(got, cur.tail[int64(len(cur.tail))-k:])
}

// appendChunks stores r from archive offset off in chunkRaw pieces and returns the bytes stored
// and the new tail.
func (a *Archive) appendChunks(ctx context.Context, tx *sql.Tx, file, off int64, r io.Reader, tail []byte) (int64, []byte, error) {
	buf := make([]byte, chunkRaw)
	var total int64
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			if chunkFault != nil {
				if err := chunkFault(); err != nil {
					return 0, nil, err
				}
			}
			data := a.enc.EncodeAll(buf[:n], nil)
			if _, err := tx.ExecContext(ctx, `INSERT INTO chunk(file, off, len, data) VALUES(?,?,?,?)`, file, off+total, n, data); err != nil {
				return 0, nil, err
			}
			total += int64(n)
			tail = append(tail, buf[:n]...)
			if len(tail) > tailLen {
				tail = slices.Clone(tail[len(tail)-tailLen:])
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return total, tail, nil
		}
		if err != nil {
			return 0, nil, err
		}
	}
}

// markGone records that files the archive holds left the disk without a prune: claude's own
// cleanup, or a person.
func (a *Archive) markGone(ctx context.Context, seen map[string]bool) (int, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT rel FROM file f WHERE pruned IS NULL AND rev = (SELECT max(rev) FROM file WHERE rel = f.rel)`)
	if err != nil {
		return 0, err
	}
	var gone []string
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			rows.Close()
			return 0, err
		}
		if !seen[rel] {
			gone = append(gone, rel)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, rel := range gone {
		if _, err := os.Lstat(filepath.Join(a.state, rel)); !errors.Is(err, fs.ErrNotExist) {
			continue // written since the walk
		}
		unlock, err := a.lock()
		if err != nil {
			return n, err
		}
		_, err = a.db.ExecContext(ctx, `UPDATE file SET pruned = ? WHERE rel = ? AND pruned IS NULL`, a.now().UnixNano(), rel)
		unlock()
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// sweep finishes prunes a crash interrupted: a file renamed aside goes back where it was when its
// row is still live, and is deleted when its row was committed as pruned.
func (a *Archive) sweep(ctx context.Context, own map[string]bool) error {
	unlock, err := a.lock()
	if err != nil {
		return err
	}
	defer unlock()
	for _, r := range roots {
		if !own[r.dir] {
			continue
		}
		dir, err := filepath.EvalSymlinks(filepath.Join(a.state, r.dir))
		if err != nil {
			continue
		}
		err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(d.Name(), pruneMark) {
				return nil
			}
			orig := strings.TrimSuffix(path, pruneMark)
			below, _ := filepath.Rel(dir, orig)
			cur, ok, err := a.current(ctx, a.db, r.dir+"/"+filepath.ToSlash(below))
			if err != nil {
				return err
			}
			if ok && cur.pruned.Valid && cur.sha != nil {
				return os.Remove(path)
			}
			if _, err := os.Lstat(orig); errors.Is(err, fs.ErrNotExist) {
				return os.Rename(path, orig)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("archive sweep: %w", err)
		}
	}
	return nil
}

// reader streams archive bytes [from, to) of one file row.
func (a *Archive) reader(ctx context.Context, q queryer, file, from, to int64) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(a.copyRange(ctx, q, pw, file, from, to))
	}()
	return pr
}

func (a *Archive) copyRange(ctx context.Context, q queryer, w io.Writer, file, from, to int64) error {
	rows, err := q.QueryContext(ctx, `SELECT off, len, data FROM chunk WHERE file = ? AND off < ? AND off + len > ? ORDER BY off`, file, to, from)
	if err != nil {
		return err
	}
	defer rows.Close()
	var buf []byte
	next := from
	for rows.Next() {
		var off, n int64
		var data []byte
		if err := rows.Scan(&off, &n, &data); err != nil {
			return err
		}
		if off > next {
			return fmt.Errorf("archive file %d: gap at %d", file, next)
		}
		if buf, err = a.dec.DecodeAll(data, buf[:0]); err != nil {
			return fmt.Errorf("archive file %d chunk %d: %w", file, off, err)
		}
		if int64(len(buf)) != n {
			return fmt.Errorf("archive file %d chunk %d: %d bytes, want %d", file, off, len(buf), n)
		}
		lo, hi := max(from-off, 0), min(to-off, n)
		if _, err := w.Write(buf[lo:hi]); err != nil {
			return err
		}
		next = off + hi
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if next < to {
		return fmt.Errorf("archive file %d: ends at %d, want %d", file, next, to)
	}
	return nil
}

func (a *Archive) hashRange(ctx context.Context, q queryer, file, from, to int64) ([]byte, error) {
	h := sha256.New()
	if err := a.copyRange(ctx, q, h, file, from, to); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

func hashFile(path string) ([]byte, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return h.Sum(nil), n, err
}

// sessionRows are the current revisions of every file of a session.
func (a *Archive) sessionRows(ctx context.Context, q queryer, harness, session string) ([]fileRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+fileCols+` FROM file f WHERE harness = ? AND session = ?
		AND rev = (SELECT max(rev) FROM file WHERE rel = f.rel) ORDER BY rel`, harness, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []fileRow
	for rows.Next() {
		r, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Prune deletes the disk copy of every session idle for at least idle, once each of its files
// matches the archive byte for byte. A file is moved aside before it is hashed, so a harness
// writing at that moment recreates it instead of losing the write. Dry lists what would go.
func (a *Archive) Prune(ctx context.Context, idle time.Duration, dry bool, out io.Writer) (ArchiveStats, error) {
	var st ArchiveStats
	if a.readOnly {
		return st, errors.New("archive: read-only")
	}
	own, err := a.claims()
	if err != nil {
		return st, err
	}
	if err := a.sweep(ctx, own); err != nil {
		return st, err
	}
	for _, r := range roots {
		if _, claimed := own[r.dir]; claimed && !own[r.dir] {
			st.Failed = append(st.Failed, fmt.Sprintf("%s: owned by %s, not pruned here", r.dir, Claimant(a.state, r.harness)))
		}
	}
	files, err := a.walk()
	if err != nil {
		return st, err
	}
	files = slices.DeleteFunc(files, func(f diskFile) bool { return !own[rootOf(f.rel)] })
	type session struct {
		harness, id string
		files       []diskFile
		newest      int64
	}
	var order []string
	bySession := map[string]*session{}
	for _, f := range files {
		k := f.harness + "/" + f.session
		s := bySession[k]
		if s == nil {
			s = &session{harness: f.harness, id: f.session}
			bySession[k] = s
			order = append(order, k)
		}
		s.files = append(s.files, f)
		s.newest = max(s.newest, f.mtime)
	}
	cutoff := a.now().Add(-idle).UnixNano()
	for _, k := range order {
		s := bySession[k]
		if s.newest > cutoff {
			continue
		}
		if err := ctx.Err(); err != nil {
			return st, err
		}
		n, err := a.pruneSession(ctx, s.harness, s.id, s.files, dry, out)
		if err != nil {
			st.Failed = append(st.Failed, fmt.Sprintf("%s: %v", k, err))
			continue
		}
		if n > 0 {
			st.Sessions++
			st.Files += len(s.files)
			st.Bytes += n
		}
	}
	return st, nil
}

// pruneSession deletes one idle session's files, all or none.
func (a *Archive) pruneSession(ctx context.Context, harness, id string, files []diskFile, dry bool, out io.Writer) (int64, error) {
	unlock, err := a.lock()
	if err != nil {
		return 0, err
	}
	defer unlock()
	rows := map[string]fileRow{}
	var total int64
	for _, f := range files {
		cur, ok, err := a.current(ctx, a.db, f.rel)
		if err != nil {
			return 0, err
		}
		if !ok || cur.pruned.Valid || cur.ino != f.ino || cur.mtime != f.mtime || cur.size-cur.base != f.size {
			if _, _, err := a.archiveFile(ctx, f, false); err != nil {
				return 0, err
			}
			if cur, ok, err = a.current(ctx, a.db, f.rel); err != nil {
				return 0, err
			}
			if !ok || cur.size-cur.base != f.size {
				return 0, nil // still being written; a later prune takes it
			}
		}
		rows[f.rel] = cur
		total += f.size
	}
	if dry {
		fmt.Fprintf(out, "%s %s: %d files, %d bytes\n", harness, id, len(files), total)
		return total, nil
	}

	var aside []diskFile
	restore := func() {
		for _, f := range aside {
			if _, err := os.Lstat(f.path); errors.Is(err, fs.ErrNotExist) {
				os.Rename(f.path+pruneMark, f.path)
			}
		}
	}
	sums := map[string][]byte{}
	for _, f := range files {
		if err := os.Rename(f.path, f.path+pruneMark); err != nil {
			restore()
			return 0, err
		}
		aside = append(aside, f)
		cur := rows[f.rel]
		disk, n, err := hashFile(f.path + pruneMark)
		if err != nil {
			restore()
			return 0, err
		}
		want, err := a.hashRange(ctx, a.db, cur.id, cur.base, cur.size)
		if err != nil {
			restore()
			return 0, err
		}
		if n != f.size || !bytes.Equal(disk, want) {
			restore()
			if n == f.size {
				// Same size and mtime, other bytes: a sync would never notice, so archive it now.
				if _, _, err := a.archiveFile(ctx, f, true); err != nil {
					return 0, err
				}
			}
			return 0, fmt.Errorf("%s differs from the archive; archived again, it prunes next time", f.rel)
		}
		sums[f.rel] = disk
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		restore()
		return 0, err
	}
	defer tx.Rollback()
	now := a.now().UnixNano()
	for _, f := range files {
		cur := rows[f.rel]
		if err := a.compact(ctx, tx, cur); err != nil {
			restore()
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE file SET sha256 = ?, pruned = ? WHERE id = ?`, sums[f.rel], now, cur.id); err != nil {
			restore()
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		restore()
		return 0, err
	}
	for _, f := range files {
		if err := os.Remove(f.path + pruneMark); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return total, err // committed: the next sweep deletes it
		}
		removeEmptyParents(filepath.Dir(f.path), filepath.Join(a.state, rootOf(f.rel)))
	}
	return total, nil
}

func rootOf(rel string) string {
	for _, r := range roots {
		if strings.HasPrefix(rel, r.dir+"/") {
			return r.dir
		}
	}
	return rel
}

// removeEmptyParents removes dir and its parents while empty, stopping below stop. Session dirs
// go; a claude project dir that still holds its memory stays.
func removeEmptyParents(dir, stop string) {
	if real, err := filepath.EvalSymlinks(stop); err == nil {
		stop = real
	}
	for dir != stop && strings.HasPrefix(dir, stop+string(filepath.Separator)) {
		if os.Remove(dir) != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// compact rewrites a file's chunks as segments of up to segmentRaw raw bytes in the denser
// encoding, where one frame spans what many small appends wrote.
func (a *Archive) compact(ctx context.Context, tx *sql.Tx, cur fileRow) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM chunk WHERE file = ?`, cur.id).Scan(&n); err != nil {
		return err
	}
	if n <= 1 && cur.size <= segmentRaw {
		return nil
	}
	type seg struct {
		off  int64
		raw  int
		data []byte
	}
	var segs []seg
	buf := make([]byte, 0, segmentRaw)
	segOff := int64(0)
	flush := func() {
		if len(buf) > 0 {
			segs = append(segs, seg{segOff, len(buf), a.dense.EncodeAll(buf, nil)})
			segOff += int64(len(buf))
			buf = buf[:0]
		}
	}
	w := writerFunc(func(p []byte) (int, error) {
		for len(p) > 0 {
			k := min(len(p), segmentRaw-len(buf))
			buf = append(buf, p[:k]...)
			p = p[k:]
			if len(buf) == segmentRaw {
				flush()
			}
		}
		return 0, nil
	})
	if err := a.copyRange(ctx, tx, w, cur.id, 0, cur.size); err != nil {
		return err
	}
	flush()
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunk WHERE file = ?`, cur.id); err != nil {
		return err
	}
	for _, s := range segs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO chunk(file, off, len, data) VALUES(?,?,?,?)`, cur.id, s.off, s.raw, s.data); err != nil {
			return err
		}
	}
	return nil
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) {
	f(p)
	return len(p), nil
}

// Find resolves an id or id prefix to one archived session of harness.
func (a *Archive) Find(ctx context.Context, harness, prefix string) (string, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT DISTINCT session FROM file WHERE harness = ? AND session LIKE ? ESCAPE '\' LIMIT 3`,
		harness, likePrefix(strings.ToLower(prefix)))
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	switch {
	case len(ids) == 0:
		return "", fmt.Errorf("%s session %s: %w", harness, prefix, ErrNotArchived)
	case len(ids) > 1 && !slices.Contains(ids, prefix):
		return "", fmt.Errorf("%s session prefix %s matches %d sessions", harness, prefix, len(ids))
	case slices.Contains(ids, prefix):
		return prefix, nil
	}
	return ids[0], rows.Err()
}

func likePrefix(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s) + "%"
}

// Restore writes back every pruned file of a session, as the archive holds it, and returns their
// paths. A file present on disk is left alone: Restore never overwrites.
func (a *Archive) Restore(ctx context.Context, harness, session string) ([]string, error) {
	if a.readOnly {
		return a.restore(ctx, harness, session, false)
	}
	unlock, err := a.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return a.restore(ctx, harness, session, true)
}

func (a *Archive) restore(ctx context.Context, harness, session string, record bool) ([]string, error) {
	rows, err := a.sessionRows(ctx, a.db, harness, session)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%s session %s: %w", harness, session, ErrNotArchived)
	}
	var paths []string
	for _, r := range rows {
		if !r.pruned.Valid {
			continue
		}
		path := filepath.Join(a.state, r.rel)
		if _, err := os.Lstat(path); err == nil {
			continue
		}
		if err := a.writeBack(ctx, r, path); err != nil {
			return paths, fmt.Errorf("restore %s: %w", r.rel, err)
		}
		paths = append(paths, path)
		if !record {
			continue
		}
		st, err := os.Stat(path)
		if err != nil {
			return paths, err
		}
		if _, err := a.db.ExecContext(ctx, `UPDATE file SET base = 0, pruned = NULL, sha256 = NULL, mtime = ?, ino = ? WHERE id = ?`,
			st.ModTime().UnixNano(), int64(inode(st)), r.id); err != nil {
			return paths, err
		}
	}
	return paths, nil
}

// writeBack publishes the whole archived file at path through a temp file and a hard link, which
// fails rather than replace a file that appeared meanwhile.
func (a *Archive) writeBack(ctx context.Context, r fileRow, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".restore-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := a.copyRange(ctx, a.db, tmp, r.id, 0, r.size); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Link(tmp.Name(), path)
}

// Newest is the most recently written pruned session whose transcript sits in dir (relative to
// the state dir), for a --continue that finds nothing newer on disk.
func (a *Archive) Newest(ctx context.Context, harness, dir string) (string, time.Time, error) {
	var id string
	var mtime int64
	err := a.db.QueryRowContext(ctx, `SELECT session, mtime FROM file f WHERE harness = ? AND main = 1 AND pruned IS NOT NULL
		AND rel LIKE ? ESCAPE '\' AND rev = (SELECT max(rev) FROM file WHERE rel = f.rel) ORDER BY mtime DESC LIMIT 1`,
		harness, likePrefix(dir+"/")).Scan(&id, &mtime)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, nil
	}
	return id, time.Unix(0, mtime), err
}

// MainFile is one archived transcript, for indexing a session whose file left the disk.
type MainFile struct {
	Harness, Session, Rel string
	Pruned                bool
}

// MainFiles lists the current revision of every archived transcript.
func (a *Archive) MainFiles(ctx context.Context) ([]MainFile, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT harness, session, rel, pruned IS NOT NULL FROM file f WHERE main = 1
		AND rev = (SELECT max(rev) FROM file WHERE rel = f.rel)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MainFile
	for rows.Next() {
		var m MainFile
		if err := rows.Scan(&m.Harness, &m.Session, &m.Rel, &m.Pruned); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Totals sums the archive: sessions, files, raw bytes and their stored size.
type Totals struct {
	Sessions, Files, Pruned int
	Raw, Stored             int64
}

func (a *Archive) Totals(ctx context.Context) (Totals, error) {
	var t Totals
	err := a.db.QueryRowContext(ctx, `SELECT count(DISTINCT harness || '/' || session), count(*), coalesce(sum(size), 0),
		coalesce(sum(pruned IS NOT NULL), 0) FROM file f WHERE rev = (SELECT max(rev) FROM file WHERE rel = f.rel)`).
		Scan(&t.Sessions, &t.Files, &t.Raw, &t.Pruned)
	if err != nil {
		return t, err
	}
	err = a.db.QueryRowContext(ctx, `SELECT coalesce(sum(length(data)), 0) FROM chunk`).Scan(&t.Stored)
	return t, err
}

// Check runs SQLite's integrity check and re-reads every chunk, so a damaged archive is found
// before the disk copies it stands for are pruned.
func (a *Archive) Check(ctx context.Context) error {
	var res string
	if err := a.db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&res); err != nil {
		return err
	}
	if res != "ok" {
		return fmt.Errorf("archive integrity: %s", res)
	}
	rows, err := a.db.QueryContext(ctx, `SELECT id, size FROM file`)
	if err != nil {
		return err
	}
	type f struct{ id, size int64 }
	var fs []f
	for rows.Next() {
		var x f
		if err := rows.Scan(&x.id, &x.size); err != nil {
			rows.Close()
			return err
		}
		fs = append(fs, x)
	}
	rows.Close()
	for _, x := range fs {
		if err := a.copyRange(ctx, a.db, io.Discard, x.id, 0, x.size); err != nil {
			return err
		}
	}
	return nil
}

// Span is where the disk copy of rel sits in its archived bytes: disk byte 0 is archive byte
// Base, and Size bytes are archived in all.
type Span struct {
	Base, Size int64
	Pruned     bool
}

// SpanOf is rel's span; false when the archive has never seen rel.
func (a *Archive) SpanOf(ctx context.Context, rel string) (Span, bool, error) {
	cur, ok, err := a.current(ctx, a.db, rel)
	if err != nil || !ok {
		return Span{}, false, err
	}
	return Span{Base: cur.base, Size: cur.size, Pruned: cur.pruned.Valid}, true, nil
}

// ReadRange streams archive bytes [from, to) of rel.
func (a *Archive) ReadRange(ctx context.Context, rel string, from, to int64) (io.ReadCloser, error) {
	cur, ok, err := a.current(ctx, a.db, rel)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s: %w", rel, ErrNotArchived)
	}
	return a.reader(ctx, a.db, cur.id, from, min(to, cur.size)), nil
}

// lockFile flocks path, creating it. The lock lives as long as the returned file stays open, and
// the kernel drops it when the holder dies.
func lockFile(path string, how int) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
