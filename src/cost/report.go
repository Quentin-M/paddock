package cost

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

// Grouping names the report's rows.
const (
	ByDay          = "day"
	ByModel        = "model"
	ByIntervention = "intervention"
	ByAgent        = "agent"
)

// SpendRow is the requests of one day, model or agent.
type SpendRow struct {
	Key               string  `json:"key"`
	Requests          int     `json:"requests"`
	Input             int64   `json:"input"`
	Output            int64   `json:"output"`
	CacheRead         int64   `json:"cache_read"`
	CacheWrite5m      int64   `json:"cache_write_5m"`
	CacheWrite1h      int64   `json:"cache_write_1h"`
	CostUSD           float64 `json:"cost_usd"`
	CostInputUSD      float64 `json:"cost_input_usd"`
	CostOutputUSD     float64 `json:"cost_output_usd"`
	CostCacheReadUSD  float64 `json:"cost_cache_read_usd"`
	CostCacheWriteUSD float64 `json:"cost_cache_write_usd"`
	ContextP50        int64   `json:"context_p50"`
	ContextP90        int64   `json:"context_p90"`
	// TTFTP50 is the median time to first token in ms over requests with timing. DecodeP50 and
	// DecodeP10 are tokens per second after the first token, over the TimedN requests long enough
	// to measure; all three are nil when there are none.
	TTFTP50   *float64 `json:"ttft_p50_ms"`
	DecodeP50 *float64 `json:"decode_p50_tps"`
	DecodeP10 *float64 `json:"decode_p10_tps"`
	TimedN    int      `json:"timed_n"`
}

// VariantRow is one variant of one intervention config version, split by tier for route decisions.
// Version is the config version the decisions carry, "" for decisions written before versions.
// Pass rate and its interval are over verified decisions; the refetch figures cover the decisions
// of guard interventions that have an outcome. FailOpen rows are the decisions that kept omp's
// model. Started and Ended (unix ms) say when the config version was first seen and when it left
// config.json; both are absent for a version the ledger has no row for.
type VariantRow struct {
	Intervention string   `json:"intervention"`
	Version      string   `json:"version"`
	Kind         string   `json:"kind"`
	Tier         string   `json:"tier"`
	Variant      string   `json:"variant"`
	FailOpen     bool     `json:"fail_open"`
	Started      *int64   `json:"started,omitempty"`
	Ended        *int64   `json:"ended,omitempty"`
	N            int      `json:"n"`
	Verified     int      `json:"verified"`
	Passed       int      `json:"passed"`
	PassRate     *float64 `json:"pass_rate"`
	WilsonLow    *float64 `json:"wilson_low"`
	WilsonHigh   *float64 `json:"wilson_high"`
	CostUSD      float64  `json:"cost_usd"`
	USDPerPass   *float64 `json:"usd_per_pass"`
	Outcomes     int      `json:"outcomes"`
	Refetches    int      `json:"refetches"`
	RefetchRate  *float64 `json:"refetch_rate"`
	// Reviews, ChangesNeeded, ChangesNeededRate and USDPerReview cover reviewer decisions (tier
	// fixed:reviewer) that reported a verdict, so a reviewer that blocks everything shows.
	Reviews           int      `json:"reviews"`
	ChangesNeeded     int      `json:"changes_needed"`
	ChangesNeededRate *float64 `json:"changes_needed_rate"`
	USDPerReview      *float64 `json:"usd_per_review"`
	// GradeBasis counts the verified decisions by the Basis* signal that graded them.
	GradeBasis map[string]int `json:"grade_basis,omitempty"`
}

// Report is the ledger summed by one grouping. Rows are SpendRow, or VariantRow by intervention.
type Report struct {
	By    string `json:"by"`
	Since string `json:"since,omitempty"`
	Rows  any    `json:"rows"`
}

// Report sums the ledger from since (zero for all of it) by day, model, intervention or agent.
func (l *Ledger) Report(ctx context.Context, by string, since time.Time) (Report, error) {
	r := Report{By: by}
	if !since.IsZero() {
		r.Since = since.UTC().Format(time.DateOnly)
	}
	var err error
	switch by {
	case ByDay, ByModel, ByAgent:
		r.Rows, err = l.spend(ctx, by, since)
	case ByIntervention:
		r.Rows, err = l.variants(ctx, since)
	default:
		err = fmt.Errorf("report by %q: want day, model, intervention or agent", by)
	}
	return r, err
}

