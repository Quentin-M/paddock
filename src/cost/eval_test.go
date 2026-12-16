package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/route"
)

func writeEvalResult(t *testing.T, state string, r map[string]any) string {
	t.Helper()
	run := r["run"].(string)
	task := r["task"].(string)
	model := strings.ReplaceAll(r["model"].(string), "/", "~")
	trial := r["trial"].(int)
	dir := filepath.Join(EvalRunsDir(state), run, task, model, string(rune('0'+trial)))
	if trial >= 10 {
		dir = filepath.Join(EvalRunsDir(state), run, task, model, jsonNum(trial))
	}
	must(t, os.MkdirAll(dir, 0o755))
	p := filepath.Join(dir, "result.json")
	b, err := json.MarshalIndent(r, "", "  ")
	must(t, err)
	must(t, os.WriteFile(p, b, 0o644))
	return p
}

func jsonNum(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func evalTrialFixture(run, task, ver, suite, tier, lang, model string, trial int, started, durMS int64, status string, pass bool, score, usd float64, tps any) map[string]any {
	slug := strings.ReplaceAll(model, "/", "~")
	return map[string]any{
		"v":             1,
		"id":            run + "/" + task + "/" + slug + "/" + jsonNum(trial),
		"run":           run,
		"task":          task,
		"task_version":  ver,
		"suite":         suite,
		"tier":          tier,
		"lang":          lang,
		"model":         model,
		"trial":         trial,
		"started":       started,
		"duration_ms":   durMS,
		"status":        status,
		"error":         "",
		"pass":          pass,
		"score":         score,
		"graders":       []map[string]any{{"name": "tests", "kind": "cmd", "pass": pass, "score": score, "unknown": false, "duration_ms": 1200, "detail": "ok"}},
		"usd":           usd,
		"requests":      12,
		"input":         50000,
		"output":        4000,
		"cache_read":    100000,
		"decode_tps":    tps,
		"files_changed": 2,
		"loc_added":     80,
		"loc_removed":   5,
		"transcript":    "session/t.jsonl",
	}
}

func near(a, b float64) bool { return math.Abs(a-b) <= 1e-9 }

func TestEvalIngestIdempotentReplacesChangedAndIngestEvalRun(t *testing.T) {
	f := newFixture(t)
	r1 := evalTrialFixture("run-1", "spsc-ring", "aaaaaaaaaaaa", "regression", "standard", "go",
		"agentgateway/gemini-4-neon", 1, 1765690200000, 412000, "done", true, 0.92, 0.84, 88.5)
	r2 := evalTrialFixture("run-1", "spsc-ring", "aaaaaaaaaaaa", "regression", "standard", "go",
		"agentgateway/gemini-4-neon", 2, 1765690300000, 300000, "timeout", false, 0.0, 0.50, nil)
	r2["error"] = "deadline exceeded"
	p1 := writeEvalResult(t, f.state, r1)
	writeEvalResult(t, f.state, r2)

	st := f.ingest()
	if st.EvalTrials != 2 {
		t.Fatalf("first ingest EvalTrials = %d, want 2", st.EvalTrials)
	}
	st2 := f.ingest()
	if st2.EvalTrials != 0 {
		t.Fatalf("second ingest EvalTrials = %d, want 0 (idempotent)", st2.EvalTrials)
	}

	l := f.ledger()
	var (
		id, run, task, ver, suite, tier, lang, model, status, errStr, graders, transcript, raw string
		v, trial, passInt, reqs, filesChanged, locAdded, locRemoved                            int
		started, durMS, input, output, cacheRead                                               int64
		score, usd                                                                             float64
		tps                                                                                    *float64
	)
	must(t, l.db.QueryRowContext(ctx, `SELECT id, v, run, task, task_version, suite, tier, lang, model, trial,
		started, duration_ms, status, error, pass, score, graders, usd, requests, input, output, cache_read,
		decode_tps, files_changed, loc_added, loc_removed, transcript, raw FROM eval_trial WHERE id = ?`, r1["id"]).
		Scan(&id, &v, &run, &task, &ver, &suite, &tier, &lang, &model, &trial, &started, &durMS, &status,
			&errStr, &passInt, &score, &graders, &usd, &reqs, &input, &output, &cacheRead, &tps,
			&filesChanged, &locAdded, &locRemoved, &transcript, &raw))
	rawWant, err := os.ReadFile(p1)
	must(t, err)
	if id != r1["id"] || v != 1 || run != "run-1" || task != "spsc-ring" || ver != "aaaaaaaaaaaa" ||
		suite != "regression" || tier != "standard" || lang != "go" || model != "agentgateway/gemini-4-neon" ||
		trial != 1 || started != 1765690200000 || durMS != 412000 || status != "done" || passInt != 1 ||
		score != 0.92 || usd != 0.84 || reqs != 12 || input != 50000 || output != 4000 || cacheRead != 100000 ||
		tps == nil || *tps != 88.5 || filesChanged != 2 || locAdded != 80 || locRemoved != 5 ||
		transcript != "session/t.jsonl" || !strings.Contains(graders, `"name":"tests"`) || raw != string(rawWant) {
		t.Fatalf("ingested row mismatch: id=%s score=%v tps=%v graders=%s", id, score, tps, graders)
	}

	r1["pass"] = false
	r1["score"] = 0.25
	writeEvalResult(t, f.state, r1)
	st3 := f.ingest()
	if st3.EvalTrials != 1 {
		t.Fatalf("changed file ingest EvalTrials = %d, want 1", st3.EvalTrials)
	}
	must(t, l.db.QueryRowContext(ctx, `SELECT pass, score FROM eval_trial WHERE id = ?`, r1["id"]).Scan(&passInt, &score))
	if passInt != 0 || score != 0.25 {
		t.Fatalf("replaced row = pass %d score %v, want 0 and 0.25", passInt, score)
	}

	r3 := evalTrialFixture("run-2", "flyweight", "bbbbbbbbbbbb", "regression", "standard", "go",
		"agentgateway/gemini-4-neon", 1, 1765690400000, 100000, "done", true, 1.0, 0.20, 120.0)
	writeEvalResult(t, f.state, r3)
	must(t, l.IngestEvalRun(ctx, f.state, "run-2"))
	var n int
	must(t, l.db.QueryRowContext(ctx, `SELECT count(*) FROM eval_trial WHERE run = 'run-2'`).Scan(&n))
	if n != 1 {
		t.Fatalf("IngestEvalRun rows = %d, want 1", n)
	}
}

func TestEvalReportComputesExactPassAtKPassPowKSuspectAndFilters(t *testing.T) {
	f := newFixture(t)
	day1 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixMilli()
	day2 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC).UnixMilli()
	m1 := "agentgateway/gemini-4-neon"
	m2 := "agentgateway/amazon-ergo-1.0"

	writeEvalResult(t, f.state, evalTrialFixture("run-old", "spsc-ring", "000000000000", "regression", "standard", "go", m1, 1, day1, 90000, "done", false, 0.0, 1.00, 50.0))

	writeEvalResult(t, f.state, evalTrialFixture("run-new", "spsc-ring", "aaaaaaaaaaaa", "regression", "standard", "go", m1, 1, day2+1, 10000, "done", true, 1.0, 0.40, 80.0))
	writeEvalResult(t, f.state, evalTrialFixture("run-new", "spsc-ring", "aaaaaaaaaaaa", "regression", "standard", "go", m1, 2, day2+2, 20000, "done", true, 0.8, 0.50, 90.0))
	writeEvalResult(t, f.state, evalTrialFixture("run-new", "spsc-ring", "aaaaaaaaaaaa", "regression", "standard", "go", m1, 3, day2+3, 30000, "done", false, 0.4, 0.60, 100.0))
	writeEvalResult(t, f.state, evalTrialFixture("run-new", "spsc-ring", "aaaaaaaaaaaa", "regression", "standard", "go", m1, 4, day2+4, 40000, "done", false, 0.2, 0.50, nil))
	writeEvalResult(t, f.state, evalTrialFixture("run-new", "flyweight", "bbbbbbbbbbbb", "regression", "standard", "go", m1, 1, day2+5, 50000, "done", true, 1.0, 0.20, 110.0))
	writeEvalResult(t, f.state, evalTrialFixture("run-new", "flyweight", "bbbbbbbbbbbb", "regression", "standard", "go", m1, 2, day2+6, 60000, "done", true, 1.0, 0.30, 120.0))
	writeEvalResult(t, f.state, evalTrialFixture("run-new", "flyweight", "bbbbbbbbbbbb", "regression", "standard", "go", m1, 3, day2+7, 70000, "done", true, 1.0, 0.50, 100.0))
	writeEvalResult(t, f.state, evalTrialFixture("run-new", "broken-task", "cccccccccccc", "capability", "demanding", "zig", m1, 1, day2+8, 80000, "timeout", false, 0.0, 0.50, nil))
	writeEvalResult(t, f.state, evalTrialFixture("run-new", "broken-task", "cccccccccccc", "capability", "demanding", "zig", m1, 2, day2+9, 90000, "capped", false, 0.0, 0.50, nil))

	writeEvalResult(t, f.state, evalTrialFixture("run-new", "spsc-ring", "aaaaaaaaaaaa", "regression", "standard", "go", m2, 1, day2+10, 15000, "done", true, 1.0, 0.10, 200.0))
	writeEvalResult(t, f.state, evalTrialFixture("run-new", "spsc-ring", "aaaaaaaaaaaa", "regression", "standard", "go", m2, 2, day2+11, 25000, "error", false, 0.0, 0.10, nil))
	writeEvalResult(t, f.state, evalTrialFixture("run-new", "broken-task", "cccccccccccc", "capability", "demanding", "zig", m2, 1, day2+12, 35000, "done", false, 0.1, 0.20, 180.0))
	writeEvalResult(t, f.state, evalTrialFixture("run-new", "broken-task", "cccccccccccc", "capability", "demanding", "zig", m2, 2, day2+13, 45000, "done", false, 0.1, 0.20, 220.0))

	f.ingest()
	l := f.ledger()

	rep, err := l.EvalReport(ctx, EvalFilter{})
	must(t, err)
	if len(rep.Models) != 2 {
		t.Fatalf("models = %d, want 2: %+v", len(rep.Models), rep.Models)
	}
	gotM1 := rep.Models[0]
	wantLo, wantHi := wilson(5, 9)
	if gotM1.Model != m1 || gotM1.Tasks != 3 || gotM1.Trials != 9 || gotM1.Passed != 5 || gotM1.K != 2 ||
		!near(*gotM1.PassAt1, 5.0/9.0) ||
		!near(*gotM1.WilsonLow, wantLo) || !near(*gotM1.WilsonHigh, wantHi) ||
		!near(*gotM1.PassAtK, 11.0/18.0) || !near(*gotM1.PassPowK, 7.0/18.0) ||
		!near(*gotM1.MeanScore, 5.4/9.0) ||
		!near(gotM1.CostUSD, 4.0) || !near(*gotM1.USDPerPass, 0.8) ||
		*gotM1.DurationP50MS != 50000 || !near(*gotM1.MeanDecodeTPS, 100.0) ||
		gotM1.Timeouts != 1 || gotM1.Capped != 1 || gotM1.Errors != 0 {
		t.Fatalf("M1 row = %+v", gotM1)
	}

	gotM2 := rep.Models[1]
	wantLo2, wantHi2 := wilson(1, 4)
	if gotM2.Model != m2 || gotM2.Tasks != 2 || gotM2.Trials != 4 || gotM2.Passed != 1 || gotM2.K != 2 ||
		!near(*gotM2.PassAt1, 0.25) ||
		!near(*gotM2.WilsonLow, wantLo2) || !near(*gotM2.WilsonHigh, wantHi2) ||
		!near(*gotM2.PassAtK, 0.5) || !near(*gotM2.PassPowK, 0.0) ||
		!near(*gotM2.MeanScore, 0.3) ||
		!near(gotM2.CostUSD, 0.6) || !near(*gotM2.USDPerPass, 0.6) ||
		*gotM2.DurationP50MS != 25000 || !near(*gotM2.MeanDecodeTPS, 200.0) ||
		gotM2.Timeouts != 0 || gotM2.Capped != 0 || gotM2.Errors != 1 {
		t.Fatalf("M2 row = %+v", gotM2)
	}

	if len(rep.Tasks) != 3 {
		t.Fatalf("tasks = %d, want 3", len(rep.Tasks))
	}
	byTask := map[string]EvalTaskRow{}
	for _, tr := range rep.Tasks {
		byTask[tr.Task] = tr
	}
	if !byTask["broken-task"].Suspect || byTask["broken-task"].Trials != 4 || byTask["broken-task"].Passed != 0 {
		t.Fatalf("broken-task = %+v, want Suspect with 4 trials 0 passes", byTask["broken-task"])
	}
	tm1 := byTask["spsc-ring"].ByModel[m1]
	tm2 := byTask["spsc-ring"].ByModel[m2]
	if byTask["spsc-ring"].Suspect || byTask["spsc-ring"].TaskVersion != "aaaaaaaaaaaa" ||
		tm1.Trials != 4 || tm1.Passed != 2 || tm1.PassRate != 0.5 || tm1.MeanScore == nil || !near(*tm1.MeanScore, 0.6) ||
		tm2.Trials != 2 || tm2.Passed != 1 || tm2.PassRate != 0.5 || tm2.MeanScore == nil || !near(*tm2.MeanScore, 0.5) {
		t.Fatalf("spsc-ring = %+v", byTask["spsc-ring"])
	}

	var textBuf bytes.Buffer
	must(t, rep.WriteText(&textBuf))
	txt := textBuf.String()
	for _, want := range []string{"PASS@1", "PASS@K", "PASS^K", "SUSPECT", "1 timeout, 1 capped", "1 error", m1, "spsc-ring"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text report missing %q:\n%s", want, txt)
		}
	}

	var jsonBuf bytes.Buffer
	must(t, rep.WriteJSON(&jsonBuf))
	var decoded EvalReport
	must(t, json.Unmarshal(jsonBuf.Bytes(), &decoded))
	if len(decoded.Models) != 2 || len(decoded.Tasks) != 3 {
		t.Fatalf("JSON roundtrip = %+v", decoded)
	}

	allV, err := l.EvalReport(ctx, EvalFilter{AllVersions: true})
	must(t, err)
	if allV.Models[0].Trials != 10 {
		t.Fatalf("--all-versions M1 trials = %d, want 10 (includes older spsc-ring)", allV.Models[0].Trials)
	}

	regOnly, err := l.EvalReport(ctx, EvalFilter{Suite: "regression", Tasks: "spsc-*", Run: "run-new", Since: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)})
	must(t, err)
	if len(regOnly.Tasks) != 1 || regOnly.Tasks[0].Task != "spsc-ring" {
		t.Fatalf("filtered report tasks = %+v, want only spsc-ring", regOnly.Tasks)
	}
}

