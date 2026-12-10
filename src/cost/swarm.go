package cost

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Quentin-M/paddock/swarm"
)

// swarmJournal is the ledger cursor key of the swarm store's journal; its offset is the last row read.
const swarmJournal = "swarm/journal"

// ingestSwarm reads the swarm journal's new rows: the routing decisions of swarm spawns and their
// outcomes, written as the same custom entries an omp session holds.
func (l *Ledger) ingestSwarm(ctx context.Context, state string, retired map[string]bool) (delta, error) {
	var d delta
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return d, err
	}
	defer tx.Rollback()
	var after int64
	err = tx.QueryRowContext(ctx, `SELECT off FROM cursor WHERE rel = ?`, swarmJournal).Scan(&after)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return d, err
	}
	before := [2]int{}
	for i, t := range []string{"decision", "outcome"} {
		if before[i], err = count(ctx, tx, t); err != nil {
			return d, err
		}
	}
	f := archivedFile{harness: "swarm", rel: swarmJournal}
	last, err := swarm.ReadJournal(ctx, state, after, func(_ int64, line []byte) error {
		d.bytes += int64(len(line))
		return parseOmp(ctx, tx, f, "swarm", line, retired)
	})
	if err != nil {
		return d, err
	}
	if last == after {
		return d, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO cursor(rel, rev, off) VALUES(?, 0, ?)
		ON CONFLICT(rel) DO UPDATE SET off = excluded.off`, swarmJournal, last); err != nil {
		return d, err
	}
	after2 := [2]int{}
	for i, t := range []string{"decision", "outcome"} {
		if after2[i], err = count(ctx, tx, t); err != nil {
			return d, err
		}
	}
	d.decisions, d.outcomes = after2[0]-before[0], after2[1]-before[1]
	return d, tx.Commit()
}
