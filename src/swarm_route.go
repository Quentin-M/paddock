package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Quentin-M/paddock/agents"
	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/route"
	"github.com/Quentin-M/paddock/swarm"
	"github.com/Quentin-M/paddock/sys"
)

const swarmClassifierTimeout = 30 * time.Second

// startSwarmSeat routes a spawn and starts it. A retry of wrong work rejects the failed worker's
// pick once its own worker has started.
func startSwarmSeat(ctx *agents.Ctx, j *swarm.Journal, req *swarm.SpawnRequest, start func(swarm.SpawnRequest) (swarm.SpawnResult, error)) (swarm.SpawnResult, error) {
	routeSwarmSeat(ctx, j, req)
	res, err := start(*req)
	if err != nil {
		if jerr := j.Outcome(context.Background(), req.Decision, map[string]any{"started": false}); jerr != nil {
			fmt.Fprintln(os.Stderr, "paddock swarm: failed start not journaled:", jerr)
		}
		return res, err
	}
	if req.Retry == nil || req.Retry.Crashed {
		return res, nil
	}
	by := req.Decision
	if by == "" {
		by = req.Room + "/" + req.Agent
	}
	if err := j.Outcome(context.Background(), req.Retry.Decision, map[string]any{"rejected_by": by}); err != nil {
		fmt.Fprintln(os.Stderr, "paddock swarm: failed pick not journaled:", err)
	}
	return res, nil
}

// routeSwarmSeat picks a spawn's harness and model. A pinned model wins. Otherwise, with a gateway
// and a routing block, the router places the spawn, and an asked-for model replaces the placement
// only when it costs less. A retry always runs where the router puts it, above wrong work or
// level with a crash.
func routeSwarmSeat(ctx *agents.Ctx, j *swarm.Journal, req *swarm.SpawnRequest) {
	m, asked := ctx.Models, req.Model
	if req.Retry != nil && !req.Pinned {
		asked, req.Model = "", ""
	}
	if _, routed := m.Routing("omp"); asked == "" || req.Pinned || !routed || m.Gateway.URL == "" {
		placeSwarmSeat(ctx, j, req)
		return
	}
	req.Model = ""
	placeSwarmSeat(ctx, j, req)
	id := catalogID(m, m.ResolveFlag(req.Harness, asked))
	if id == catalogID(m, req.Model) {
		return
	}
	price, priced := outputCost(m, id)
	routed, _ := outputCost(m, catalogID(m, req.Model))
	if priced && price < routed && (req.Harness != "claude" || m.Attrs(id)["api"] == "anthropic") {
		req.Model, req.Decision = asked, ""
		return
	}
	fmt.Fprintf(os.Stderr, "paddock swarm: %s runs on %s, not %s: --model only moves a worker to a cheaper model. Use --pin only when the user named the model for this worker.\n", req.Agent, req.Model, asked)
}

// catalogID is ref as models.yaml keys it: no provider prefix, no thinking suffix.
func catalogID(m *config.Models, ref string) string {
	id, _, _ := strings.Cut(ref, ":")
	return strings.TrimPrefix(id, m.Provider()+"/")
}

// outputCost is what the catalog says a model's output tokens cost, false when it does not say.
func outputCost(m *config.Models, id string) (float64, bool) {
	cost, _ := m.Attrs(id)["cost"].(map[string]any)
	switch v := cost["output"].(type) {
	case int:
		return float64(v), true
	case float64:
		return v, true
	}
	return 0, false
}

