package swarm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	DefaultRoom  = "main"
	PresenceTTL  = 3 * time.Minute
	MaxNotesSize = 16 * 1024
	MaxBodySize  = 1024 * 1024
	MaxNameLen   = 64
)

var validNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func ValidName(s string) bool {
	return len(s) > 0 && len(s) <= MaxNameLen && validNameRe.MatchString(s)
}

func Dir(state string) string { return filepath.Join(state, "swarm") }

func DBPath(state string) string { return filepath.Join(Dir(state), "swarm.db") }

func LogPath(state, room, agent string) string {
	return filepath.Join(Dir(state), "logs", room, agent+".log")
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS rooms (
	name       TEXT PRIMARY KEY,
	title      TEXT NOT NULL DEFAULT '',
	status     TEXT NOT NULL DEFAULT 'active',
	rolled_to  TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS members (
	room       TEXT NOT NULL,
	agent      TEXT NOT NULL,
	role       TEXT NOT NULL DEFAULT 'worker',
	grp        TEXT NOT NULL DEFAULT '',
	track      TEXT NOT NULL DEFAULT '',
	harness    TEXT NOT NULL DEFAULT '',
	model      TEXT NOT NULL DEFAULT '',
	workspace  TEXT NOT NULL DEFAULT '',
	brief      TEXT NOT NULL DEFAULT '',
	state      TEXT NOT NULL DEFAULT 'idle',
	doing      TEXT NOT NULL DEFAULT '',
	verified   INTEGER NOT NULL DEFAULT 0,
	cursor        INTEGER NOT NULL DEFAULT 0,
	urgent_cursor INTEGER NOT NULL DEFAULT 0,
	pid        INTEGER NOT NULL DEFAULT 0,
	session_id TEXT NOT NULL DEFAULT '',
	decision   TEXT NOT NULL DEFAULT '',
	notes      TEXT NOT NULL DEFAULT '',
	joined_at  INTEGER NOT NULL,
	last_seen  INTEGER NOT NULL,
	state_since INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (room, agent)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS messages (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	room       TEXT NOT NULL,
	sender     TEXT NOT NULL,
	to_list    TEXT NOT NULL DEFAULT 'all',
	cc_list    TEXT NOT NULL DEFAULT '',
	topic      TEXT NOT NULL DEFAULT '',
	kind       TEXT NOT NULL DEFAULT 'msg',
	urgent     INTEGER NOT NULL DEFAULT 0,
	reply_to   INTEGER NOT NULL DEFAULT 0,
	sha        TEXT NOT NULL DEFAULT '',
	status     TEXT NOT NULL DEFAULT '',
	body       TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_room_id ON messages(room, id);
CREATE INDEX IF NOT EXISTS idx_messages_room_reply ON messages(room, reply_to) WHERE reply_to > 0;

CREATE TABLE IF NOT EXISTS events (
	seq     INTEGER PRIMARY KEY AUTOINCREMENT,
	ts      INTEGER NOT NULL,
	source  TEXT NOT NULL,
	room    TEXT NOT NULL,
	kind    TEXT NOT NULL,
	payload TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS uplinks (
	local_room       TEXT NOT NULL,
	hub              TEXT NOT NULL,
	queen_id         TEXT NOT NULL,
	agent            TEXT NOT NULL DEFAULT 'coordinator',
	repos_json       TEXT NOT NULL DEFAULT '[]',
	env              TEXT NOT NULL DEFAULT '',
	branch           TEXT NOT NULL DEFAULT '',
	touching_json    TEXT NOT NULL DEFAULT '[]',
	watch_rooms_json TEXT NOT NULL DEFAULT '[]',
	wake_kinds_json  TEXT NOT NULL DEFAULT '[]',
	status           TEXT NOT NULL DEFAULT 'working',
	summary          TEXT NOT NULL DEFAULT '',
	active           INTEGER NOT NULL DEFAULT 1,
	last_hb_at       INTEGER NOT NULL DEFAULT 0,
	last_error       TEXT NOT NULL DEFAULT '',
	updated_at       INTEGER NOT NULL,
	session_id       TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (local_room, hub)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS hub_peers (
	hub           TEXT NOT NULL,
	queen_id      TEXT NOT NULL,
	owner         TEXT NOT NULL DEFAULT '',
	repos_json    TEXT NOT NULL DEFAULT '[]',
	rooms_json    TEXT NOT NULL DEFAULT '[]',
	branch        TEXT NOT NULL DEFAULT '',
	env           TEXT NOT NULL DEFAULT '',
	summary       TEXT NOT NULL DEFAULT '',
	touching_json TEXT NOT NULL DEFAULT '[]',
	status        TEXT NOT NULL DEFAULT '',
	harness       TEXT NOT NULL DEFAULT '',
	model         TEXT NOT NULL DEFAULT '',
	joined_at     TEXT NOT NULL DEFAULT '',
	updated_at    TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (hub, queen_id)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS hub_messages (
	hub       TEXT NOT NULL,
	room      TEXT NOT NULL,
	id        INTEGER NOT NULL,
	sender    TEXT NOT NULL,
	owner     TEXT NOT NULL DEFAULT '',
	to_json   TEXT NOT NULL DEFAULT '[]',
	cc_json   TEXT NOT NULL DEFAULT '[]',
	kind      TEXT NOT NULL DEFAULT 'fyi',
	topic     TEXT NOT NULL DEFAULT '',
	refs_json TEXT NOT NULL DEFAULT '{}',
	body      TEXT NOT NULL,
	ts        TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (hub, room, id)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS hub_cursors (
	hub     TEXT NOT NULL,
	room    TEXT NOT NULL,
	agent   TEXT NOT NULL,
	last_id INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (hub, room, agent)
) WITHOUT ROWID;
`

type Store struct {
	// Judge reads messages to spawned members; without one they are refused.
	Judge JudgeFunc

	db           *sql.DB
	state        string
	now          func() time.Time
	pollInterval time.Duration
	heartbeat    time.Duration // how often a busy worker loop refreshes its presence
}

func Open(state string) (*Store, error) {
	if err := os.MkdirAll(Dir(state), 0o700); err != nil {
		return nil, fmt.Errorf("swarm: %w", err)
	}
	path := DBPath(state)
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("swarm: %w", err)
	}
	db.SetMaxOpenConns(2)
	if err := createSchema(db, schemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("swarm %s: %w", path, err)
	}
	if err := migrateSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("swarm %s: %w", path, err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
			db.Close()
			return nil, fmt.Errorf("swarm: %w", err)
		}
	}
	return &Store{db: db, state: state, now: time.Now, pollInterval: 200 * time.Millisecond, heartbeat: PresenceTTL / 3}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// createSchema runs the DDL. The first opens of a new database race to switch it to WAL, which
// takes an exclusive lock that the busy timeout does not wait on: a loser retries for up to 5s.
func createSchema(db *sql.DB, ddl string) error {
	var err error
	for range 50 {
		if _, err = db.Exec(ddl); err == nil || !strings.Contains(err.Error(), "SQLITE_BUSY") {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return err
}

func migrateSchema(db *sql.DB) error {
	for _, m := range []struct{ table, col, ddl string }{
		{"members", "state_since", "INTEGER NOT NULL DEFAULT 0"},
		{"members", "urgent_cursor", "INTEGER NOT NULL DEFAULT 0"},
		{"members", "one_task", "INTEGER NOT NULL DEFAULT 0"},
		{"messages", "urgent", "INTEGER NOT NULL DEFAULT 0"},
		{"uplinks", "session_id", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := addColumn(db, m.table, m.col, m.ddl); err != nil {
			return err
		}
	}
	return nil
}

func addColumn(db *sql.DB, table, col, ddl string) error {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == col {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	err = createSchema(db, `ALTER TABLE `+table+` ADD COLUMN `+col+` `+ddl)
	if err != nil && strings.Contains(err.Error(), "duplicate column name") {
		return nil
	}
	return err
}

func (s *Store) StateDir() string { return s.state }

func (s *Store) nowMs() int64 { return s.now().UnixMilli() }

type Room struct {
	Name      string `json:"name"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	RolledTo  string `json:"rolled_to,omitempty"`
	Members   int    `json:"members"`
	Live      int    `json:"live,omitempty"` // members present now; LiveRooms only
	Messages  int    `json:"messages"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

type Member struct {
	Room       string `json:"room"`
	Agent      string `json:"agent"`
	Role       string `json:"role"`
	Group      string `json:"group,omitempty"`
	Track      string `json:"track,omitempty"`
	Harness    string `json:"harness,omitempty"`
	Model      string `json:"model,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
	Brief      string `json:"brief,omitempty"`
	State      string `json:"state"`
	Doing      string `json:"doing,omitempty"`
	Verified   bool   `json:"verified"`
	Cursor     int64  `json:"cursor"`
	PID        int    `json:"pid,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	JoinedAt   int64  `json:"joined_at"`
	LastSeen   int64  `json:"last_seen"`
	StateSince int64  `json:"state_since"`
}

type JoinOpts struct {
	// OneTask holds the member to one task: set by the worker loop for members it spawns.
	OneTask bool

	Room      string
	Agent     string
	Role      string
	Group     string
	Track     string
	Harness   string
	Model     string
	Workspace string
	Brief     string
	PID       int
	SessionID string
	Decision  string // the routing decision that picked its model
	Replay    bool
}

type MemberStats struct {
	Agent    string  `json:"agent"`
	Posts    int     `json:"posts"`
	Bytes    int     `json:"bytes"`
	Wakes    int     `json:"wakes"`
	AckShare float64 `json:"ack_share"`
}

func (s *Store) ensureRoom(ctx context.Context, name string) error {
	if !ValidName(name) {
		return fmt.Errorf("swarm: invalid room name %q", name)
	}
	now := s.nowMs()
	_, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO rooms(name, title, status, rolled_to, created_at, updated_at) VALUES(?, '', 'active', '', ?, ?)`,
		name, now, now)
	return err
}

// ResolveRoom follows any room roll chain (OLD -> NEW). Returns the resolved name and whether it moved.
func (s *Store) ResolveRoom(ctx context.Context, name string) (string, bool, error) {
	if name == "" {
		name = DefaultRoom
	}
	cur := name
	moved := false
	for range 16 {
		var next string
		err := s.db.QueryRowContext(ctx, `SELECT rolled_to FROM rooms WHERE name = ?`, cur).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) || next == "" {
			return cur, moved, nil
		}
		if err != nil {
			return "", false, err
		}
		cur = next
		moved = true
	}
	return "", false, fmt.Errorf("swarm: room roll cycle from %q", name)
}

func (s *Store) SetTitle(ctx context.Context, room, title string) error {
	if !ValidName(room) {
		return fmt.Errorf("swarm: invalid room name %q", room)
	}
	now := s.nowMs()
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO rooms(name, title, status, rolled_to, created_at, updated_at)
			VALUES(?, ?, 'active', '', ?, ?)
			ON CONFLICT(name) DO UPDATE SET title = excluded.title, updated_at = excluded.updated_at`,
			room, title, now, now); err != nil {
			return err
		}
		_, err := s.appendEventTx(ctx, tx, "local", room, "room", map[string]any{"name": room, "title": title, "status": "active"})
		return err
	})
}

func (s *Store) GetRoom(ctx context.Context, room string) (Room, error) {
	var r Room
	err := s.db.QueryRowContext(ctx, `
		SELECT r.name, r.title, r.status, r.rolled_to, r.created_at, r.updated_at,
		       (SELECT COUNT(*) FROM members m WHERE m.room = r.name),
		       (SELECT COUNT(*) FROM messages msg WHERE msg.room = r.name)
		FROM rooms r WHERE r.name = ?`, room).Scan(
		&r.Name, &r.Title, &r.Status, &r.RolledTo, &r.CreatedAt, &r.UpdatedAt, &r.Members, &r.Messages)
	if errors.Is(err, sql.ErrNoRows) {
		return Room{Name: room, Status: "active"}, nil
	}
	return r, err
}

func (s *Store) ListRooms(ctx context.Context, archived bool) ([]Room, error) {
	q := `
		SELECT r.name, r.title, r.status, r.rolled_to, r.created_at, r.updated_at,
		       (SELECT COUNT(*) FROM members m WHERE m.room = r.name),
		       (SELECT COUNT(*) FROM messages msg WHERE msg.room = r.name)
		FROM rooms r
		WHERE r.rolled_to = '' AND r.status ` + map[bool]string{true: `= 'archived'`, false: `!= 'archived'`}[archived] + `
		ORDER BY r.updated_at DESC`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Room
	for rows.Next() {
		var r Room
		if err := rows.Scan(&r.Name, &r.Title, &r.Status, &r.RolledTo, &r.CreatedAt, &r.UpdatedAt, &r.Members, &r.Messages); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LiveRooms are the rooms worth watching, newest activity first: not finished, archived or rolled
// away, with at least one member present (not retired, seen within PresenceTTL).
func (s *Store) LiveRooms(ctx context.Context) ([]Room, error) {
	cutoff := s.nowMs() - PresenceTTL.Milliseconds()
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.name, r.title, r.status, r.created_at, r.updated_at,
		       (SELECT COUNT(*) FROM members m WHERE m.room = r.name),
		       (SELECT COUNT(*) FROM members m WHERE m.room = r.name AND m.state != 'retired' AND m.last_seen >= ?) AS live,
		       (SELECT COUNT(*) FROM messages msg WHERE msg.room = r.name)
		FROM rooms r
		WHERE r.rolled_to = '' AND r.status = 'active' AND live > 0
		ORDER BY r.updated_at DESC, r.name`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Room
	for rows.Next() {
		var r Room
		if err := rows.Scan(&r.Name, &r.Title, &r.Status, &r.CreatedAt, &r.UpdatedAt, &r.Members, &r.Live, &r.Messages); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) ArchiveRoom(ctx context.Context, room string) error {
	now := s.nowMs()
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE rooms SET status = 'archived', updated_at = ? WHERE name = ?`, now, room)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("swarm: room %q not found", room)
		}
		_, err = s.appendEventTx(ctx, tx, "local", room, "room", map[string]any{"name": room, "status": "archived"})
		return err
	})
}

func (s *Store) UnarchiveRoom(ctx context.Context, room string) error {
	now := s.nowMs()
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE rooms SET status = 'active', updated_at = ? WHERE name = ? AND status = 'archived'`, now, room)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("swarm: archived room %q not found", room)
		}
		_, err = s.appendEventTx(ctx, tx, "local", room, "room", map[string]any{"name": room, "status": "active"})
		return err
	})
}

func (s *Store) ClearRoom(ctx context.Context, room string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		for _, stmt := range []string{
			`DELETE FROM messages WHERE room = ?`,
			`DELETE FROM members WHERE room = ?`,
			`DELETE FROM uplinks WHERE local_room = ?`,
			`DELETE FROM rooms WHERE name = ?`,
		} {
			if _, err := tx.ExecContext(ctx, stmt, room); err != nil {
				return err
			}
		}
		_, err := s.appendEventTx(ctx, tx, "local", room, "room", map[string]any{"name": room, "status": "cleared"})
		return err
	})
}

