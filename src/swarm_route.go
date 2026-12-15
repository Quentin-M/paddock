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
	"github.com/Quentin-M/paddock/route"
	"github.com/Quentin-M/paddock/swarm"
)

const swarmClassifierTimeout = 30 * time.Second

// routeSwarmSeat picks a spawn's harness and model. An explicit --model wins. Otherwise, with a
// gateway and a routing block, the spawn goes through the same router as omp's task spawns: a
// verifier draws from the fixed reviewer arms, a deep worker from the top tier, any other worker
// from the tier the classifier gives its brief; route.Choose draws the arm from the ledger's
// outcomes of earlier swarm picks, and the decision is journaled for the ledger. A routed spawn
// with no harness named runs omp, whose own task spawns the router then picks too. Any failure
// falls back to the role's model from models.yaml, journaled as fail-open.
func routeSwarmSeat(ctx *agents.Ctx, j *swarm.Journal, req *swarm.SpawnRequest) {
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
			req.Harness = "claude"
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
	failOpen := func(reason string) {
		req.Model = fallback
		decision["variant"] = ""
		decision["action"] = map[string]any{"model": "", "fail_open": true, "reason": reason}
		if err := j.Decision(context.Background(), decision); err != nil {
			fmt.Fprintln(os.Stderr, "paddock swarm: route decision not journaled:", err)
		}
	}

	r, _ := m.Routing(req.Harness)
	var arms []string
	var tier, basis string
	switch {
	case strings.HasPrefix(req.Role, "verifier") && len(r.Fixed["reviewer"]) > 0:
		arms, tier, basis = r.Fixed["reviewer"], swarm.ReviewerTier, "fixed arms for reviewer"
	case req.Role == "deep" && slices.Contains(r.Order, "demanding"):
		tier, basis = "demanding", "deep role"
	default:
		cctx, cancel := context.WithTimeout(context.Background(), swarmClassifierTimeout)
		c, err := route.ClassifyTrack(cctx, route.Gateway{URL: m.OpenAIURL(), Key: m.KeyValue(ctx.Sys), HTTP: http.DefaultClient},
			classifierModel(r.Classifier), r.Order, brief)
		cancel()
		decision["classifier"] = c
		if err != nil {
			failOpen(err.Error())
			return
		}
		tier, basis = c.Tier, fmt.Sprintf("classified %s at %g", c.Tier, c.Conf)
		if c.Conf < r.Floor && slices.Contains(r.Order, "standard") {
			tier = "standard"
		}
	}
	if arms == nil {
		arms = r.Tiers[tier]
	}
	if req.Harness == "claude" {
		// Claude Code speaks only Anthropic's API.
		arms = slices.DeleteFunc(slices.Clone(arms), func(a string) bool { return m.Attrs(a)["api"] != "anthropic" })
	}
	if len(arms) == 0 {
		failOpen(fmt.Sprintf("tier %s has no model %s can run", tier, req.Harness))
		return
	}
	sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	stats, err := ledgerStats(ctx.State)(sctx, swarm.Intervention, tier)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "paddock swarm: ledger:", err)
		stats = nil
	}
	var priors map[string]route.Prior
	if r.EvalPrior && !route.IsFixed(tier) {
		priors = loadEvalPriors(ctx.State, tier)
	}
	pick := route.ChooseIn(tier, arms, stats, priors, route.Rand(req.Room+"/"+req.Agent+"/"+id))
	req.Model, req.Decision = pick.Model, id
	decision["variant"] = pick.Model
	decision["action"] = map[string]any{"model": pick.Model, "tier": tier, "policy": pick.Policy, "stats": pick.Stats, "basis": basis}
	if err := j.Decision(context.Background(), decision); err != nil {
		fmt.Fprintln(os.Stderr, "paddock swarm: route decision not journaled:", err)
		req.Decision = ""
	}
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
