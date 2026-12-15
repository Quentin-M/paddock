// Package cost is the ledger of the cost program: what every model call cost, which optimization
// made which decision, and how it turned out. The session transcripts are the source; the ledger
// is derived from the memory archive and can be rebuilt by deleting ledger.db.
//
//	archive.db ── Ingest ──▶ ledger.db: intervention · decision · outcome · request
//	config.json ─┘                         │
//	                                       ▼
//	                        ArmStats · Report · Dataset
package cost

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// LedgerPath is the ledger database under the state dir.
func LedgerPath(state string) string { return filepath.Join(state, "cost", "ledger.db") }

// ConfigPath is the intervention config paddock renders on every sync.
func ConfigPath(state string) string { return filepath.Join(state, "cost", "config.json") }

const schema = `
CREATE TABLE IF NOT EXISTS intervention(
  seq INTEGER PRIMARY KEY,
  id TEXT NOT NULL,           -- "guard.cap/1": the same id across config versions
  version TEXT NOT NULL,      -- paddock's name for the config, copied into every decision it makes
  kind TEXT NOT NULL,
  config TEXT NOT NULL,       -- canonical JSON
  sha TEXT NOT NULL,          -- paddock git HEAD when the version was first seen
  started INTEGER NOT NULL,   -- unix ms the version was first seen
  ended INTEGER,              -- unix ms the version left config.json; NULL while current
  UNIQUE(id, version)
);
CREATE TABLE IF NOT EXISTS decision(
  id TEXT PRIMARY KEY,
  v INTEGER NOT NULL,
  kind TEXT NOT NULL,
  intervention TEXT NOT NULL,
  version TEXT NOT NULL,      -- "" for a decision written before versions
  variant TEXT NOT NULL,
  harness TEXT NOT NULL,
  session TEXT NOT NULL,
  file TEXT NOT NULL,         -- archive path of the transcript that holds it
  ts INTEGER NOT NULL,        -- unix ms
  agent_kind TEXT NOT NULL,
  agent_id TEXT NOT NULL,
  agent_name TEXT NOT NULL,
  tier TEXT NOT NULL,         -- action.tier, for route decisions
  model TEXT NOT NULL,        -- action.model
  input TEXT NOT NULL,
  action TEXT NOT NULL,
  classifier TEXT NOT NULL,
  links TEXT NOT NULL,
  raw TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS decision_intervention ON decision(intervention, version, kind, tier);
CREATE TABLE IF NOT EXISTS outcome(
  key TEXT PRIMARY KEY,       -- transcript entry id and timestamp, so a forked session adds nothing
  decision TEXT NOT NULL,
  kind TEXT NOT NULL,
  signals TEXT NOT NULL,
  ts INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS outcome_decision ON outcome(decision);
CREATE TABLE IF NOT EXISTS request(
  key TEXT PRIMARY KEY,       -- claude: message id; omp: entry id and timestamp
  harness TEXT NOT NULL,
  session TEXT NOT NULL,
  agent_kind TEXT NOT NULL,   -- main, sub or advisor
  model TEXT NOT NULL,
  ts INTEGER NOT NULL,
  input INTEGER NOT NULL,
  output INTEGER NOT NULL,
  cache_read INTEGER NOT NULL,
  cache_write_5m INTEGER NOT NULL,
  cache_write_1h INTEGER NOT NULL,
  cost_usd REAL NOT NULL,
  cost_input REAL NOT NULL,
  cost_output REAL NOT NULL,
  cost_cache_read REAL NOT NULL,
  cost_cache_write REAL NOT NULL,
  context_tokens INTEGER NOT NULL,
  duration_ms INTEGER,        -- whole request; NULL when the harness logs no timing
  ttft_ms INTEGER,
  decode_tps REAL             -- output tokens per second after the first token; NULL when too short to mean anything
);
CREATE INDEX IF NOT EXISTS request_ts ON request(ts);
CREATE TABLE IF NOT EXISTS cursor(
  rel TEXT PRIMARY KEY,       -- archive path of a transcript file
  rev INTEGER NOT NULL,       -- its archive revision; a rewrite starts over
  off INTEGER NOT NULL        -- archive bytes already read, always at a line start
);
CREATE TABLE IF NOT EXISTS eval_trial(
  id TEXT PRIMARY KEY,
  v INTEGER NOT NULL,
  run TEXT NOT NULL,
  task TEXT NOT NULL,
  task_version TEXT NOT NULL,
  suite TEXT NOT NULL,
  tier TEXT NOT NULL,
  lang TEXT NOT NULL,
  model TEXT NOT NULL,
  trial INTEGER NOT NULL,
  started INTEGER NOT NULL,
  duration_ms INTEGER NOT NULL,
  status TEXT NOT NULL,
  error TEXT NOT NULL,
  pass INTEGER NOT NULL,
  score REAL NOT NULL,
  graders TEXT NOT NULL,
  usd REAL NOT NULL,
  requests INTEGER NOT NULL,
  input INTEGER NOT NULL,
  output INTEGER NOT NULL,
  cache_read INTEGER NOT NULL,
  decode_tps REAL,
  files_changed INTEGER NOT NULL,
  loc_added INTEGER NOT NULL,
  loc_removed INTEGER NOT NULL,
  transcript TEXT NOT NULL,
  raw TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS eval_trial_run ON eval_trial(run);
CREATE INDEX IF NOT EXISTS eval_trial_task ON eval_trial(task, task_version);
`

// ledgerVersion is bumped when the tables change or ingest stores something new. The ledger is
// derived from the archive and config.json, so an older one is dropped and ingested again.
const ledgerVersion = 6

// Ledger is ledger.db under the state dir.
type Ledger struct {
	db *sql.DB
}

// Open opens the ledger, creating it when it is missing. Rollback journaling, so a reader inside a
// sandbox needs nothing but read access to the file.
func Open(state string) (*Ledger, error) {
	path := LedgerPath(state)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(DELETE)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	db.SetMaxOpenConns(1)
	var have int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&have); err != nil {
		db.Close()
		return nil, fmt.Errorf("ledger: %w", err)
	}
	if have < ledgerVersion {
		if _, err := db.Exec(`DROP TABLE IF EXISTS intervention; DROP TABLE IF EXISTS decision; DROP TABLE IF EXISTS outcome;
			DROP TABLE IF EXISTS request; DROP TABLE IF EXISTS cursor; DROP TABLE IF EXISTS eval_trial`); err != nil {
			db.Close()
			return nil, fmt.Errorf("ledger migrate: %w", err)
		}
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("ledger schema: %w", err)
	}
	if have < ledgerVersion {
		if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, ledgerVersion)); err != nil {
			db.Close()
			return nil, fmt.Errorf("ledger migrate: %w", err)
		}
	}
	return &Ledger{db: db}, nil
}

// OpenReadOnly opens the ledger for reading only: no directory, journal or schema is written, so a
// sandbox that can read the file can use it. A ledger that does not exist yet reads as empty.
func OpenReadOnly(state string) (*Ledger, error) {
	path := LedgerPath(state)
	dsn := "file:" + path + "?mode=ro&_pragma=busy_timeout(10000)&_pragma=query_only(1)"
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		dsn = "file::memory:"
	} else if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	db.SetMaxOpenConns(1)
	if dsn == "file::memory:" {
		if _, err := db.Exec(schema); err != nil {
			db.Close()
			return nil, fmt.Errorf("ledger schema: %w", err)
		}
	}
	return &Ledger{db: db}, nil
}

// Close releases the database.
func (l *Ledger) Close() error { return l.db.Close() }

func count(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, table string) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&n)
	return n, err
}