func (s *Store) RollRoom(ctx context.Context, oldRoom, newRoom string) error {
	if !ValidName(oldRoom) || !ValidName(newRoom) {
		return fmt.Errorf("swarm: invalid room name")
	}
	if oldRoom == newRoom {
		return fmt.Errorf("swarm: old and new room names are identical")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var title string
	if err := tx.QueryRowContext(ctx, `SELECT title FROM rooms WHERE name = ?`, oldRoom).Scan(&title); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("swarm: room %q not found", oldRoom)
		}
		return err
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM rooms WHERE name = ?`, newRoom).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return fmt.Errorf("swarm: room %q already exists", newRoom)
	}
	now := s.nowMs()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO rooms(name, title, status, rolled_to, created_at, updated_at) VALUES(?, ?, 'active', '', ?, ?)`,
		newRoom, title, now, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE rooms SET rolled_to = ?, status = 'archived', updated_at = ? WHERE name = ?`,
		newRoom, now, oldRoom); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO members(room, agent, role, grp, track, harness, model, workspace, brief, state, doing, verified, cursor, pid, session_id, decision, notes, joined_at, last_seen, state_since, one_task)
		SELECT ?, agent, role, grp, track, harness, model, workspace, brief, state, doing, verified, 0, pid, session_id, decision, notes, joined_at, last_seen, state_since, one_task
		FROM members WHERE room = ?`, newRoom, oldRoom); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Join(ctx context.Context, opts JoinOpts) (Member, error) {
	if opts.Room == "" {
		opts.Room = DefaultRoom
	}
	if !ValidName(opts.Room) {
		return Member{}, fmt.Errorf("swarm: invalid room name %q", opts.Room)
	}
	if !ValidName(opts.Agent) {
		return Member{}, fmt.Errorf("swarm: invalid agent id %q", opts.Agent)
	}
	if opts.Role == "" {
		opts.Role = "worker"
	}
	var out Member
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := s.ensureRoomTx(ctx, tx, opts.Room); err != nil {
			return err
		}
		var cursor int64
		if !opts.Replay {
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages WHERE room = ?`, opts.Room).Scan(&cursor); err != nil {
				return err
			}
		}
		now := s.nowMs()
		_, err := tx.ExecContext(ctx, `
			INSERT INTO members(room, agent, role, grp, track, harness, model, workspace, brief, state, doing, verified, cursor, pid, session_id, decision, notes, joined_at, last_seen, state_since)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, 'idle', '', 0, ?, ?, ?, ?, '', ?, ?, ?)
			ON CONFLICT(room, agent) DO UPDATE SET
				role       = COALESCE(NULLIF(excluded.role, ''), members.role),
				grp        = COALESCE(NULLIF(excluded.grp, ''), members.grp),
				track      = COALESCE(NULLIF(excluded.track, ''), members.track),
				harness    = COALESCE(NULLIF(excluded.harness, ''), members.harness),
				model      = COALESCE(NULLIF(excluded.model, ''), members.model),
				workspace  = COALESCE(NULLIF(excluded.workspace, ''), members.workspace),
				brief      = COALESCE(NULLIF(excluded.brief, ''), members.brief),
				pid        = CASE WHEN excluded.pid > 0 THEN excluded.pid ELSE members.pid END,
				session_id = COALESCE(NULLIF(excluded.session_id, ''), members.session_id),
				decision   = COALESCE(NULLIF(excluded.decision, ''), members.decision),
				state       = CASE WHEN members.state IN ('retired', 'gone') THEN 'idle' ELSE members.state END,
				state_since = CASE WHEN members.state IN ('retired', 'gone') THEN excluded.state_since ELSE members.state_since END,
				last_seen   = excluded.last_seen`,
			opts.Room, opts.Agent, opts.Role, opts.Group, opts.Track, opts.Harness, opts.Model,
			opts.Workspace, opts.Brief, cursor, opts.PID, opts.SessionID, opts.Decision, now, now, now)
		if err != nil {
			return err
		}
		if opts.OneTask {
			if _, err := tx.ExecContext(ctx, `UPDATE members SET one_task = 1 WHERE room = ? AND agent = ?`, opts.Room, opts.Agent); err != nil {
				return err
			}
		}
		var verified int
		if err := tx.QueryRowContext(ctx, `
			SELECT room, agent, role, grp, track, harness, model, workspace, brief, state, doing, verified, cursor, pid, session_id, joined_at, last_seen, state_since
			FROM members WHERE room = ? AND agent = ?`, opts.Room, opts.Agent).Scan(
			&out.Room, &out.Agent, &out.Role, &out.Group, &out.Track, &out.Harness, &out.Model, &out.Workspace, &out.Brief,
			&out.State, &out.Doing, &verified, &out.Cursor, &out.PID, &out.SessionID, &out.JoinedAt, &out.LastSeen, &out.StateSince); err != nil {
			return err
		}
		out.Verified = verified != 0
		out.State = s.effectiveState(out)
		_, err = s.appendEventTx(ctx, tx, "local", opts.Room, "member", out)
		return err
	})
	return out, err
}

// RetryOf is the pick agent ran on, for the worker that takes its failed task over.
func (s *Store) RetryOf(ctx context.Context, room, agent string) (Retry, error) {
	r := Retry{Agent: agent}
	err := s.db.QueryRowContext(ctx, `SELECT model, decision, doing = ? FROM members WHERE room = ? AND agent = ?`, turnFailed, room, agent).Scan(&r.Model, &r.Decision, &r.Crashed)
	if err != nil {
		return Retry{}, fmt.Errorf("swarm spawn: --retry-of %s: no such member in %s: %w", agent, room, err)
	}
	return r, nil
}

func (s *Store) GetMember(ctx context.Context, room, agent string) (Member, error) {
	var m Member
	var verified int
	err := s.db.QueryRowContext(ctx, `
		SELECT room, agent, role, grp, track, harness, model, workspace, brief, state, doing, verified, cursor, pid, session_id, joined_at, last_seen, state_since
		FROM members WHERE room = ? AND agent = ?`, room, agent).Scan(
		&m.Room, &m.Agent, &m.Role, &m.Group, &m.Track, &m.Harness, &m.Model, &m.Workspace, &m.Brief,
		&m.State, &m.Doing, &verified, &m.Cursor, &m.PID, &m.SessionID, &m.JoinedAt, &m.LastSeen, &m.StateSince)
	if err != nil {
		return Member{}, err
	}
	m.Verified = verified != 0
	m.State = s.effectiveState(m)
	return m, nil
}

func (s *Store) effectiveState(m Member) string {
	if m.State == "retired" {
		return "retired"
	}
	if s.nowMs()-m.LastSeen > PresenceTTL.Milliseconds() {
		return "gone"
	}
	return m.State
}

func (s *Store) SetState(ctx context.Context, room, agent, state, doing string) error {
	now := s.nowMs()
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if err := s.ensureRoomTx(ctx, tx, room); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE members SET state_since = CASE WHEN state = ? THEN state_since ELSE ? END, state = ?, doing = ?, last_seen = ? WHERE room = ? AND agent = ?`,
			state, now, state, doing, now, room, agent)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("swarm: member %q not in room %q (run join first)", agent, room)
		}
		_, err = s.appendEventTx(ctx, tx, "local", room, "member", map[string]any{
			"room": room, "agent": agent, "state": state, "doing": doing, "last_seen": now,
		})
		return err
	})
}

