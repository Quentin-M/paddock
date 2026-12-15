package cost

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// ArmStat is what one model earned among the route decisions of an intervention and tier.
type ArmStat struct {
	N        int // decisions
	Verified int
	Passed   int
	CostUSD  float64
}

// ArmStats counts, per model, the route decisions of intervention whose action tier is tier and
// that the intervention's current config made, matched on the config version the decision carries.
// Verified and Passed follow Verdict; CostUSD sums the cost_usd the outcomes report. An
// intervention that left config.json has no current config and no stats; one config.json never
// named counts every decision.
func (l *Ledger) ArmStats(ctx context.Context, intervention, tier string) (map[string]ArmStat, error) {
	cfgs, err := l.configs(ctx)
	if err != nil {
		return nil, err
	}
	current, named := cfgs.current[intervention]
	if named && current == nil {
		return map[string]ArmStat{}, nil
	}
	where := `d.kind = 'route' AND d.intervention = ? AND d.tier = ? AND d.model != ''`
	decisions, err := l.decisions(ctx, where, intervention, tier)
	if err != nil {
		return nil, err
	}
	signals, err := l.mergedSignals(ctx, where, intervention, tier)
	if err != nil {
		return nil, err
	}
	grade, err := l.newGrader(ctx, decisions, signals)
	if err != nil {
		return nil, err
	}
	out := map[string]ArmStat{}
	for _, d := range decisions {
		if current != nil && d.version != *current {
			continue
		}
		s := out[d.model]
		s.N++
		v := grade.of(d, signals[d.id])
		if v.Verified {
			s.Verified++
		}
		if v.Passed {
			s.Passed++
		}
		s.CostUSD += v.CostUSD
		out[d.model] = s
	}
	return out, nil
}

// configKey names one version of one intervention.
type configKey struct{ id, version string }

// config is one row of the intervention table: a version, when it was first seen and when it left
// config.json.
type config struct {
	started int64
	ended   *int64
}

type configs struct {
	rows map[configKey]*config
	// current maps every id config.json has named to its current version, nil once it left.
	current map[string]*string
}

