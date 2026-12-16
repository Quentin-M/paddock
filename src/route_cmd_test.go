package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Quentin-M/paddock/cost"
	"github.com/Quentin-M/paddock/route"
)

func pickWith(t *testing.T, in string, stats armStats) (int, string, error) {
	t.Helper()
	var out bytes.Buffer
	code, err := routePick(strings.NewReader(in), &out, stats, nil, nil)
	return code, out.String(), err
}

func TestRoutePickSingleArmPrintsContractJSON(t *testing.T) {
	stats := func(_ context.Context, intervention, tier string) (map[string]route.Stat, error) {
		if intervention != "route/1" || tier != "standard" {
			t.Errorf("stats asked for %q %q", intervention, tier)
		}
		return map[string]route.Stat{"gw/neon": {N: 5, Verified: 3, Passed: 2}}, nil
	}
	code, out, err := pickWith(t, `{"intervention":"route/1","tier":"standard","arms":["gw/neon"],"seed":"s"}`, stats)
	want := `{"model":"gw/neon","tier":"standard","policy":"single","stats":{"gw/neon":{"n":5,"verified":3,"passed":2}}}` + "\n"
	if code != 0 || err != nil || out != want {
		t.Fatalf("code %d err %v out %q, want %q", code, err, out, want)
	}
}

func TestRoutePickLedgerErrorFallsBackToUniform(t *testing.T) {
	stats := func(context.Context, string, string) (map[string]route.Stat, error) { return nil, errors.New("locked") }
	code, out, err := pickWith(t, `{"intervention":"route/1","tier":"routine","arms":["a","b"],"seed":"s"}`, stats)
	if code != 0 || err != nil {
		t.Fatalf("code %d err %v", code, err)
	}
	want := route.Choose([]string{"a", "b"}, nil, nil, route.Rand("s"))
	if !strings.Contains(out, `"policy":"uniform"`) || !strings.Contains(out, `"model":"`+want.Model+`"`) ||
		!strings.Contains(out, `"stats":{"a":{"n":0,"verified":0,"passed":0},"b":{"n":0,"verified":0,"passed":0}}`) {
		t.Fatalf("out %q", out)
	}
}

func TestRoutePickRejectsEmptyArmsAndBadJSON(t *testing.T) {
	stats := func(context.Context, string, string) (map[string]route.Stat, error) { return nil, nil }
	for _, in := range []string{`{"intervention":"route/1","tier":"routine","arms":[],"seed":"s"}`, `{"intervention":"route/1","tier":"routine","seed":"s"}`, `nope`} {
		code, out, err := pickWith(t, in, stats)
		if code != 2 || err == nil || out != "" {
			t.Fatalf("%q: code %d err %v out %q", in, code, err, out)
		}
	}
}

func TestRoutePickPlacesFactsAndNamesTheTier(t *testing.T) {
	stats := func(_ context.Context, _, tier string) (map[string]route.Stat, error) {
		if tier != "fixed:reviewer" {
			t.Errorf("stats asked for tier %q", tier)
		}
		return nil, nil
	}
	in := `{"intervention":"route/1","facts":{"review":true,"confidence":1},"floor":0.7,` +
		`"tiers":{"routine":["gw/amazon-ergo-1.0"]},"reviewers":["gw/gemini-4-neon","gw/gpt-6.1-sol"],` +
		`"authors":["gw/claude-opus-5-5"],"seed":"s"}`
	code, out, err := pickWith(t, in, stats)
	want := `{"model":"gw/gemini-4-neon","tier":"fixed:reviewer","basis":"review of gw/claude-opus-5-5: gw/gemini-4-neon","policy":"single",` +
		`"stats":{"gw/gemini-4-neon":{"n":0,"verified":0,"passed":0}}}` + "\n"
	if code != 0 || err != nil || out != want {
		t.Fatalf("code %d err %v out %q, want %q", code, err, out, want)
	}
}

func TestRoutePickPrintsSubagentDecodeSpeedPerArm(t *testing.T) {
	stats := func(context.Context, string, string) (map[string]route.Stat, error) {
		return map[string]route.Stat{"a": {N: 2, Verified: 1, Passed: 1}}, nil
	}
	speeds := func(context.Context) (map[string]float64, error) { return map[string]float64{"a": 142.5}, nil }
	var out bytes.Buffer
	code, err := routePick(strings.NewReader(`{"intervention":"route/1","tier":"routine","arms":["a"],"seed":"s"}`), &out, stats, speeds, nil)
	want := `{"model":"a","tier":"routine","policy":"single","stats":{"a":{"n":2,"verified":1,"passed":1,"decode_tps_p50":142.5}}}` + "\n"
	if code != 0 || err != nil || out.String() != want {
		t.Fatalf("code %d err %v out %q, want %q", code, err, out.String(), want)
	}
}

