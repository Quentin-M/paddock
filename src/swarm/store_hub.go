package swarm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

type Uplink struct {
	LocalRoom  string   `json:"local_room"`
	Hub        string   `json:"hub"`
	QueenID    string   `json:"queen_id"`
	Agent      string   `json:"agent"`
	SessionID  string   `json:"session_id,omitempty"` // the agent session its peer messages are pushed to
	Repos      []string `json:"repos,omitempty"`
	Env        string   `json:"env,omitempty"`
	Branch     string   `json:"branch,omitempty"`
	Touching   []string `json:"touching,omitempty"`
	WatchRooms []string `json:"watch_rooms,omitempty"`
	WakeKinds  []string `json:"wake_kinds,omitempty"`
	Status     string   `json:"status"`
	Summary    string   `json:"summary,omitempty"`
	Active     bool     `json:"active"`
	LastHBAt   int64    `json:"last_hb_at,omitempty"`
	LastError  string   `json:"last_error,omitempty"`
	UpdatedAt  int64    `json:"updated_at"`
}

type HubPeer struct {
	Hub       string   `json:"hub"`
	QueenID   string   `json:"queen_id"`
	Owner     string   `json:"owner"`
	Repos     []string `json:"repos,omitempty"`
	Rooms     []string `json:"rooms,omitempty"`
	Branch    string   `json:"branch,omitempty"`
	Env       string   `json:"env,omitempty"`
	Summary   string   `json:"summary,omitempty"`
	Touching  []string `json:"touching,omitempty"`
	Status    string   `json:"status"`
	Harness   string   `json:"harness,omitempty"`
	Model     string   `json:"model,omitempty"`
	JoinedAt  string   `json:"joined_at,omitempty"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

type HubMessage struct {
	Hub   string            `json:"hub"`
	Room  string            `json:"room"`
	ID    int64             `json:"id"`
	From  string            `json:"from"`
	Owner string            `json:"owner"`
	To    []string          `json:"to,omitempty"`
	CC    []string          `json:"cc,omitempty"`
	Kind  string            `json:"kind"`
	Topic string            `json:"topic,omitempty"`
	Refs  map[string]string `json:"refs,omitempty"`
	Body  string            `json:"body"`
	TS    string            `json:"ts"`
}

type HubRoom struct {
	Hub      string `json:"hub"`
	Room     string `json:"room"`
	Queens   int    `json:"queens"`
	Messages int    `json:"messages"`
	LastID   int64  `json:"last_id"`
}

func (s *Store) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ensureRoomTx(ctx context.Context, tx *sql.Tx, name string) error {
	if !ValidName(name) {
		return fmt.Errorf("swarm: invalid room name %q", name)
	}
	now := s.nowMs()
	_, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO rooms(name, title, status, rolled_to, created_at, updated_at) VALUES(?, '', 'active', '', ?, ?)`,
		name, now, now)
	return err
}

func (s *Store) appendEventTx(ctx context.Context, tx *sql.Tx, source, room, kind string, data any) (int64, error) {
	payload := "{}"
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return 0, err
		}
		payload = string(b)
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO events(ts, source, room, kind, payload) VALUES(?, ?, ?, ?, ?)`,
		s.nowMs(), source, room, kind, payload)
	if err != nil {
		return 0, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if seq > MaxEvents && seq%500 == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE seq <= ?`, seq-MaxEvents); err != nil {
			return 0, err
		}
	}
	return seq, nil
}

func marshalStringSlice(in []string) string {
	if in == nil {
		return "[]"
	}
	b, _ := json.Marshal(in)
	return string(b)
}

