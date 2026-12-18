package swarm

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

var DefaultWakeKinds = []string{"msg", "question", "verdict", "done", "stop", KindShutdown}

// KindShutdown is the room-wide lifecycle post only FinishRoom writes; it retires every member.
// A "done" post is an ordinary completion report and never retires anyone.
const KindShutdown = "shutdown"

const (
	ExitOK       = 0
	ExitTimeout  = 10
	ExitShutdown = 11
)

type Message struct {
	ID        int64  `json:"id"`
	Room      string `json:"room"`
	From      string `json:"from"`
	To        string `json:"to"`
	CC        string `json:"cc,omitempty"`
	Topic     string `json:"topic,omitempty"`
	Kind      string `json:"kind"`
	Urgent    bool   `json:"urgent,omitempty"`
	ReplyTo   int64  `json:"reply_to,omitempty"`
	SHA       string `json:"sha,omitempty"`
	Status    string `json:"status,omitempty"`
	Body      string `json:"body"`
	CreatedAt int64  `json:"created_at"`
}

type SendOpts struct {
	Room    string
	From    string
	To      string
	CC      string
	Topic   string
	Kind    string
	Urgent  bool
	ReplyTo int64
	SHA     string
	Status  string
	Body    string
	// TurnToken is the secret the host gave the turn posting this (SWARM_TURN_TOKEN). The post
	// then carries a proof of it, which the host checks before a verdict grades anything.
	TurnToken string
}

// Proof binds a post's content to a turn's token: HMAC-SHA256 over the fields a grade reads.
// The store is readable from every sandbox, so a copied proof cannot vouch for other content.
func Proof(token string, o SendOpts) string {
	mac := hmac.New(sha256.New, []byte(token))
	for _, f := range []string{o.Room, o.From, o.To, o.CC, o.Kind, o.Status, o.SHA, o.Body} {
		fmt.Fprintf(mac, "%d:%s;", len(f), f)
	}
	return hex.EncodeToString(mac.Sum(nil))
}

type ReadOpts struct {
	Room      string
	Agent     string
	Kinds     []string // if non-empty, only return these kinds (skip others)
	WakeKinds []string // kinds that trigger a wake (default DefaultWakeKinds)
	Timeout   time.Duration
}

func (s *Store) Send(ctx context.Context, opts SendOpts) (Message, error) {
	if opts.Kind == KindShutdown {
		return Message{}, fmt.Errorf("swarm: kind %q is reserved for paddock swarm done", KindShutdown)
	}
	return s.send(ctx, opts)
}

