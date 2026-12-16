package cost

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

// EvalFilter scopes an eval report.
type EvalFilter struct {
	Run         string
	Suite       string
	Tasks       string
	Since       time.Time
	AllVersions bool
}

// EvalModelRow summarises one model across the filtered eval trials.
type EvalModelRow struct {
	Model         string   `json:"model"`
	Tasks         int      `json:"tasks"`
	Trials        int      `json:"trials"`
	Passed        int      `json:"passed"`
	PassAt1       *float64 `json:"pass_at_1"`
	WilsonLow     *float64 `json:"wilson_low"`
	WilsonHigh    *float64 `json:"wilson_high"`
	K             int      `json:"k"`
	PassAtK       *float64 `json:"pass_at_k"`
	PassPowK      *float64 `json:"pass_pow_k"`
	MeanScore     *float64 `json:"mean_score"`
	CostUSD       float64  `json:"cost_usd"`
	USDPerPass    *float64 `json:"usd_per_pass"`
	DurationP50MS *int64   `json:"duration_p50_ms"`
	MeanDecodeTPS *float64 `json:"mean_decode_tps"`
	Timeouts      int      `json:"timeouts"`
	Capped        int      `json:"capped"`
	Errors        int      `json:"errors"`
}

// EvalTaskModel is one model's pass rate on one task.
type EvalTaskModel struct {
	Trials    int      `json:"trials"`
	Passed    int      `json:"passed"`
	PassRate  float64  `json:"pass_rate"`
	MeanScore *float64 `json:"mean_score,omitempty"`
	scoreSum  float64
}

// EvalTaskRow summarises one task across models; Suspect marks >= 4 trials with 0 passes everywhere.
type EvalTaskRow struct {
	Task        string                   `json:"task"`
	TaskVersion string                   `json:"task_version,omitempty"`
	Suite       string                   `json:"suite"`
	Tier        string                   `json:"tier"`
	Lang        string                   `json:"lang"`
	Trials      int                      `json:"trials"`
	Passed      int                      `json:"passed"`
	Suspect     bool                     `json:"suspect"`
	ByModel     map[string]EvalTaskModel `json:"by_model"`
}

// EvalReport holds the per-model and per-task tables of `paddock eval report`.
type EvalReport struct {
	Run         string         `json:"run,omitempty"`
	Suite       string         `json:"suite,omitempty"`
	TasksGlob   string         `json:"tasks_glob,omitempty"`
	Since       string         `json:"since,omitempty"`
	AllVersions bool           `json:"all_versions,omitempty"`
	Models      []EvalModelRow `json:"models"`
	Tasks       []EvalTaskRow  `json:"tasks"`
}

type evalTrialRow struct {
	task        string
	taskVersion string
	suite       string
	tier        string
	lang        string
	model       string
	started     int64
	durationMS  int64
	status      string
	pass        bool
	score       float64
	usd         float64
	decodeTPS   sql.NullFloat64
}