func queryUplinksTx(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, where string, args ...any) ([]Uplink, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT local_room, hub, queen_id, agent, repos_json, env, branch, touching_json, watch_rooms_json, wake_kinds_json, status, summary, active, last_hb_at, last_error, updated_at, session_id
		FROM uplinks `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Uplink
	for rows.Next() {
		var u Uplink
		var reposJ, touchJ, watchJ, wakeJ string
		var active int
		if err := rows.Scan(&u.LocalRoom, &u.Hub, &u.QueenID, &u.Agent, &reposJ, &u.Env, &u.Branch,
			&touchJ, &watchJ, &wakeJ, &u.Status, &u.Summary, &active, &u.LastHBAt, &u.LastError, &u.UpdatedAt, &u.SessionID); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(reposJ), &u.Repos)
		_ = json.Unmarshal([]byte(touchJ), &u.Touching)
		_ = json.Unmarshal([]byte(watchJ), &u.WatchRooms)
		_ = json.Unmarshal([]byte(wakeJ), &u.WakeKinds)
		u.Active = active != 0
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) UpsertUplink(ctx context.Context, u Uplink) (Uplink, error) {
	if u.LocalRoom == "" {
		u.LocalRoom = DefaultRoom
	}
	if u.Hub == "" || u.QueenID == "" {
		return Uplink{}, errors.New("swarm: uplink requires hub and queen_id")
	}
	if u.Agent == "" {
		u.Agent = "coordinator"
	}
	if u.Status == "" {
		u.Status = "working"
	}
	u.Active = true
	u.UpdatedAt = s.nowMs()
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := s.ensureRoomTx(ctx, tx, u.LocalRoom); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO uplinks(local_room, hub, queen_id, agent, repos_json, env, branch, touching_json, watch_rooms_json, wake_kinds_json, status, summary, active, last_hb_at, last_error, updated_at, session_id)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
			ON CONFLICT(local_room, hub) DO UPDATE SET
				queen_id = excluded.queen_id,
				agent = excluded.agent,
				repos_json = excluded.repos_json,
				env = excluded.env,
				branch = excluded.branch,
				touching_json = excluded.touching_json,
				watch_rooms_json = excluded.watch_rooms_json,
				wake_kinds_json = excluded.wake_kinds_json,
				status = excluded.status,
				summary = excluded.summary,
				active = 1,
				last_error = '',
				updated_at = excluded.updated_at,
				session_id = excluded.session_id`,
			u.LocalRoom, u.Hub, u.QueenID, u.Agent,
			marshalStringSlice(u.Repos), u.Env, u.Branch,
			marshalStringSlice(u.Touching), marshalStringSlice(u.WatchRooms), marshalStringSlice(u.WakeKinds),
			u.Status, u.Summary, u.LastHBAt, u.LastError, u.UpdatedAt, u.SessionID)
		if err != nil {
			return err
		}
		_, err = s.appendEventTx(ctx, tx, u.Hub, u.LocalRoom, "uplink", u)
		return err
	})
	return u, err
}

func (s *Store) DetachUplink(ctx context.Context, localRoom, hub string) error {
	now := s.nowMs()
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if hub == "" {
			_, err = tx.ExecContext(ctx, `UPDATE uplinks SET active = 0, updated_at = ? WHERE local_room = ?`, now, localRoom)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE uplinks SET active = 0, updated_at = ? WHERE local_room = ? AND hub = ?`, now, localRoom, hub)
		}
		if err != nil {
			return err
		}
		src := hub
		if src == "" {
			src = "local"
		}
		_, err = s.appendEventTx(ctx, tx, src, localRoom, "uplink", map[string]any{
			"local_room": localRoom, "hub": hub, "active": false,
		})
		return err
	})
}

func (s *Store) GetUplinks(ctx context.Context, localRoom string) ([]Uplink, error) {
	return queryUplinksTx(ctx, s.db, `WHERE local_room = ? ORDER BY hub ASC`, localRoom)
}

func (s *Store) ActiveUplinks(ctx context.Context) ([]Uplink, error) {
	return queryUplinksTx(ctx, s.db, `WHERE active = 1 ORDER BY local_room ASC, hub ASC`)
}

func (s *Store) MarkUplinkHeartbeat(ctx context.Context, localRoom, hub, status, summary, lastErr string) error {
	now := s.nowMs()
	return s.inTx(ctx, func(tx *sql.Tx) error {
		hb := now
		if lastErr != "" {
			hb = 0
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE uplinks SET status = ?, summary = ?, last_error = ?,
			       last_hb_at = CASE WHEN ? > 0 THEN ? ELSE last_hb_at END,
			       updated_at = ?
			WHERE local_room = ? AND hub = ?`,
			status, summary, lastErr, hb, hb, now, localRoom, hub)
		if err != nil {
			return err
		}
		_, err = s.appendEventTx(ctx, tx, hub, localRoom, "uplink", map[string]any{
			"local_room": localRoom, "hub": hub, "status": status, "summary": summary, "last_error": lastErr,
		})
		return err
	})
}