func (s *Store) TouchPresence(ctx context.Context, room, agent string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE members SET last_seen = ? WHERE room = ? AND agent = ?`,
		s.nowMs(), room, agent)
	return err
}

func (s *Store) SetSessionID(ctx context.Context, room, agent, sid string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE members SET session_id = ?, last_seen = ? WHERE room = ? AND agent = ?`,
		sid, s.nowMs(), room, agent)
	return err
}

// Verify marks a member's track verified. It grades nothing: the coordinator is an agent, and only
// verdicts grade routed picks.
func (s *Store) Verify(ctx context.Context, room, agent string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE members SET verified = 1 WHERE room = ? AND agent = ?`, room, agent)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("swarm: member %q not in room %q", agent, room)
		}
		_, err = s.appendEventTx(ctx, tx, "local", room, "member", map[string]any{
			"room": room, "agent": agent, "verified": true,
		})
		return err
	})
}

func (s *Store) Roster(ctx context.Context, room string) ([]Member, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT room, agent, role, grp, track, harness, model, workspace, brief, state, doing, verified, cursor, pid, session_id, joined_at, last_seen, state_since
		FROM members WHERE room = ?
		ORDER BY CASE role WHEN 'coordinator' THEN 0 WHEN 'verifier' THEN 2 WHEN 'verifier-lite' THEN 2 ELSE 1 END, joined_at ASC`, room)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		var verified int
		if err := rows.Scan(
			&m.Room, &m.Agent, &m.Role, &m.Group, &m.Track, &m.Harness, &m.Model, &m.Workspace, &m.Brief,
			&m.State, &m.Doing, &verified, &m.Cursor, &m.PID, &m.SessionID, &m.JoinedAt, &m.LastSeen, &m.StateSince); err != nil {
			return nil, err
		}
		m.Verified = verified != 0
		m.State = s.effectiveState(m)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) Notes(ctx context.Context, room, agent string) (string, error) {
	var notes string
	err := s.db.QueryRowContext(ctx, `SELECT notes FROM members WHERE room = ? AND agent = ?`, room, agent).Scan(&notes)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("swarm: member %q not in room %q", agent, room)
	}
	return notes, err
}

