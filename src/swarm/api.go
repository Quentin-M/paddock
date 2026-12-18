package swarm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"
)

const MaxEvents = 10000

type Event struct {
	Seq    int64           `json:"seq"`
	TS     int64           `json:"ts"`
	Source string          `json:"source"`
	Room   string          `json:"room,omitempty"`
	Type   string          `json:"type"`
	Data   json.RawMessage `json:"data,omitempty"`
}

type BroodSnapshot struct {
	Room     Room             `json:"room"`
	Members  []Member         `json:"members"`
	Unread   map[string]int   `json:"unread"`
	Usage    map[string]Usage `json:"usage,omitempty"`
	Spawns   []SpawnRequest   `json:"spawns"`
	Messages []Message        `json:"messages"`
	Uplinks  []Uplink         `json:"uplinks,omitempty"`
}

type HubSnapshot struct {
	Name     string       `json:"name"`
	Peers    []HubPeer    `json:"peers"`
	Rooms    []HubRoom    `json:"rooms"`
	Messages []HubMessage `json:"messages,omitempty"`
}

type Snapshot struct {
	Seq    int64           `json:"seq"`
	TS     int64           `json:"ts"`
	Broods []BroodSnapshot `json:"broods"`
	Hubs   []HubSnapshot   `json:"hubs,omitempty"`
}

type SnapshotOpts struct {
	Room     string
	All      bool
	MsgLimit int
}

type EventsOpts struct {
	Since  int64
	Room   string
	Source string
	Follow bool
}