func (s *Store) UpsertHubPeers(ctx context.Context, hub string, peers []HubPeer) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM hub_peers WHERE hub = ?`, hub); err != nil {
			return err
		}
		for _, p := range peers {
			p.Hub = hub
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO hub_peers(hub, queen_id, owner, repos_json, rooms_json, branch, env, summary, touching_json, status, harness, model, joined_at, updated_at)
				VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				hub, p.QueenID, p.Owner, marshalStringSlice(p.Repos), marshalStringSlice(p.Rooms),
				p.Branch, p.Env, p.Summary, marshalStringSlice(p.Touching), p.Status, p.Harness, p.Model, p.JoinedAt, p.UpdatedAt); err != nil {
				return err
			}
		}
		_, err := s.appendEventTx(ctx, tx, hub, "", "hub_peer", map[string]any{"hub": hub, "peers": peers})
		return err
	})
}

func listHubPeersTx(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, hub string) ([]HubPeer, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT hub, queen_id, owner, repos_json, rooms_json, branch, env, summary, touching_json, status, harness, model, joined_at, updated_at
		FROM hub_peers WHERE hub = ? ORDER BY queen_id ASC`, hub)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HubPeer{}
	for rows.Next() {
		var p HubPeer
		var reposJ, roomsJ, touchJ string
		if err := rows.Scan(&p.Hub, &p.QueenID, &p.Owner, &reposJ, &roomsJ, &p.Branch, &p.Env, &p.Summary, &touchJ, &p.Status, &p.Harness, &p.Model, &p.JoinedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(reposJ), &p.Repos)
		_ = json.Unmarshal([]byte(roomsJ), &p.Rooms)
		_ = json.Unmarshal([]byte(touchJ), &p.Touching)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) ListHubPeers(ctx context.Context, hub string) ([]HubPeer, error) {
	return listHubPeersTx(ctx, s.db, hub)
}

func scanHubMessages(rows *sql.Rows) ([]HubMessage, error) {
	out := []HubMessage{}
	for rows.Next() {
		var m HubMessage
		var toJ, ccJ, refsJ string
		if err := rows.Scan(&m.Hub, &m.Room, &m.ID, &m.From, &m.Owner, &toJ, &ccJ, &m.Kind, &m.Topic, &refsJ, &m.Body, &m.TS); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(toJ), &m.To)
		_ = json.Unmarshal([]byte(ccJ), &m.CC)
		_ = json.Unmarshal([]byte(refsJ), &m.Refs)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) InsertHubMessage(ctx context.Context, m HubMessage) (bool, error) {
	if m.Hub == "" || m.Room == "" || m.ID <= 0 {
		return false, errors.New("swarm: hub message requires hub, room, and positive id")
	}
	refs := m.Refs
	if refs == nil {
		refs = map[string]string{}
	}
	refsJ, _ := json.Marshal(refs)
	inserted := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO hub_messages(hub, room, id, sender, owner, to_json, cc_json, kind, topic, refs_json, body, ts)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			m.Hub, m.Room, m.ID, m.From, m.Owner, marshalStringSlice(m.To), marshalStringSlice(m.CC),
			m.Kind, m.Topic, string(refsJ), m.Body, m.TS)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			inserted = true
			if _, err := s.appendEventTx(ctx, tx, m.Hub, m.Room, "hub_message", m); err != nil {
				return err
			}
		}
		return nil
	})
	return inserted, err
}

