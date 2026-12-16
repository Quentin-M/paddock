package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Quentin-M/paddock/cost"
	"github.com/Quentin-M/paddock/route"
	"github.com/Quentin-M/paddock/sys"
)

const routeUsage = `usage: paddock route pick   (request JSON on stdin, pick JSON on stdout)`

func routeCmd(env sys.Env, argv []string) (int, error) {
	if len(argv) != 1 || argv[0] != "pick" {
		return 2, errors.New(routeUsage)
	}
	state := stateDir(env)
	return routePick(os.Stdin, os.Stdout, ledgerStats(state), ledgerSpeeds(state), evalPriors(state))
}

// ledgerSpeeds reads the median decode speed of each model's subagent requests, read-only like
// ledgerStats.
func ledgerSpeeds(state string) decodeSpeeds {
	return func(ctx context.Context) (map[string]float64, error) {
		l, err := cost.OpenReadOnly(state)
		if err != nil {
			return nil, err
		}
		defer l.Close()
		return l.SubagentDecodeP50(ctx)
	}
}

// ledgerStats reads arm stats from the ledger without writing to it, so a sandbox that can only
// read the state dir still sees what the host ingested.
func ledgerStats(state string) armStats {
	return func(ctx context.Context, intervention, tier string) (map[string]route.Stat, error) {
		l, err := cost.OpenReadOnly(state)
		if err != nil {
			return nil, err
		}
		defer l.Close()
		got, err := l.ArmStats(ctx, intervention, tier)
		if err != nil {
			return nil, err
		}
		out := make(map[string]route.Stat, len(got))
		for model, s := range got {
			out[model] = route.Stat{N: s.N, Verified: s.Verified, Passed: s.Passed}
		}
		return out, nil
	}
}

// decodeSpeeds gives each model's median decode speed in tokens per second. The pick prints it and
// never reads it.
type decodeSpeeds func(ctx context.Context) (map[string]float64, error)

// armOut is one arm in the pick: its counts, and the decode speed of its subagents when known.
type armOut struct {
	route.Stat
	DecodeTPSP50 *float64 `json:"decode_tps_p50,omitempty"`
}

type pickOut struct {
	Model  string            `json:"model"`
	Tier   string            `json:"tier"`
	Basis  string            `json:"basis,omitempty"`
	Policy string            `json:"policy"`
	Stats  map[string]armOut `json:"stats"`
}

type armStats func(ctx context.Context, intervention, tier string) (map[string]route.Stat, error)

type armPriors func(intervention, tier string, explicit *bool) map[string]route.Prior

func evalPriors(state string) armPriors {
	return func(intervention, tier string, explicit *bool) map[string]route.Prior {
		enabled := false
		if explicit != nil {
			enabled = *explicit
		} else {
			enabled = evalPriorEnabled(state, intervention)
		}
		if !enabled || route.IsFixed(tier) {
			return nil
		}
		return loadEvalPriors(state, tier)
	}
}

func evalPriorEnabled(state, intervention string) bool {
	raw, err := os.ReadFile(cost.ConfigPath(state))
	if err != nil {
		return false
	}
	var cfg struct {
		Interventions []struct {
			ID     string `json:"id"`
			Config struct {
				EvalPrior bool `json:"eval_prior"`
			} `json:"config"`
		} `json:"interventions"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false
	}
	for _, iv := range cfg.Interventions {
		if iv.ID == intervention {
			return iv.Config.EvalPrior
		}
	}
	return false
}

func loadEvalPriors(state, tier string) map[string]route.Prior {
	pf, err := cost.ReadEvalPrior(state)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "paddock route: eval prior:", err)
		return nil
	}
	entries := pf.Tiers[tier]
	if len(entries) == 0 {
		return nil
	}
	out := make(map[string]route.Prior, len(entries))
	for model, e := range entries {
		out[model] = route.Prior{Alpha: e.Alpha, Beta: e.Beta}
	}
	return out
}

// routePick never fails a spawn over the ledger: if its stats cannot be read, the pick is uniform.
func routePick(in io.Reader, out io.Writer, stats armStats, speeds decodeSpeeds, priors armPriors) (int, error) {
	var req route.Request
	if err := json.NewDecoder(in).Decode(&req); err != nil {
		return 2, fmt.Errorf("route pick: read request: %w", err)
	}
	var basis string
	if req.Facts != nil {
		p := route.Place(*req.Facts, req.Floor, req.Tiers, req.Reviewers, req.Authors)
		req.Tier, req.Arms, basis = p.Tier, p.Arms, p.Basis
	}
	if len(req.Arms) == 0 {
		return 2, fmt.Errorf("route pick: tier %q has no arms", req.Tier)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	got, err := stats(ctx, req.Intervention, req.Tier)
	if err != nil {
		fmt.Fprintln(os.Stderr, "paddock route pick: ledger:", err)
		got = nil
	}
	var p map[string]route.Prior
	if priors != nil {
		p = priors(req.Intervention, req.Tier, req.EvalPrior)
	}
	pick := route.ChooseIn(req.Tier, req.Arms, got, p, route.Rand(req.Seed))
	var tps map[string]float64
	if speeds != nil {
		if tps, err = speeds(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "paddock route pick: ledger:", err)
		}
	}
	res := pickOut{Model: pick.Model, Tier: req.Tier, Basis: basis, Policy: pick.Policy, Stats: make(map[string]armOut, len(pick.Stats))}
	for model, s := range pick.Stats {
		a := armOut{Stat: s}
		if v, ok := tps[model]; ok {
			a.DecodeTPSP50 = &v
		}
		res.Stats[model] = a
	}
	if err := json.NewEncoder(out).Encode(res); err != nil {
		return 1, fmt.Errorf("route pick: write pick: %w", err)
	}
	return 0, nil
}