// placeSwarmSeat sends a spawn through the same router as omp's task spawns: a verifier is placed
// as a review, a role with a fixed model on that model, any other worker where route.Place puts
// the classifier's facts about its brief, and the decision is journaled for the ledger. A routed
// spawn with no harness named runs omp, whose own task spawns the router then picks too. Any
// failure falls back to the role's model from models.yaml, journaled as fail-open.
func placeSwarmSeat(ctx *agents.Ctx, j *swarm.Journal, req *swarm.SpawnRequest) {
	m := ctx.Models
	ompRouting, routed := m.Routing("omp")
	routed = routed && m.Gateway.URL != ""
	if req.Harness == "" {
		switch {
		case routed && req.Model == "":
			req.Harness = "omp"
		case ctx.Sys.Env.Get("HARNESS_DEFAULT") != "":
			req.Harness = ctx.Sys.Env.Get("HARNESS_DEFAULT")
		default:
			req.Harness = agents.DefaultName
		}
	}
	if req.Model != "" {
		return
	}
	fallback := m.RoleModel(req.Harness, swarmRole(req.Role))
	if !routed {
		req.Model = fallback
		return
	}
	id := swarm.NewDecisionID()
	brief := swarmTrackText(req)
	decision := map[string]any{
		"v": 1, "id": id, "kind": "route", "intervention": swarm.Intervention, "version": agents.RouteVersion(ompRouting),
		"agent": map[string]string{"kind": "swarm", "id": req.Room + "/" + req.Agent, "name": req.Agent},
		"input": map[string]string{"task": brief, "solutionSpace": "", "context": "", "name": req.Agent, "agent": req.Role},
		"links": map[string]string{"room": req.Room, "agent": req.Agent, "track": req.Track},
	}
	if req.Retry != nil {
		decision["links"].(map[string]string)["retry_of"] = req.Retry.Decision
	}
	failOpen := func(reason string) {
		req.Model = fallback
		decision["variant"] = ""
		decision["action"] = map[string]any{"model": "", "fail_open": true, "reason": reason}
		if err := j.Decision(context.Background(), decision); err != nil {
			fmt.Fprintln(os.Stderr, "paddock swarm: route decision not journaled:", err)
		}
	}

	r, _ := m.Routing(req.Harness)
	var p route.Placement
	retry, retried := retryTier(m, r, req.Retry)
	switch {
	case strings.HasPrefix(req.Role, "verifier"):
		p = route.Place(route.Facts{Review: true, Confidence: 1}, r.Floor, r.Tiers, r.Fixed["reviewer"])
	case r.Fixed[req.Role] != "":
		p = route.Placement{Model: r.Fixed[req.Role], Tier: "fixed:" + req.Role, Basis: "fixed role"}
	case retried:
		p = retry
	default:
		cctx, cancel := context.WithTimeout(context.Background(), swarmClassifierTimeout)
		c, err := route.ClassifyTrack(cctx, route.Gateway{URL: m.OpenAIURL(), Key: m.KeyValue(ctx.Sys), HTTP: http.DefaultClient},
			classifierModel(r.Classifier), req.Role, brief)
		cancel()
		decision["classifier"] = c
		if err != nil {
			failOpen(err.Error())
			return
		}
		p = route.Place(*c.Facts, r.Floor, r.Tiers, r.Fixed["reviewer"])
	}
	// Claude Code speaks only Anthropic's API.
	if p.Model == "" || req.Harness == "claude" && m.Attrs(p.Model)["api"] != "anthropic" {
		failOpen(fmt.Sprintf("tier %s has no model %s can run", p.Tier, req.Harness))
		return
	}
	req.Model, req.Decision = p.Model, id
	decision["variant"] = p.Model
	decision["action"] = p
	if err := j.Decision(context.Background(), decision); err != nil {
		fmt.Fprintln(os.Stderr, "paddock swarm: route decision not journaled:", err)
		req.Decision = ""
	}
}

// retryTier places a retry of wrong work one tier above the model that did it, or on the top tier
// again. A crash is retried on its own tier. It reports false when there is no retry or that model is on no tier.
func retryTier(m *config.Models, r config.Routing, failed *swarm.Retry) (route.Placement, bool) {
	if failed == nil {
		return route.Placement{}, false
	}
	for i, tier := range slices.Backward(r.Order) {
		if r.Tiers[tier] == "" || catalogID(m, r.Tiers[tier]) != catalogID(m, failed.Model) {
			continue
		}
		if failed.Crashed {
			return route.Placement{Model: r.Tiers[tier], Tier: tier, Basis: "retry of " + failed.Agent + ", whose turn crashed"}, true
		}
		for _, up := range r.Order[i+1:] {
			if r.Tiers[up] != "" {
				tier = up
				break
			}
		}
		return route.Placement{Model: r.Tiers[tier], Tier: tier, Basis: "retry of " + failed.Agent}, true
	}
	return route.Placement{}, false
}

// swarmRole is the models.yaml role a swarm role runs on when nothing routes it.
func swarmRole(role string) string {
	switch {
	case strings.HasPrefix(role, "verifier"):
		return "review"
	case role == "deep":
		return "default"
	}
	return "fast"
}

// classifierModel is routing.classifier as the id the gateway serves, without omp's provider
// prefix or thinking suffix.
func classifierModel(ref string) string {
	id, _, _ := strings.Cut(ref[strings.LastIndex(ref, "/")+1:], ":")
	return id
}

// judgeNewTask asks omp's judge model, the tiny role, whether message is work outside a member's brief.
func judgeNewTask(ctx context.Context, env sys.Env, brief, message string) (bool, error) {
	pctx, err := newCtx(env)
	if err != nil {
		return false, err
	}
	m := pctx.Models
	cctx, cancel := context.WithTimeout(ctx, swarmClassifierTimeout)
	defer cancel()
	return route.NewTask(cctx, route.Gateway{URL: m.OpenAIURL(), Key: m.KeyValue(pctx.Sys), HTTP: http.DefaultClient},
		classifierModel(m.RoleModel("omp", "tiny")), brief, message)
}

// swarmTrackText is what the classifier reads of a spawn: its track, role and brief.
func swarmTrackText(req *swarm.SpawnRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "role: %s\ntrack: %s\n", req.Role, req.Track)
	if req.Brief != "" {
		if data, err := os.ReadFile(req.Brief); err == nil {
			b.WriteString("\n")
			b.Write(data[:min(len(data), route.TrackCap)])
		}
	}
	return b.String()
}