func TestEvalPriorComputesBoundedBetaPseudoCounts(t *testing.T) {
	if EvalPriorMaxWeight >= route.MinVerified {
		t.Fatalf("EvalPriorMaxWeight %d must be strictly below route.MinVerified %d", EvalPriorMaxWeight, route.MinVerified)
	}
	f := newFixture(t)
	ts := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC).UnixMilli()
	m1, m2 := "agentgateway/gemini-4-neon", "agentgateway/amazon-ergo-1.0"
	for i := 1; i <= 15; i++ {
		writeEvalResult(t, f.state, evalTrialFixture("run-p", "spsc-ring", "aaaaaaaaaaaa", "regression", "standard", "go", m1, i, ts+int64(i), 10000, "done", i <= 12, 1.0, 0.1, 90.0))
	}
	for i := 1; i <= 4; i++ {
		writeEvalResult(t, f.state, evalTrialFixture("run-p", "spsc-ring", "aaaaaaaaaaaa", "regression", "standard", "go", m2, i, ts+int64(i), 10000, "done", i == 1, 1.0, 0.1, 90.0))
	}
	f.ingest()
	l := f.ledger()

	pf, err := l.EvalPrior(ctx, false)
	must(t, err)
	e1 := pf.Tiers["standard"][m1]
	if e1.Trials != 15 || e1.Passed != 12 || !near(e1.Weight, 10) || !near(e1.Alpha, 8) || !near(e1.Beta, 2) {
		t.Fatalf("m1 prior = %+v, want weight 10 alpha 8 beta 2", e1)
	}
	e2 := pf.Tiers["standard"][m2]
	if e2.Trials != 4 || e2.Passed != 1 || !near(e2.Weight, 4) || !near(e2.Alpha, 1) || !near(e2.Beta, 3) {
		t.Fatalf("m2 prior = %+v, want weight 4 alpha 1 beta 3", e2)
	}

	must(t, WriteEvalPrior(f.state, pf))
	got, err := ReadEvalPrior(f.state)
	must(t, err)
	if got.Tiers["standard"][m1] != e1 || got.Tiers["standard"][m2] != e2 {
		t.Fatalf("prior.json roundtrip = %+v, want %+v", got, pf)
	}
	var buf bytes.Buffer
	must(t, pf.WriteText(&buf))
	if !strings.Contains(buf.String(), "standard") || !strings.Contains(buf.String(), "8.00") {
		t.Fatalf("prior text = %s", buf.String())
	}
}