// EvalReport summarises eval_trial rows matching f, counting only the latest task_version per task
// unless f.AllVersions is set.
func (l *Ledger) EvalReport(ctx context.Context, f EvalFilter) (EvalReport, error) {
	if f.Tasks != "" {
		if _, err := path.Match(f.Tasks, ""); err != nil {
			return EvalReport{}, fmt.Errorf("eval report: tasks glob %q: %w", f.Tasks, err)
		}
	}
	rep := EvalReport{
		Run:         f.Run,
		Suite:       f.Suite,
		TasksGlob:   f.Tasks,
		AllVersions: f.AllVersions,
		Models:      []EvalModelRow{},
		Tasks:       []EvalTaskRow{},
	}
	if !f.Since.IsZero() {
		rep.Since = f.Since.UTC().Format(time.DateOnly)
	}
	trials, err := l.queryEvalTrials(ctx, f)
	if err != nil {
		return EvalReport{}, err
	}
	if !f.AllVersions {
		trials = filterLatestEvalVersions(trials)
	}
	if len(trials) == 0 {
		return rep, nil
	}

	type tc struct {
		n, c     int
		scoreSum float64
	}
	type modelAcc struct {
		row       EvalModelRow
		byTask    map[string]*tc
		scoreSum  float64
		durations []int64
		tpsSum    float64
		tpsN      int
	}
	type taskAcc struct {
		row      EvalTaskRow
		versions map[string]bool
	}
	models := map[string]*modelAcc{}
	tasks := map[string]*taskAcc{}

	for _, t := range trials {
		ma := models[t.model]
		if ma == nil {
			ma = &modelAcc{row: EvalModelRow{Model: t.model}, byTask: map[string]*tc{}}
			models[t.model] = ma
		}
		ma.row.Trials++
		if t.pass {
			ma.row.Passed++
		}
		ma.scoreSum += t.score
		ma.row.CostUSD += t.usd
		ma.durations = append(ma.durations, t.durationMS)
		if t.decodeTPS.Valid {
			ma.tpsSum += t.decodeTPS.Float64
			ma.tpsN++
		}
		switch t.status {
		case "timeout":
			ma.row.Timeouts++
		case "capped":
			ma.row.Capped++
		case "error":
			ma.row.Errors++
		}
		mt := ma.byTask[t.task]
		if mt == nil {
			mt = &tc{}
			ma.byTask[t.task] = mt
		}
		mt.n++
		mt.scoreSum += t.score
		if t.pass {
			mt.c++
		}

		ta := tasks[t.task]
		if ta == nil {
			ta = &taskAcc{
				row: EvalTaskRow{
					Task:    t.task,
					Suite:   t.suite,
					Tier:    t.tier,
					Lang:    t.lang,
					ByModel: map[string]EvalTaskModel{},
				},
				versions: map[string]bool{},
			}
			tasks[t.task] = ta
		}
		ta.versions[t.taskVersion] = true
		ta.row.Trials++
		if t.pass {
			ta.row.Passed++
		}
		tm := ta.row.ByModel[t.model]
		tm.Trials++
		tm.scoreSum += t.score
		if t.pass {
			tm.Passed++
		}
		ta.row.ByModel[t.model] = tm
	}

	rep.Models = make([]EvalModelRow, 0, len(models))
	for _, ma := range models {
		r := ma.row
		r.Tasks = len(ma.byTask)
		if r.Trials > 0 {
			p := float64(r.Passed) / float64(r.Trials)
			lo, hi := wilson(r.Passed, r.Trials)
			r.PassAt1, r.WilsonLow, r.WilsonHigh = &p, &lo, &hi
			ms := ma.scoreSum / float64(r.Trials)
			r.MeanScore = &ms
			p50 := percentile(ma.durations, 0.5)
			r.DurationP50MS = &p50
		}
		if r.Passed > 0 {
			c := r.CostUSD / float64(r.Passed)
			r.USDPerPass = &c
		}
		if ma.tpsN > 0 {
			avg := ma.tpsSum / float64(ma.tpsN)
			r.MeanDecodeTPS = &avg
		}
		if len(ma.byTask) > 0 {
			k := 0
			for _, mt := range ma.byTask {
				if k == 0 || mt.n < k {
					k = mt.n
				}
			}
			r.K = k
			var sumAt, sumPow float64
			for _, mt := range ma.byTask {
				sumAt += passAtK(mt.n, mt.c, k)
				sumPow += passPowK(mt.n, mt.c, k)
			}
			at := sumAt / float64(len(ma.byTask))
			pw := sumPow / float64(len(ma.byTask))
			r.PassAtK, r.PassPowK = &at, &pw
		}
		rep.Models = append(rep.Models, r)
	}
	slices.SortFunc(rep.Models, func(a, b EvalModelRow) int {
		if c := cmpOptFloatDesc(a.MeanScore, b.MeanScore); c != 0 {
			return c
		}
		if c := cmpOptFloatDesc(a.PassAt1, b.PassAt1); c != 0 {
			return c
		}
		if a.CostUSD != b.CostUSD {
			if a.CostUSD < b.CostUSD {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Model, b.Model)
	})

	rep.Tasks = make([]EvalTaskRow, 0, len(tasks))
	for _, ta := range tasks {
		r := ta.row
		if len(ta.versions) == 1 {
			for v := range ta.versions {
				r.TaskVersion = v
			}
		}
		for m, tm := range r.ByModel {
			if tm.Trials > 0 {
				tm.PassRate = float64(tm.Passed) / float64(tm.Trials)
				ms := tm.scoreSum / float64(tm.Trials)
				tm.MeanScore = &ms
			}
			r.ByModel[m] = tm
		}
		r.Suspect = r.Trials >= 4 && r.Passed == 0
		rep.Tasks = append(rep.Tasks, r)
	}
	slices.SortFunc(rep.Tasks, func(a, b EvalTaskRow) int {
		return strings.Compare(a.Task, b.Task)
	})
	return rep, nil
}

func (l *Ledger) queryEvalTrials(ctx context.Context, f EvalFilter) ([]evalTrialRow, error) {
	var conds []string
	var args []any
	if f.Run != "" {
		conds = append(conds, `run = ?`)
		args = append(args, f.Run)
	}
	if f.Suite != "" {
		conds = append(conds, `suite = ?`)
		args = append(args, f.Suite)
	}
	if !f.Since.IsZero() {
		conds = append(conds, `started >= ?`)
		args = append(args, sinceMillis(f.Since))
	}
	q := `SELECT task, task_version, suite, tier, lang, model, started, duration_ms, status, pass, score, usd, decode_tps FROM eval_trial`
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	q += ` ORDER BY started, id`
	rows, err := l.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("eval report: %w", err)
	}
	defer rows.Close()
	var out []evalTrialRow
	for rows.Next() {
		var r evalTrialRow
		var passInt int
		if err := rows.Scan(&r.task, &r.taskVersion, &r.suite, &r.tier, &r.lang, &r.model, &r.started,
			&r.durationMS, &r.status, &passInt, &r.score, &r.usd, &r.decodeTPS); err != nil {
			return nil, fmt.Errorf("eval report: %w", err)
		}
		if f.Tasks != "" {
			matched, err := path.Match(f.Tasks, r.task)
			if err != nil {
				return nil, fmt.Errorf("eval report: tasks glob %q: %w", f.Tasks, err)
			}
			if !matched {
				continue
			}
		}
		r.pass = passInt != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func filterLatestEvalVersions(rows []evalTrialRow) []evalTrialRow {
	type latest struct {
		version string
		started int64
	}
	best := map[string]latest{}
	for _, r := range rows {
		cur, ok := best[r.task]
		if !ok || r.started > cur.started || (r.started == cur.started && r.taskVersion > cur.version) {
			best[r.task] = latest{version: r.taskVersion, started: r.started}
		}
	}
	out := make([]evalTrialRow, 0, len(rows))
	for _, r := range rows {
		if r.taskVersion == best[r.task].version {
			out = append(out, r)
		}
	}
	return out
}

func combRatio(a, n, k int) float64 {
	if k <= 0 {
		return 1
	}
	if a < k || n < k {
		return 0
	}
	r := 1.0
	for i := range k {
		r *= float64(a-i) / float64(n-i)
	}
	return r
}

func passAtK(n, c, k int) float64 {
	return 1 - combRatio(n-c, n, k)
}

func passPowK(n, c, k int) float64 {
	return combRatio(c, n, k)
}

func cmpOptFloatDesc(a, b *float64) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return 1
	}
	if b == nil {
		return -1
	}
	if *a > *b {
		return -1
	}
	if *a < *b {
		return 1
	}
	return 0
}