func (s *Store) send(ctx context.Context, opts SendOpts) (Message, error) {
	if opts.Room == "" {
		opts.Room = DefaultRoom
	}
	if !ValidName(opts.From) {
		return Message{}, fmt.Errorf("swarm: invalid sender %q", opts.From)
	}
	if len(opts.Body) > MaxBodySize {
		return Message{}, fmt.Errorf("swarm: message body exceeds %d bytes", MaxBodySize)
	}
	if opts.To == "" {
		opts.To = "all"
	}
	if opts.Kind == "" {
		opts.Kind = "msg"
	}
	if opts.Urgent {
		if opts.Kind == "fyi" || opts.Kind == "ack" {
			return Message{}, fmt.Errorf("swarm: --urgent cannot be used with kind %q", opts.Kind)
		}
		if slices.Contains(splitTokens(opts.To), "all") {
			return Message{}, errors.New("swarm: --urgent cannot be used with --to all")
		}
	}
	now := s.nowMs()
	proof := ""
	if opts.TurnToken != "" {
		proof = Proof(opts.TurnToken, opts)
	}
	urgentInt := 0
	if opts.Urgent {
		urgentInt = 1
	}
	var out Message
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := s.ensureRoomTx(ctx, tx, opts.Room); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO messages(room, sender, to_list, cc_list, topic, kind, urgent, reply_to, sha, status, body, proof, created_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			opts.Room, opts.From, opts.To, opts.CC, opts.Topic, opts.Kind, urgentInt, opts.ReplyTo, opts.SHA, opts.Status, opts.Body, proof, now)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE rooms SET updated_at = ? WHERE name = ?`, now, opts.Room); err != nil {
			return err
		}
		_, _ = tx.ExecContext(ctx, `UPDATE members SET last_seen = ? WHERE room = ? AND agent = ?`, now, opts.Room, opts.From)
		out = Message{
			ID: id, Room: opts.Room, From: opts.From, To: opts.To, CC: opts.CC,
			Topic: opts.Topic, Kind: opts.Kind, Urgent: opts.Urgent, ReplyTo: opts.ReplyTo,
			SHA: opts.SHA, Status: opts.Status, Body: opts.Body, CreatedAt: now,
		}
		_, err = s.appendEventTx(ctx, tx, "local", opts.Room, "message", out)
		return err
	})
	return out, err
}

func matchesTarget(list, agent, grp string) bool {
	for _, tok := range splitTokens(list) {
		if tok == "all" || tok == agent || tok == "@"+agent {
			return true
		}
		if grp != "" && tok == "@"+grp {
			return true
		}
	}
	return false
}

func isWakeKind(kind string, wakeKinds []string) bool {
	if kind == "fyi" || kind == "ack" {
		return false
	}
	if len(wakeKinds) == 0 {
		wakeKinds = DefaultWakeKinds
	}
	return slices.Contains(wakeKinds, kind)
}

func scanMessages(rows *sql.Rows) ([]Message, error) {
	var out []Message
	for rows.Next() {
		var m Message
		var urgent int
		if err := rows.Scan(&m.ID, &m.Room, &m.From, &m.To, &m.CC, &m.Topic, &m.Kind, &urgent, &m.ReplyTo, &m.SHA, &m.Status, &m.Body, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.Urgent = urgent != 0
		out = append(out, m)
	}
	return out, rows.Err()
}

const selectMsgCols = `SELECT id, room, sender, to_list, cc_list, topic, kind, urgent, reply_to, sha, status, body, created_at FROM messages`

// fetchUnread returns unread messages addressed to agent (in to_list or cc_list),
// whether any message is a waking message, whether a shutdown (room shutdown, or a stop addressed
// to agent) arrived, and the highest message id seen in the room.
func (s *Store) fetchUnread(ctx context.Context, opts ReadOpts) (delivered []Message, wake, shutdown bool, maxID int64, err error) {
	var cursor, urgentCursor int64
	var grp string
	err = s.db.QueryRowContext(ctx, `SELECT cursor, urgent_cursor, grp FROM members WHERE room = ? AND agent = ?`, opts.Room, opts.Agent).Scan(&cursor, &urgentCursor, &grp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, false, 0, fmt.Errorf("swarm: member %q not in room %q (run join first)", opts.Agent, opts.Room)
	}
	if err != nil {
		return nil, false, false, 0, err
	}

	rows, err := s.db.QueryContext(ctx, selectMsgCols+` WHERE room = ? AND id > ? ORDER BY id ASC`, opts.Room, cursor)
	if err != nil {
		return nil, false, false, 0, err
	}
	defer rows.Close()
	all, err := scanMessages(rows)
	if err != nil {
		return nil, false, false, 0, err
	}
	maxID = cursor
	for _, m := range all {
		if m.ID > maxID {
			maxID = m.ID
		}
		if m.From == opts.Agent {
			continue
		}
		inTo := matchesTarget(m.To, opts.Agent, grp)
		inCC := matchesTarget(m.CC, opts.Agent, grp)
		if m.Urgent && inTo && m.ID <= urgentCursor {
			continue
		}
		if !inTo && !inCC {
			continue
		}
		if len(opts.Kinds) > 0 && !slices.Contains(opts.Kinds, m.Kind) {
			continue
		}
		delivered = append(delivered, m)
		if inTo && isWakeKind(m.Kind, opts.WakeKinds) {
			wake = true
			if m.Kind == KindShutdown || m.Kind == "stop" {
				shutdown = true
			}
		}
	}
	return delivered, wake, shutdown, maxID, nil
}

// UrgentPending returns unread urgent messages directly addressed to agent that have not yet been
// consumed by a steer. Cc recipients and fyi/ack kinds never preempt.
func (s *Store) UrgentPending(ctx context.Context, room, agent string) ([]Message, error) {
	var cursor, urgentCursor int64
	var grp string
	err := s.db.QueryRowContext(ctx, `SELECT cursor, urgent_cursor, grp FROM members WHERE room = ? AND agent = ?`, room, agent).Scan(&cursor, &urgentCursor, &grp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("swarm: member %q not in room %q (run join first)", agent, room)
	}
	if err != nil {
		return nil, err
	}
	since := max(cursor, urgentCursor)
	rows, err := s.db.QueryContext(ctx, selectMsgCols+` WHERE room = ? AND id > ? AND urgent = 1 ORDER BY id ASC`, room, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	var out []Message
	for _, m := range all {
		if m.From == agent || m.Kind == "fyi" || m.Kind == "ack" {
			continue
		}
		if !matchesTarget(m.To, agent, grp) {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// MarkUrgent advances agent's urgent_cursor so already-steered urgent messages are not delivered
// again on the next wake while leaving normal messages above cursor untouched.
func (s *Store) MarkUrgent(ctx context.Context, room, agent string, id int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE members SET urgent_cursor = MAX(urgent_cursor, ?) WHERE room = ? AND agent = ?`,
		id, room, agent)
	return err
}