func TestEvalReportMeanScoreIncludesFloorTrials(t *testing.T) {
	f := newFixture(t)
	ts := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC).UnixMilli()
	m := "agentgateway/gemini-4-neon"
	writeEvalResult(t, f.state, evalTrialFixture("run-floor", "timing-wheel", "aaaaaaaaaaaa", "capability", "standard", "go", m, 1, ts+1, 10000, "done", true, 1.0, 0.1, 90.0))
	writeEvalResult(t, f.state, evalTrialFixture("run-floor", "timing-wheel", "aaaaaaaaaaaa", "capability", "standard", "go", m, 2, ts+2, 10000, "timeout", false, -4, 0.1, 0.0))
	writeEvalResult(t, f.state, evalTrialFixture("run-floor", "timing-wheel", "aaaaaaaaaaaa", "capability", "standard", "go", m, 3, ts+3, 10000, "capped", false, -4, 0.1, 0.0))
	f.ingest()
	rep, err := f.ledger().EvalReport(context.Background(), EvalFilter{})
	must(t, err)
	if len(rep.Models) != 1 || rep.Models[0].MeanScore == nil {
		t.Fatalf("report = %+v", rep)
	}
	if got := *rep.Models[0].MeanScore; math.Abs(got-(-7.0/3.0)) > 1e-9 {
		t.Fatalf("mean score = %v, want %v (floor trials included)", got, -7.0/3.0)
	}
}
