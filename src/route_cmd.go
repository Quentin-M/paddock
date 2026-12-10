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
	return routePick(os.Stdin, os.Stdout, ledgerStats(stateDir(env)))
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

type armStats func(ctx context.Context, intervention, tier string) (map[string]route.Stat, error)

// routePick never fails a spawn over the ledger: if its stats cannot be read, the pick is uniform.
func routePick(in io.Reader, out io.Writer, stats armStats) (int, error) {
	var req route.Request
	if err := json.NewDecoder(in).Decode(&req); err != nil {
		return 2, fmt.Errorf("route pick: read request: %w", err)
	}
	if len(req.Arms) == 0 {
		return 2, errors.New("route pick: no arms")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	got, err := stats(ctx, req.Intervention, req.Tier)
	if err != nil {
		fmt.Fprintln(os.Stderr, "paddock route pick: ledger:", err)
		got = nil
	}
	if err := json.NewEncoder(out).Encode(route.Choose(req.Arms, got, route.Rand(req.Seed))); err != nil {
		return 1, fmt.Errorf("route pick: write pick: %w", err)
	}
	return 0, nil
}