func sinceMillis(since time.Time) int64 {
	if since.IsZero() {
		return 0
	}
	return since.UnixMilli()
}

func (l *Ledger) spend(ctx context.Context, by string, since time.Time) ([]SpendRow, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT harness, agent_kind, model, ts, input, output, cache_read, cache_write_5m,
		cache_write_1h, cost_usd, cost_input, cost_output, cost_cache_read, cost_cache_write, context_tokens,
		ttft_ms, decode_tps FROM request WHERE ts >= ? ORDER BY ts, key`, sinceMillis(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := map[string]*SpendRow{}
	contexts := map[string][]int64{}
	ttfts, decodes := map[string][]float64{}, map[string][]float64{}
	for rows.Next() {
		var harness, kind, model string
		var ts, ctxTokens int64
		var s SpendRow
		var ttft, tps sql.NullFloat64
		if err := rows.Scan(&harness, &kind, &model, &ts, &s.Input, &s.Output, &s.CacheRead, &s.CacheWrite5m, &s.CacheWrite1h,
			&s.CostUSD, &s.CostInputUSD, &s.CostOutputUSD, &s.CostCacheReadUSD, &s.CostCacheWriteUSD, &ctxTokens, &ttft, &tps); err != nil {
			return nil, err
		}
		var key string
		switch by {
		case ByDay:
			key = time.UnixMilli(ts).UTC().Format(time.DateOnly)
		case ByModel:
			key = model
		case ByAgent:
			key = harness + "/" + kind
		}
		g := groups[key]
		if g == nil {
			g = &SpendRow{Key: key}
			groups[key] = g
		}
		g.Requests++
		g.Input += s.Input
		g.Output += s.Output
		g.CacheRead += s.CacheRead
		g.CacheWrite5m += s.CacheWrite5m
		g.CacheWrite1h += s.CacheWrite1h
		g.CostUSD += s.CostUSD
		g.CostInputUSD += s.CostInputUSD
		g.CostOutputUSD += s.CostOutputUSD
		g.CostCacheReadUSD += s.CostCacheReadUSD
		g.CostCacheWriteUSD += s.CostCacheWriteUSD
		contexts[key] = append(contexts[key], ctxTokens)
		if ttft.Valid {
			ttfts[key] = append(ttfts[key], ttft.Float64)
		}
		if tps.Valid {
			decodes[key] = append(decodes[key], tps.Float64)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]SpendRow, 0, len(groups))
	for key, g := range groups {
		g.ContextP50, g.ContextP90 = percentile(contexts[key], 0.5), percentile(contexts[key], 0.9)
		g.TimedN = len(decodes[key])
		g.TTFTP50 = quantile(ttfts[key], 0.5)
		g.DecodeP50, g.DecodeP10 = quantile(decodes[key], 0.5), quantile(decodes[key], 0.1)
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b SpendRow) int {
		if by != ByDay && a.CostUSD != b.CostUSD {
			if a.CostUSD > b.CostUSD {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Key, b.Key)
	})
	return out, nil
}

// quantile is the nearest-rank quantile of v, which it sorts; nil for no values.
func quantile(v []float64, p float64) *float64 {
	if len(v) == 0 {
		return nil
	}
	slices.Sort(v)
	q := v[max(int(math.Ceil(p*float64(len(v))))-1, 0)]
	return &q
}

// percentile is the nearest-rank percentile of v, which it sorts.
func percentile(v []int64, p float64) int64 {
	if len(v) == 0 {
		return 0
	}
	slices.Sort(v)
	return v[int(math.Ceil(p*float64(len(v))))-1]
}

func (l *Ledger) variants(ctx context.Context, since time.Time) ([]VariantRow, error) {
	where := `d.ts >= ?`
	decisions, err := l.decisions(ctx, where, sinceMillis(since))
	if err != nil {
		return nil, err
	}
	signals, err := l.mergedSignals(ctx, where, sinceMillis(since))
	if err != nil {
		return nil, err
	}
	cfgs, err := l.configs(ctx)
	if err != nil {
		return nil, err
	}
	sessionUSD, err := l.sessionSpend(ctx)
	if err != nil {
		return nil, err
	}
	grade, err := l.newGrader(ctx, decisions, signals)
	if err != nil {
		return nil, err
	}
	type key struct {
		intervention, kind, tier, variant string
		failOpen                          bool
		version                           string
	}
	groups := map[key]*VariantRow{}
	for _, d := range decisions {
		k := key{intervention: d.intervention, kind: d.kind, tier: d.tier, variant: d.variant, failOpen: d.failOpen, version: d.version}
		g := groups[k]
		if g == nil {
			g = &VariantRow{Intervention: d.intervention, Version: d.version, Kind: d.kind, Tier: d.tier, Variant: d.variant, FailOpen: d.failOpen}
			if c := cfgs.rows[configKey{d.intervention, d.version}]; c != nil {
				g.Started, g.Ended = &c.started, c.ended
			}
			groups[k] = g
		}
		g.N++
		sig, hasOutcome := signals[d.id]
		v := grade.of(d, sig)
		if d.tier == reviewerTier {
			switch sig["reviewer"] {
			case "PASS":
				g.Reviews++
			case "CHANGES_NEEDED":
				g.Reviews++
				g.ChangesNeeded++
			}
		}
		if v.Verified {
			g.Verified++
			if g.GradeBasis == nil {
				g.GradeBasis = map[string]int{}
			}
			g.GradeBasis[v.Basis]++
		}
		if v.Passed {
			g.Passed++
		}
		if d.kind == "main.model" {
			v.CostUSD = sessionUSD[d.harness+"/"+d.session]
		}
		g.CostUSD += v.CostUSD
		if hasOutcome {
			g.Outcomes++
			if refetch, _ := sig["refetch"].(bool); refetch {
				g.Refetches++
			}
		}
	}
	out := make([]VariantRow, 0, len(groups))
	for _, g := range groups {
		if g.Verified > 0 {
			p := float64(g.Passed) / float64(g.Verified)
			lo, hi := wilson(g.Passed, g.Verified)
			g.PassRate, g.WilsonLow, g.WilsonHigh = &p, &lo, &hi
		}
		if g.Passed > 0 {
			c := g.CostUSD / float64(g.Passed)
			g.USDPerPass = &c
		}
		if strings.HasPrefix(g.Kind, "guard.") && g.Outcomes > 0 {
			r := float64(g.Refetches) / float64(g.Outcomes)
			g.RefetchRate = &r
		}
		if g.Reviews > 0 {
			r := float64(g.ChangesNeeded) / float64(g.Reviews)
			c := g.CostUSD / float64(g.Reviews)
			g.ChangesNeededRate, g.USDPerReview = &r, &c
		}
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b VariantRow) int {
		return strings.Compare(a.sortKey(), b.sortKey())
	})
	return out, nil
}

func (v VariantRow) sortKey() string {
	started := int64(0)
	if v.Started != nil {
		started = *v.Started
	}
	failOpen := "0"
	if v.FailOpen {
		failOpen = "1"
	}
	return fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%020d\x00%s", v.Intervention, v.Kind, v.Tier, failOpen, v.Variant, started, v.Version)
}

// sessionSpend is what every request of each session cost, keyed harness/session: a main-model
// decision owns its whole session.
func (l *Ledger) sessionSpend(ctx context.Context) (map[string]float64, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT harness || '/' || session, sum(cost_usd) FROM request GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var key string
		var usd float64
		if err := rows.Scan(&key, &usd); err != nil {
			return nil, err
		}
		out[key] = usd
	}
	return out, rows.Err()
}

// z90 is the two-sided 90% normal quantile.
const z90 = 1.6448536269514722

// wilson is the 90% Wilson score interval for k successes in n trials.
func wilson(k, n int) (lo, hi float64) {
	nf := float64(n)
	p := float64(k) / nf
	den := 1 + z90*z90/nf
	centre := (p + z90*z90/(2*nf)) / den
	half := z90 * math.Sqrt(p*(1-p)/nf+z90*z90/(4*nf*nf)) / den
	return max(0, centre-half), min(1, centre+half)
}

// WriteJSON prints the report as one JSON document.
func (r Report) WriteJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// WriteText prints the report as an aligned table.
func (r Report) WriteText(w io.Writer) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	switch rows := r.Rows.(type) {
	case []SpendRow:
		speed := r.By == ByModel || r.By == ByAgent
		head := strings.ToUpper(r.By) + "\tREQS\tINPUT\tOUTPUT\tCACHE-READ\tWRITE-5M\tWRITE-1H\t$IN\t$OUT\t$READ\t$WRITE\t$TOTAL\tCTX-P50\tCTX-P90"
		if speed {
			head += "\tTTFT-P50\tDECODE-P50\tDECODE-P10\tN-TIMED"
		}
		fmt.Fprintln(tw, head)
		var total SpendRow
		for _, s := range rows {
			fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\t%d\t%.2f\t%.2f\t%.2f\t%.2f\t%.2f\t%d\t%d", s.Key, s.Requests, s.Input, s.Output,
				s.CacheRead, s.CacheWrite5m, s.CacheWrite1h, s.CostInputUSD, s.CostOutputUSD, s.CostCacheReadUSD, s.CostCacheWriteUSD,
				s.CostUSD, s.ContextP50, s.ContextP90)
			if speed {
				fmt.Fprintf(tw, "\t%s\t%s\t%s\t%d", figure(s.TTFTP50, "%.0fms"), figure(s.DecodeP50, "%.1f"), figure(s.DecodeP10, "%.1f"), s.TimedN)
			}
			fmt.Fprintln(tw)
			total.Requests += s.Requests
			total.CostUSD += s.CostUSD
		}
		fmt.Fprintf(tw, "total\t%d\t\t\t\t\t\t\t\t\t\t%.2f\t\t\n", total.Requests, total.CostUSD)
	case []VariantRow:
		fmt.Fprintln(tw, "INTERVENTION\tVERSION\tKIND\tTIER\tVARIANT\tN\tVERIFIED\tPASSED\tPASS-RATE\t90% INTERVAL\t$\t$/PASS\tREFETCH\tCHANGES-NEEDED\t$/REVIEW\tGRADE-BASIS")
		for _, v := range rows {
			variant := v.Variant
			if v.FailOpen {
				variant = "(fail-open)"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\t%.2f\t%s\t%s\t%s\t%s\t%s\n", v.Intervention, v.Version, v.Kind, v.Tier, variant, v.N, v.Verified, v.Passed,
				percent(v.PassRate), interval(v.WilsonLow, v.WilsonHigh), v.CostUSD, dollars(v.USDPerPass), refetch(v), changesNeeded(v), dollars(v.USDPerReview), gradeBasis(v.GradeBasis))
		}
	}
	return tw.Flush()
}

func figure(v *float64, format string) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf(format, *v)
}

func percent(p *float64) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f%%", *p*100)
}

func interval(lo, hi *float64) string {
	if lo == nil || hi == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f%%-%.1f%%", *lo*100, *hi*100)
}

func dollars(d *float64) string {
	if d == nil {
		return "-"
	}
	return fmt.Sprintf("%.4f", *d)
}

func refetch(v VariantRow) string {
	if v.RefetchRate == nil {
		return "-"
	}
	return fmt.Sprintf("%d/%d (%.1f%%)", v.Refetches, v.Outcomes, *v.RefetchRate*100)
}

func changesNeeded(v VariantRow) string {
	if v.ChangesNeededRate == nil {
		return "-"
	}
	return fmt.Sprintf("%d/%d (%.1f%%)", v.ChangesNeeded, v.Reviews, *v.ChangesNeededRate*100)
}

var basisOrder = []string{BasisManual, BasisCrash, BasisRetry, BasisTests, BasisReviewer, BasisReviewed, BasisRework, BasisRediscovery}

func gradeBasis(counts map[string]int) string {
	var parts []string
	for _, b := range basisOrder {
		if counts[b] > 0 {
			parts = append(parts, fmt.Sprintf("%s:%d", b, counts[b]))
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " ")
}
