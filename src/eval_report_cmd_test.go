package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Quentin-M/paddock/cost"
)

func writeCmdEvalFixture(t *testing.T, state, run, task, model string, trial int, pass bool) {
	t.Helper()
	slug := strings.ReplaceAll(model, "/", "~")
	dir := filepath.Join(cost.EvalRunsDir(state), run, task, slug, string(rune('0'+trial)))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := map[string]any{
		"v": 1, "id": run + "/" + task + "/" + slug + "/" + string(rune('0'+trial)),
		"run": run, "task": task, "task_version": "abcdef123456",
		"suite": "regression", "tier": "standard", "lang": "go",
		"model": model, "trial": trial, "started": int64(1765690200000 + trial*1000),
		"duration_ms": int64(20000), "status": "done", "error": "",
		"pass": pass, "score": 1.0,
		"graders":       []map[string]any{{"name": "tests", "kind": "cmd", "pass": pass, "score": 1.0, "unknown": false, "duration_ms": 500, "detail": ""}},
		"usd":           0.25,
		"requests":      5,
		"input":         1000,
		"output":        200,
		"cache_read":    0,
		"decode_tps":    95.0,
		"files_changed": 1,
		"loc_added":     20,
		"loc_removed":   2,
		"transcript":    "session/s.jsonl",
	}
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(dir, "result.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEvalReportAndPriorCLI(t *testing.T) {
	state := t.TempDir()
	writeCmdEvalFixture(t, state, "r1", "spsc-ring", "gw/neon", 1, true)
	writeCmdEvalFixture(t, state, "r1", "spsc-ring", "gw/neon", 2, false)
	writeCmdEvalFixture(t, state, "r1", "spsc-ring", "gw/ergo", 1, false)
	writeCmdEvalFixture(t, state, "r1", "spsc-ring", "gw/ergo", 2, false)

	var out bytes.Buffer
	code, err := evalReport(context.Background(), state, []string{"--run", "r1", "--json"}, &out)
	if code != 0 || err != nil {
		t.Fatalf("evalReport json: code %d err %v", code, err)
	}
	var rep cost.EvalReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal report: %v\n%s", err, out.String())
	}
	if len(rep.Models) != 2 || rep.Models[0].Model != "gw/neon" || *rep.Models[0].PassAtK != 1.0 || *rep.Models[0].PassPowK != 0.0 {
		t.Fatalf("report models = %+v", rep.Models)
	}

	out.Reset()
	code, err = evalPrior(context.Background(), state, []string{"--write"}, &out)
	if code != 0 || err != nil {
		t.Fatalf("evalPrior --write: code %d err %v", code, err)
	}
	if !strings.Contains(out.String(), "standard") || !strings.Contains(out.String(), "gw/neon") {
		t.Fatalf("evalPrior output = %s", out.String())
	}
	pf, err := cost.ReadEvalPrior(state)
	if err != nil {
		t.Fatalf("ReadEvalPrior: %v", err)
	}
	if pf.Tiers["standard"]["gw/neon"].Alpha != 1 || pf.Tiers["standard"]["gw/neon"].Beta != 1 {
		t.Fatalf("written prior = %+v", pf.Tiers["standard"]["gw/neon"])
	}
}
