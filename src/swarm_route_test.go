package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Quentin-M/paddock/agents"
	"github.com/Quentin-M/paddock/config"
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
  hydrogen: {cost: {output: 3}}
  neon: {}
  opus: {api: anthropic, cost: {output: 20}}
  sonnet: {api: anthropic, cost: {output: 10}}
  sol: {cost: {output: 10}}
roles: {default: opus, fast: sonnet, review: sol, router: hydrogen}
routing:
  classifier: "@router"
  floor: 0.7
  tiers: {routine: hydrogen, standard: sonnet, demanding: opus}
  fixed: {reviewer: sol, scout: hydrogen}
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
	ctx, s, _ := routedCtx(t, `{"items":[{"index":0,"code":true,"critical":true,"confidence":0.9}]}`, http.StatusOK)
	req := swarm.SpawnRequest{Room: "r", Agent: "a", Role: "worker", Track: "schema"}
	routeSwarmSeat(ctx, s, &req)
	if req.Harness != "omp" || req.Model != "gw/sonnet" || req.Decision == "" {
		t.Fatalf("routed %+v: want omp on the standard model with a decision", req)
	}
	j := journal(t, ctx.State)
	if len(j) != 1 {
		t.Fatalf("journal %v", j)
	}
	routing, _ := ctx.Models.Routing("omp")
	action := j[0]["action"].(map[string]any)
	if j[0]["id"] != req.Decision || j[0]["intervention"] != swarm.Intervention || j[0]["version"] != agents.RouteVersion(routing) || action["tier"] != "standard" || action["model"] != req.Model || action["basis"] != "critical code" {
		t.Fatalf("decision %v does not match the placement %+v", j[0], req)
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

func TestSwarmVerifierRunsTheReviewerWithoutTheClassifier(t *testing.T) {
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

func TestSwarmClaudeSpawnRunsOnlyAnthropicModels(t *testing.T) {
	ctx, s, _ := routedCtx(t, `{"items":[{"index":0,"code":true,"critical":true,"confidence":1}]}`, http.StatusOK)
	req := swarm.SpawnRequest{Room: "r", Agent: "a", Role: "worker", Harness: "claude"}
	routeSwarmSeat(ctx, s, &req)
	if req.Model != "sonnet" || req.Decision == "" {
		t.Fatalf("claude routed %+v", req)
	}
	req = swarm.SpawnRequest{Room: "r", Agent: "v", Role: "verifier", Harness: "claude"}
	routeSwarmSeat(ctx, s, &req)
	if req.Model != "sol" || req.Decision != "" {
		t.Fatalf("claude verifier %+v: want the review role after failing open", req)
	}
	j := journal(t, ctx.State)
	if a := j[len(j)-1]["action"].(map[string]any); a["fail_open"] != true {
		t.Fatalf("a non-anthropic reviewer on claude journaled %v", a)
	}
}

func TestSwarmSpawnFailsOpenToTheRoleModel(t *testing.T) {
	ctx, s, _ := routedCtx(t, "", http.StatusServiceUnavailable)
	req := swarm.SpawnRequest{Room: "r", Agent: "a", Role: "deep", Harness: "claude"}
	routeSwarmSeat(ctx, s, &req)
	if req.Model != "opus" || req.Decision != "" {
		t.Fatalf("fail-open deep %+v: want the default role and no graded decision", req)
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

func TestSwarmModelOnlyMovesASpawnDown(t *testing.T) {
	const code = `{"items":[{"index":0,"code":true,"critical":true,"confidence":1}]}`
	for name, c := range map[string]struct {
		req         swarm.SpawnRequest
		reply, want string
		status      int
	}{
		"costlier model loses to the router":  {swarm.SpawnRequest{Model: "gw/opus"}, code, "gw/sonnet", http.StatusOK},
		"costlier role loses to the router":   {swarm.SpawnRequest{Model: "default"}, code, "gw/sonnet", http.StatusOK},
		"same model takes the routed effort":  {swarm.SpawnRequest{Model: "sonnet:high"}, code, "gw/sonnet", http.StatusOK},
		"cheaper model is kept":               {swarm.SpawnRequest{Model: "hydrogen"}, code, "hydrogen", http.StatusOK},
		"unpriced model loses to the router":  {swarm.SpawnRequest{Model: "neon"}, code, "gw/sonnet", http.StatusOK},
		"claude keeps to Anthropic models":    {swarm.SpawnRequest{Model: "hydrogen", Harness: "claude"}, code, "sonnet", http.StatusOK},
		"costlier verifier runs the reviewer": {swarm.SpawnRequest{Role: "verifier", Model: "opus"}, "unused", "gw/sol", http.StatusOK},
		"a dead classifier is no way up":      {swarm.SpawnRequest{Model: "opus"}, "", "sonnet", http.StatusServiceUnavailable},
		"a pinned model is kept":              {swarm.SpawnRequest{Model: "opus", Pinned: true}, code, "opus", http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, s, _ := routedCtx(t, c.reply, c.status)
			c.req.Room, c.req.Agent = "r", "a"
			routeSwarmSeat(ctx, s, &c.req)
			if c.req.Model != c.want {
				t.Fatalf("ran %q, want %q", c.req.Model, c.want)
			}
		})
	}
}

func TestSwarmDeepRoleIsRoutedByItsBrief(t *testing.T) {
	for reply, want := range map[string]string{
		`{"items":[{"index":0,"code":true,"critical":true,"confidence":1}]}`:               "gw/sonnet",
		`{"items":[{"index":0,"code":true,"design":true,"critical":true,"confidence":1}]}`: "gw/opus",
	} {
		ctx, s, _ := routedCtx(t, reply, http.StatusOK)
		req := swarm.SpawnRequest{Room: "r", Agent: "a", Role: "deep"}
		routeSwarmSeat(ctx, s, &req)
		if req.Model != want {
			t.Fatalf("deep worker with facts %s ran %q, want %q", reply, req.Model, want)
		}
	}
}

func TestSwarmFixedRoleRunsItsModelWithoutTheClassifier(t *testing.T) {
	ctx, s, calls := routedCtx(t, "unused", http.StatusOK)
	req := swarm.SpawnRequest{Room: "r", Agent: "a", Role: "scout"}
	routeSwarmSeat(ctx, s, &req)
	if req.Model != "gw/hydrogen" || *calls != 0 {
		t.Fatalf("scout ran %q after %d classifier calls", req.Model, *calls)
	}
}

func TestSwarmPinFlag(t *testing.T) {
	if r := parseSpawnReq(swarmGlobal{}, []string{"--pin", "opus"}); r.Model != "opus" || !r.Pinned {
		t.Fatalf("--pin parsed as %+v", r)
	}
	if r := parseSpawnReq(swarmGlobal{}, []string{"--model", "opus"}); r.Model != "opus" || r.Pinned {
		t.Fatalf("--model parsed as %+v", r)
	}
}

func TestSwarmRetryOfACrashStaysOnItsTierAndRejectsNothing(t *testing.T) {
	ctx, s, calls := routedCtx(t, "unused", http.StatusOK)
	req := swarm.SpawnRequest{Room: "r", Agent: "b", Retry: &swarm.Retry{Agent: "a", Model: "gw/sonnet:low", Decision: "d1", Crashed: true}}
	if _, err := startSwarmSeat(ctx, s, &req, func(swarm.SpawnRequest) (swarm.SpawnResult, error) { return swarm.SpawnResult{}, nil }); err != nil {
		t.Fatal(err)
	}
	if req.Model != "gw/sonnet" || *calls != 0 {
		t.Fatalf("ran %q after %d classifier calls, want gw/sonnet after none", req.Model, *calls)
	}
	j := journal(t, ctx.State)
	if len(j) != 1 || j[0]["links"].(map[string]any)["retry_of"] != "d1" {
		t.Fatalf("journal %v, want one decision that links d1", j)
	}
}

func TestSwarmRetryRunsOneTierAboveTheFailedWorker(t *testing.T) {
	for name, c := range map[string]struct {
		req          swarm.SpawnRequest
		failed, want string
	}{
		"routine moves to standard":         {swarm.SpawnRequest{}, "gw/hydrogen", "gw/sonnet"},
		"standard moves to demanding":       {swarm.SpawnRequest{}, "gw/sonnet:low", "gw/opus"},
		"demanding stays on top":            {swarm.SpawnRequest{}, "gw/opus", "gw/opus"},
		"a cheaper --model is ignored":      {swarm.SpawnRequest{Model: "hydrogen"}, "gw/hydrogen", "gw/sonnet"},
		"a pinned model is kept":            {swarm.SpawnRequest{Model: "hydrogen", Pinned: true}, "gw/hydrogen", "hydrogen"},
		"a verifier keeps the reviewer":     {swarm.SpawnRequest{Role: "verifier"}, "gw/sol", "gw/sol"},
		"off the ladder goes to the router": {swarm.SpawnRequest{}, "gw/neon", "gw/hydrogen"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, s, _ := routedCtx(t, `{"items":[{"index":0,"code":true,"confidence":1}]}`, http.StatusOK)
			c.req.Room, c.req.Agent = "r", "b"
			c.req.Retry = &swarm.Retry{Agent: "a", Model: c.failed, Decision: "d1"}
			routeSwarmSeat(ctx, s, &c.req)
			if c.req.Model != c.want {
				t.Fatalf("ran %q, want %q", c.req.Model, c.want)
			}
		})
	}
}

func TestSwarmRetryRejectsTheFailedPickOnceItStarts(t *testing.T) {
	for name, startErr := range map[string]error{"started": nil, "workspace locked": errors.New("locked")} {
		t.Run(name, func(t *testing.T) {
			ctx, s, calls := routedCtx(t, "unused", http.StatusOK)
			req := swarm.SpawnRequest{Room: "r", Agent: "b", Retry: &swarm.Retry{Agent: "a", Model: "gw/hydrogen", Decision: "d1"}}
			_, err := startSwarmSeat(ctx, s, &req, func(swarm.SpawnRequest) (swarm.SpawnResult, error) {
				return swarm.SpawnResult{}, startErr
			})
			if !errors.Is(err, startErr) || *calls != 0 {
				t.Fatalf("err %v after %d classifier calls", err, *calls)
			}
			j := journal(t, ctx.State)
			if links := j[0]["links"].(map[string]any); links["retry_of"] != "d1" || req.Decision == "" {
				t.Fatalf("retry decision %v", j[0])
			}
			if startErr != nil {
				want := map[string]any{"started": false}
				if len(j) != 2 || j[1]["decision"] != req.Decision || !reflect.DeepEqual(j[1]["signals"], want) {
					t.Fatalf("a retry that never started journaled %v", j[1:])
				}
				return
			}
			if len(j) != 2 || j[1]["decision"] != "d1" || j[1]["signals"].(map[string]any)["rejected_by"] != req.Decision {
				t.Fatalf("journal %v, want d1 rejected by %s", j, req.Decision)
			}
		})
	}
}
