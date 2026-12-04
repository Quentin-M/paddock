package memory

// The index is every session's turns and every memory file in SQLite FTS5, for the memory tools
// and the recall hook. It derives from the transcripts and the archive and rebuilds from them.
//
//	transcript on disk ─┐
//	archive.db ─────────┼─ Sync ─▶ index.db: session · turn · turn_fts · note · note_fts
//	memory/*.md ────────┘
//
// Ranking follows Samuel Reed's search-sessions ablation: bm25 weights prose 10, tool I/O 2,
// thinking 1, then a role factor that puts what people and agents said above what tools printed.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

const (
	tsLayout  = "2006-01-02T15:04:05.000Z"
	tailCheck = 64
	topK      = 2000 // FTS rows ranked before joins and filters
	topKWide  = 5000 // when filters drop most of them
)

// IndexDir holds index.db and its WAL; the sandbox may write here, never to the archive.
func IndexDir(state string) string { return filepath.Join(state, "memory", "index") }

func IndexPath(state string) string { return filepath.Join(IndexDir(state), "index.db") }

const indexSchema = `
CREATE TABLE IF NOT EXISTS session(
  id INTEGER PRIMARY KEY,
  harness TEXT NOT NULL,
  sid TEXT NOT NULL,                -- the harness's session id
  rel TEXT NOT NULL UNIQUE,         -- transcript path below the state dir
  project TEXT,                     -- memory key of the session's project
  cwd TEXT, title TEXT, first TEXT, entry TEXT,
  hidden TEXT,                      -- why it is no person's work: review seat, mirror
  probe INTEGER NOT NULL DEFAULT 0, -- first prompt reads like a smoke test
  human INTEGER NOT NULL DEFAULT 0, -- turns a person wrote
  turns INTEGER NOT NULL DEFAULT 0,
  started TEXT, ended TEXT,         -- UTC, ` + tsLayout + `
  off INTEGER NOT NULL DEFAULT 0,   -- transcript bytes parsed
  size INTEGER NOT NULL DEFAULT 0, mtime INTEGER NOT NULL DEFAULT 0, ino INTEGER NOT NULL DEFAULT 0,
  tail BLOB                         -- the bytes before off, to catch a rewrite
);
CREATE INDEX IF NOT EXISTS session_sid ON session(sid);
CREATE INDEX IF NOT EXISTS session_project ON session(project, ended);
CREATE TABLE IF NOT EXISTS turn(
  id INTEGER PRIMARY KEY,
  session INTEGER NOT NULL,
  seq INTEGER NOT NULL,
  role TEXT NOT NULL,               -- user, peer, assistant, thinking, tool_use, tool_result
  tool TEXT, at TEXT,
  prose TEXT, io TEXT, thinking TEXT
);
CREATE INDEX IF NOT EXISTS turn_session ON turn(session, seq);
CREATE VIRTUAL TABLE IF NOT EXISTS turn_fts USING fts5(prose, io, thinking, content='turn', content_rowid='id');
CREATE VIRTUAL TABLE IF NOT EXISTS turn_vocab USING fts5vocab(turn_fts, 'row');
CREATE TABLE IF NOT EXISTS note(
  id INTEGER PRIMARY KEY,
  project TEXT NOT NULL,
  path TEXT NOT NULL UNIQUE,
  name TEXT, description TEXT, type TEXT, body TEXT,
  origin TEXT,                      -- the session it was written in
  mtime INTEGER NOT NULL
);
CREATE VIRTUAL TABLE IF NOT EXISTS note_fts USING fts5(name, description, body, content='note', content_rowid='id');
CREATE TABLE IF NOT EXISTS recalled(session TEXT NOT NULL, ref TEXT NOT NULL, PRIMARY KEY(session, ref)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT NOT NULL);
`

// visible keeps the sessions a person worked in.
const visible = `s.hidden IS NULL AND s.human > 0 AND NOT (s.probe AND s.human <= 2)
	AND NOT (coalesce(s.entry, '') IN ('sdk-cli', 'codex_exec') AND s.human < 3)`

// Index is index.db.
type Index struct {
	db, ro *sql.DB
	state  string
	now    func() time.Time
	roots  map[string]string // cwd → memory key, for one sync
}