// WriteJSON prints the eval report as one indented JSON document.
func (r EvalReport) WriteJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// WriteText prints the per-model and per-task tables as aligned text.
func (r EvalReport) WriteText(w io.Writer) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tTRIALS\tPASS@1\t90% INTERVAL\tK\tPASS@K\tPASS^K\tLEGACY-SCORE\t$\t$/PASS\tP50-DUR\tDECODE-TPS\tSTATUS")
	for _, m := range r.Models {
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%d\t%s\t%s\t%s\t%.2f\t%s\t%s\t%s\t%s\n",
			m.Model, m.Trials, percent(m.PassAt1), interval(m.WilsonLow, m.WilsonHigh),
			m.K, percent(m.PassAtK), percent(m.PassPowK), figure(m.MeanScore, "%.2f"),
			m.CostUSD, dollars(m.USDPerPass), fmtDurationMS(m.DurationP50MS),
			figure(m.MeanDecodeTPS, "%.1f"), evalStatusSummary(m.Timeouts, m.Capped, m.Errors))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(r.Tasks) == 0 {
		return nil
	}
	fmt.Fprintln(w)
	tw2 := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	var head strings.Builder
	head.WriteString("TASK\tSUITE\tTIER")
	for _, m := range r.Models {
		head.WriteByte('\t')
		head.WriteString(m.Model)
	}
	head.WriteString("\tFLAG")
	fmt.Fprintln(tw2, head.String())
	for _, t := range r.Tasks {
		var line strings.Builder
		fmt.Fprintf(&line, "%s\t%s\t%s", t.Task, t.Suite, t.Tier)
		for _, m := range r.Models {
			line.WriteByte('\t')
			if tm, ok := t.ByModel[m.Model]; ok && tm.Trials > 0 {
				fmt.Fprintf(&line, "%d/%d score=%s", tm.Passed, tm.Trials, figure(tm.MeanScore, "%.2f"))
			} else {
				line.WriteByte('-')
			}
		}
		line.WriteByte('\t')
		if t.Suspect {
			line.WriteString("SUSPECT")
		}
		fmt.Fprintln(tw2, line.String())
	}
	return tw2.Flush()
}

func fmtDurationMS(ms *int64) string {
	if ms == nil {
		return "-"
	}
	v := *ms
	if v < 1000 {
		return fmt.Sprintf("%dms", v)
	}
	if v < 60_000 {
		return fmt.Sprintf("%.1fs", float64(v)/1000)
	}
	s := (v + 500) / 1000
	return fmt.Sprintf("%dm%02ds", s/60, s%60)
}

func evalStatusSummary(timeouts, capped, errs int) string {
	var parts []string
	if timeouts > 0 {
		parts = append(parts, fmt.Sprintf("%d timeout", timeouts))
	}
	if capped > 0 {
		parts = append(parts, fmt.Sprintf("%d capped", capped))
	}
	if errs > 0 {
		parts = append(parts, fmt.Sprintf("%d error", errs))
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}