func (s *Store) SetNotes(ctx context.Context, room, agent, notes string) error {
	if len(notes) > MaxNotesSize {
		return fmt.Errorf("swarm: notes exceed %d bytes", MaxNotesSize)
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE members SET notes = ?, last_seen = ? WHERE room = ? AND agent = ?`,
			notes, s.nowMs(), room, agent)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("swarm: member %q not in room %q", agent, room)
		}
		_, err = s.appendEventTx(ctx, tx, "local", room, "member", map[string]any{
			"room": room, "agent": agent, "notes_updated": true,
		})
		return err
	})
}

// FinishRoom posts the room-wide shutdown that retires every member, then marks the room finished.
func (s *Store) FinishRoom(ctx context.Context, room, from, body string) (Message, error) {
	msg, err := s.send(ctx, SendOpts{Room: room, From: from, To: "all", Kind: KindShutdown, Body: body})
	if err != nil {
		return Message{}, err
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE rooms SET status = 'finished', updated_at = ? WHERE name = ?`, s.nowMs(), msg.Room); err != nil {
			return err
		}
		_, err := s.appendEventTx(ctx, tx, "local", msg.Room, "room", map[string]any{"name": msg.Room, "status": "finished"})
		return err
	})
	return msg, err
}

func (s *Store) Stats(ctx context.Context, room string, since time.Duration) ([]MemberStats, error) {
	cutoff := int64(0)
	if since > 0 {
		cutoff = s.now().Add(-since).UnixMilli()
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT sender, kind, to_list, LENGTH(body)
		FROM messages WHERE room = ? AND created_at >= ?`, room, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byAgent := map[string]*MemberStats{}
	acks := map[string]int{}
	for rows.Next() {
		var sender, kind, toList string
		var nbytes int
		if err := rows.Scan(&sender, &kind, &toList, &nbytes); err != nil {
			return nil, err
		}
		st := byAgent[sender]
		if st == nil {
			st = &MemberStats{Agent: sender}
			byAgent[sender] = st
		}
		st.Posts++
		st.Bytes += nbytes
		if kind == "ack" || kind == "fyi" {
			acks[sender]++
		} else if toList != "" {
			st.Wakes += len(splitTokens(toList))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]MemberStats, 0, len(byAgent))
	for _, st := range byAgent {
		if st.Posts > 0 {
			st.AckShare = float64(acks[st.Agent]) / float64(st.Posts)
		}
		out = append(out, *st)
	}
	return out, nil
}

func splitTokens(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}