func (l *Ledger) configs(ctx context.Context) (configs, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT id, version, started, ended FROM intervention ORDER BY seq`)
	if err != nil {
		return configs{}, err
	}
	defer rows.Close()
	out := configs{rows: map[configKey]*config{}, current: map[string]*string{}}
	for rows.Next() {
		var id, version string
		c := &config{}
		if err := rows.Scan(&id, &version, &c.started, &c.ended); err != nil {
			return configs{}, err
		}
		out.rows[configKey{id, version}] = c
		if _, ok := out.current[id]; !ok {
			out.current[id] = nil
		}
		if c.ended == nil {
			v := version
			out.current[id] = &v
		}
	}
	return out, rows.Err()
}

type decisionRow struct {
	id, kind, intervention, version, variant, model, tier, harness, session string
	failOpen                                                                bool
	ts                                                                      int64
}

func (l *Ledger) decisions(ctx context.Context, where string, args ...any) ([]decisionRow, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT d.id, d.kind, d.intervention, d.version, d.variant, d.model, d.tier, d.harness, d.session,
		coalesce(json_extract(d.action, '$.fail_open'), 0), d.ts FROM decision d WHERE `+where+` ORDER BY d.ts, d.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []decisionRow
	for rows.Next() {
		var d decisionRow
		if err := rows.Scan(&d.id, &d.kind, &d.intervention, &d.version, &d.variant, &d.model, &d.tier, &d.harness, &d.session, &d.failOpen, &d.ts); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// outcomeRow is one outcome entry of a decision.
type outcomeRow struct {
	ts  int64
	sig map[string]any
}

// outcomeRows lists the outcomes of the decisions matching where, oldest first, per decision.
func (l *Ledger) outcomeRows(ctx context.Context, where string, args ...any) (map[string][]outcomeRow, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT o.decision, o.ts, o.signals FROM outcome o JOIN decision d ON d.id = o.decision
		WHERE `+where+` ORDER BY o.ts, o.rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]outcomeRow{}
	for rows.Next() {
		var id, raw string
		var o outcomeRow
		if err := rows.Scan(&id, &o.ts, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &o.sig); err != nil {
			return nil, fmt.Errorf("outcome of %s: %w", id, err)
		}
		out[id] = append(out[id], o)
	}
	return out, rows.Err()
}

// foldSignals merges the outcomes stamped after since, oldest first. A later outcome overrides the
// keys it repeats, except a failure: the child's exit 1 survives the parent's later exit 0.
func foldSignals(rows []outcomeRow, since int64) map[string]any {
	out := map[string]any{}
	for _, o := range rows {
		if o.ts <= since {
			continue
		}
		for k, v := range o.sig {
			if !failed(k, out[k]) {
				out[k] = v
			}
		}
	}
	return out
}

// mergedSignals folds every outcome of the decisions matching where into one signal set per decision.
func (l *Ledger) mergedSignals(ctx context.Context, where string, args ...any) (map[string]map[string]any, error) {
	rows, err := l.outcomeRows(ctx, where, args...)
	if err != nil {
		return nil, err
	}
	out := make(map[string]map[string]any, len(rows))
	for id, rs := range rows {
		out[id] = foldSignals(rs, math.MinInt64)
	}
	return out, nil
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
	case "manual":
		return value == "reject"
	}
	return false
}

// Grade bases name the signal that decided a route decision's grade, strongest first.
const (
	BasisManual      = "manual"
	BasisCrash       = "crash"
	BasisRetry       = "retry"
	BasisTests       = "tests"
	BasisReviewer    = "reviewer"
	BasisRework      = "rework"
	BasisRediscovery = "rediscovery"
	// BasisReviewed grades a reviewer decision by the work it reviewed.
	BasisReviewed = "reviewed"
)

// Result is how one route decision turned out.
type Result struct {
	// Verified: a signal that could have passed or failed the work fired: Q's label, tests, a
	// reviewer, or the parent's rework or rediscovery window. A hard fail or a rejection counts too.
	Verified bool
	// Passed: not failed, and Q accepted it, tests passed, the reviewer said PASS, or, with no
	// reviewer verdict, the parent closed its window without redoing the work.
	Passed bool
	// Failed: a hard fail, a rejection, or, unless Q accepted the work, tests that ran and failed or
	// a parent that redid it.
	Failed bool
	// Accepted: Q accepted it by hand.
	Accepted bool
	// Confirmed: not failed, and the tests passed or Q accepted it. A reviewer's PASS does not count.
	Confirmed bool
	// Basis is the Basis* signal that decided a verified grade, "" when unverified.
	Basis   string
	CostUSD float64
}

// Verdict reads a decision's merged outcome signals. A hard fail is a non-zero exit_code, aborted,
// a yield_status of aborted, or a retry_failure. Rejected is a manual reject, or a rejected_by
// decision id unless Q accepted it by hand; a manual reject beats a manual accept. rework and
// rediscovery ("pass" or "fail") are the parent's verdict once a child returned.
func Verdict(sig map[string]any) Result {
	var r Result
	if v, ok := sig["cost_usd"].(float64); ok {
		r.CostUSD = v
	}
	tests, _ := sig["tests"].(map[string]any)
	ran, _ := tests["ran"].(bool)
	testsPassed, _ := tests["passed"].(bool)
	reviewer, _ := sig["reviewer"].(string)
	rework, _ := sig["rework"].(string)
	rediscovery, _ := sig["rediscovery"].(string)
	hardFail := failed("exit_code", sig["exit_code"]) || failed("aborted", sig["aborted"]) ||
		failed("retry_failure", sig["retry_failure"]) || failed("yield_status", sig["yield_status"])
	rejected := failed("rejected_by", sig["rejected_by"])
	manual := strings.ToLower(fmt.Sprint(sig["manual"]))
	accepted := false
	switch manual {
	case "accept":
		accepted, rejected = true, false
	case "reject":
		rejected = true
	default:
		manual = ""
	}
	window := reviewer == "" && (rework == "pass" || rediscovery == "pass")
	r.Accepted = accepted
	r.Failed = hardFail || rejected || !accepted && (ran && !testsPassed || rework == "fail" || rediscovery == "fail")
	r.Passed = !r.Failed && (accepted || ran && testsPassed || reviewer == "PASS" || window)
	r.Confirmed = !r.Failed && (accepted || ran && testsPassed)
	r.Verified = r.Failed || r.Passed || manual != "" || ran || reviewer != "" || rework != "" || rediscovery != ""
	for _, b := range []struct {
		basis      string
		fail, pass bool
		undecided  bool
	}{
		{BasisManual, manual == "reject", accepted, false},
		{BasisCrash, hardFail, false, false},
		{BasisRetry, rejected, false, false},
		{BasisTests, ran && !testsPassed, ran && testsPassed, false},
		{BasisReviewer, false, reviewer == "PASS", reviewer != ""},
		{BasisRework, rework == "fail", rework == "pass", false},
		{BasisRediscovery, rediscovery == "fail", rediscovery == "pass", false},
	} {
		if r.Failed && b.fail || r.Passed && b.pass || !r.Failed && !r.Passed && b.undecided {
			r.Basis = b.basis
			break
		}
	}
	return r
}

// reviewerTier is the tier of decisions that pick the reviewer's model.
const reviewerTier = "fixed:reviewer"

// grader scores decisions. A reviewer decision is graded by what happened to the work it reviewed
// after its verdict; every other decision by its own outcomes.
type grader struct {
	outcomes map[string][]outcomeRow
	retried  map[string]bool
}

func (l *Ledger) newGrader(ctx context.Context, decisions []decisionRow, signals map[string]map[string]any) (*grader, error) {
	g := &grader{outcomes: map[string][]outcomeRow{}, retried: map[string]bool{}}
	var ids []any
	seen := map[string]bool{}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	var reviewed []any
	for _, d := range decisions {
		if d.tier != reviewerTier {
			continue
		}
		add(d.id)
		if id, _ := signals[d.id]["reviewed"].(string); id != "" {
			add(id)
			reviewed = append(reviewed, id)
		}
	}
	if len(ids) == 0 {
		return g, nil
	}
	var err error
	if g.outcomes, err = l.outcomeRows(ctx, `d.id IN (?`+strings.Repeat(`,?`, len(ids)-1)+`)`, ids...); err != nil {
		return nil, err
	}
	if len(reviewed) == 0 {
		return g, nil
	}
	rows, err := l.db.QueryContext(ctx, `SELECT json_extract(links, '$.retry_of') FROM decision WHERE json_extract(links, '$.retry_of') IN (?`+
		strings.Repeat(`,?`, len(reviewed)-1)+`)`, reviewed...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		g.retried[id] = true
	}
	return g, rows.Err()
}

// of grades d. A reviewer's PASS is a hit or a miss only on evidence stamped after the verdict:
// tests that passed before the review say nothing about whether the review was right.
func (g *grader) of(d decisionRow, sig map[string]any) Result {
	if d.tier != reviewerTier {
		return Verdict(sig)
	}
	r := Result{}
	if v, ok := sig["cost_usd"].(float64); ok {
		r.CostUSD = v
	}
	verdict, _ := sig["reviewer"].(string)
	id, _ := sig["reviewed"].(string)
	target := g.outcomes[id]
	if len(target) == 0 {
		return r
	}
	var at int64 = math.MinInt64
	for _, o := range g.outcomes[d.id] {
		if _, ok := o.sig["reviewer"]; ok {
			at = max(at, o.ts)
		}
	}
	if at == math.MinInt64 {
		return r
	}
	whole, after := Verdict(foldSignals(target, math.MinInt64)), Verdict(foldSignals(target, at))
	switch {
	case verdict == "PASS" && after.Failed:
		r.Verified = true
	case verdict == "PASS" && !whole.Failed && after.Confirmed:
		r.Verified, r.Passed = true, true
	case verdict == "CHANGES_NEEDED" && whole.Accepted && after.Accepted && !g.retried[id]:
		r.Verified = true
	}
	if r.Verified {
		r.Basis = BasisReviewed
	}
	return r
}

// SubagentDecodeP50 is the median decode speed (tokens per second) of the subagent requests of each
// model, over the requests long enough to time. A model with none is absent. Informational: no
// policy reads it.
func (l *Ledger) SubagentDecodeP50(ctx context.Context) (map[string]float64, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT model, decode_tps FROM request WHERE agent_kind = 'sub' AND decode_tps IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byModel := map[string][]float64{}
	for rows.Next() {
		var model string
		var tps float64
		if err := rows.Scan(&model, &tps); err != nil {
			return nil, err
		}
		byModel[model] = append(byModel[model], tps)
	}
	out := make(map[string]float64, len(byModel))
	for model, v := range byModel {
		out[model] = *quantile(v, 0.5)
	}
	return out, rows.Err()
}
