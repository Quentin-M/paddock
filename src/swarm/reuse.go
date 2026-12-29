package swarm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

// ColdAfter is the provider's short prompt-cache lifetime. A member idle this long is never woken:
// its next turn would pay for its whole context again.
const ColdAfter = 5 * time.Minute

// ErrReuse is a send refused because it would reuse a spawned member.
var ErrReuse = errors.New("swarm: one agent, one task")

// JudgeFunc reports whether message asks the member for work outside its brief.
type JudgeFunc func(ctx context.Context, brief, message string) (newTask bool, err error)

// checkReuse refuses a waking message to a spawned member that finished, went cold, or would take on
// a new task. Members joined by hand are peers, and members spawned before the rule keep the one they
// were briefed under: neither is checked.
func (s *Store) checkReuse(ctx context.Context, opts SendOpts) error {
	if !isWakeKind(opts.Kind, nil) || opts.Kind == "stop" || opts.Kind == "system" || opts.Kind == KindShutdown {
		return nil
	}
	roster, err := s.Roster(ctx, opts.Room)
	if err != nil {
		return err
	}
	held, err := s.oneTaskMembers(ctx, opts.Room)
	if err != nil {
		return err
	}
	targets := splitTokens(opts.To)
	for _, m := range roster {
		if !held[m.Agent] || m.Agent == opts.From || !matchesTarget(opts.To, m.Agent, m.Group) {
			continue
		}
		fresh := "Spawn a fresh member under a new id with a standalone brief."
		if !slices.Contains(targets, m.Agent) && !slices.Contains(targets, "@"+m.Agent) {
			return fmt.Errorf("%w: a broadcast reaches members on unrelated tasks; address %s by its id", ErrReuse, m.Agent)
		}
		if m.State == "retired" || m.State == "gone" {
			return fmt.Errorf("%w: %s finished and takes no more messages. %s", ErrReuse, m.Agent, fresh)
		}
		if m.State != "working" && s.nowMs()-m.StateSince >= ColdAfter.Milliseconds() {
			return fmt.Errorf("%w: %s has been idle over %s and its context is cold. %s", ErrReuse, m.Agent, ColdAfter, fresh)
		}
		if s.Judge == nil {
			return fmt.Errorf("%w: no judge to check this message against %s's task", ErrReuse, m.Agent)
		}
		brief := m.Track
		if m.Brief != "" {
			data, err := os.ReadFile(m.Brief)
			if err != nil {
				return fmt.Errorf("%w: cannot read %s's brief: %w", ErrReuse, m.Agent, err)
			}
			brief = strings.TrimSpace(m.Track + "\n" + string(data))
		}
		newTask, err := s.Judge(ctx, brief, opts.Body)
		if err != nil {
			return fmt.Errorf("%w: could not check that this stays within %s's task, so it was not sent: %w", ErrReuse, m.Agent, err)
		}
		if newTask {
			return fmt.Errorf("%w: this asks %s for work outside its brief. %s", ErrReuse, m.Agent, fresh)
		}
	}
	return nil
}

func (s *Store) oneTaskMembers(ctx context.Context, room string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent FROM members WHERE room = ? AND one_task = 1`, room)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var agent string
		if err := rows.Scan(&agent); err != nil {
			return nil, err
		}
		out[agent] = true
	}
	return out, rows.Err()
}

// awaitsAnswer reports whether a question agent posted after message id is still open: nothing from
// anyone it asked has been read since.
func (s *Store) awaitsAnswer(ctx context.Context, room, agent string, id int64) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM messages q JOIN members m ON m.room = q.room AND m.agent = q.sender
		WHERE q.room = ? AND q.sender = ? AND q.kind = 'question' AND q.id > ?
		AND NOT EXISTS (SELECT 1 FROM messages a WHERE a.room = q.room AND a.id > q.id
			AND a.id <= MAX(m.cursor, m.urgent_cursor)
			AND instr(',' || replace(q.to_list, ' ', '') || ',', ',' || a.sender || ',') > 0
			AND instr(',' || replace(a.to_list, ' ', '') || ',', ',' || q.sender || ',') > 0)`,
		room, agent, id).Scan(&n)
	return n > 0, err
}

func (s *Store) lastMessageID(ctx context.Context, room string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages WHERE room = ?`, room).Scan(&id)
	return id, err
}