// LoadSnapshot reads a consistent snapshot and its event watermark inside one WAL read transaction.
func (s *Store) LoadSnapshot(ctx context.Context, opts SnapshotOpts, meter Meter) (Snapshot, error) {
	if opts.MsgLimit <= 0 {
		opts.MsgLimit = 50
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Snapshot{}, err
	}
	defer tx.Rollback()

	snap := Snapshot{
		TS:     s.nowMs(),
		Broods: []BroodSnapshot{},
	}
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&snap.Seq); err != nil {
		return Snapshot{}, err
	}

	var rooms []Room
	if opts.All || opts.Room == "" {
		rows, err := tx.QueryContext(ctx, `
			SELECT r.name, r.title, r.status, r.rolled_to, r.created_at, r.updated_at,
			       (SELECT COUNT(*) FROM members m WHERE m.room = r.name),
			       (SELECT COUNT(*) FROM messages msg WHERE msg.room = r.name)
			FROM rooms r
			WHERE r.rolled_to = '' AND r.status != 'archived'
			ORDER BY r.updated_at DESC`)
		if err != nil {
			return Snapshot{}, err
		}
		for rows.Next() {
			var r Room
			if err := rows.Scan(&r.Name, &r.Title, &r.Status, &r.RolledTo, &r.CreatedAt, &r.UpdatedAt, &r.Members, &r.Messages); err != nil {
				rows.Close()
				return Snapshot{}, err
			}
			rooms = append(rooms, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return Snapshot{}, err
		}
		rows.Close()
	} else {
		var r Room
		err := tx.QueryRowContext(ctx, `
			SELECT r.name, r.title, r.status, r.rolled_to, r.created_at, r.updated_at,
			       (SELECT COUNT(*) FROM members m WHERE m.room = r.name),
			       (SELECT COUNT(*) FROM messages msg WHERE msg.room = r.name)
			FROM rooms r WHERE r.name = ?`, opts.Room).Scan(
			&r.Name, &r.Title, &r.Status, &r.RolledTo, &r.CreatedAt, &r.UpdatedAt, &r.Members, &r.Messages)
		if errors.Is(err, sql.ErrNoRows) {
			r = Room{Name: opts.Room, Status: "active"}
		} else if err != nil {
			return Snapshot{}, err
		}
		rooms = []Room{r}
	}

	for _, r := range rooms {
		b := BroodSnapshot{
			Room:     r,
			Members:  []Member{},
			Unread:   map[string]int{},
			Usage:    map[string]Usage{},
			Spawns:   []SpawnRequest{},
			Messages: []Message{},
		}
		mRows, err := tx.QueryContext(ctx, `
			SELECT room, agent, role, grp, track, harness, model, workspace, brief, state, doing, verified, cursor, urgent_cursor, pid, session_id, joined_at, last_seen, state_since
			FROM members WHERE room = ?
			ORDER BY CASE role WHEN 'coordinator' THEN 0 WHEN 'verifier' THEN 2 WHEN 'verifier-lite' THEN 2 ELSE 1 END, joined_at ASC`, r.Name)
		if err != nil {
			return Snapshot{}, err
		}
		type memberCursors struct {
			member       Member
			urgentCursor int64
		}
		var mcs []memberCursors
		for mRows.Next() {
			var mc memberCursors
			var verified int
			if err := mRows.Scan(
				&mc.member.Room, &mc.member.Agent, &mc.member.Role, &mc.member.Group, &mc.member.Track,
				&mc.member.Harness, &mc.member.Model, &mc.member.Workspace, &mc.member.Brief,
				&mc.member.State, &mc.member.Doing, &verified, &mc.member.Cursor, &mc.urgentCursor,
				&mc.member.PID, &mc.member.SessionID, &mc.member.JoinedAt, &mc.member.LastSeen, &mc.member.StateSince); err != nil {
				mRows.Close()
				return Snapshot{}, err
			}
			mc.member.Verified = verified != 0
			mc.member.State = s.effectiveState(mc.member)
			b.Members = append(b.Members, mc.member)
			mcs = append(mcs, mc)
		}
		mRows.Close()

		msgRows, err := tx.QueryContext(ctx, `
			SELECT id, room, sender, to_list, cc_list, topic, kind, urgent, reply_to, sha, status, body, created_at
			FROM (SELECT * FROM messages WHERE room = ? ORDER BY id DESC LIMIT ?)
			ORDER BY id ASC`, r.Name, opts.MsgLimit)
		if err != nil {
			return Snapshot{}, err
		}
		b.Messages, err = scanMessages(msgRows)
		msgRows.Close()
		if err != nil {
			return Snapshot{}, err
		}

		for _, mc := range mcs {
			unreadRows, err := tx.QueryContext(ctx, selectMsgCols+` WHERE room = ? AND id > ? ORDER BY id ASC`, r.Name, mc.member.Cursor)
			if err != nil {
				return Snapshot{}, err
			}
			allUnread, err := scanMessages(unreadRows)
			unreadRows.Close()
			if err != nil {
				return Snapshot{}, err
			}
			cnt := 0
			for _, msg := range allUnread {
				if msg.From == mc.member.Agent {
					continue
				}
				inTo := matchesTarget(msg.To, mc.member.Agent, mc.member.Group)
				inCC := matchesTarget(msg.CC, mc.member.Agent, mc.member.Group)
				if msg.Urgent && inTo && msg.ID <= mc.urgentCursor {
					continue
				}
				if inTo || inCC {
					cnt++
				}
			}
			b.Unread[mc.member.Agent] = cnt
			if meter != nil && mc.member.SessionID != "" {
				if u, ok := meter(mc.member.Harness, mc.member.SessionID); ok {
					b.Usage[mc.member.Agent] = u
				}
			}
		}

		spRows, err := tx.QueryContext(ctx, `
			SELECT id, room, agent, role, grp, track, harness, model, workspace, brief, base_ref, launcher_pid, status, worker_pid, log_path, error
			FROM spawn_requests WHERE room = ? ORDER BY id DESC LIMIT 50`, r.Name)
		if err != nil {
			return Snapshot{}, err
		}
		for spRows.Next() {
			var sp SpawnRequest
			if err := spRows.Scan(&sp.ID, &sp.Room, &sp.Agent, &sp.Role, &sp.Group, &sp.Track, &sp.Harness, &sp.Model,
				&sp.Workspace, &sp.Brief, &sp.BaseRef, &sp.LauncherPID, &sp.Status, &sp.WorkerPID, &sp.LogPath, &sp.Error); err != nil {
				spRows.Close()
				return Snapshot{}, err
			}
			b.Spawns = append(b.Spawns, sp)
		}
		spRows.Close()

		uplinks, err := queryUplinksTx(ctx, tx, `WHERE local_room = ? ORDER BY hub ASC`, r.Name)
		if err != nil {
			return Snapshot{}, err
		}
		b.Uplinks = uplinks
		snap.Broods = append(snap.Broods, b)
	}

	hubNames := map[string]struct{}{}
	for _, q := range []string{
		`SELECT DISTINCT hub FROM uplinks`,
		`SELECT DISTINCT hub FROM hub_peers`,
		`SELECT DISTINCT hub FROM hub_messages`,
	} {
		rows, err := tx.QueryContext(ctx, q)
		if err != nil {
			return Snapshot{}, err
		}
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err == nil && h != "" {
				hubNames[h] = struct{}{}
			}
		}
		rows.Close()
	}
	var sortedHubs []string
	for h := range hubNames {
		sortedHubs = append(sortedHubs, h)
	}
	sort.Strings(sortedHubs)

	for _, h := range sortedHubs {
		peers, err := listHubPeersTx(ctx, tx, h)
		if err != nil {
			return Snapshot{}, err
		}
		hrooms, err := listHubRoomsTx(ctx, tx, h)
		if err != nil {
			return Snapshot{}, err
		}
		hmRows, err := tx.QueryContext(ctx, `
			SELECT hub, room, id, sender, owner, to_json, cc_json, kind, topic, refs_json, body, ts
			FROM hub_messages WHERE hub = ? ORDER BY id DESC LIMIT ?`, h, opts.MsgLimit)
		if err != nil {
			return Snapshot{}, err
		}
		hms, err := scanHubMessages(hmRows)
		hmRows.Close()
		if err != nil {
			return Snapshot{}, err
		}
		for i, j := 0, len(hms)-1; i < j; i, j = i+1, j-1 {
			hms[i], hms[j] = hms[j], hms[i]
		}
		snap.Hubs = append(snap.Hubs, HubSnapshot{
			Name:     h,
			Peers:    peers,
			Rooms:    hrooms,
			Messages: hms,
		})
	}

	return snap, nil
}

