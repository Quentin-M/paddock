package cost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"text/tabwriter"

	"github.com/Quentin-M/paddock/fsx"
)

// EvalPriorMaxWeight caps the total Beta pseudo-count weight (alpha + beta) of an offline eval
// prior strictly below route.MinVerified (30), so 30 live outcomes outweigh the prior 3:1.
const EvalPriorMaxWeight = 10

// EvalPriorEntry is the Beta pseudo-count prior for one model in one router tier.
type EvalPriorEntry struct {
	Alpha    float64 `json:"alpha"`
	Beta     float64 `json:"beta"`
	Trials   int     `json:"trials"`
	Passed   int     `json:"passed"`
	PassRate float64 `json:"pass_rate"`
	Weight   float64 `json:"weight"`
}

// EvalPriorFile is the JSON file written by `paddock eval prior --write` and read by the router.
type EvalPriorFile struct {
	Version   int                                  `json:"v"`
	Generated int64                                `json:"generated"`
	MaxWeight float64                              `json:"max_weight"`
	Tiers     map[string]map[string]EvalPriorEntry `json:"tiers"`
}

// EvalPrior computes per-(tier, model) Beta pseudo-counts from eval_trial rows, counting only the
// latest task_version per task unless allVersions is set.
func (l *Ledger) EvalPrior(ctx context.Context, allVersions bool) (EvalPriorFile, error) {
	trials, err := l.queryEvalTrials(ctx, EvalFilter{AllVersions: allVersions})
	if err != nil {
		return EvalPriorFile{}, fmt.Errorf("eval prior: %w", err)
	}
	if !allVersions {
		trials = filterLatestEvalVersions(trials)
	}
	type key struct {
		tier, model string
	}
	type counts struct {
		trials, passed int
	}
	groups := map[key]*counts{}
	for _, t := range trials {
		if t.tier == "" || t.model == "" {
			continue
		}
		k := key{tier: t.tier, model: t.model}
		c := groups[k]
		if c == nil {
			c = &counts{}
			groups[k] = c
		}
		c.trials++
		if t.pass {
			c.passed++
		}
	}
	out := EvalPriorFile{
		Version:   1,
		Generated: now().UnixMilli(),
		MaxWeight: EvalPriorMaxWeight,
		Tiers:     map[string]map[string]EvalPriorEntry{},
	}
	for k, c := range groups {
		p := float64(c.passed) / float64(c.trials)
		w := min(float64(c.trials), float64(EvalPriorMaxWeight))
		if out.Tiers[k.tier] == nil {
			out.Tiers[k.tier] = map[string]EvalPriorEntry{}
		}
		out.Tiers[k.tier][k.model] = EvalPriorEntry{
			Alpha:    w * p,
			Beta:     w * (1 - p),
			Trials:   c.trials,
			Passed:   c.passed,
			PassRate: p,
			Weight:   w,
		}
	}
	return out, nil
}

// WriteEvalPrior stores p at <state>/eval/prior.json atomically.
func WriteEvalPrior(state string, p EvalPriorFile) error {
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("write eval prior: %w", err)
	}
	b = append(b, '\n')
	if err := fsx.Write(EvalPriorPath(state), b); err != nil {
		return fmt.Errorf("write eval prior: %w", err)
	}
	return nil
}

// ReadEvalPrior reads <state>/eval/prior.json.
func ReadEvalPrior(state string) (EvalPriorFile, error) {
	path := EvalPriorPath(state)
	b, err := os.ReadFile(path)
	if err != nil {
		return EvalPriorFile{}, err
	}
	var p EvalPriorFile
	if err := json.Unmarshal(b, &p); err != nil {
		return EvalPriorFile{}, fmt.Errorf("eval prior %s: %w", path, err)
	}
	return p, nil
}

// WriteJSON prints the prior table as indented JSON.
func (p EvalPriorFile) WriteJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(p)
}

// WriteText prints the per-tier Beta priors as an aligned table.
func (p EvalPriorFile) WriteText(w io.Writer) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TIER\tMODEL\tTRIALS\tPASSED\tPASS-RATE\tWEIGHT\tALPHA\tBETA")
	tiers := make([]string, 0, len(p.Tiers))
	for tier := range p.Tiers {
		tiers = append(tiers, tier)
	}
	slices.Sort(tiers)
	for _, tier := range tiers {
		models := make([]string, 0, len(p.Tiers[tier]))
		for m := range p.Tiers[tier] {
			models = append(models, m)
		}
		slices.Sort(models)
		for _, m := range models {
			e := p.Tiers[tier][m]
			fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%.1f%%\t%.1f\t%.2f\t%.2f\n",
				tier, m, e.Trials, e.Passed, e.PassRate*100, e.Weight, e.Alpha, e.Beta)
		}
	}
	return tw.Flush()
}
