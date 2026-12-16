package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Quentin-M/paddock/agents"
	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/cost"
	"github.com/Quentin-M/paddock/route"
	"github.com/Quentin-M/paddock/swarm"
	"github.com/Quentin-M/paddock/sys"
)

// routedCtx is a host ctx whose models.yaml routes through a fake gateway answering reply.
func routedCtx(t *testing.T, reply string, status int) (*agents.Ctx, *swarm.Journal, *int) {
	t.Helper()
	calls := new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		var body struct{ Model string }
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &body)
		if body.Model != "hydrogen" {
			http.Error(w, "classifier ran on "+body.Model, http.StatusBadRequest)
			return
		}
		if status != http.StatusOK {
			http.Error(w, "down", status)
			return
		}
		out, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": reply}}}})
		w.Write(out)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	yaml := `provider: gw
gateway: {url: ` + srv.URL + `}
models:
  hydrogen: {}
  neon: {}
  opus: {api: anthropic}
  sonnet: {api: anthropic}
  sol: {}
roles: {default: opus, fast: sonnet, review: sol, router: hydrogen}
routing:
  classifier: "@router"
  floor: 0.7
  tiers: {routine: [hydrogen], standard: [neon, sonnet], demanding: [opus]}
  fixed: {reviewer: [sol]}
`
	path := filepath.Join(dir, "models.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := config.Load(path, filepath.Join(dir, "none"))
	if err != nil {
		t.Fatal(err)
	}
	env := sys.Env{"HOME": dir}
	ctx := &agents.Ctx{State: filepath.Join(dir, "state"), Models: m, Env: env, Sys: sys.New(env)}
	s, err := swarm.OpenJournal(ctx.State)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return ctx, s, calls
}

func journal(t *testing.T, state string) []map[string]any {
	t.Helper()
	var out []map[string]any
	swarm.ReadJournal(context.Background(), state, 0, func(_ int64, line []byte) error {
		var e struct{ Data map[string]any }
		json.Unmarshal(line, &e)
		out = append(out, e.Data)
		return nil
	})
	return out
}

func TestSwarmSpawnRoutesByTheClassifiedTier(t *testing.T) {
	ctx, s, _ := routedCtx(t, `{"items":[{"index":0,"code":true,"confidence":0.9}]}`, http.StatusOK)
	req := swarm.SpawnRequest{Room: "r", Agent: "a", Role: "worker", Track: "schema"}
	routeSwarmSeat(ctx, s, &req)
	if req.Harness != "omp" || !slices.Contains([]string{"gw/neon", "gw/sonnet"}, req.Model) || req.Decision == "" {
		t.Fatalf("routed %+v: want omp on a standard arm with a decision", req)
	}
	j := journal(t, ctx.State)
	if len(j) != 1 {
		t.Fatalf("journal %v", j)
	}
	routing, _ := ctx.Models.Routing("omp")
	action := j[0]["action"].(map[string]any)
	if j[0]["id"] != req.Decision || j[0]["intervention"] != swarm.Intervention || j[0]["version"] != agents.RouteVersion(routing) || action["tier"] != "standard" || action["model"] != req.Model || action["policy"] != "uniform" {
		t.Fatalf("decision %v does not match the pick %+v", j[0], req)
	}
}

func TestSwarmSpawnBelowTheFloorRunsStandard(t *testing.T) {
	ctx, s, _ := routedCtx(t, `{"items":[{"index":0,"confidence":0.4}]}`, http.StatusOK)
	req := swarm.SpawnRequest{Room: "r", Agent: "a", Role: "worker"}
	routeSwarmSeat(ctx, s, &req)
	if a := journal(t, ctx.State)[0]["action"].(map[string]any); a["tier"] != "standard" {
		t.Fatalf("tier %v, want standard under the floor", a["tier"])
	}
}

func TestSwarmVerifierDrawsTheReviewerArmsWithoutTheClassifier(t *testing.T) {
	ctx, s, calls := routedCtx(t, "unused", http.StatusOK)
	req := swarm.SpawnRequest{Room: "r", Agent: "v", Role: "verifier"}
	routeSwarmSeat(ctx, s, &req)
	if req.Model != "gw/sol" || *calls != 0 {
		t.Fatalf("verifier %+v after %d classifier calls", req, *calls)
	}
	if a := journal(t, ctx.State)[0]["action"].(map[string]any); a["tier"] != route.ReviewerTier {
		t.Fatalf("tier %v", a["tier"])
	}
}

