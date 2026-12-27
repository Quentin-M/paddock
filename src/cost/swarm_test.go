package cost

import (
	"context"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/swarm"
)

// Swarm decisions and outcomes reach the ledger through the host's journal, each once.
func TestSwarmJournalReachesTheLedger(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	j, err := swarm.OpenJournal(state)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for _, id := range []string{"d-a", "d-b"} {
		must(t, j.Decision(ctx, map[string]any{"v": 1, "id": id, "kind": "route", "intervention": swarm.Intervention,
			"version": "", "variant": "neon", "action": map[string]any{"model": "neon", "tier": "standard"}}))
	}
	must(t, j.Outcome(ctx, "d-a", map[string]any{"exit_code": 1}))

	l, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	d, err := l.ingestSwarm(ctx, state, nil)
	must(t, err)
	if d.decisions != 2 || d.outcomes != 1 {
		t.Fatalf("ingested %d decisions, %d outcomes; want 2, 1", d.decisions, d.outcomes)
	}
	if again, _ := l.ingestSwarm(ctx, state, nil); again.decisions+again.outcomes != 0 {
		t.Fatalf("second ingest re-read %+v", again)
	}
	r, err := l.Report(ctx, ByIntervention, time.Time{})
	must(t, err)
	if rows := r.Rows.([]VariantRow); len(rows) != 1 || rows[0].N != 2 || rows[0].Verified != 1 || rows[0].Passed != 0 {
		t.Fatalf("rows = %+v", r.Rows)
	}
}
