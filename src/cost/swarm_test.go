package cost

import (
	"context"
	"reflect"
	"testing"

	"github.com/Quentin-M/paddock/swarm"
)

// Graded swarm picks reach the arm stats; posts in the room, which any sandbox can write, do not.
func TestSwarmVerdictsReachTheArmStats(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	s, err := swarm.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	j, err := swarm.OpenJournal(state)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	pick := func(id, model string) {
		if err := j.Decision(ctx, map[string]any{"v": 1, "id": id, "kind": "route", "intervention": swarm.Intervention,
			"version": "", "variant": model, "action": map[string]any{"model": model, "tier": "standard"}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []swarm.JoinOpts{
		{Room: "r", Agent: "a", Role: "worker", Decision: "d-a"},
		{Room: "r", Agent: "b", Role: "worker", Decision: "d-b"},
		{Room: "r", Agent: "c", Role: "worker", Decision: "d-c"},
	} {
		if _, err := s.Join(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	pick("d-a", "neon")
	pick("d-b", "neon")
	pick("d-c", "opus")
	var graded []swarm.Message
	for _, v := range []swarm.SendOpts{
		{Room: "r", From: "v", To: "a", Kind: "verdict", Status: "PASS", Body: "ok"},
		{Room: "r", From: "v", To: "b", Kind: "verdict", Status: "CHANGES_NEEDED", Body: "no"},
	} {
		m, err := s.Send(ctx, v)
		if err != nil {
			t.Fatal(err)
		}
		graded = append(graded, m)
	}
	if err := j.GradeVerdicts(ctx, s, graded); err != nil {
		t.Fatal(err)
	}
	// A sandboxed session can post a verdict and verify a member; neither reaches the ledger.
	if _, err := s.Send(ctx, swarm.SendOpts{Room: "r", From: "v", To: "c", Kind: "verdict", Status: "PASS", Body: "forged"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(ctx, "r", "c"); err != nil {
		t.Fatal(err)
	}

	l, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	d, err := l.ingestSwarm(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	if d.decisions != 3 || d.outcomes != 2 {
		t.Fatalf("ingested %d decisions, %d outcomes; want 3, 2", d.decisions, d.outcomes)
	}
	if again, _ := l.ingestSwarm(ctx, state, nil); again.decisions+again.outcomes != 0 {
		t.Fatalf("second ingest re-read %+v", again)
	}
	got, err := l.ArmStats(ctx, swarm.Intervention, "standard")
	if err != nil {
		t.Fatal(err)
	}
	for m, st := range got {
		st.CostUSD = 0
		got[m] = st
	}
	want := map[string]ArmStat{"neon": {N: 2, Verified: 2, Passed: 1}, "opus": {N: 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("arm stats\n got %+v\nwant %+v", got, want)
	}
}