// OpenIndex opens the index, creating it.
func OpenIndex(state string) (*Index, error) {
	if err := os.MkdirAll(IndexDir(state), 0o700); err != nil {
		return nil, fmt.Errorf("index: %w", err)
	}
	path := IndexPath(state)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("index: %w", err)
	}
	db.SetMaxOpenConns(2)
	if _, err := db.Exec(indexSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("index %s: %w", path, err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
			db.Close()
			return nil, fmt.Errorf("index: %w", err)
		}
	}
	ro, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)")
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("index: %w", err)
	}
	ro.SetMaxOpenConns(2)
	return &Index{db: db, ro: ro, state: state, now: time.Now}, nil
}

func (x *Index) Close() error { return errors.Join(x.ro.Close(), x.db.Close()) }

// Synced is when the last sync finished; zero when none has.
func (x *Index) Synced(ctx context.Context) time.Time {
	var v string
	if x.db.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'synced'`).Scan(&v) != nil {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339Nano, v)
	return t
}

// IndexStats counts one Sync.
type IndexStats struct {
	Sessions, Turns, Notes, Reindexed int
	Busy                              bool // another process holds the sync lock
	Failed                            []string
}

// source is one transcript as the index reads it: the disk file, continued from the archive when a
// harness recreated it after a prune, or the archive alone once the file left the disk.
type source struct {
	harness, sid, rel, path string
	disk                    bool
	size, mtime             int64
	ino                     uint64
	span                    Span // zero without an archive
	archived                bool
}

func (s source) length() int64 {
	if !s.disk {
		return s.span.Size
	}
	return s.span.Base + s.size
}

// open streams the transcript's logical bytes from off: archived bytes before the disk copy, then
// the disk.
func (s source) open(ctx context.Context, arc *Archive, off int64) (io.ReadCloser, error) {
	if !s.disk {
		return arc.ReadRange(ctx, s.rel, off, s.span.Size)
	}
	f, err := os.Open(s.path)
	if err != nil {
		return nil, err
	}
	if off >= s.span.Base {
		if _, err := f.Seek(off-s.span.Base, io.SeekStart); err != nil {
			f.Close()
			return nil, err
		}
		return struct {
			io.Reader
			io.Closer
		}{io.LimitReader(f, s.size-(off-s.span.Base)), f}, nil
	}
	head, err := arc.ReadRange(ctx, s.rel, off, s.span.Base)
	if err != nil {
		f.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(head, io.LimitReader(f, s.size)), closers{head, f}}, nil
}

type closers []io.Closer

func (c closers) Close() error {
	var errs []error
	for _, x := range c {
		errs = append(errs, x.Close())
	}
	return errors.Join(errs...)
}

// Sync indexes what changed since the last sync. Only one process syncs at a time; a second
// returns at once with Busy set. arc may be nil: transcripts that left the disk then stay as
// indexed.
func (x *Index) Sync(ctx context.Context, arc *Archive) (IndexStats, error) {
	var st IndexStats
	lock, err := lockFile(filepath.Join(IndexDir(x.state), "sync.lock"), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		st.Busy = true
		return st, nil
	} else if err != nil {
		return st, fmt.Errorf("index lock: %w", err)
	}
	defer lock.Close()
	x.roots = map[string]string{}

	srcs, err := x.sources(ctx, arc)
	if err != nil {
		return st, err
	}
	for _, s := range srcs {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		n, re, err := x.syncSession(ctx, arc, s)
		if err != nil {
			st.Failed = append(st.Failed, fmt.Sprintf("%s: %v", s.rel, err))
			continue
		}
		if n > 0 || re {
			st.Sessions++
			st.Turns += n
		}
		if re {
			st.Reindexed++
		}
	}
	if st.Notes, err = x.syncNotes(ctx); err != nil {
		return st, err
	}
	_, err = x.db.ExecContext(ctx, `INSERT INTO meta(k, v) VALUES('synced', ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`,
		x.now().UTC().Format(time.RFC3339Nano))
	return st, err
}

func (x *Index) sources(ctx context.Context, arc *Archive) ([]source, error) {
	disk, err := sessionFiles(x.state, true)
	if err != nil {
		return nil, err
	}
	var out []source
	onDisk := map[string]bool{}
	for _, f := range disk {
		s := source{harness: f.harness, sid: f.session, rel: f.rel, path: f.path, disk: true, size: f.size, mtime: f.mtime, ino: f.ino}
		if arc != nil {
			if sp, ok, err := arc.SpanOf(ctx, f.rel); err != nil {
				return nil, err
			} else if ok && sp.Pruned {
				// Back on disk, but the archive has not looked at it since it left: the file may hold
				// only what came after. Index the archive's copy until an archive sync places it.
				continue
			} else if ok {
				s.span, s.archived = sp, true
			}
		}
		onDisk[f.rel] = true
		out = append(out, s)
	}
	if arc == nil {
		return out, nil
	}
	mains, err := arc.MainFiles(ctx)
	if err != nil {
		return nil, err
	}
	for _, m := range mains {
		if onDisk[m.Rel] {
			continue
		}
		sp, ok, err := arc.SpanOf(ctx, m.Rel)
		if err != nil || !ok {
			return nil, err
		}
		out = append(out, source{harness: m.Harness, sid: m.Session, rel: m.Rel, span: sp, archived: true})
	}
	return out, nil
}

type sessionRow struct {
	id               int64
	meta             Meta
	project          string
	turns            int
	started, ended   string
	off, size, mtime int64
	ino              uint64
	tail             []byte
}

func (x *Index) session(ctx context.Context, q queryer, rel string) (sessionRow, bool, error) {
	var r sessionRow
	var project, cwd, title, first, entry, hidden, started, ended sql.NullString
	var ino int64
	err := q.QueryRowContext(ctx, `SELECT id, sid, project, cwd, title, first, entry, hidden, probe, human, turns, started, ended,
		off, size, mtime, ino, tail FROM session WHERE rel = ?`, rel).Scan(&r.id, &r.meta.ID, &project, &cwd, &title, &first,
		&entry, &hidden, &r.meta.Probe, &r.meta.Human, &r.turns, &started, &ended, &r.off, &r.size, &r.mtime, &ino, &r.tail)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	r.project, r.meta.Cwd, r.meta.Title, r.meta.First = project.String, cwd.String, title.String, first.String
	r.meta.Entry, r.meta.Hidden, r.started, r.ended, r.ino = entry.String, hidden.String, started.String, ended.String, uint64(ino)
	return r, err == nil, err
}

// syncSession indexes the transcript's new turns, or all of it again when it was rewritten.
func (x *Index) syncSession(ctx context.Context, arc *Archive, s source) (int, bool, error) {
	row, ok, err := x.session(ctx, x.db, s.rel)
	if err != nil {
		return 0, false, err
	}
	length := s.length()
	if ok && (s.disk && row.size == s.size && row.mtime == s.mtime && row.ino == s.ino || !s.disk && row.off >= length) {
		return 0, false, nil
	}
	reindex := false
	if ok && row.off > 0 {
		if length < row.off {
			reindex = true
		} else if !s.disk && !s.archived {
			reindex = true
		} else if tail, err := readAt(ctx, arc, s, row.off-int64(len(row.tail)), len(row.tail)); err != nil || !bytes.Equal(tail, row.tail) {
			reindex = true
		}
	}

	tx, err := x.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	if !ok {
		res, err := tx.ExecContext(ctx, `INSERT INTO session(harness, sid, rel) VALUES(?,?,?)`, s.harness, s.sid, s.rel)
		if err != nil {
			return 0, false, err
		}
		row.id, _ = res.LastInsertId()
		row.meta.ID = s.sid
	}
	if reindex {
		if err := dropTurns(ctx, tx, row.id); err != nil {
			return 0, false, err
		}
		row = sessionRow{id: row.id, meta: Meta{ID: s.sid}}
	}

	r, err := s.open(ctx, arc, row.off)
	if err != nil {
		return 0, false, err
	}
	defer r.Close()
	ins, err := tx.PrepareContext(ctx, `INSERT INTO turn(session, seq, role, tool, at, prose, io, thinking) VALUES(?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, false, err
	}
	defer ins.Close()
	fts, err := tx.PrepareContext(ctx, `INSERT INTO turn_fts(rowid, prose, io, thinking) VALUES(?,?,?,?)`)
	if err != nil {
		return 0, false, err
	}
	defer fts.Close()

	var emitErr error
	added := 0
	p := newParser(s.harness, row.meta, func(t Turn) {
		if emitErr != nil {
			return
		}
		var prose, io, think any
		switch t.Role {
		case "tool_use", "tool_result":
			io = t.Text
		case "thinking":
			think = t.Text
		default:
			prose = t.Text
		}
		at := ""
		if !t.At.IsZero() {
			at = t.At.UTC().Format(tsLayout)
			if row.started == "" || at < row.started {
				row.started = at
			}
			if at > row.ended {
				row.ended = at
			}
		}
		res, err := ins.ExecContext(ctx, row.id, row.turns, t.Role, nullable(t.Tool), nullable(at), prose, io, think)
		if err != nil {
			emitErr = err
			return
		}
		id, _ := res.LastInsertId()
		if _, err := fts.ExecContext(ctx, id, prose, io, think); err != nil {
			emitErr = err
			return
		}
		row.turns++
		added++
	})
	var lr lineReader
	n, err := p.read(r, &lr)
	if err == nil {
		err = emitErr
	}
	if err != nil {
		return 0, false, err
	}
	m := p.Meta
	if m.Hidden != "" && row.turns > 0 {
		// Hidden by a first prompt that came after other turns: keep none.
		if err := dropTurns(ctx, tx, row.id); err != nil {
			return 0, false, err
		}
		row.turns, added = 0, 0
	}
	off := row.off + n
	var tail []byte
	if n > 0 {
		k := int(min(int64(tailCheck), off))
		if tail, err = readAt(ctx, arc, s, off-int64(k), k); err != nil {
			return 0, false, err
		}
	} else {
		tail = row.tail
	}
	project := x.project(m.Cwd, s)
	_, err = tx.ExecContext(ctx, `UPDATE session SET sid=?, project=?, cwd=?, title=?, first=?, entry=?, hidden=?, probe=?, human=?,
		turns=?, started=?, ended=?, off=?, size=?, mtime=?, ino=?, tail=? WHERE id=?`,
		coalesce(m.ID, s.sid), nullable(project), nullable(m.Cwd), nullable(m.Title), nullable(m.First), nullable(m.Entry),
		nullable(m.Hidden), m.Probe, m.Human, row.turns, nullable(row.started), nullable(row.ended), off, s.size, s.mtime,
		int64(s.ino), tail, row.id)
	if err != nil {
		return 0, false, err
	}
	return added, reindex, tx.Commit()
}

func dropTurns(ctx context.Context, tx *sql.Tx, session int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM turn_fts WHERE rowid IN (SELECT id FROM turn WHERE session = ?)`, session); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM turn WHERE session = ?`, session)
	return err
}

