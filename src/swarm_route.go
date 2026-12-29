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
	"github.com/Quentin-M/paddock/sys"
)

const swarmClassifierTimeout = 30 * time.Second

// routeSwarmSeat picks a spawn's harness and model. An explicit --model wins. Otherwise, with a
// gateway and a routing block, the spawn goes through the same router as omp's task spawns: a
// verifier is placed as a review, a deep worker in the top tier, any other worker where
// route.Place puts the classifier's facts about its brief, and the decision is journaled for the
// ledger. A routed spawn with no harness named runs omp, whose own task spawns the router then
// picks too. Any failure falls back to the role's model from models.yaml, journaled as fail-open.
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
	switch {
	case strings.HasPrefix(req.Role, "verifier"):
		p = route.Place(route.Facts{Review: true, Confidence: 1}, r.Floor, r.Tiers, r.Fixed["reviewer"])
	case req.Role == "deep" && slices.Contains(r.Order, route.Demanding):
		p = route.Placement{Model: r.Tiers[route.Demanding], Tier: route.Demanding, Basis: "deep role"}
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