// Poll reads all unread messages addressed to agent, advances the cursor, and refreshes presence.
func (s *Store) Poll(ctx context.Context, opts ReadOpts) ([]Message, bool, error) {
	msgs, _, shutdown, maxID, err := s.fetchUnread(ctx, opts)
	if err != nil {
		return nil, false, err
	}
	now := s.nowMs()
	if _, err := s.db.ExecContext(ctx,
		`UPDATE members SET cursor = MAX(cursor, ?), last_seen = ? WHERE room = ? AND agent = ?`,
		maxID, now, opts.Room, opts.Agent); err != nil {
		return nil, false, err
	}
	return msgs, shutdown, nil
}

// Inbox peeks unread messages addressed to agent without advancing the cursor.
func (s *Store) Inbox(ctx context.Context, opts ReadOpts) ([]Message, error) {
	msgs, _, _, _, err := s.fetchUnread(ctx, opts)
	return msgs, err
}

// Wait blocks until a waking message arrives for agent, a shutdown (KindShutdown, or a stop for
// agent) arrives, or opts.Timeout expires. Returns (messages, exitCode, error) where exitCode is
// ExitOK (0), ExitTimeout (10), or ExitShutdown (11).
func (s *Store) Wait(ctx context.Context, opts ReadOpts) ([]Message, int, error) {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	interval := s.pollInterval
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	lastBeat := time.Time{}

	for {
		msgs, wake, shutdown, maxID, err := s.fetchUnread(ctx, opts)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, ExitTimeout, nil
			}
			return nil, 1, err
		}
		if wake {
			now := s.nowMs()
			if _, err := s.db.ExecContext(ctx,
				`UPDATE members SET cursor = MAX(cursor, ?), last_seen = ? WHERE room = ? AND agent = ?`,
				maxID, now, opts.Room, opts.Agent); err != nil {
				return nil, 1, err
			}
			if shutdown {
				return msgs, ExitShutdown, nil
			}
			return msgs, ExitOK, nil
		}
		if s.now().Sub(lastBeat) >= 30*time.Second {
			_ = s.TouchPresence(ctx, opts.Room, opts.Agent)
			lastBeat = s.now()
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				_ = s.TouchPresence(context.Background(), opts.Room, opts.Agent)
				return nil, ExitTimeout, nil
			}
			return nil, ExitTimeout, ctx.Err()
		case <-time.After(interval):
		}
	}
}

type WaitResult struct {
	Messages    []Message    `json:"messages,omitempty"`
	HubMessages []HubMessage `json:"hub_messages,omitempty"`
	Code        int          `json:"code"`
}

// WaitWithHubs blocks until a local waking message or (when includeHubs is true) a watched Overmind
// hub message arrives for any active uplink on opts.Room.
func (s *Store) WaitWithHubs(ctx context.Context, opts ReadOpts, includeHubs bool) (WaitResult, error) {
	if !includeHubs {
		msgs, code, err := s.Wait(ctx, opts)
		return WaitResult{Messages: msgs, Code: code}, err
	}
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	interval := s.pollInterval
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	lastBeat := time.Time{}
	for {
		msgs, wake, shutdown, maxID, err := s.fetchUnread(ctx, opts)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return WaitResult{Code: ExitTimeout}, nil
			}
			return WaitResult{Code: 1}, err
		}
		var hubMsgs []HubMessage
		hubWake := false
		if uplinks, uerr := s.GetUplinks(ctx, opts.Room); uerr == nil {
			for _, u := range uplinks {
				if !u.Active || (u.Agent != "" && u.Agent != opts.Agent) {
					continue
				}
				wk := u.WakeKinds
				if len(wk) == 0 {
					wk = opts.WakeKinds
				}
				consumer := u.LocalRoom + ":" + opts.Agent
				for _, rm := range u.WatchRooms {
					hms, hw, hmax, herr := s.fetchUnreadHub(ctx, u.Hub, rm, consumer, u.QueenID, wk)
					if herr != nil {
						continue
					}
					if hw {
						hubWake = true
						hubMsgs = append(hubMsgs, hms...)
						if hmax > 0 {
							_ = s.SetHubCursor(ctx, u.Hub, rm, consumer, hmax)
						}
					}
				}
			}
		}
		if wake || hubWake {
			if wake {
				now := s.nowMs()
				if _, err := s.db.ExecContext(ctx,
					`UPDATE members SET cursor = MAX(cursor, ?), last_seen = ? WHERE room = ? AND agent = ?`,
					maxID, now, opts.Room, opts.Agent); err != nil {
					return WaitResult{Code: 1}, err
				}
			}
			code := ExitOK
			if shutdown {
				code = ExitShutdown
			}
			return WaitResult{Messages: msgs, HubMessages: hubMsgs, Code: code}, nil
		}
		if s.now().Sub(lastBeat) >= 30*time.Second {
			_ = s.TouchPresence(ctx, opts.Room, opts.Agent)
			lastBeat = s.now()
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				_ = s.TouchPresence(context.Background(), opts.Room, opts.Agent)
				return WaitResult{Code: ExitTimeout}, nil
			}
			return WaitResult{Code: ExitTimeout}, ctx.Err()
		case <-time.After(interval):
		}
	}
}