// readAt reads n logical bytes of s from off.
func readAt(ctx context.Context, arc *Archive, s source, off int64, n int) ([]byte, error) {
	if n <= 0 {
		return nil, nil
	}
	if s.disk && off >= s.span.Base {
		f, err := os.Open(s.path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		b := make([]byte, n)
		_, err = f.ReadAt(b, off-s.span.Base)
		return b, err
	}
	if arc == nil {
		return nil, errors.New("no archive")
	}
	r, err := s.open(ctx, arc, off)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b := make([]byte, n)
	_, err = io.ReadFull(r, b)
	return b, err
}

// project is the memory key of the session's project: its cwd's checkout, else the claude project
// dir it was written in.
func (x *Index) project(cwd string, s source) string {
	if filepath.IsAbs(cwd) {
		if k, ok := x.roots[cwd]; ok {
			return k
		}
		k := Key(Root(cwd))
		x.roots[cwd] = k
		return k
	}
	if s.harness == "claude" {
		parts := strings.Split(s.rel, "/")
		if len(parts) >= 3 {
			return parts[2]
		}
	}
	return ""
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func coalesce(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ── notes ───────────────────────────────────────────────────────────────────

var frontmatter = regexp.MustCompile(`(?s)^---\n(.*?)\n---\n?(.*)$`)

// syncNotes indexes every project's memory files and drops the ones deleted.
func (x *Index) syncNotes(ctx context.Context) (int, error) {
	dir, err := filepath.EvalSymlinks(filepath.Join(x.state, "claude", "projects"))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*", "memory", "*.md"))
	if err != nil {
		return 0, err
	}
	have := map[string]int64{}
	rows, err := x.db.QueryContext(ctx, `SELECT path, mtime FROM note`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var p string
		var m int64
		if err := rows.Scan(&p, &m); err != nil {
			rows.Close()
			return 0, err
		}
		have[p] = m
	}
	rows.Close()
	tx, err := x.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n := 0
	seen := map[string]bool{}
	for _, p := range paths {
		if filepath.Base(p) == indexFile {
			continue
		}
		seen[p] = true
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		if m, ok := have[p]; ok && m == st.ModTime().UnixNano() {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		nt := parseNote(string(b))
		if nt.name == "" {
			nt.name = strings.TrimSuffix(filepath.Base(p), ".md")
		}
		project := filepath.Base(filepath.Dir(filepath.Dir(p)))
		if err := dropNote(ctx, tx, p); err != nil {
			return n, err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO note(project, path, name, description, type, body, origin, mtime) VALUES(?,?,?,?,?,?,?,?)`,
			project, p, nt.name, nt.description, nt.kind, nt.body, nullable(nt.origin), st.ModTime().UnixNano())
		if err != nil {
			return n, err
		}
		id, _ := res.LastInsertId()
		if _, err := tx.ExecContext(ctx, `INSERT INTO note_fts(rowid, name, description, body) VALUES(?,?,?,?)`,
			id, nt.name, nt.description, nt.body); err != nil {
			return n, err
		}
		n++
	}
	for p := range have {
		if !seen[p] {
			if err := dropNote(ctx, tx, p); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, tx.Commit()
}

func dropNote(ctx context.Context, tx *sql.Tx, path string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM note_fts WHERE rowid IN (SELECT id FROM note WHERE path = ?)`, path); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM note WHERE path = ?`, path)
	return err
}

type note struct{ name, description, kind, origin, body string }

// parseNote reads a memory file's frontmatter keys at any depth: claude nests type and
// originSessionId under metadata.
func parseNote(s string) note {
	var n note
	m := frontmatter.FindStringSubmatch(s)
	if m == nil {
		n.body = strings.TrimSpace(s)
		return n
	}
	for _, line := range strings.Split(m[1], "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch strings.TrimSpace(k) {
		case "name":
			n.name = v
		case "description":
			n.description = v
		case "type":
			n.kind = v
		case "originSessionId":
			n.origin = v
		}
	}
	n.body = strings.TrimSpace(m[2])
	return n
}

// ── queries ─────────────────────────────────────────────────────────────────

// Query is one search.
type Query struct {
	Text       string // FTS5 syntax; paths and flags are quoted for it
	Project    string // memory key; "" searches every project
	Harness    string
	Role       string
	Session    string // id or id prefix: search inside one session, hidden or not
	Exclude    string // session id left out: the caller's own
	Since      time.Time
	Until      time.Time
	Limit      int
	PerSession int // hits per session; 0 means 1, or unlimited inside one session
	Notes      bool
}

// Hit is a turn or a memory file that matched.
type Hit struct {
	Note                               bool
	Session, Harness, Project, Role    string
	Tool, Title, Snippet, Path, Origin string
	Seq                                int
	At                                 time.Time
	Score                              float64
	Turn                               int64
}

// Ref names the hit for read: "<session>#<seq>", or the memory file.
func (h Hit) Ref() string {
	if h.Note {
		return h.Path
	}
	return fmt.Sprintf("%s#%d", h.Session, h.Seq)
}

var roleFactor = `CASE t.role WHEN 'user' THEN 2.0 WHEN 'assistant' THEN 2.0 WHEN 'peer' THEN 1.0 WHEN 'tool_use' THEN 0.5
	WHEN 'tool_result' THEN 0.25 WHEN 'thinking' THEN 0.2 ELSE 1.0 END`

// Search ranks inside FTS5 first and joins only its top rows: a join ahead of the ranking scans
// every match of a common word.
func (x *Index) Search(ctx context.Context, q Query) ([]Hit, error) {
	match := FTSQuery(q.Text)
	if match == "" {
		return nil, nil
	}
	if q.Limit <= 0 {
		q.Limit = 10
	}
	var hits []Hit
	if q.Notes && q.Session == "" {
		ns, err := x.searchNotes(ctx, match, q)
		if err != nil {
			return nil, err
		}
		hits = append(hits, ns...)
	}
	inner, args := `turn_fts MATCH ?`, []any{match}
	k := topK
	where, wargs := []string{visible}, []any{}
	if q.Session != "" {
		id, err := x.resolve(ctx, q.Session)
		if err != nil {
			return nil, err
		}
		inner += ` AND rowid IN (SELECT id FROM turn WHERE session = ?)`
		args = append(args, id)
		where = []string{"1"}
	}
	if q.Project != "" || q.Harness != "" || q.Role != "" || !q.Since.IsZero() || !q.Until.IsZero() {
		k = topKWide
	}
	for _, f := range []struct {
		col, v string
	}{{"s.project", q.Project}, {"s.harness", q.Harness}, {"t.role", q.Role}} {
		if f.v != "" {
			where, wargs = append(where, f.col+" = ?"), append(wargs, f.v)
		}
	}
	if q.Exclude != "" {
		where, wargs = append(where, "s.sid != ?"), append(wargs, q.Exclude)
	}
	if !q.Since.IsZero() {
		where, wargs = append(where, "t.at >= ?"), append(wargs, q.Since.UTC().Format(tsLayout))
	}
	if !q.Until.IsZero() {
		where, wargs = append(where, "t.at < ?"), append(wargs, q.Until.UTC().Format(tsLayout))
	}
	sqlText := fmt.Sprintf(`WITH top AS MATERIALIZED (SELECT rowid AS id, bm25(turn_fts, 10.0, 2.0, 1.0) AS b FROM turn_fts
		WHERE %s ORDER BY b LIMIT %d)
		SELECT s.sid, s.harness, coalesce(s.project, ''), coalesce(s.title, s.first, ''), t.seq, t.role, coalesce(t.tool, ''),
		  coalesce(t.at, ''), t.id, top.b * %s AS score
		FROM top CROSS JOIN turn t ON t.id = top.id JOIN session s ON s.id = t.session
		WHERE %s ORDER BY score LIMIT ?`, inner, k, roleFactor, strings.Join(where, " AND "))
	per := q.PerSession
	if per == 0 && q.Session == "" {
		per = 1
	}
	rows, err := x.ro.QueryContext(ctx, sqlText, append(append(args, wargs...), max(q.Limit*40, 400))...)
	if err != nil {
		return nil, fmt.Errorf("search %q: %w", match, err)
	}
	counts := map[string]int{}
	var turns []Hit
	for rows.Next() {
		var h Hit
		var at string
		if err := rows.Scan(&h.Session, &h.Harness, &h.Project, &h.Title, &h.Seq, &h.Role, &h.Tool, &at, &h.Turn, &h.Score); err != nil {
			rows.Close()
			return nil, err
		}
		if per > 0 && counts[h.Session] >= per {
			continue
		}
		counts[h.Session]++
		h.At, _ = time.Parse(tsLayout, at)
		turns = append(turns, h)
		if len(turns) >= q.Limit {
			break
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range turns {
		x.ro.QueryRowContext(ctx, `SELECT snippet(turn_fts, -1, '[', ']', '…', 24) FROM turn_fts WHERE turn_fts MATCH ? AND rowid = ?`,
			match, turns[i].Turn).Scan(&turns[i].Snippet)
		turns[i].Snippet = oneLine(turns[i].Snippet)
	}
	return append(hits, turns...), nil
}

func (x *Index) searchNotes(ctx context.Context, match string, q Query) ([]Hit, error) {
	where, args := "", []any{match}
	if q.Project != "" {
		where, args = " AND n.project = ?", append(args, q.Project)
	}
	rows, err := x.ro.QueryContext(ctx, `SELECT n.path, n.name, coalesce(n.description, ''), coalesce(n.origin, ''), n.project, n.mtime,
		bm25(note_fts, 5.0, 3.0, 1.0), snippet(note_fts, 2, '[', ']', '…', 24)
		FROM note_fts JOIN note n ON n.id = note_fts.rowid WHERE note_fts MATCH ?`+where+` ORDER BY 7 LIMIT ?`,
		append(args, min(q.Limit, 5))...)
	if err != nil {
		return nil, fmt.Errorf("search notes %q: %w", match, err)
	}
	defer rows.Close()
	var out []Hit
	for rows.Next() {
		h := Hit{Note: true, Role: "note"}
		var mtime int64
		if err := rows.Scan(&h.Path, &h.Title, &h.Snippet, &h.Origin, &h.Project, &mtime, &h.Score, &h.Tool); err != nil {
			return nil, err
		}
		h.At = time.Unix(0, mtime)
		h.Snippet = oneLine(h.Snippet + " · " + h.Tool)
		h.Tool = ""
		out = append(out, h)
	}
	return out, rows.Err()
}

// resolve finds the session an id or id prefix names.
func (x *Index) resolve(ctx context.Context, prefix string) (int64, error) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return 0, errors.New("no session id")
	}
	rows, err := x.ro.QueryContext(ctx, `SELECT id, sid FROM session WHERE sid LIKE ? ESCAPE '\' ORDER BY ended DESC LIMIT 3`, likePrefix(prefix))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []int64
	var sids []string
	for rows.Next() {
		var id int64
		var sid string
		if err := rows.Scan(&id, &sid); err != nil {
			return 0, err
		}
		if sid == prefix {
			return id, nil
		}
		ids, sids = append(ids, id), append(sids, sid)
	}
	switch len(ids) {
	case 0:
		return 0, fmt.Errorf("no session matches %q", prefix)
	case 1:
		return ids[0], nil
	}
	return 0, fmt.Errorf("session prefix %q is ambiguous: %s", prefix, strings.Join(sids, ", "))
}

// Read renders the turns of a session from seq-before to seq+after; a turn past 3000 characters
// is cut unless full.
func (x *Index) Read(ctx context.Context, session string, seq, before, after int, roles []string, full bool) (string, error) {
	id, err := x.resolve(ctx, session)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	var sid, harness string
	var project, cwd, title, started, ended sql.NullString
	var turns int
	if err := x.ro.QueryRowContext(ctx, `SELECT sid, harness, project, cwd, coalesce(title, first), started, ended, turns FROM session WHERE id = ?`, id).
		Scan(&sid, &harness, &project, &cwd, &title, &started, &ended, &turns); err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "# %s %s %s → %s, %d turns, cwd %s\n# %s\n", sid, harness, started.String, ended.String, turns, cwd.String, title.String)
	lo, hi := max(seq-before, 0), seq+after
	where, args := `session = ? AND seq BETWEEN ? AND ?`, []any{id, lo, hi}
	if len(roles) > 0 {
		where += ` AND role IN (` + strings.TrimSuffix(strings.Repeat("?,", len(roles)), ",") + `)`
		for _, r := range roles {
			args = append(args, r)
		}
	}
	rows, err := x.ro.QueryContext(ctx, `SELECT seq, role, coalesce(tool, ''), coalesce(at, ''), coalesce(prose, io, thinking, '')
		FROM turn WHERE `+where+` ORDER BY seq`, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cap := 3000
	if full {
		cap = 1 << 30
	}
	for rows.Next() {
		var n int
		var role, tool, at, text string
		if err := rows.Scan(&n, &role, &tool, &at, &text); err != nil {
			return "", err
		}
		if tool != "" {
			role += " " + tool
		}
		if len(text) > cap {
			text = clip(text, cap) + fmt.Sprintf(" [%d more bytes: read with full]", len(text)-cap)
		}
		fmt.Fprintf(&b, "\n--- #%d %s %s\n%s\n", n, role, at, text)
	}
	return b.String(), rows.Err()
}

var sqlStatement = regexp.MustCompile(`(?is)^\s*(select|with)\b`)

// SQL runs one read-only SELECT and renders up to limit rows as tab-separated text.
func (x *Index) SQL(ctx context.Context, q string, limit, width int) (string, error) {
	q = strings.TrimRight(strings.TrimSpace(q), ";")
	if !sqlStatement.MatchString(q) || strings.Contains(q, ";") {
		return "", errors.New("one SELECT or WITH statement only")
	}
	rows, err := x.ro.QueryContext(ctx, q)
	if err != nil {
		return "", fmt.Errorf("sql: %w", err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(strings.Join(cols, "\t") + "\n")
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	n := 0
	for rows.Next() {
		if n >= limit {
			fmt.Fprintf(&b, "… stopped at %d rows\n", limit)
			break
		}
		if err := rows.Scan(ptrs...); err != nil {
			return "", err
		}
		cells := make([]string, len(cols))
		for i, v := range vals {
			switch v := v.(type) {
			case nil:
			case []byte:
				cells[i] = clip(oneLine(string(v)), width)
			default:
				cells[i] = clip(oneLine(fmt.Sprint(v)), width)
			}
		}
		b.WriteString(strings.Join(cells, "\t") + "\n")
		n++
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("sql: %w", err)
	}
	return b.String(), nil
}

// SessionInfo is one session in a list.
type SessionInfo struct {
	Session, Harness, Project, Cwd, Title, Rel string
	Started, Ended                             time.Time
	Turns, Human                               int
}

// SessionByID is one session, hidden or not.
func (x *Index) SessionByID(ctx context.Context, sid string) (SessionInfo, error) {
	ss, err := x.sessions(ctx, "s.sid = ?", []any{sid}, 1)
	if err != nil {
		return SessionInfo{}, err
	}
	if len(ss) == 0 {
		return SessionInfo{}, fmt.Errorf("no session %s", sid)
	}
	return ss[0], nil
}

// Sessions lists visible sessions newest first; project "" lists every project.
func (x *Index) Sessions(ctx context.Context, project, harness string, limit int) ([]SessionInfo, error) {
	where, args := visible, []any{}
	if project != "" {
		where, args = where+" AND s.project = ?", append(args, project)
	}
	if harness != "" {
		where, args = where+" AND s.harness = ?", append(args, harness)
	}
	return x.sessions(ctx, where, args, limit)
}

func (x *Index) sessions(ctx context.Context, where string, args []any, limit int) ([]SessionInfo, error) {
	rows, err := x.ro.QueryContext(ctx, `SELECT s.sid, s.harness, coalesce(s.project, ''), coalesce(s.cwd, ''), coalesce(s.title, s.first, ''),
		s.rel, coalesce(s.started, ''), coalesce(s.ended, ''), s.turns, s.human FROM session s WHERE `+where+
		` ORDER BY s.ended DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionInfo
	for rows.Next() {
		var s SessionInfo
		var started, ended string
		if err := rows.Scan(&s.Session, &s.Harness, &s.Project, &s.Cwd, &s.Title, &s.Rel, &started, &ended, &s.Turns, &s.Human); err != nil {
			return nil, err
		}
		s.Started, _ = time.Parse(tsLayout, started)
		s.Ended, _ = time.Parse(tsLayout, ended)
		out = append(out, s)
	}
	return out, rows.Err()
}

// ── FTS query ───────────────────────────────────────────────────────────────

var (
	ftsBare  = regexp.MustCompile(`^[\p{L}\p{N}_*]+$`)
	ftsToken = regexp.MustCompile(`"[^"]*"|\S+`)
	ftsCol   = regexp.MustCompile(`^(prose|io|thinking|name|description|body):(.+)$`)
	nonWord  = regexp.MustCompile(`[^\p{L}\p{N}_]+`)
	ftsOps   = map[string]bool{"AND": true, "OR": true, "NOT": true, "NEAR": true, "(": true, ")": true}
)

// FTSQuery turns what a model or a person typed into FTS5 syntax: a token FTS5 would reject (a
// path, a dotted name, a hyphenated word) becomes a phrase, -word excludes, and --flag stays a
// literal. Operators, phrases and prefix* pass through.
func FTSQuery(q string) string {
	var pos, neg []string
	for _, tok := range ftsToken.FindAllString(q, -1) {
		if strings.HasPrefix(tok, `"`) || ftsOps[tok] {
			if tok != `""` {
				pos = append(pos, tok)
			}
			continue
		}
		negate := len(tok) > 1 && tok[0] == '-' && tok[1] != '-'
		if negate {
			tok = tok[1:]
		}
		col := ""
		if m := ftsCol.FindStringSubmatch(tok); m != nil {
			col, tok = m[1]+":", m[2]
		}
		if !ftsBare.MatchString(tok) {
			star := strings.HasSuffix(tok, "*")
			body := strings.TrimSpace(nonWord.ReplaceAllString(strings.TrimSuffix(tok, "*"), " "))
			if body == "" {
				continue
			}
			tok = `"` + body + `"`
			if star {
				tok += "*"
			}
		} else if strings.Trim(tok, "*") == "" {
			continue
		}
		if negate {
			neg = append(neg, col+tok)
		} else {
			pos = append(pos, col+tok)
		}
	}
	pos = slices.DeleteFunc(pos, func(s string) bool { return s == "" })
	for len(pos) > 0 && ftsOps[pos[len(pos)-1]] && pos[len(pos)-1] != ")" {
		pos = pos[:len(pos)-1]
	}
	for len(pos) > 0 && ftsOps[pos[0]] && pos[0] != "(" {
		pos = pos[1:]
	}
	if len(pos) == 0 {
		return ""
	}
	out := strings.Join(pos, " ")
	if len(neg) > 0 {
		out = "(" + out + ") NOT " + strings.Join(neg, " NOT ")
	}
	return out
}
