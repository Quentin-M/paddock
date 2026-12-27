package cost

import (
	"context"
	"encoding/json"
	"fmt"
)

// configKey names one version of one intervention.
type configKey struct{ id, version string }

// config is one row of the intervention table: a version, when it was first seen and when it left
// config.json.
type config struct {
	started int64
	ended   *int64
}

type configs map[configKey]*config

func (l *Ledger) configs(ctx context.Context) (configs, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT id, version, started, ended FROM intervention ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := configs{}
	for rows.Next() {
		var id, version string
		c := &config{}
		if err := rows.Scan(&id, &version, &c.started, &c.ended); err != nil {
			return nil, err
		}
		out[configKey{id, version}] = c
	}
	return out, rows.Err()
}

type decisionRow struct {
	id, kind, intervention, version, variant, tier string
	failOpen                                       bool
}

func (l *Ledger) decisions(ctx context.Context, where string, args ...any) ([]decisionRow, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT d.id, d.kind, d.intervention, d.version, d.variant, d.tier,
		coalesce(json_extract(d.action, '$.fail_open'), 0) FROM decision d WHERE `+where+` ORDER BY d.ts, d.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []decisionRow
	for rows.Next() {
		var d decisionRow
		if err := rows.Scan(&d.id, &d.kind, &d.intervention, &d.version, &d.variant, &d.tier, &d.failOpen); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// mergedSignals folds every outcome of the decisions matching where into one signal set per
// decision, oldest first. A later outcome overrides the keys it repeats, except a failure: the
// child's exit 1 survives the parent's later exit 0.
func (l *Ledger) mergedSignals(ctx context.Context, where string, args ...any) (map[string]map[string]any, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT o.decision, o.signals FROM outcome o JOIN decision d ON d.id = o.decision
		WHERE `+where+` ORDER BY o.ts, o.rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]any{}
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var sig map[string]any
		if err := json.Unmarshal([]byte(raw), &sig); err != nil {
			return nil, fmt.Errorf("outcome of %s: %w", id, err)
		}
		got := out[id]
		if got == nil {
			got = map[string]any{}
			out[id] = got
		}
		for k, v := range sig {
			if !failed(k, got[k]) {
				got[k] = v
			}
		}
	}
	return out, rows.Err()
}

// failed reports whether value, held under signal key, is a failure that no later outcome erases.
func failed(key string, value any) bool {
	switch key {
	case "exit_code":
		code, ok := value.(float64)
		return ok && code != 0
	case "aborted", "retry_failure":
		b, _ := value.(bool)
		return b
	case "yield_status":
		return value == "aborted"
	case "rejected_by":
		by, _ := value.(string)
		return by != ""
	}
	return false
}

// Grade bases name the signal that decided a route decision's grade, strongest first.
const (
	BasisCrash = "crash"
	BasisRetry = "retry"
	BasisTests = "tests"
)

// Result is how one route decision turned out.
type Result struct {
	// Verified: a signal that could have passed or failed the work fired: a hard fail, a
	// rejection or a test run.
	Verified bool
	// Passed: not failed, and the tests passed.
	Passed bool
	// Basis is the Basis* signal that decided a verified grade, "" when unverified.
	Basis   string
	CostUSD float64
}

// Verdict reads a decision's merged outcome signals. A hard fail is a non-zero exit_code, aborted,
// a yield_status of aborted, or a retry_failure; rejected_by names the decision that redid the
// work; either beats the tests.
func Verdict(sig map[string]any) Result {
	var r Result
	if v, ok := sig["cost_usd"].(float64); ok {
		r.CostUSD = v
	}
	tests, _ := sig["tests"].(map[string]any)
	ran, _ := tests["ran"].(bool)
	switch {
	case failed("exit_code", sig["exit_code"]) || failed("aborted", sig["aborted"]) ||
		failed("retry_failure", sig["retry_failure"]) || failed("yield_status", sig["yield_status"]):
		r.Basis = BasisCrash
	case failed("rejected_by", sig["rejected_by"]):
		r.Basis = BasisRetry
	case ran:
		r.Basis = BasisTests
		r.Passed, _ = tests["passed"].(bool)
	}
	r.Verified = r.Basis != ""
	return r
}
