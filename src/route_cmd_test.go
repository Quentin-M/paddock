package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Quentin-M/paddock/route"
)

func pickWith(t *testing.T, in string, stats armStats) (int, string, error) {
	t.Helper()
	var out bytes.Buffer
	code, err := routePick(strings.NewReader(in), &out, stats, nil)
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
	want := route.Choose([]string{"a", "b"}, nil, route.Rand("s"))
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
	code, err := routePick(strings.NewReader(`{"intervention":"route/1","tier":"routine","arms":["a"],"seed":"s"}`), &out, stats, speeds)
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
