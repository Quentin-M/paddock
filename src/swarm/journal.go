package swarm

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// The journal holds the routing decisions of swarm spawns and their outcomes, one omp-style
// custom entry per row, so the cost ledger ingests them as it ingests a session's. It sits apart
// from the room store, outside every sandbox grant: only host processes (the spawn relay, a host
// spawn, the worker loops) write it, so no sandboxed session can forge a pick or its grade.
const (
	DecisionType = "paddock.decision"
	OutcomeType  = "paddock.outcome"
	// Intervention names the routing of swarm members in the ledger, apart from task spawns.
	Intervention = "swarm/1"
	// ReviewerTier is the ledger tier of a verifier's pick: graded by what became of the work it
	// judged.
	ReviewerTier = "fixed:reviewer"
)

const journalSchema = `CREATE TABLE IF NOT EXISTS journal (
	seq  INTEGER PRIMARY KEY AUTOINCREMENT,
	line TEXT NOT NULL
);`

func JournalPath(state string) string { return filepath.Join(state, "swarm-journal", "journal.db") }

// Journal is the host's writer of the journal.
type Journal struct {
	db  *sql.DB
	now func() time.Time
}

// OpenJournal opens the journal for writing, creating it. Inside a sandbox it fails: the state
// dir is read-only there.
func OpenJournal(state string) (*Journal, error) {
	path := JournalPath(state)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("swarm journal: %w", err)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("swarm journal: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := createSchema(db, journalSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("swarm journal %s: %w", path, err)
	}
	return &Journal{db: db, now: time.Now}, nil
}

// Close closes the journal; a nil journal has nothing to close.
func (j *Journal) Close() error {
	if j == nil {
		return nil
	}
	return j.db.Close()
}

var errNoJournal = errors.New("swarm: no journal")

type journalLine struct {
	Type       string `json:"type"`
	ID         string `json:"id"`
	Timestamp  string `json:"timestamp"`
	CustomType string `json:"customType"`
	Data       any    `json:"data"`
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// NewDecisionID is the id a decision entry carries and its outcomes name.
func NewDecisionID() string { return randomID() }

func (j *Journal) append(ctx context.Context, customType string, data any) error {
	if j == nil {
		return errNoJournal
	}
	line, err := json.Marshal(journalLine{Type: "custom", ID: randomID(),
		Timestamp: j.now().UTC().Format("2006-01-02T15:04:05.000Z"), CustomType: customType, Data: data})
	if err != nil {
		return err
	}
	_, err = j.db.ExecContext(ctx, `INSERT INTO journal(line) VALUES(?)`, string(line))
	return err
}

// Decision journals one routing decision; data follows omp's paddock.decision entry.
func (j *Journal) Decision(ctx context.Context, data map[string]any) error {
	return j.append(ctx, DecisionType, data)
}

// Outcome journals signals for a decision, in the shape cost.Verdict grades.
func (j *Journal) Outcome(ctx context.Context, decision string, signals map[string]any) error {
	if decision == "" {
		return nil
	}
	return j.append(ctx, OutcomeType, map[string]any{"v": 1, "decision": decision, "kind": "route", "signals": signals})
}

func (s *Store) memberDecision(ctx context.Context, room, agent string) (decision, role string) {
	_ = s.db.QueryRowContext(ctx, `SELECT decision, role FROM members WHERE room = ? AND agent = ?`, room, agent).Scan(&decision, &role)
	return decision, role
}

// Verdicts are the verdicts agent posted in room after message id after whose proof matches
// token, each once. The sender field is self-asserted and the store is writable from every
// sandbox; only the turn holding token can prove its content, and a copied row grades nothing new.
func (s *Store) Verdicts(ctx context.Context, room, agent, token string, after int64) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, room, sender, to_list, cc_list, topic, kind, reply_to, sha, status, body, created_at, proof
		FROM messages WHERE room = ? AND sender = ? AND kind = 'verdict' AND id > ? AND proof != '' ORDER BY id`, room, agent, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	seen := map[string]bool{}
	for rows.Next() {
		var m Message
		var proof string
		if err := rows.Scan(&m.ID, &m.Room, &m.From, &m.To, &m.CC, &m.Topic, &m.Kind, &m.ReplyTo, &m.SHA, &m.Status, &m.Body, &m.CreatedAt, &proof); err != nil {
			return nil, err
		}
		want := Proof(token, SendOpts{Room: m.Room, From: m.From, To: m.To, CC: m.CC, Kind: m.Kind, Status: m.Status, SHA: m.SHA, Body: m.Body})
		if seen[proof] || !hmac.Equal([]byte(proof), []byte(want)) {
			continue
		}
		seen[proof] = true
		out = append(out, m)
	}
	return out, rows.Err()
}

// LastID is the newest message id in room, 0 when it has none.
func (s *Store) LastID(ctx context.Context, room string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages WHERE room = ?`, room).Scan(&id)
	return id, err
}

// GradeVerdicts journals what verdicts say about routed picks: each routed worker a verdict names,
// in --to or --cc, gets it, and the verifier's own pick gets it with the work it judged.
func (j *Journal) GradeVerdicts(ctx context.Context, s *Store, verdicts []Message) error {
	var errs []error
	for _, m := range verdicts {
		if m.Status != "PASS" && m.Status != "CHANGES_NEEDED" {
			continue
		}
		judge, _ := s.memberDecision(ctx, m.Room, m.From)
		seen := map[string]bool{m.From: true}
		for _, tok := range slices.Concat(splitTokens(m.To), splitTokens(m.CC)) {
			if seen[tok] {
				continue
			}
			seen[tok] = true
			d, role := s.memberDecision(ctx, m.Room, tok)
			if d == "" || role == "coordinator" || role == "verifier" || role == "verifier-lite" {
				continue
			}
			errs = append(errs, j.Outcome(ctx, d, map[string]any{"reviewer": m.Status, "sha": m.SHA}))
			errs = append(errs, j.Outcome(ctx, judge, map[string]any{"reviewer": m.Status, "reviewed": d}))
		}
	}
	return errors.Join(errs...)
}

// ReadJournal calls fn for every journal row after seq, in order, and returns the last seq read.
// It opens the journal read-only; a journal not created yet reads empty.
func ReadJournal(ctx context.Context, state string, after int64, fn func(seq int64, line []byte) error) (int64, error) {
	path := JournalPath(state)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return after, nil
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)")
	if err != nil {
		return after, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT seq, line FROM journal WHERE seq > ? ORDER BY seq`, after)
	if err != nil {
		return after, err
	}
	defer rows.Close()
	last := after
	for rows.Next() {
		var seq int64
		var line []byte
		if err := rows.Scan(&seq, &line); err != nil {
			return last, err
		}
		if err := fn(seq, line); err != nil {
			return last, err
		}
		last = seq
	}
	return last, rows.Err()
}