// StreamEvents emits events strictly after opts.Since. If opts.Since is behind the retained window,
// it emits a single "resync" event at the current watermark so callers re-run LoadSnapshot.
func (s *Store) StreamEvents(ctx context.Context, opts EventsOpts, emit func(Event) error) error {
	since := opts.Since
	filterHub, filterRoom := ParseRoomAddr(opts.Room)
	filterSource := opts.Source
	if filterHub != "" && filterSource == "" {
		filterSource = filterHub
	}

	var minSeq, maxSeq int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(seq), 0), COALESCE(MAX(seq), 0) FROM events`).Scan(&minSeq, &maxSeq); err != nil {
		return err
	}
	if since > 0 && minSeq > 0 && since < minSeq-1 {
		if err := emit(Event{Seq: maxSeq, TS: s.nowMs(), Source: "local", Type: "resync"}); err != nil {
			return err
		}
		since = maxSeq
	}

	interval := s.pollInterval
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}

	for {
		rows, err := s.db.QueryContext(ctx, `
			SELECT seq, ts, source, room, kind, payload
			FROM events WHERE seq > ? ORDER BY seq ASC LIMIT 500`, since)
		if err != nil {
			return err
		}
		count := 0
		for rows.Next() {
			var ev Event
			var payload string
			if err := rows.Scan(&ev.Seq, &ev.TS, &ev.Source, &ev.Room, &ev.Type, &payload); err != nil {
				rows.Close()
				return err
			}
			since = ev.Seq
			count++
			if filterSource != "" && ev.Source != filterSource {
				continue
			}
			if filterRoom != "" && ev.Room != filterRoom {
				continue
			}
			if payload != "" {
				ev.Data = json.RawMessage(payload)
			}
			if err := emit(ev); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		if count == 500 {
			continue
		}
		if !opts.Follow {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}