func (s *Store) TailHubMessages(ctx context.Context, hub, room string, limit int) ([]HubMessage, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT hub, room, id, sender, owner, to_json, cc_json, kind, topic, refs_json, body, ts
		FROM (SELECT * FROM hub_messages WHERE hub = ? AND room = ? ORDER BY id DESC LIMIT ?)
		ORDER BY id ASC`, hub, room, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanHubMessages(rows)
}

func listHubRoomsTx(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, hub string) ([]HubRoom, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT hub, room, COUNT(*), COALESCE(MAX(id), 0)
		FROM hub_messages WHERE hub = ? GROUP BY hub, room ORDER BY room ASC`, hub)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HubRoom{}
	for rows.Next() {
		var r HubRoom
		if err := rows.Scan(&r.Hub, &r.Room, &r.Messages, &r.LastID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) ListHubRoomsCached(ctx context.Context, hub string) ([]HubRoom, error) {
	return listHubRoomsTx(ctx, s.db, hub)
}

func (s *Store) HubCursor(ctx context.Context, hub, room, agent string) (int64, error) {
	var lastID int64
	err := s.db.QueryRowContext(ctx,
		`SELECT last_id FROM hub_cursors WHERE hub = ? AND room = ? AND agent = ?`, hub, room, agent).Scan(&lastID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return lastID, err
}

func (s *Store) SetHubCursor(ctx context.Context, hub, room, agent string, lastID int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO hub_cursors(hub, room, agent, last_id) VALUES(?, ?, ?, ?)
			ON CONFLICT(hub, room, agent) DO UPDATE SET last_id = MAX(hub_cursors.last_id, excluded.last_id)`,
			hub, room, agent, lastID)
		return err
	})
}

// hubSyncCursor is the hub_cursors agent of the room watcher. Every message up to its last_id that the
// hub still had is stored; above it, ids may be missing until the stream catches up.
const hubSyncCursor = ""

// ReceiveHubMessage stores a message read from the room's stream, which arrives in id order, and
// moves the sync cursor to it.
func (s *Store) ReceiveHubMessage(ctx context.Context, m HubMessage) error {
	if _, err := s.InsertHubMessage(ctx, m); err != nil {
		return err
	}
	return s.SetHubCursor(ctx, m.Hub, m.Room, hubSyncCursor, m.ID)
}

// fetchUnreadHub reads up to the sync cursor only: a reader that moved past it would skip the
// messages the stream has yet to fill in.
func (s *Store) fetchUnreadHub(ctx context.Context, hub, room, agent, selfQueenID string, wakeKinds []string) (msgs []HubMessage, wake bool, maxID int64, err error) {
	cursor, err := s.HubCursor(ctx, hub, room, agent)
	if err != nil {
		return nil, false, 0, err
	}
	synced, err := s.HubCursor(ctx, hub, room, hubSyncCursor)
	if err != nil {
		return nil, false, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT hub, room, id, sender, owner, to_json, cc_json, kind, topic, refs_json, body, ts
		FROM hub_messages WHERE hub = ? AND room = ? AND id > ? AND id <= ? ORDER BY id ASC`, hub, room, cursor, synced)
	if err != nil {
		return nil, false, 0, err
	}
	defer rows.Close()
	all, err := scanHubMessages(rows)
	if err != nil {
		return nil, false, 0, err
	}
	maxID = cursor
	for _, m := range all {
		if m.ID > maxID {
			maxID = m.ID
		}
		if selfQueenID != "" && strings.EqualFold(m.From, selfQueenID) {
			continue
		}
		targeted := len(m.To) == 0 && len(m.CC) == 0
		if !targeted && selfQueenID != "" {
			targeted = slices.Contains(m.To, selfQueenID) || slices.Contains(m.CC, selfQueenID) || slices.Contains(m.To, "all")
		}
		if !targeted {
			continue
		}
		msgs = append(msgs, m)
		if len(wakeKinds) == 0 || slices.Contains(wakeKinds, m.Kind) || (selfQueenID != "" && slices.Contains(m.To, selfQueenID)) {
			wake = true
		}
	}
	return msgs, wake, maxID, nil
}