func TestSwarmClaudeSpawnDrawsOnlyAnthropicArms(t *testing.T) {
	ctx, s, _ := routedCtx(t, `{"items":[{"index":0,"code":true,"confidence":1}]}`, http.StatusOK)
	for i := range 20 {
		req := swarm.SpawnRequest{Room: "r", Agent: "a" + string(rune('a'+i)), Role: "worker", Harness: "claude"}
		routeSwarmSeat(ctx, s, &req)
		if req.Model != "sonnet" {
			t.Fatalf("claude drew %q", req.Model)
		}
	}
}

func TestSwarmSpawnFailsOpenToTheRoleModel(t *testing.T) {
	ctx, s, _ := routedCtx(t, "", http.StatusServiceUnavailable)
	req := swarm.SpawnRequest{Room: "r", Agent: "a", Role: "deep", Harness: "claude"}
	routeSwarmSeat(ctx, s, &req)
	if req.Model != "opus" || req.Decision == "" {
		t.Fatalf("deep %+v: want the demanding arm without the classifier", req)
	}
	req = swarm.SpawnRequest{Room: "r", Agent: "b", Role: "worker"}
	routeSwarmSeat(ctx, s, &req)
	if req.Model != "sonnet" || req.Decision != "" {
		t.Fatalf("fail-open %+v: want the fast role and no graded decision", req)
	}
	j := journal(t, ctx.State)
	if a := j[len(j)-1]["action"].(map[string]any); a["fail_open"] != true || a["model"] != "" {
		t.Fatalf("fail-open action %v", a)
	}
}

func TestSwarmExplicitModelSkipsTheRouter(t *testing.T) {
	ctx, s, calls := routedCtx(t, "unused", http.StatusOK)
	req := swarm.SpawnRequest{Room: "r", Agent: "a", Model: "opus"}
	routeSwarmSeat(ctx, s, &req)
	if req.Model != "opus" || req.Decision != "" || *calls != 0 || len(journal(t, ctx.State)) != 0 {
		t.Fatalf("explicit model was routed: %+v", req)
	}
}

func TestSwarmRouteUsesEvalPriorWhenEnabled(t *testing.T) {
	ctx, s, _ := routedCtx(t, `{"items":[{"index":0,"code":true,"confidence":0.95}]}`, http.StatusOK)
	if err := cost.WriteEvalPrior(ctx.State, cost.EvalPriorFile{
		Version:   1,
		MaxWeight: cost.EvalPriorMaxWeight,
		Tiers: map[string]map[string]cost.EvalPriorEntry{
			"standard": {
				"gw/neon":   {Alpha: 9.5, Beta: 0.5, Trials: 10, Passed: 10, PassRate: 0.95, Weight: 10},
				"gw/sonnet": {Alpha: 0.5, Beta: 9.5, Trials: 10, Passed: 0, PassRate: 0.05, Weight: 10},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	ctx.Models.Raw["routing"].(map[string]any)["eval_prior"] = true
	hits := map[string]int{}
	for i := range 200 {
		req := swarm.SpawnRequest{Room: "r", Agent: fmt.Sprintf("a%d", i), Role: "worker", Track: "t"}
		routeSwarmSeat(ctx, s, &req)
		hits[req.Model]++
	}
	if hits["gw/neon"] < 160 {
		t.Fatalf("swarm eval_prior on: gw/neon won %d of 200: %v", hits["gw/neon"], hits)
	}
	j := journal(t, ctx.State)
	if a := j[len(j)-1]["action"].(map[string]any); a["policy"] != route.Thompson {
		t.Fatalf("policy = %v, want thompson", a["policy"])
	}

	ctx.Models.Raw["routing"].(map[string]any)["eval_prior"] = false
	req := swarm.SpawnRequest{Room: "r", Agent: "off", Role: "worker", Track: "t"}
	routeSwarmSeat(ctx, s, &req)
	j = journal(t, ctx.State)
	if a := j[len(j)-1]["action"].(map[string]any); a["policy"] != route.Uniform {
		t.Fatalf("eval_prior off policy = %v, want uniform", a["policy"])
	}
}