func TestRoutePickKeepsFixedTiersUniformPastThirtyVerified(t *testing.T) {
	stats := func(context.Context, string, string) (map[string]route.Stat, error) {
		return map[string]route.Stat{"a": {N: 90, Verified: 90, Passed: 90}, "b": {N: 90, Verified: 90, Passed: 0}}, nil
	}
	code, out, err := pickWith(t, `{"intervention":"route/1","tier":"fixed:reviewer","arms":["a","b"],"seed":"s"}`, stats)
	if code != 0 || err != nil || !strings.Contains(out, `"policy":"uniform"`) {
		t.Fatalf("code %d err %v out %q", code, err, out)
	}
}

func TestRoutePickEvalPriorWiringAndToggle(t *testing.T) {
	state := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(cost.ConfigPath(state)), 0o700); err != nil {
		t.Fatal(err)
	}
	writeCfg := func(enabled bool) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"sha": "abc",
			"interventions": []map[string]any{{
				"id":      "route/1",
				"kind":    "route",
				"version": "v1",
				"config":  map[string]any{"eval_prior": enabled},
			}},
		})
		if err := os.WriteFile(cost.ConfigPath(state), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := cost.WriteEvalPrior(state, cost.EvalPriorFile{
		Version:   1,
		MaxWeight: cost.EvalPriorMaxWeight,
		Tiers: map[string]map[string]cost.EvalPriorEntry{
			"standard": {
				"gw/a": {Alpha: 9.5, Beta: 0.5, Trials: 10, Passed: 10, PassRate: 0.95, Weight: 10},
				"gw/b": {Alpha: 0.5, Beta: 9.5, Trials: 10, Passed: 0, PassRate: 0.05, Weight: 10},
			},
			"fixed:reviewer": {
				"gw/a": {Alpha: 10, Beta: 0, Trials: 10, Passed: 10, PassRate: 1, Weight: 10},
				"gw/b": {Alpha: 0, Beta: 10, Trials: 10, Passed: 0, PassRate: 0, Weight: 10},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	emptyStats := func(context.Context, string, string) (map[string]route.Stat, error) { return nil, nil }
	draw := func(tier string, n int) (map[string]int, string) {
		hits := map[string]int{}
		policy := ""
		for i := range n {
			var out bytes.Buffer
			req := fmt.Sprintf(`{"intervention":"route/1","tier":%q,"arms":["gw/a","gw/b"],"seed":"s-%d"}`, tier, i)
			code, err := routePick(strings.NewReader(req), &out, emptyStats, nil, evalPriors(state))
			if code != 0 || err != nil {
				t.Fatalf("code %d err %v", code, err)
			}
			var res pickOut
			if err := json.Unmarshal(out.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			hits[res.Model]++
			policy = res.Policy
		}
		return hits, policy
	}

	writeCfg(true)
	hits, policy := draw("standard", 1000)
	if policy != route.Thompson || hits["gw/a"] < 850 {
		t.Fatalf("eval_prior on: policy %q hits %v", policy, hits)
	}
	fixedHits, fixedPolicy := draw("fixed:reviewer", 200)
	if fixedPolicy != route.Uniform || fixedHits["gw/a"] < 70 || fixedHits["gw/a"] > 130 {
		t.Fatalf("fixed tier ignored prior failed: policy %q hits %v", fixedPolicy, fixedHits)
	}

	writeCfg(false)
	offHits, offPolicy := draw("standard", 1000)
	if offPolicy != route.Uniform || offHits["gw/a"] < 420 || offHits["gw/a"] > 580 {
		t.Fatalf("eval_prior off: policy %q hits %v", offPolicy, offHits)
	}

	writeCfg(true)
	if err := os.Remove(cost.EvalPriorPath(state)); err != nil {
		t.Fatal(err)
	}
	missHits, missPolicy := draw("standard", 200)
	if missPolicy != route.Uniform || missHits["gw/a"] < 70 || missHits["gw/a"] > 130 {
		t.Fatalf("missing prior.json: policy %q hits %v", missPolicy, missHits)
	}
}