func (s *Store) Tail(ctx context.Context, room string, n int) ([]Message, error) {
	if n <= 0 {
		n = 20
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, room, sender, to_list, cc_list, topic, kind, urgent, reply_to, sha, status, body, created_at
		FROM (SELECT * FROM messages WHERE room = ? ORDER BY id DESC LIMIT ?)
		ORDER BY id ASC`, room, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

func (s *Store) History(ctx context.Context, room string, n int) ([]Message, error) {
	if n <= 0 {
		n = 50
	}
	rows, err := s.db.QueryContext(ctx, selectMsgCols+` WHERE room = ? ORDER BY id ASC LIMIT ?`, room, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

func (s *Store) Thread(ctx context.Context, room string, msgID int64) ([]Message, error) {
	// Walk up to root of the reply chain.
	root := msgID
	for range 64 {
		var parent int64
		err := s.db.QueryRowContext(ctx, `SELECT reply_to FROM messages WHERE room = ? AND id = ?`, room, root).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("swarm: message %d not found in room %q", msgID, room)
		}
		if err != nil {
			return nil, err
		}
		if parent == 0 {
			break
		}
		root = parent
	}
	rows, err := s.db.QueryContext(ctx, `
		WITH RECURSIVE chain(id) AS (
			SELECT id FROM messages WHERE room = ? AND id = ?
			UNION ALL
			SELECT m.id FROM messages m JOIN chain c ON m.reply_to = c.id WHERE m.room = ?
		)
		`+selectMsgCols+` WHERE room = ? AND id IN (SELECT id FROM chain) ORDER BY id ASC`,
		room, root, room, room)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

func (s *Store) Search(ctx context.Context, room, term, agent string, useRegex bool, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 20
	}
	var re *regexp.Regexp
	if useRegex {
		var err error
		re, err = regexp.Compile(term)
		if err != nil {
			return nil, fmt.Errorf("swarm: invalid regex: %w", err)
		}
	}
	q := selectMsgCols + ` WHERE room = ?`
	args := []any{room}
	if agent != "" {
		q += ` AND sender = ?`
		args = append(args, agent)
	}
	q += ` ORDER BY id DESC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	lower := strings.ToLower(term)
	var out []Message
	for _, m := range all {
		hay := m.Topic + "\n" + m.Body
		hit := false
		if re != nil {
			hit = re.MatchString(hay)
		} else {
			hit = strings.Contains(strings.ToLower(hay), lower)
		}
		if hit {
			out = append(out, m)
			if len(out) >= limit {
				break
			}
		}
	}
	slices.Reverse(out)
	return out, nil
}

func FormatMessage(m Message) string {
	ts := time.UnixMilli(m.CreatedAt).Local().Format("15:04:05")
	var hdr strings.Builder
	fmt.Fprintf(&hdr, "#%d [%s] %s -> %s", m.ID, ts, m.From, m.To)
	if m.CC != "" {
		fmt.Fprintf(&hdr, " (cc %s)", m.CC)
	}
	fmt.Fprintf(&hdr, " [%s]", m.Kind)
	if m.Urgent {
		hdr.WriteString(" URGENT")
	}
	if m.Topic != "" {
		fmt.Fprintf(&hdr, " topic=%s", m.Topic)
	}
	if m.Status != "" {
		fmt.Fprintf(&hdr, " status=%s", m.Status)
	}
	if m.SHA != "" {
		fmt.Fprintf(&hdr, " sha=%s", m.SHA)
	}
	if m.ReplyTo > 0 {
		fmt.Fprintf(&hdr, " reply_to=#%d", m.ReplyTo)
	}
	return hdr.String() + "\n" + strings.TrimRight(m.Body, "\n") + "\n"
}
